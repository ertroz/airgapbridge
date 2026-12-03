package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	staticCacheMaxTotalBytes = 64 << 20 // 64 MiB bounded RAM budget
	staticCacheMaxFileBytes  = 4 << 20  // 4 MiB max per cached file
	gzipMinLengthBytes       = 1024     // skip gzip below 1 KiB
	maxPublicIndexEntries    = 10000
)

var (
	gzipDefaultPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
			return w
		},
	}
	gzipFastPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return w
		},
	}
)

type cachedStaticFile struct {
	key          string
	name         string
	modTime      time.Time
	size         int64
	contentType  string
	etag         string
	etagGzip     string
	raw          []byte
	gzipped      []byte
	compressible bool
	immutable    bool
	memBytes     int64
}

type staticAssetCache struct {
	mu         sync.RWMutex
	entries    map[string]*cachedStaticFile
	order      []string
	totalBytes int64
	maxBytes   int64
}

func newStaticAssetCache(maxBytes int64) *staticAssetCache {
	return &staticAssetCache{
		entries:  make(map[string]*cachedStaticFile, 64),
		maxBytes: maxBytes,
	}
}

func (c *staticAssetCache) get(key string) (*cachedStaticFile, bool) {
	c.mu.RLock()
	e, ok := c.entries[key]
	c.mu.RUnlock()
	return e, ok
}

func (c *staticAssetCache) put(entry *cachedStaticFile) {
	if entry.memBytes > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if prev, exists := c.entries[entry.key]; exists {
		c.totalBytes -= prev.memBytes
		c.entries[entry.key] = entry
		c.totalBytes += entry.memBytes
		c.evictLocked()
		return
	}

	c.entries[entry.key] = entry
	c.order = append(c.order, entry.key)
	c.totalBytes += entry.memBytes
	c.evictLocked()
}

func (c *staticAssetCache) evictLocked() {
	for c.totalBytes > c.maxBytes && len(c.order) > 0 {
		oldestKey := c.order[0]
		c.order[0] = ""
		c.order = c.order[1:]
		if oldest, ok := c.entries[oldestKey]; ok {
			c.totalBytes -= oldest.memBytes
			delete(c.entries, oldestKey)
		}
	}
	if len(c.order) == 0 {
		c.order = nil
	}
}

