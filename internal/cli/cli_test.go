package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"airgapbridge/internal/config"
)

func TestResolveCLIName(t *testing.T) {
	cases := []struct {
		arg0 string
		want string
	}{
		{"agb", "agb"},
		{"/usr/local/bin/agb", "agb"},
		{`C:\Users\dev\bin\agb.exe`, "agb"},
		{"airgapbridge", "airgapbridge"},
		{"/usr/local/bin/airgapbridge", "airgapbridge"},
		{`C:\Users\dev\bin\airgapbridge.exe`, "airgapbridge"},
		{"other-binary", "agb"},
	}

	for _, tc := range cases {
		if got := resolveCLIName(tc.arg0); got != tc.want {
			t.Fatalf("resolveCLIName(%q) = %q, want %q", tc.arg0, got, tc.want)
		}
	}
}

func TestVersionAndHelpOutput(t *testing.T) {
	out := captureStdout(t, func() {
		code := Run([]string{"agb", "--version"})
		if code != 0 {
			t.Fatalf("expected exit 0, got %d", code)
		}
	})
	if strings.TrimSpace(out) != "agb v"+Version {
		t.Fatalf("unexpected version output: %q", out)
	}

	helpOut := captureStdout(t, func() {
		code := Run([]string{"agb", "--help"})
		if code != 0 {
			t.Fatalf("expected exit 0, got %d", code)
		}
	})
	if !strings.Contains(helpOut, "agb <command> [flags]") {
		t.Fatalf("expected help output to mention agb usage, got:\n%s", helpOut)
	}
	if !strings.Contains(helpOut, "update") {
		t.Fatalf("expected help output to list update command, got:\n%s", helpOut)
	}

	code := Run([]string{"agb", "update", "--help"})
	if code != 0 {
		t.Fatalf("expected agb update --help to exit 0, got %d", code)
	}
}

func TestMaybeStartQAOffload(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".next", "static"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Disabled flag returns original qaPort with nil server
	srv, port, err := maybeStartQAOffload(dir, config.FrameworkNextJS, 3000, true)
	if err != nil || srv != nil || port != 3000 {
		t.Fatalf("expected disabled offload to keep port 3000, got srv=%v port=%d err=%v", srv, port, err)
	}

	// Vite never uses Next.js static offload
	srv, port, err = maybeStartQAOffload(dir, config.FrameworkVite, 4173, false)
	if err != nil || srv != nil || port != 4173 {
		t.Fatalf("expected Vite to skip offload, got srv=%v port=%d err=%v", srv, port, err)
	}

	// Next.js enables offload and binds ephemeral port
	srv, port, err = maybeStartQAOffload(dir, config.FrameworkNextJS, 3000, false)
	if err != nil {
		t.Fatalf("maybeStartQAOffload failed: %v", err)
	}
	if srv == nil || port == 3000 || port <= 0 {
		t.Fatalf("expected offload server on ephemeral port, got srv=%v port=%d", srv, port)
	}
	_ = srv.Close()
}

func TestMaybeStartQAStaticSPA(t *testing.T) {
	viteDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(viteDir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(viteDir, "dist", "index.html"), []byte("<html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Explicit --qa-command skips built-in Go SPA server
	srv, _, err := maybeStartQAStaticSPA(viteDir, config.FrameworkVite, 0, true, false)
	if err != nil || srv != nil {
		t.Fatalf("expected explicit qa-command to skip Go SPA server, got srv=%v err=%v", srv, err)
	}

	// --no-static-offload skips built-in Go SPA server
	srv, _, err = maybeStartQAStaticSPA(viteDir, config.FrameworkVite, 0, false, true)
	if err != nil || srv != nil {
		t.Fatalf("expected disabled flag to skip Go SPA server, got srv=%v err=%v", srv, err)
	}

	// Default Vite build starts Go SPA server with 0 Node.js
	srv, label, err := maybeStartQAStaticSPA(viteDir, config.FrameworkVite, 0, false, false)
	if err != nil {
		t.Fatalf("maybeStartQAStaticSPA failed: %v", err)
	}
	if srv == nil || label != "dist" || srv.Port <= 0 {
		t.Fatalf("expected Go SPA server for dist/, got srv=%v label=%q", srv, label)
	}
	_ = srv.Close()
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = orig
	}()

	fn()
	_ = w.Close()

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String()
}
