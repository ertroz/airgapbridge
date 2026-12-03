package proxy

import (
	"context"
	"encoding/json"
	"fmt"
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
	"strings"
	"time"
)

type QAOffloadOptions struct {
	UpstreamPort int
	ListenPort   int
	StaticDir    string
	PublicDir    string
	BasePath     string
}

type QAOffloadServer struct {
	Port      int
	StaticDir string
	PublicDir string
	BasePath  string
	server    *http.Server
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
}

func (s *QASPAServer) Close() error {
	if s == nil || s.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.server.Shutdown(ctx)
}

func (s *QAOffloadServer) Close() error {
	if s == nil || s.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.server.Shutdown(ctx)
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
	basePath := normalizeBasePath(opts.BasePath)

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
		serveSPAStatic(w, r, opts.RootDir, basePath)
	})

	listenAddr := fmt.Sprintf("127.0.0.1:%d", opts.ListenPort)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to bind QA static SPA server on %s: %w", listenAddr, err)
	}

	srv := &http.Server{
		Handler: handler,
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
	}, nil
}

func serveSPAStatic(w http.ResponseWriter, r *http.Request, rootDir, basePath string) {
	if hasDotDotSegment(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	cleanPath := path.Clean("/" + r.URL.Path)
	appPath := cleanPath
	if basePath != "" {
		if cleanPath == basePath {
			appPath = "/"
		} else if strings.HasPrefix(cleanPath, basePath+"/") {
			appPath = strings.TrimPrefix(cleanPath, basePath)
		} else {
			http.NotFound(w, r)
			return
		}
	}

	if appPath != "/" {
		rel := strings.TrimPrefix(appPath, "/")
		if f, info, err := openSafeFile(rootDir, rel); err == nil {
			defer f.Close()
			if ct := contentTypeForExt(filepath.Ext(info.Name())); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.Header().Set("Cache-Control", spaCacheControl(appPath))
			w.Header().Set("X-AirgapBridge-Offload", "spa-static")
			http.ServeContent(w, r, info.Name(), info.ModTime(), f)
			return
		}

		if isLikelyAssetPath(appPath) {
			http.NotFound(w, r)
			return
		}
	}

	// SPA History API fallback: serve index.html without aggressive caching.
	f, info, err := openSafeFile(rootDir, "index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("X-AirgapBridge-Offload", "spa-fallback")
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func spaCacheControl(appPath string) string {
	if strings.EqualFold(appPath, "/index.html") {
		return "no-cache, no-store, must-revalidate"
	}
	if strings.HasPrefix(appPath, "/assets/") ||
		strings.HasPrefix(appPath, "/static/") ||
		strings.HasPrefix(appPath, "/_next/static/") {
		return "public, max-age=31536000, immutable"
	}
	return "public, max-age=0, must-revalidate"
}

func isLikelyAssetPath(appPath string) bool {
	if strings.HasPrefix(appPath, "/assets/") ||
		strings.HasPrefix(appPath, "/static/") ||
		strings.HasPrefix(appPath, "/_next/static/") {
		return true
	}
	ext := strings.ToLower(path.Ext(appPath))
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

	basePath := normalizeBasePath(opts.BasePath)

	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}

	upstreamProxy := &httputil.ReverseProxy{
		Transport:     transport,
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
			if serveOffloadedStatic(w, r, opts.StaticDir, opts.PublicDir, basePath) {
				return
			}
		}
		upstreamProxy.ServeHTTP(w, r)
	})

	listenAddr := fmt.Sprintf("127.0.0.1:%d", opts.ListenPort)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to bind QA offload proxy on %s: %w", listenAddr, err)
	}

	srv := &http.Server{
		Handler: handler,
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	actualPort := ln.Addr().(*net.TCPAddr).Port
	return &QAOffloadServer{
		Port:      actualPort,
		StaticDir: opts.StaticDir,
		PublicDir: opts.PublicDir,
		BasePath:  basePath,
		server:    srv,
	}, nil
}

func serveOffloadedStatic(w http.ResponseWriter, r *http.Request, staticDir, publicDir, basePath string) bool {
	if hasDotDotSegment(r.URL.Path) {
		return false
	}
	cleanPath := path.Clean("/" + r.URL.Path)

	appPath := cleanPath
	if basePath != "" {
		if cleanPath == basePath {
			appPath = "/"
		} else if strings.HasPrefix(cleanPath, basePath+"/") {
			appPath = strings.TrimPrefix(cleanPath, basePath)
		} else {
			return false
		}
	}

	if staticDir != "" && strings.HasPrefix(appPath, "/_next/static/") {
		rel := strings.TrimPrefix(appPath, "/_next/static/")
		if f, info, err := openSafeFile(staticDir, rel); err == nil {
			defer f.Close()
			if ct := contentTypeForExt(filepath.Ext(info.Name())); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			w.Header().Set("X-AirgapBridge-Offload", "next-static")
			http.ServeContent(w, r, info.Name(), info.ModTime(), f)
			return true
		}
		return false
	}

	if publicDir != "" &&
		appPath != "/" &&
		appPath != "/index.html" &&
		!strings.HasPrefix(appPath, "/_next/") &&
		!strings.HasPrefix(appPath, "/api/") {
		rel := strings.TrimPrefix(appPath, "/")
		if f, info, err := openSafeFile(publicDir, rel); err == nil {
			defer f.Close()
			if ct := contentTypeForExt(filepath.Ext(info.Name())); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
			w.Header().Set("X-AirgapBridge-Offload", "public")
			http.ServeContent(w, r, info.Name(), info.ModTime(), f)
			return true
		}
	}

	return false
}

func hasDotDotSegment(slashPath string) bool {
	for _, seg := range strings.Split(slashPath, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func openSafeFile(rootDir, relSlashPath string) (*os.File, os.FileInfo, error) {
	if relSlashPath == "" || relSlashPath == "." || strings.ContainsRune(relSlashPath, 0) {
		return nil, nil, os.ErrNotExist
	}
	if strings.ContainsRune(relSlashPath, '\\') || hasDotDotSegment(relSlashPath) {
		return nil, nil, os.ErrPermission
	}
	cleaned := path.Clean("/" + relSlashPath)
	trimmed := strings.TrimPrefix(cleaned, "/")
	if trimmed == "" || trimmed == "." || !fs.ValidPath(trimmed) {
		return nil, nil, os.ErrNotExist
	}

	rootAbs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, nil, err
	}
	target := filepath.Join(rootAbs, filepath.FromSlash(trimmed))
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, nil, os.ErrPermission
	}

	f, err := os.Open(target)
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

func contentTypeForExt(ext string) string {
	switch strings.ToLower(ext) {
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
