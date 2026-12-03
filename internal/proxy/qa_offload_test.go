package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestQAOffloadServesStaticAndForwardsSSRAndNextAuth(t *testing.T) {
	projectDir := t.TempDir()
	staticChunkDir := filepath.Join(projectDir, ".next", "static", "chunks")
	if err := os.MkdirAll(staticChunkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staticChunkDir, "app.js"), []byte("console.log('chunk');"), 0o644); err != nil {
		t.Fatal(err)
	}
	publicDir := filepath.Join(projectDir, "public")
	if err := os.MkdirAll(publicDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publicDir, "logo.svg"), []byte("<svg/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Even if a file exists at public/index.html, "/" must always go to SSR upstream
	if err := os.WriteFile(filepath.Join(publicDir, "index.html"), []byte("STATIC_INDEX"), 0o644); err != nil {
		t.Fatal(err)
	}

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		bodyBytes, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method":         r.Method,
			"path":           r.URL.RequestURI(),
			"host":           r.Host,
			"xfHost":         r.Header.Get("X-Forwarded-Host"),
			"xfProto":        r.Header.Get("X-Forwarded-Proto"),
			"body":           string(bodyBytes),
			"servedByServer": "upstream",
		})
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	var upstreamPort int
	_, _ = fmt.Sscanf(u.Port(), "%d", &upstreamPort)

	sDir, pDir, ok := DetectNextStaticDirs(projectDir)
	if !ok || sDir == "" || pDir == "" {
		t.Fatalf("expected DetectNextStaticDirs to find both dirs, got ok=%v sDir=%q pDir=%q", ok, sDir, pDir)
	}

	offloadSrv, err := StartQAOffload(QAOffloadOptions{
		UpstreamPort: upstreamPort,
		ListenPort:   0,
		StaticDir:    sDir,
		PublicDir:    pDir,
	})
	if err != nil {
		t.Fatalf("StartQAOffload failed: %v", err)
	}
	defer offloadSrv.Close()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", offloadSrv.Port)

	// 1. /_next/static/* should be served directly by offload proxy (0 upstream hits)
	resp, err := http.Get(baseURL + "/_next/static/chunks/app.js")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "console.log('chunk');" {
		t.Fatalf("unexpected static response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if got := resp.Header.Get("X-AirgapBridge-Offload"); got != "next-static" {
		t.Fatalf("expected X-AirgapBridge-Offload=next-static, got %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("unexpected Cache-Control for next-static: %q", got)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("unexpected Content-Type for js: %q", ct)
	}

	// 2. public/* should be served directly by offload proxy (0 upstream hits)
	resp, err = http.Get(baseURL + "/logo.svg")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "<svg/>" {
		t.Fatalf("unexpected public response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if got := resp.Header.Get("X-AirgapBridge-Offload"); got != "public" {
		t.Fatalf("expected X-AirgapBridge-Offload=public, got %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=0, must-revalidate" {
		t.Fatalf("unexpected Cache-Control for public: %q", got)
	}

	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits after static requests, got %d", upstreamHits.Load())
	}

	// 3. "/" must go to SSR upstream, not public/index.html
	resp, err = http.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	resp.Body.Close()
	if payload["servedByServer"] != "upstream" || payload["path"] != "/" {
		t.Fatalf("expected '/' to reach upstream, got %+v", payload)
	}

	// 4. NextAuth POST + custom Host/X-Forwarded-* must reach upstream intact
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/auth/callback/azure-ad", strings.NewReader("code=123"))
	req.Host = "sit-app.company.com"
	req.Header.Set("X-Forwarded-Host", "sit-app.company.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	payload = map[string]string{}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	resp.Body.Close()
	if payload["method"] != http.MethodPost ||
		payload["path"] != "/api/auth/callback/azure-ad" ||
		payload["host"] != "sit-app.company.com" ||
		payload["xfHost"] != "sit-app.company.com" ||
		payload["xfProto"] != "https" ||
		payload["body"] != "code=123" {
		t.Fatalf("unexpected upstream NextAuth payload: %+v", payload)
	}

	// 5. /_next/image must go to upstream
	resp, err = http.Get(baseURL + "/_next/image?url=%2Flogo.svg&w=64&q=75")
	if err != nil {
		t.Fatal(err)
	}
	payload = map[string]string{}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	resp.Body.Close()
	if payload["servedByServer"] != "upstream" {
		t.Fatalf("expected /_next/image to reach upstream, got %+v", payload)
	}
}

func TestQAOffloadBasePathAndPathTraversalSafety(t *testing.T) {
	projectDir := t.TempDir()
	staticDir := filepath.Join(projectDir, ".next", "static")
	if err := os.MkdirAll(staticDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "style.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".next", "routes-manifest.json"), []byte(`{"basePath":"/portal"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "secret.txt"), []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}

	basePath := DetectNextBasePath(projectDir)
	if basePath != "/portal" {
		t.Fatalf("DetectNextBasePath = %q, want /portal", basePath)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "UPSTREAM:"+r.URL.Path)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	var upstreamPort int
	_, _ = fmt.Sscanf(u.Port(), "%d", &upstreamPort)

	offloadSrv, err := StartQAOffload(QAOffloadOptions{
		UpstreamPort: upstreamPort,
		ListenPort:   0,
		StaticDir:    staticDir,
		BasePath:     basePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer offloadSrv.Close()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", offloadSrv.Port)

	// Matching basePath static request is offloaded
	resp, err := http.Get(baseURL + "/portal/_next/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "body{}" || resp.Header.Get("X-AirgapBridge-Offload") != "next-static" {
		t.Fatalf("expected offloaded style.css, got body=%q header=%q", string(body), resp.Header.Get("X-AirgapBridge-Offload"))
	}

	// Non-matching basePath goes to upstream
	resp, err = http.Get(baseURL + "/_next/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "UPSTREAM:/_next/static/style.css" {
		t.Fatalf("expected non-basePath request to hit upstream, got %q", string(body))
	}

	// openSafeFile must reject path traversal
	if f, _, err := openSafeFile(staticDir, "../../secret.txt"); err == nil {
		_ = f.Close()
		t.Fatal("expected openSafeFile to reject path traversal")
	}
}

func TestDetectStaticSPADirAndStartQAStaticSPA(t *testing.T) {
	// 1. Vite project with custom outDir + basePath
	viteDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(viteDir, "vite.config.ts"), []byte("export default { base: '/portal/', build: { outDir: 'custom-dist' } }"), 0o644); err != nil {
		t.Fatal(err)
	}
	outAssets := filepath.Join(viteDir, "custom-dist", "assets")
	if err := os.MkdirAll(outAssets, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(viteDir, "custom-dist", "index.html"), []byte("<html>SPA</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outAssets, "index-abc.js"), []byte("console.log('spa');"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(viteDir, "custom-dist", "favicon.ico"), []byte("ICO"), 0o644); err != nil {
		t.Fatal(err)
	}

	spaDir, label, basePath, ok := DetectStaticSPADir(viteDir, "vite")
	if !ok || label != "custom-dist" || basePath != "/portal" || !strings.HasSuffix(spaDir, "custom-dist") {
		t.Fatalf("unexpected Vite SPA detection: ok=%v label=%q basePath=%q spaDir=%q", ok, label, basePath, spaDir)
	}

	srv, err := StartQAStaticSPA(QASPAOptions{
		ListenPort: 0,
		RootDir:    spaDir,
		BasePath:   basePath,
	})
	if err != nil {
		t.Fatalf("StartQAStaticSPA failed: %v", err)
	}
	defer srv.Close()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", srv.Port)

	// Hashed asset -> immutable cache + CORS header
	resp, err := http.Get(baseURL + "/portal/assets/index-abc.js")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "console.log('spa');" {
		t.Fatalf("unexpected SPA asset response: %d %q", resp.StatusCode, string(body))
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("expected immutable cache-control, got %q", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected CORS *, got %q", got)
	}

	// SPA client route -> index.html fallback with no-cache
	resp, err = http.Get(baseURL + "/portal/dashboard/users/42")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "<html>SPA</html>" {
		t.Fatalf("expected SPA fallback index.html, got %d %q", resp.StatusCode, string(body))
	}
	if got := resp.Header.Get("X-AirgapBridge-Offload"); got != "spa-fallback" {
		t.Fatalf("expected spa-fallback header, got %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache, no-store, must-revalidate" {
		t.Fatalf("expected no-cache on index.html fallback, got %q", got)
	}

	// Missing .js asset -> 404 (not index.html)
	resp, err = http.Get(baseURL + "/portal/assets/missing.js")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing js asset, got %d", resp.StatusCode)
	}

	// Non-asset public file -> must-revalidate
	resp, err = http.Get(baseURL + "/portal/favicon.ico")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ICO" {
		t.Fatalf("expected favicon.ico, got %d %q", resp.StatusCode, string(body))
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=0, must-revalidate" {
		t.Fatalf("expected must-revalidate for favicon, got %q", got)
	}

	// 2. Next.js SSR must NOT be detected as SPA, whereas Next.js output: 'export' IS detected
	nextSSR := t.TempDir()
	_ = os.WriteFile(filepath.Join(nextSSR, "next.config.ts"), []byte("export default { reactStrictMode: true }"), 0o644)
	_ = os.MkdirAll(filepath.Join(nextSSR, "out"), 0o755)
	_ = os.WriteFile(filepath.Join(nextSSR, "out", "index.html"), []byte("stale"), 0o644)
	if _, _, _, ok := DetectStaticSPADir(nextSSR, "nextjs"); ok {
		t.Fatal("expected Next.js SSR without output:'export' NOT to trigger SPA mode")
	}

	nextExport := t.TempDir()
	_ = os.WriteFile(filepath.Join(nextExport, "next.config.mjs"), []byte("export default { output: 'export' }"), 0o644)
	_ = os.MkdirAll(filepath.Join(nextExport, "out"), 0o755)
	_ = os.WriteFile(filepath.Join(nextExport, "out", "index.html"), []byte("exported"), 0o644)
	if _, lbl, _, ok := DetectStaticSPADir(nextExport, "nextjs"); !ok || lbl != "out" {
		t.Fatalf("expected Next.js output:'export' to detect out/, got ok=%v label=%q", ok, lbl)
	}

	// 3. CRACO / CRA build/ detection
	cracoDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(cracoDir, "build"), 0o755)
	_ = os.WriteFile(filepath.Join(cracoDir, "build", "index.html"), []byte("craco"), 0o644)
	if _, lbl, _, ok := DetectStaticSPADir(cracoDir, "unknown"); !ok || lbl != "build" {
		t.Fatalf("expected CRACO/CRA build/ detection, got ok=%v label=%q", ok, lbl)
	}
}
