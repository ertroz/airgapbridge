package proxy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const proxyCopyBufSize = 32 * 1024

var (
	connectEstablishedResp = []byte("HTTP/1.1 200 Connection Established\r\nProxy-agent: airgapbridge\r\n\r\n")
	sharedBufPool          = &bytesBufferPool{
		pool: sync.Pool{
			New: func() any {
				b := make([]byte, proxyCopyBufSize)
				return &b
			},
		},
	}
)

type bytesBufferPool struct {
	pool sync.Pool
}

func (p *bytesBufferPool) Get() []byte {
	return *(p.pool.Get().(*[]byte))
}

func (p *bytesBufferPool) Put(b []byte) {
	if cap(b) < proxyCopyBufSize {
		return
	}
	b = b[:proxyCopyBufSize]
	p.pool.Put(&b)
}

func copyWithPool(dst io.Writer, src io.Reader) (int64, error) {
	bufPtr := sharedBufPool.pool.Get().(*[]byte)
	n, err := io.CopyBuffer(dst, src, *bufPtr)
	sharedBufPool.pool.Put(bufPtr)
	return n, err
}

// chanListener delivers hijacked CONNECT sockets directly to the internal TLS
// http.Server without an extra loopback TCP hop, kernel socket pair, or copy goroutines.
type chanListener struct {
	addr   net.Addr
	connCh chan net.Conn
	done   chan struct{}
	once   sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{
		addr:   &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443},
		connCh: make(chan net.Conn, 64),
		done:   make(chan struct{}),
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.connCh:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() {
		close(l.done)
	})
	return nil
}

func (l *chanListener) Addr() net.Addr {
	return l.addr
}

func (l *chanListener) Enqueue(c net.Conn) bool {
	select {
	case l.connCh <- c:
		return true
	case <-l.done:
		return false
	}
}

type prefixedConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

type Options struct {
	SitURL      string
	LocalPort   int
	ProxyPort   int
	BypassPaths []string
}

type Server struct {
	ProxyPort      int
	forwardServer  *http.Server
	internalServer *http.Server
	transports     []*http.Transport
}

func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var (
		wg         sync.WaitGroup
		err1, err2 error
	)
	if s.forwardServer != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err1 = s.forwardServer.Shutdown(ctx)
		}()
	}
	if s.internalServer != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err2 = s.internalServer.Shutdown(ctx)
		}()
	}
	wg.Wait()

	for _, tr := range s.transports {
		if tr != nil {
			tr.CloseIdleConnections()
		}
	}

	if err1 != nil {
		return err1
	}
	return err2
}

