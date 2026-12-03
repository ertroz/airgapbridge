package proxy

import (
	"bufio"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestProxyInterceptsSitHTTPAndWebSocketAndPassesThroughOthers(t *testing.T) {
	// 1. Mock local dev server (HTTP + WebSocket upgrade echo)
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()

			sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			accept := base64.StdEncoding.EncodeToString(sum[:])
			_, _ = fmt.Fprintf(conn,
				"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\nHMR_OK",
				accept,
			)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"url":    r.URL.RequestURI(),
			"host":   r.Host,
			"origin": r.Header.Get("Origin"),
		})
	}))
	defer localSrv.Close()

	localURL, _ := url.Parse(localSrv.URL)
	var localPort int
	_, _ = fmt.Sscanf(localURL.Port(), "%d", &localPort)

	// 2. Mock external TCP server for passthrough test
	extLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer extLn.Close()
	go func() {
		for {
			c, err := extLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 64)
				n, _ := conn.Read(buf)
				_, _ = conn.Write([]byte("PASSTHROUGH:" + string(buf[:n])))
			}(c)
		}
	}()

	// 3. Start proxy on ephemeral port
	srv, err := Start(Options{
		SitURL:      "https://sit-app.company.com",
		LocalPort:   localPort,
		ProxyPort:   0,
		BypassPaths: []string{"^/api/auth/.*", "^/login/callback.*"},
	})
	if err != nil {
		t.Fatalf("proxy.Start failed: %v", err)
	}
	defer srv.Close()

	proxyAddr := fmt.Sprintf("127.0.0.1:%d", srv.ProxyPort)

	// Test A: CONNECT sit-app.company.com:443 -> TLS -> HTTP/1.1 request
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(conn, "CONNECT sit-app.company.com:443 HTTP/1.1\r\nHost: sit-app.company.com:443\r\n\r\n")
	br := bufio.NewReader(conn)
	statusLine, _ := br.ReadString('\n')
	if !strings.Contains(statusLine, "200") {
		t.Fatalf("expected 200 Connection Established, got %q", statusLine)
	}
	for {
		line, _ := br.ReadString('\n')
		if line == "\r\n" || line == "" {
			break
		}
	}

	tlsConn := tls.Client(conn, &tls.Config{
		ServerName:         "sit-app.company.com",
		InsecureSkipVerify: true,
	})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("TLS handshake failed: %v", err)
	}
	_, _ = fmt.Fprintf(tlsConn, "GET /hello?x=1 HTTP/1.1\r\nHost: sit-app.company.com\r\nOrigin: https://sit-app.company.com\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), nil)
	if err != nil {
		t.Fatalf("ReadResponse failed: %v", err)
	}
	var payload map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	_ = resp.Body.Close()
	_ = tlsConn.Close()

	if payload["url"] != "/hello?x=1" || payload["host"] != "sit-app.company.com" || payload["origin"] != "https://sit-app.company.com" {
		t.Fatalf("unexpected proxied payload: %+v", payload)
	}

	// Test A2: HTTP/2 multiplexing over intercepted CONNECT TLS tunnel
	proxyURL, _ := url.Parse("http://" + proxyAddr)
	h2Client := &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		},
	}
	defer h2Client.CloseIdleConnections()

	h2Resp, err := h2Client.Get("https://sit-app.company.com/vite/module.js")
	if err != nil {
		t.Fatalf("HTTP/2 proxied request failed: %v", err)
	}
	var h2Payload map[string]string
	_ = json.NewDecoder(h2Resp.Body).Decode(&h2Payload)
	_ = h2Resp.Body.Close()
	if h2Resp.ProtoMajor != 2 {
		t.Fatalf("expected HTTP/2 over intercepted TLS proxy, got %s", h2Resp.Proto)
	}
	if h2Payload["url"] != "/vite/module.js" || h2Payload["host"] != "sit-app.company.com" {
		t.Fatalf("unexpected HTTP/2 payload: %+v", h2Payload)
	}

	// Test B: CONNECT sit-app.company.com:443 -> TLS -> WebSocket Upgrade (HMR)
	wsRawConn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(wsRawConn, "CONNECT sit-app.company.com:443 HTTP/1.1\r\nHost: sit-app.company.com:443\r\n\r\n")
	wsBr := bufio.NewReader(wsRawConn)
	_, _ = wsBr.ReadString('\n')
	for {
		line, _ := wsBr.ReadString('\n')
		if line == "\r\n" || line == "" {
			break
		}
	}
	wsTLS := tls.Client(wsRawConn, &tls.Config{
		ServerName:         "sit-app.company.com",
		InsecureSkipVerify: true,
	})
	_, _ = fmt.Fprintf(wsTLS,
		"GET /_next/webpack-hmr HTTP/1.1\r\nHost: sit-app.company.com\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
	)
	wsRespBytes, _ := io.ReadAll(wsTLS)
	_ = wsTLS.Close()
	wsRespStr := string(wsRespBytes)
	if !strings.Contains(wsRespStr, "101 Switching Protocols") || !strings.Contains(wsRespStr, "HMR_OK") {
		t.Fatalf("expected 101 Switching Protocols + HMR_OK, got:\n%s", wsRespStr)
	}

	// Test C: CONNECT external host -> pure TCP passthrough
	ptConn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	extAddr := extLn.Addr().String()
	_, _ = fmt.Fprintf(ptConn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", extAddr, extAddr)
	ptBr := bufio.NewReader(ptConn)
	_, _ = ptBr.ReadString('\n')
	for {
		line, _ := ptBr.ReadString('\n')
		if line == "\r\n" || line == "" {
			break
		}
	}
	_, _ = ptConn.Write([]byte("PING"))
	ptOut, _ := io.ReadAll(ptBr)
	_ = ptConn.Close()
	if string(ptOut) != "PASSTHROUGH:PING" {
		t.Fatalf("expected PASSTHROUGH:PING, got %q", string(ptOut))
	}
}

