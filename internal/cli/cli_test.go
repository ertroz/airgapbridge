package cli

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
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