// extractAnchoredLiteralPrefix recognizes common patterns like "^/api/auth/.*" or "^/login/callback"
// that are semantically equivalent to strings.HasPrefix(s, literal).
func extractAnchoredLiteralPrefix(pattern string) (string, bool) {
	if !strings.HasPrefix(pattern, "^") {
		return "", false
	}
	body := pattern[1:]
	body = strings.TrimSuffix(body, ".*")
	if body == "" {
		return "", false
	}
	if strings.ContainsAny(body, `.+*?^$()|[]\`) {
		return "", false
	}
	return body, true
}

func buildBypassMatcher(patterns []string) (func(string) bool, error) {
	if len(patterns) == 0 {
		return func(string) bool { return false }, nil
	}

	prefixes := make([]string, 0, len(patterns))
	regexes := make([]*regexp.Regexp, 0, len(patterns))

	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("invalid bypassPath regex %q: %w", p, err)
		}
		if prefix, ok := extractAnchoredLiteralPrefix(p); ok {
			prefixes = append(prefixes, prefix)
		} else {
			regexes = append(regexes, re)
		}
	}

	if len(regexes) == 0 {
		return func(reqURL string) bool {
			for _, pfx := range prefixes {
				if strings.HasPrefix(reqURL, pfx) {
					return true
				}
			}
			return false
		}, nil
	}

	return func(reqURL string) bool {
		for _, pfx := range prefixes {
			if strings.HasPrefix(reqURL, pfx) {
				return true
			}
		}
		if idx := strings.IndexByte(reqURL, '?'); idx != -1 {
			pathOnly := reqURL[:idx]
			for _, re := range regexes {
				if re.MatchString(pathOnly) || re.MatchString(reqURL) {
					return true
				}
			}
			return false
		}
		for _, re := range regexes {
			if re.MatchString(reqURL) {
				return true
			}
		}
		return false
	}, nil
}

func Start(opts Options) (*Server, error) {
	sitParsed, err := url.Parse(opts.SitURL)
	if err != nil {
		return nil, fmt.Errorf("invalid sitUrl: %w", err)
	}
	sitHostname := strings.ToLower(sitParsed.Hostname())
	sitOrigin := fmt.Sprintf("%s://%s", sitParsed.Scheme, sitParsed.Host)

	localTarget, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", opts.LocalPort))
	if err != nil {
		return nil, err
	}

	shouldBypass, err := buildBypassMatcher(opts.BypassPaths)
	if err != nil {
		return nil, err
	}

	localDialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	localTransport := &http.Transport{
		Proxy:                 nil,
		DialContext:           localDialer.DialContext,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		WriteBufferSize:       proxyCopyBufSize,
		ReadBufferSize:        proxyCopyBufSize,
	}

	sitDialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	sitTransport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           sitDialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		WriteBufferSize:       proxyCopyBufSize,
		ReadBufferSize:        proxyCopyBufSize,
	}

	localHTTPPrefix := fmt.Sprintf("http://localhost:%d", opts.LocalPort)
	localIPPrefix := fmt.Sprintf("http://127.0.0.1:%d", opts.LocalPort)

	localProxy := httputil.NewSingleHostReverseProxy(localTarget)
	localProxy.Transport = localTransport
	localProxy.BufferPool = sharedBufPool
	localProxy.FlushInterval = -1
	origLocalDirector := localProxy.Director
	localProxy.Director = func(req *http.Request) {
		origHost := req.Host
		origOrigin := req.Header.Get("Origin")
		origLocalDirector(req)
		if origHost != "" {
			req.Host = origHost
		}
		if origOrigin != "" {
			req.Header.Set("Origin", origOrigin)
		}
		req.Header.Set("X-Forwarded-Host", sitParsed.Host)
		req.Header.Set("X-Forwarded-Proto", sitParsed.Scheme)
	}
	localProxy.ModifyResponse = func(resp *http.Response) error {
		if loc := resp.Header.Get("Location"); loc != "" {
			if strings.HasPrefix(loc, localHTTPPrefix) {
				resp.Header.Set("Location", sitOrigin+loc[len(localHTTPPrefix):])
			} else if strings.HasPrefix(loc, localIPPrefix) {
				resp.Header.Set("Location", sitOrigin+loc[len(localIPPrefix):])
			}
		}
		return nil
	}
	localProxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintf(w, "[airgapbridge] Local dev proxy error: %v", err)
	}

	sitProxy := httputil.NewSingleHostReverseProxy(sitParsed)
	sitProxy.Transport = sitTransport
	sitProxy.BufferPool = sharedBufPool
	sitProxy.FlushInterval = -1
	origSitDirector := sitProxy.Director
	sitProxy.Director = func(req *http.Request) {
		origHost := req.Host
		origSitDirector(req)
		if origHost != "" {
			req.Host = origHost
		}
	}
	sitProxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintf(w, "[airgapbridge] SIT upstream proxy error: %v", err)
	}

	cert, err := generateSelfSignedCert(sitHostname)
	if err != nil {
		return nil, fmt.Errorf("failed to generate TLS cert: %w", err)
	}

	internalMux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if shouldBypass(r.URL.RequestURI()) {
			sitProxy.ServeHTTP(w, r)
			return
		}
		localProxy.ServeHTTP(w, r)
	})

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	internalLn := newChanListener()
	internalServer := &http.Server{
		Handler:           internalMux,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		_ = internalServer.ServeTLS(internalLn, "", "")
	}()

	passthroughDialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	forwardHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			handleConnect(w, r, sitHostname, internalLn, passthroughDialer)
			return
		}
		handlePlainHTTP(w, r, sitHostname, shouldBypass, localProxy, sitTransport)
	})

	forwardAddr := fmt.Sprintf("127.0.0.1:%d", opts.ProxyPort)
	forwardLn, err := net.Listen("tcp", forwardAddr)
	if err != nil {
		_ = internalServer.Close()
		return nil, fmt.Errorf("failed to bind proxy on %s: %w", forwardAddr, err)
	}

	forwardServer := &http.Server{
		Handler:           forwardHandler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		_ = forwardServer.Serve(forwardLn)
	}()

	actualPort := forwardLn.Addr().(*net.TCPAddr).Port
	return &Server{
		ProxyPort:      actualPort,
		forwardServer:  forwardServer,
		internalServer: internalServer,
		transports:     []*http.Transport{localTransport, sitTransport},
	}, nil
}

func handleConnect(
	w http.ResponseWriter,
	r *http.Request,
	sitHostname string,
	internalLn *chanListener,
	dialer *net.Dialer,
) {
	authority := r.Host
	if authority == "" {
		authority = r.RequestURI
	}
	targetHost := extractHost(authority)

	// Intercepted SIT host: hand the hijacked client socket directly to the
	// internal TLS server (zero loopback TCP hop, zero extra copy goroutines).
	if strings.EqualFold(targetHost, sitHostname) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking not supported", http.StatusInternalServerError)
			return
		}
		clientConn, buf, err := hijacker.Hijack()
		if err != nil {
			return
		}
		if _, err := clientConn.Write(connectEstablishedResp); err != nil {
			_ = clientConn.Close()
			return
		}

		var handoffConn net.Conn = clientConn
		if buf != nil && buf.Reader.Buffered() > 0 {
			buffered := make([]byte, buf.Reader.Buffered())
			n, _ := io.ReadFull(buf.Reader, buffered)
			if n > 0 {
				handoffConn = &prefixedConn{
					Conn: clientConn,
					r:    io.MultiReader(bytes.NewReader(buffered[:n]), clientConn),
				}
			}
		}

		if !internalLn.Enqueue(handoffConn) {
			_ = handoffConn.Close()
		}
		return
	}

	// External host: pure TCP passthrough.
	upstreamConn, err := dialer.DialContext(r.Context(), "tcp", authority)
	if err != nil {
		http.Error(w, fmt.Sprintf("upstream dial failed: %v", err), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstreamConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, buf, err := hijacker.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		return
	}

	if _, err := clientConn.Write(connectEstablishedResp); err != nil {
		_ = upstreamConn.Close()
		_ = clientConn.Close()
		return
	}

	// Flush any buffered bytes from client reader into upstream.
	if buf != nil && buf.Reader.Buffered() > 0 {
		buffered := make([]byte, buf.Reader.Buffered())
		n, _ := io.ReadFull(buf.Reader, buffered)
		if n > 0 {
			_, _ = upstreamConn.Write(buffered[:n])
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = copyWithPool(upstreamConn, clientConn)
		if tc, ok := upstreamConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = copyWithPool(clientConn, upstreamConn)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
	_ = upstreamConn.Close()
	_ = clientConn.Close()
}

func handlePlainHTTP(
	w http.ResponseWriter,
	r *http.Request,
	sitHostname string,
	shouldBypass func(string) bool,
	localProxy *httputil.ReverseProxy,
	passthroughTransport *http.Transport,
) {
	if strings.EqualFold(r.URL.Hostname(), sitHostname) && !shouldBypass(r.URL.RequestURI()) {
		r.URL.Scheme = ""
		r.URL.Host = ""
		localProxy.ServeHTTP(w, r)
		return
	}

	req := r.Clone(r.Context())
	req.RequestURI = ""
	req.Header.Del("Proxy-Connection")
	resp, err := passthroughTransport.RoundTrip(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	dst := w.Header()
	for k, vals := range resp.Header {
		dst[k] = append([]string(nil), vals...)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = copyWithPool(w, resp.Body)
}

func extractHost(authority string) string {
	host, _, err := net.SplitHostPort(authority)
	if err == nil {
		return host
	}
	return strings.Trim(authority, "[]")
}

func generateSelfSignedCert(hostname string) (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}

	now := time.Now()
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: hostname,
		},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{hostname},
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(derBytes)
	if err != nil {
		return tls.Certificate{}, err
	}

	return tls.Certificate{
		Certificate: [][]byte{derBytes},
		PrivateKey:  priv,
		Leaf:        leaf,
	}, nil
}