func TestBuildBypassMatcher(t *testing.T) {
	matcher, err := buildBypassMatcher([]string{"^/api/auth/.*", "^/login/callback.*"})
	if err != nil {
		t.Fatalf("buildBypassMatcher failed: %v", err)
	}
	if !matcher("/api/auth/session") {
		t.Fatal("expected /api/auth/session to bypass")
	}
	if !matcher("/login/callback?code=123") {
		t.Fatal("expected /login/callback?code=123 to bypass")
	}
	if matcher("/dashboard/overview") {
		t.Fatal("expected /dashboard/overview not to bypass")
	}

	if _, err := buildBypassMatcher([]string{"[invalid"}); err == nil {
		t.Fatal("expected error for invalid regex")
	}
}

func BenchmarkBuildBypassMatcher(b *testing.B) {
	matcher, err := buildBypassMatcher([]string{"^/api/auth/.*", "^/login/callback.*", "^/oauth2/.*"})
	if err != nil {
		b.Fatal(err)
	}
	urls := []string{
		"/_next/static/chunks/main-app.js",
		"/dashboard/orders/42",
		"/api/v1/users?page=1&limit=20",
		"/api/auth/callback/azure-ad?code=abc",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = matcher(urls[i%len(urls)])
	}
}

func BenchmarkProxyInterceptedHTTPS(b *testing.B) {
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	}))
	defer localSrv.Close()

	localURL, _ := url.Parse(localSrv.URL)
	var localPort int
	_, _ = fmt.Sscanf(localURL.Port(), "%d", &localPort)

	srv, err := Start(Options{
		SitURL:      "https://sit-app.company.com",
		LocalPort:   localPort,
		ProxyPort:   0,
		BypassPaths: []string{"^/api/auth/.*", "^/login/callback.*"},
	})
	if err != nil {
		b.Fatal(err)
	}
	defer srv.Close()

	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", srv.ProxyPort))
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		},
	}
	defer client.CloseIdleConnections()

	// Warm connection
	resp, err := client.Get("https://sit-app.company.com/health")
	if err != nil {
		b.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := client.Get("https://sit-app.company.com/assets/chunk.js")
		if err != nil {
			b.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}