func (c *staticAssetCache) serveFromRoot(
	w http.ResponseWriter,
	r *http.Request,
	root *os.Root,
	cacheNamespace string,
	relSlashPath string,
	cacheControl string,
	offloadLabel string,
	immutable bool,
	defaultContentType string,
) bool {
	trimmed, ok := cleanRelSlashPath(relSlashPath)
	if !ok {
		return false
	}

	cacheKey := cacheNamespace + ":" + trimmed
	if entry, found := c.get(cacheKey); found {
		if entry.immutable {
			serveCachedStaticFile(w, r, entry, cacheControl, offloadLabel)
			return true
		}
		// Mutable asset: validate mtime + size with a single stat before reusing cached bytes.
		if info, err := root.Stat(trimmed); err == nil && !info.IsDir() && info.Mode().IsRegular() {
			if info.Size() == entry.size && info.ModTime().Equal(entry.modTime) {
				serveCachedStaticFile(w, r, entry, cacheControl, offloadLabel)
				return true
			}
		} else {
			return false
		}
	}

	f, info, err := openSafeFileFromRoot(root, trimmed)
	if err != nil {
		return false
	}
	defer f.Close()

	ct := defaultContentType
	if ct == "" {
		ct = contentTypeForExt(filepath.Ext(info.Name()))
	}
	compressible := isCompressibleExt(filepath.Ext(info.Name()))

	// Small/medium files: load into bounded in-memory cache with pre-compressed gzip bytes.
	if info.Size() <= staticCacheMaxFileBytes {
		raw, err := io.ReadAll(io.LimitReader(f, staticCacheMaxFileBytes+1))
		if err != nil {
			return false
		}
		if ct == "" && len(raw) > 0 {
			ct = http.DetectContentType(raw)
		}

		etag := makeETag(info.Size(), info.ModTime(), false)
		var (
			gz       []byte
			etagGzip string
		)
		if compressible && len(raw) >= gzipMinLengthBytes {
			if compressed, ok := compressBytesGzip(raw); ok && len(compressed) < len(raw) {
				gz = compressed
				etagGzip = makeETag(info.Size(), info.ModTime(), true)
			}
		}

		entry := &cachedStaticFile{
			key:          cacheKey,
			name:         info.Name(),
			modTime:      info.ModTime(),
			size:         info.Size(),
			contentType:  ct,
			etag:         etag,
			etagGzip:     etagGzip,
			raw:          raw,
			gzipped:      gz,
			compressible: compressible,
			immutable:    immutable,
			memBytes:     int64(len(raw) + len(gz) + len(cacheKey) + 128),
		}
		c.put(entry)
		serveCachedStaticFile(w, r, entry, cacheControl, offloadLabel)
		return true
	}

	// Large files (> 4 MiB): stream from disk (or streaming gzip when compressible & non-Range).
	hdr := w.Header()
	if ct != "" {
		hdr.Set("Content-Type", ct)
	}
	hdr.Set("Cache-Control", cacheControl)
	hdr.Set("X-AirgapBridge-Offload", offloadLabel)

	if compressible {
		hdr.Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodGet && r.Header.Get("Range") == "" && acceptsGzip(r) {
			etagGzip := makeETag(info.Size(), info.ModTime(), true)
			hdr.Set("ETag", etagGzip)
			if matchIfNoneMatch(r.Header.Get("If-None-Match"), etagGzip) {
				w.WriteHeader(http.StatusNotModified)
				return true
			}
			hdr.Set("Content-Encoding", "gzip")
			hdr.Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusOK)

			gzw := gzipFastPool.Get().(*gzip.Writer)
			gzw.Reset(w)
			_, _ = copyWithPool(gzw, f)
			_ = gzw.Close()
			gzw.Reset(io.Discard)
			gzipFastPool.Put(gzw)
			return true
		}
	}

	hdr.Set("ETag", makeETag(info.Size(), info.ModTime(), false))
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	return true
}

func serveCachedStaticFile(
	w http.ResponseWriter,
	r *http.Request,
	entry *cachedStaticFile,
	cacheControl string,
	offloadLabel string,
) {
	hdr := w.Header()
	if entry.contentType != "" {
		hdr.Set("Content-Type", entry.contentType)
	}
	hdr.Set("Cache-Control", cacheControl)
	hdr.Set("X-AirgapBridge-Offload", offloadLabel)

	if entry.compressible {
		hdr.Add("Vary", "Accept-Encoding")
	}

	payload := entry.raw
	etag := entry.etag
	if len(entry.gzipped) > 0 && r.Header.Get("Range") == "" && acceptsGzip(r) {
		hdr.Set("Content-Encoding", "gzip")
		payload = entry.gzipped
		etag = entry.etagGzip
	}
	if etag != "" {
		hdr.Set("ETag", etag)
	}
	http.ServeContent(w, r, entry.name, entry.modTime, bytes.NewReader(payload))
}

