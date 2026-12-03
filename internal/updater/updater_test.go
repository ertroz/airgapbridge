package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssetName(t *testing.T) {
	cases := []struct {
		goos    string
		goarch  string
		want    string
		wantErr bool
	}{
		{"darwin", "arm64", "agb-darwin-arm64", false},
		{"darwin", "amd64", "agb-darwin-amd64", false},
		{"linux", "amd64", "agb-linux-amd64", false},
		{"windows", "amd64", "agb-windows-amd64.exe", false},
		{"linux", "arm64", "", true},
		{"windows", "arm64", "", true},
		{"freebsd", "amd64", "", true},
	}

	for _, tc := range cases {
		got, err := AssetName(tc.goos, tc.goarch)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("AssetName(%q, %q) expected error, got %q", tc.goos, tc.goarch, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("AssetName(%q, %q) unexpected error: %v", tc.goos, tc.goarch, err)
		}
		if got != tc.want {
			t.Fatalf("AssetName(%q, %q) = %q, want %q", tc.goos, tc.goarch, got, tc.want)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a    string
		b    string
		want int
	}{
		{"1.3.0", "1.4.1", -1},
		{"v1.4.1", "1.4.1", 0},
		{"1.4.1", "1.4.0", 1},
		{"1.10.0", "1.9.0", 1},
		{"1.1", "1.1.0", 0},
		{"1.4.1-beta.1", "1.4.1", -1},
		{"1.4.1", "1.4.1-beta.1", 1},
		{"1.4.1-alpha.1", "1.4.1-beta.1", -1},
		{"2.0.0", "1.99.99", 1},
	}

	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Fatalf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestRunCheckOnlyAndFullUpdate(t *testing.T) {
	newBinaryPayload := []byte("#!/bin/sh\necho agb-v1.4.1\n")
	downloadHits := 0

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/ertroz/airgapbridge/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v1.4.1",
				Assets: []githubAsset{
					{
						Name:               "agb-darwin-arm64",
						BrowserDownloadURL: srv.URL + "/download/agb-darwin-arm64",
					},
				},
			})
		case "/download/agb-darwin-arm64":
			downloadHits++
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(newBinaryPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	exePath := filepath.Join(dir, "agb")
	if err := os.WriteFile(exePath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. CheckOnly should report update available without downloading
	var out bytes.Buffer
	res, err := Run(context.Background(), Options{
		CurrentVersion: "1.3.0",
		CheckOnly:      true,
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     srv.URL,
		ExecutablePath: exePath,
		HTTPClient:     srv.Client(),
		Stdout:         &out,
	})
	if err != nil {
		t.Fatalf("CheckOnly failed: %v", err)
	}
	if res.Updated || res.AlreadyLatest || res.LatestVersion != "1.4.1" {
		t.Fatalf("unexpected check result: %+v", res)
	}
	if downloadHits != 0 {
		t.Fatalf("expected 0 download hits during --check, got %d", downloadHits)
	}
	if !strings.Contains(out.String(), "Update available: v1.3.0 -> v1.4.1") {
		t.Fatalf("unexpected stdout: %s", out.String())
	}

	// 2. Full update replaces binary and sets executable permission
	out.Reset()
	res, err = Run(context.Background(), Options{
		CurrentVersion: "1.3.0",
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     srv.URL,
		ExecutablePath: exePath,
		HTTPClient:     srv.Client(),
		Stdout:         &out,
	})
	if err != nil {
		t.Fatalf("Run update failed: %v", err)
	}
	if !res.Updated || res.LatestVersion != "1.4.1" {
		t.Fatalf("unexpected update result: %+v", res)
	}
	if downloadHits != 1 {
		t.Fatalf("expected 1 download hit, got %d", downloadHits)
	}
	gotBytes, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, newBinaryPayload) {
		t.Fatalf("binary content mismatch: got %q, want %q", string(gotBytes), string(newBinaryPayload))
	}
	info, err := os.Stat(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable bit set, got mode %v", info.Mode().Perm())
	}

	// 3. Already up to date skips download unless Force is true
	out.Reset()
	res, err = Run(context.Background(), Options{
		CurrentVersion: "1.4.1",
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     srv.URL,
		ExecutablePath: exePath,
		HTTPClient:     srv.Client(),
		Stdout:         &out,
	})
	if err != nil {
		t.Fatalf("up-to-date check failed: %v", err)
	}
	if res.Updated || !res.AlreadyLatest {
		t.Fatalf("expected AlreadyLatest=true, Updated=false, got %+v", res)
	}
	if downloadHits != 1 {
		t.Fatalf("expected no additional download when up to date, got %d", downloadHits)
	}

	// 4. Force re-downloads even when version matches
	out.Reset()
	res, err = Run(context.Background(), Options{
		CurrentVersion: "1.4.1",
		Force:          true,
		GOOS:           "darwin",
		GOARCH:         "arm64",
		APIBaseURL:     srv.URL,
		ExecutablePath: exePath,
		HTTPClient:     srv.Client(),
		Stdout:         &out,
	})
	if err != nil {
		t.Fatalf("force update failed: %v", err)
	}
	if !res.Updated || downloadHits != 2 {
		t.Fatalf("expected force update to re-download, got res=%+v hits=%d", res, downloadHits)
	}
}

func TestRunPinnedVersionAndWindowsReplace(t *testing.T) {
	payload := []byte("MZ-fake-windows-binary-v1.4.0")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/ertroz/airgapbridge/releases/tags/v1.4.0":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v1.4.0",
				Assets: []githubAsset{
					{
						Name:               "agb-windows-amd64.exe",
						BrowserDownloadURL: srv.URL + "/download/agb-windows-amd64.exe",
					},
				},
			})
		case "/download/agb-windows-amd64.exe":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	exePath := filepath.Join(dir, "agb.exe")
	if err := os.WriteFile(exePath, []byte("old-exe"), 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	res, err := Run(context.Background(), Options{
		CurrentVersion: "1.4.1",
		TargetVersion:  "1.4.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		APIBaseURL:     srv.URL,
		ExecutablePath: exePath,
		HTTPClient:     srv.Client(),
		Stdout:         &out,
	})
	if err != nil {
		t.Fatalf("pinned version update failed: %v", err)
	}
	if !res.Updated || res.LatestVersion != "1.4.0" {
		t.Fatalf("unexpected result: %+v", res)
	}
	got, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q, want %q", string(got), string(payload))
	}
}