func compressBytesGzip(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	buf.Grow(len(raw) / 2)
	gzw := gzipDefaultPool.Get().(*gzip.Writer)
	gzw.Reset(&buf)
	_, err := gzw.Write(raw)
	closeErr := gzw.Close()
	gzw.Reset(io.Discard)
	gzipDefaultPool.Put(gzw)
	if err != nil || closeErr != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func makeETag(size int64, modTime time.Time, isGzip bool) string {
	var b [48]byte
	out := b[:0]
	out = append(out, '"')
	out = strconv.AppendInt(out, size, 16)
	out = append(out, '-')
	out = strconv.AppendInt(out, modTime.UnixNano(), 16)
	if isGzip {
		out = append(out, '-', 'g', 'z')
	}
	out = append(out, '"')
	return string(out)
}

func matchIfNoneMatch(headerVal, etag string) bool {
	if headerVal == "" || etag == "" {
		return false
	}
	if headerVal == etag || headerVal == "*" {
		return true
	}
	for s := headerVal; s != ""; {
		var token string
		if idx := strings.IndexByte(s, ','); idx >= 0 {
			token = strings.TrimSpace(s[:idx])
			s = s[idx+1:]
		} else {
			token = strings.TrimSpace(s)
			s = ""
		}
		if token == etag || token == "W/"+etag {
			return true
		}
	}
	return false
}

func acceptsGzip(r *http.Request) bool {
	ae := r.Header.Get("Accept-Encoding")
	if ae == "" {
		return false
	}
	// Fast path for the common browser header "gzip, deflate, br, zstd".
	if strings.HasPrefix(ae, "gzip,") || ae == "gzip" {
		return true
	}
	for s := ae; s != ""; {
		var part string
		if idx := strings.IndexByte(s, ','); idx >= 0 {
			part = s[:idx]
			s = s[idx+1:]
		} else {
			part = s
			s = ""
		}
		part = strings.TrimSpace(part)
		name := part
		params := ""
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			name = strings.TrimSpace(part[:semi])
			params = strings.TrimSpace(part[semi+1:])
		}
		if !strings.EqualFold(name, "gzip") {
			continue
		}
		// Reject explicit q=0 / q=0.0 / q=0.000.
		if params != "" && isZeroQValue(params) {
			return false
		}
		return true
	}
	return false
}

func isZeroQValue(params string) bool {
	for s := params; s != ""; {
		var kv string
		if idx := strings.IndexByte(s, ';'); idx >= 0 {
			kv = strings.TrimSpace(s[:idx])
			s = s[idx+1:]
		} else {
			kv = strings.TrimSpace(s)
			s = ""
		}
		if len(kv) >= 2 && (kv[0] == 'q' || kv[0] == 'Q') && kv[1] == '=' {
			val := strings.TrimSpace(kv[2:])
			if val == "0" || val == "0.0" || val == "0.00" || val == "0.000" {
				return true
			}
		}
	}
	return false
}

func isCompressibleExt(ext string) bool {
	switch toLowerASCIIExt(ext) {
	case ".html", ".htm", ".js", ".mjs", ".cjs", ".css", ".json", ".map",
		".svg", ".txt", ".xml", ".wasm", ".ico", ".ttf", ".otf", ".eot":
		return true
	default:
		return false
	}
}

func buildPublicFileIndex(publicDir string) map[string]struct{} {
	index := make(map[string]struct{}, 32)
	limitReached := false
	err := filepath.WalkDir(publicDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(publicDir, p)
		if err != nil {
			return nil
		}
		index[filepath.ToSlash(rel)] = struct{}{}
		if len(index) > maxPublicIndexEntries {
			limitReached = true
			return fs.SkipAll
		}
		return nil
	})
	if err != nil || limitReached {
		return nil
	}
	return index
}

type QAOffloadOptions struct {
	UpstreamPort int
	ListenPort   int
	StaticDir    string
	PublicDir    string
	BasePath     string
}

type QAOffloadServer struct {
	Port       int
	StaticDir  string
	PublicDir  string
	BasePath   string
	server     *http.Server
	transport  *http.Transport
	staticRoot *os.Root
	publicRoot *os.Root
}

type QASPAOptions struct {
	ListenPort int
	RootDir    string
	BasePath   string
}

type QASPAServer struct {
	Port     int
	RootDir  string
	BasePath string
	server   *http.Server
	rootFS   *os.Root
}

func (s *QASPAServer) Close() error {
	if s == nil {
		return nil
	}
	var err error
	if s.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err = s.server.Shutdown(ctx)
	}
	if s.rootFS != nil {
		_ = s.rootFS.Close()
	}
	return err
}

func (s *QAOffloadServer) Close() error {
	if s == nil {
		return nil
	}
	var err error
	if s.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err = s.server.Shutdown(ctx)
	}
	if s.transport != nil {
		s.transport.CloseIdleConnections()
	}
	if s.staticRoot != nil {
		_ = s.staticRoot.Close()
	}
	if s.publicRoot != nil {
		_ = s.publicRoot.Close()
	}
	return err
}