func TestRunRejectsHTMLDownloadAndPreservesOriginal(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/ertroz/airgapbridge/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v1.4.1",
				Assets: []githubAsset{
					{
						Name:               "agb-linux-amd64",
						BrowserDownloadURL: srv.URL + "/download/agb-linux-amd64",
					},
				},
			})
		case "/download/agb-linux-amd64":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>blocked</body></html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	exePath := filepath.Join(dir, "agb")
	orig := []byte("original-good-binary")
	if err := os.WriteFile(exePath, orig, 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	_, err := Run(context.Background(), Options{
		CurrentVersion: "1.3.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		APIBaseURL:     srv.URL,
		ExecutablePath: exePath,
		HTTPClient:     srv.Client(),
		Stdout:         &out,
	})
	if err == nil {
		t.Fatal("expected error when server returns HTML, got nil")
	}

	got, readErr := os.ReadFile(exePath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(got, orig) {
		t.Fatalf("original binary was modified on error: got %q", string(got))
	}
}

func TestFormatWriteErrorPermissionHints(t *testing.T) {
	permErr := fmt.Errorf("open /usr/local/bin: %w", os.ErrPermission)

	unixErr := formatWriteError(permErr, "/usr/local/bin", "agb", "darwin", "1.4.1", true)
	if !strings.Contains(unixErr.Error(), "sudo agb update --version v1.4.1 --force") {
		t.Fatalf("expected sudo hint, got: %v", unixErr)
	}

	winErr := formatWriteError(permErr, `C:\bin\agb.exe`, "agb", "windows", "", false)
	if !strings.Contains(winErr.Error(), "Administrator") {
		t.Fatalf("expected Administrator hint, got: %v", winErr)
	}
}