func (s *QAOffloadServer) Summary() string {
	parts := make([]string, 0, 2)
	if s.StaticDir != "" {
		parts = append(parts, ".next/static")
	}
	if s.PublicDir != "" {
		parts = append(parts, "public")
	}
	summary := strings.Join(parts, " & ")
	if s.BasePath != "" {
		summary += " basePath=" + s.BasePath
	}
	return summary
}

func DetectNextStaticDirs(projectDir string) (staticDir, publicDir string, ok bool) {
	nextStatic := filepath.Join(projectDir, ".next", "static")
	if info, err := os.Stat(nextStatic); err == nil && info.IsDir() {
		staticDir = nextStatic
	}
	pub := filepath.Join(projectDir, "public")
	if info, err := os.Stat(pub); err == nil && info.IsDir() {
		publicDir = pub
	}
	return staticDir, publicDir, staticDir != "" || publicDir != ""
}

func DetectNextBasePath(projectDir string) string {
	manifestPath := filepath.Join(projectDir, ".next", "routes-manifest.json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return ""
	}
	var manifest struct {
		BasePath string `json:"basePath"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return ""
	}
	return normalizeBasePath(manifest.BasePath)
}

var (
	viteOutDirRe   = regexp.MustCompile(`outDir\s*:\s*['"]([^'"]+)['"]`)
	viteBaseRe     = regexp.MustCompile(`(?m)\bbase\s*:\s*['"]([^'"]+)['"]`)
	nextExportRe   = regexp.MustCompile(`output\s*:\s*['"]export['"]`)
	nextBasePathRe = regexp.MustCompile(`basePath\s*:\s*['"]([^'"]+)['"]`)
)

// DetectStaticSPADir detects a static SPA build directory (index.html) for Vite,
// Next.js static export (`output: 'export'`), or CRA/CRACO/Vue CLI projects.
func DetectStaticSPADir(projectDir string, framework string) (rootDir string, label string, basePath string, ok bool) {
	switch framework {
	case "vite":
		candidates := []string{"dist", "build"}
		for _, cfgName := range []string{"vite.config.ts", "vite.config.mts", "vite.config.js", "vite.config.mjs"} {
			data, err := os.ReadFile(filepath.Join(projectDir, cfgName))
			if err != nil {
				continue
			}
			content := string(data)
			if m := viteOutDirRe.FindStringSubmatch(content); len(m) == 2 {
				customOut := strings.TrimSpace(m[1])
				if customOut != "" {
					candidates = append([]string{customOut}, candidates...)
				}
			}
			if m := viteBaseRe.FindStringSubmatch(content); len(m) == 2 {
				rawBase := strings.TrimSpace(m[1])
				if strings.HasPrefix(rawBase, "/") {
					basePath = normalizeBasePath(rawBase)
				}
			}
			break
		}
		for _, rel := range candidates {
			dir := rel
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(projectDir, rel)
			}
			if hasIndexHTML(dir) {
				return dir, rel, basePath, true
			}
		}
		return "", "", "", false

	case "nextjs":
		isExport := false
		for _, cfgName := range []string{"next.config.ts", "next.config.mjs", "next.config.js", "next.config.cjs"} {
			data, err := os.ReadFile(filepath.Join(projectDir, cfgName))
			if err != nil {
				continue
			}
			content := string(data)
			if nextExportRe.MatchString(content) {
				isExport = true
			}
			if m := nextBasePathRe.FindStringSubmatch(content); len(m) == 2 {
				basePath = normalizeBasePath(m[1])
			}
			break
		}
		if !isExport {
			return "", "", "", false
		}
		outDir := filepath.Join(projectDir, "out")
		if hasIndexHTML(outDir) {
			return outDir, "out", basePath, true
		}
		return "", "", "", false

	default:
		// Do not hijack unconfigured Next.js projects.
		if info, err := os.Stat(filepath.Join(projectDir, ".next")); err == nil && info.IsDir() {
			return "", "", "", false
		}
		basePath = detectPackageHomepageBasePath(projectDir)
		for _, rel := range []string{"build", "dist"} {
			dir := filepath.Join(projectDir, rel)
			if hasIndexHTML(dir) {
				return dir, rel, basePath, true
			}
		}
		return "", "", "", false
	}
}

func detectPackageHomepageBasePath(projectDir string) string {
	data, err := os.ReadFile(filepath.Join(projectDir, "package.json"))
	if err != nil {
		return ""
	}
	var pkg struct {
		Homepage string `json:"homepage"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return ""
	}
	hp := strings.TrimSpace(pkg.Homepage)
	if hp == "" || hp == "." || hp == "./" {
		return ""
	}
	if strings.HasPrefix(hp, "/") {
		return normalizeBasePath(hp)
	}
	if u, err := url.Parse(hp); err == nil && u.Path != "" {
		return normalizeBasePath(u.Path)
	}
	return ""
}

func hasIndexHTML(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "index.html"))
	return err == nil && !info.IsDir() && info.Mode().IsRegular()
}

func normalizeBasePath(bp string) string {
	bp = strings.TrimSpace(bp)
	if bp == "" || bp == "/" {
		return ""
	}
	if !strings.HasPrefix(bp, "/") {
		bp = "/" + bp
	}
	return strings.TrimRight(bp, "/")
}

func StartQAStaticSPA(opts QASPAOptions) (*QASPAServer, error) {
	if !hasIndexHTML(opts.RootDir) {
		return nil, fmt.Errorf("SPA static directory %q does not contain index.html", opts.RootDir)
	}
	rootFS, err := os.OpenRoot(opts.RootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open SPA static directory %q: %w", opts.RootDir, err)
	}

	basePath := normalizeBasePath(opts.BasePath)
	basePathSlash := ""
	if basePath != "" {
		basePathSlash = basePath + "/"
	}
	cache := newStaticAssetCache(staticCacheMaxTotalBytes)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "*")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		serveSPAStatic(w, r, rootFS, cache, basePath, basePathSlash)
	})

	listenAddr := fmt.Sprintf("127.0.0.1:%d", opts.ListenPort)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		_ = rootFS.Close()
		return nil, fmt.Errorf("failed to bind QA static SPA server on %s: %w", listenAddr, err)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	actualPort := ln.Addr().(*net.TCPAddr).Port
	return &QASPAServer{
		Port:     actualPort,
		RootDir:  opts.RootDir,
		BasePath: basePath,
		server:   srv,
		rootFS:   rootFS,
	}, nil
}

func serveSPAStatic(
	w http.ResponseWriter,
	r *http.Request,
	rootFS *os.Root,
	cache *staticAssetCache,
	basePath string,
	basePathSlash string,
) {
	if hasDotDotSegment(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	cleanPath := cleanSlashPath(r.URL.Path)
	appPath := cleanPath
	if basePath != "" {
		if cleanPath == basePath {
			appPath = "/"
		} else if strings.HasPrefix(cleanPath, basePathSlash) {
			appPath = cleanPath[len(basePath):]
		} else {
			http.NotFound(w, r)
			return
		}
	}

	if appPath != "/" {
		rel := appPath[1:]
		cc, immutable := spaCacheControl(appPath)
		if cache.serveFromRoot(w, r, rootFS, "spa", rel, cc, "spa-static", immutable, "") {
			return
		}

		if isLikelyAssetPath(appPath) {
			http.NotFound(w, r)
			return
		}
	}

	// SPA History API fallback: serve index.html without aggressive caching.
	if !cache.serveFromRoot(
		w, r, rootFS, "spa", "index.html",
		"no-cache, no-store, must-revalidate",
		"spa-fallback",
		false,
		"text/html; charset=utf-8",
	) {
		http.NotFound(w, r)
	}
}

func spaCacheControl(appPath string) (header string, immutable bool) {
	if strings.EqualFold(appPath, "/index.html") {
		return "no-cache, no-store, must-revalidate", false
	}
	if isImmutableAssetPrefix(appPath) {
		return "public, max-age=31536000, immutable", true
	}
	return "public, max-age=0, must-revalidate", false
}

func isImmutableAssetPrefix(appPath string) bool {
	return strings.HasPrefix(appPath, "/assets/") ||
		strings.HasPrefix(appPath, "/static/") ||
		strings.HasPrefix(appPath, "/_next/static/")
}

func isLikelyAssetPath(appPath string) bool {
	if isImmutableAssetPrefix(appPath) {
		return true
	}
	ext := toLowerASCIIExt(path.Ext(appPath))
	return ext != "" && ext != ".html" && ext != ".htm"
}

func StartQAOffload(opts QAOffloadOptions) (*QAOffloadServer, error) {
	if opts.UpstreamPort <= 0 || opts.UpstreamPort > 65535 {
		return nil, fmt.Errorf("invalid upstream port %d", opts.UpstreamPort)
	}

	upstreamURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", opts.UpstreamPort))
	if err != nil {
		return nil, err
	}

	var staticRoot, publicRoot *os.Root
	var publicIndex map[string]struct{}

	if opts.StaticDir != "" {
		staticRoot, err = os.OpenRoot(opts.StaticDir)
		if err != nil {
			return nil, fmt.Errorf("failed to open static dir %q: %w", opts.StaticDir, err)
		}
	}
	if opts.PublicDir != "" {
		publicRoot, err = os.OpenRoot(opts.PublicDir)
		if err != nil {
			if staticRoot != nil {
				_ = staticRoot.Close()
			}
			return nil, fmt.Errorf("failed to open public dir %q: %w", opts.PublicDir, err)
		}
		publicIndex = buildPublicFileIndex(opts.PublicDir)
	}

	basePath := normalizeBasePath(opts.BasePath)
	basePathSlash := ""
	if basePath != "" {
		basePathSlash = basePath + "/"
	}
	cache := newStaticAssetCache(staticCacheMaxTotalBytes)

	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		WriteBufferSize:       proxyCopyBufSize,
		ReadBufferSize:        proxyCopyBufSize,
	}

	upstreamProxy := &httputil.ReverseProxy{
		Transport:     transport,
		BufferPool:    sharedBufPool,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstreamURL)
			if pr.In.Host != "" {
				pr.Out.Host = pr.In.Host
			}
			if xfHost := pr.In.Header.Get("X-Forwarded-Host"); xfHost != "" {
				pr.Out.Header.Set("X-Forwarded-Host", xfHost)
			}
			if xfProto := pr.In.Header.Get("X-Forwarded-Proto"); xfProto != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", xfProto)
			}
			if xfFor := pr.In.Header.Get("X-Forwarded-For"); xfFor != "" {
				pr.Out.Header.Set("X-Forwarded-For", xfFor)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprintf(w, "[airgapbridge] QA upstream error: %v", err)
		},
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if serveOffloadedStatic(w, r, staticRoot, publicRoot, publicIndex, cache, basePath, basePathSlash) {
				return
			}
		}
		upstreamProxy.ServeHTTP(w, r)
	})

	listenAddr := fmt.Sprintf("127.0.0.1:%d", opts.ListenPort)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		if staticRoot != nil {
			_ = staticRoot.Close()
		}
		if publicRoot != nil {
			_ = publicRoot.Close()
		}
		return nil, fmt.Errorf("failed to bind QA offload proxy on %s: %w", listenAddr, err)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	actualPort := ln.Addr().(*net.TCPAddr).Port
	return &QAOffloadServer{
		Port:       actualPort,
		StaticDir:  opts.StaticDir,
		PublicDir:  opts.PublicDir,
		BasePath:   basePath,
		server:     srv,
		transport:  transport,
		staticRoot: staticRoot,
		publicRoot: publicRoot,
	}, nil
}

func serveOffloadedStatic(
	w http.ResponseWriter,
	r *http.Request,
	staticRoot *os.Root,
	publicRoot *os.Root,
	publicIndex map[string]struct{},
	cache *staticAssetCache,
	basePath string,
	basePathSlash string,
) bool {
	if hasDotDotSegment(r.URL.Path) {
		return false
	}
	cleanPath := cleanSlashPath(r.URL.Path)

	appPath := cleanPath
	if basePath != "" {
		if cleanPath == basePath {
			appPath = "/"
		} else if strings.HasPrefix(cleanPath, basePathSlash) {
			appPath = cleanPath[len(basePath):]
		} else {
			return false
		}
	}

	if staticRoot != nil && strings.HasPrefix(appPath, "/_next/static/") {
		rel := appPath[len("/_next/static/"):]
		return cache.serveFromRoot(
			w, r, staticRoot, "next-static", rel,
			"public, max-age=31536000, immutable",
			"next-static",
			true,
			"",
		)
	}

	if publicRoot != nil &&
		appPath != "/" &&
		appPath != "/index.html" &&
		!strings.HasPrefix(appPath, "/_next/") &&
		!strings.HasPrefix(appPath, "/api/") {
		rel := appPath[1:]
		// Fast O(1) negative check avoids failing filesystem syscalls on SSR page routes.
		if publicIndex != nil {
			if _, exists := publicIndex[rel]; !exists {
				return false
			}
		}
		return cache.serveFromRoot(
			w, r, publicRoot, "public", rel,
			"public, max-age=0, must-revalidate",
			"public",
			false,
			"",
		)
	}

	return false
}

func cleanSlashPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] == '/' && !strings.Contains(p, "//") && !strings.Contains(p, "/.") {
		if len(p) > 1 && p[len(p)-1] == '/' {
			return p[:len(p)-1]
		}
		return p
	}
	return path.Clean("/" + p)
}

func hasDotDotSegment(slashPath string) bool {
	if !strings.Contains(slashPath, "..") {
		return false
	}
	for s := slashPath; ; {
		var seg string
		if i := strings.IndexByte(s, '/'); i >= 0 {
			seg = s[:i]
			s = s[i+1:]
		} else {
			return s == ".."
		}
		if seg == ".." {
			return true
		}
	}
}

func cleanRelSlashPath(relSlashPath string) (string, bool) {
	if relSlashPath == "" || relSlashPath == "." || strings.ContainsRune(relSlashPath, 0) {
		return "", false
	}
	if strings.ContainsRune(relSlashPath, '\\') || hasDotDotSegment(relSlashPath) {
		return "", false
	}
	var trimmed string
	if relSlashPath[0] != '/' && !strings.Contains(relSlashPath, "//") && !strings.Contains(relSlashPath, "/.") {
		trimmed = strings.TrimSuffix(relSlashPath, "/")
	} else {
		cleaned := path.Clean("/" + relSlashPath)
		trimmed = strings.TrimPrefix(cleaned, "/")
	}
	if trimmed == "" || trimmed == "." || !fs.ValidPath(trimmed) {
		return "", false
	}
	return trimmed, true
}

func openSafeFileFromRoot(root *os.Root, trimmed string) (*os.File, os.FileInfo, error) {
	f, err := root.Open(trimmed)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, os.ErrNotExist
	}
	return f, info, nil
}

func openSafeFile(rootDir, relSlashPath string) (*os.File, os.FileInfo, error) {
	if relSlashPath == "" || relSlashPath == "." || strings.ContainsRune(relSlashPath, 0) {
		return nil, nil, os.ErrNotExist
	}
	if strings.ContainsRune(relSlashPath, '\\') || hasDotDotSegment(relSlashPath) {
		return nil, nil, os.ErrPermission
	}
	trimmed, ok := cleanRelSlashPath(relSlashPath)
	if !ok {
		return nil, nil, os.ErrNotExist
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	return openSafeFileFromRoot(root, trimmed)
}

func toLowerASCIIExt(ext string) string {
	for i := 0; i < len(ext); i++ {
		if ext[i] >= 'A' && ext[i] <= 'Z' {
			return strings.ToLower(ext)
		}
	}
	return ext
}

func contentTypeForExt(ext string) string {
	switch toLowerASCIIExt(ext) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs", ".cjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".avif":
		return "image/avif"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".eot":
		return "application/vnd.ms-fontobject"
	case ".wasm":
		return "application/wasm"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".xml":
		return "application/xml; charset=utf-8"
	case ".pdf":
		return "application/pdf"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	default:
		return mime.TypeByExtension(ext)
	}
}
