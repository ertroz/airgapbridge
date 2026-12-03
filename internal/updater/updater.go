package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultRepo            = "ertroz/airgapbridge"
	DefaultAPIBaseURL      = "https://api.github.com"
	DefaultDownloadBaseURL = "https://github.com"
)

type Options struct {
	CurrentVersion  string
	TargetVersion   string
	CheckOnly       bool
	Force           bool
	CLIName         string
	Repo            string
	GOOS            string
	GOARCH          string
	APIBaseURL      string
	DownloadBaseURL string
	ExecutablePath  string
	HTTPClient      *http.Client
	Stdout          io.Writer
}

type Result struct {
	CurrentVersion string
	LatestVersion  string
	Updated        bool
	AlreadyLatest  bool
	ExecutablePath string
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

func AssetName(goos, goarch string) (string, error) {
	switch goos {
	case "darwin":
		switch goarch {
		case "arm64":
			return "agb-darwin-arm64", nil
		case "amd64":
			return "agb-darwin-amd64", nil
		}
	case "linux":
		if goarch == "amd64" {
			return "agb-linux-amd64", nil
		}
	case "windows":
		if goarch == "amd64" {
			return "agb-windows-amd64.exe", nil
		}
	}
	return "", fmt.Errorf("no prebuilt release binary for %s/%s; please build from source (go install ./cmd/agb)", goos, goarch)
}

func Run(ctx context.Context, opts Options) (*Result, error) {
	cliName := strings.TrimSpace(opts.CLIName)
	if cliName == "" {
		cliName = "agb"
	}
	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = DefaultRepo
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBaseURL
	}
	dlBase := strings.TrimRight(strings.TrimSpace(opts.DownloadBaseURL), "/")
	if dlBase == "" {
		dlBase = DefaultDownloadBaseURL
	}
	out := opts.Stdout
	if out == nil {
		out = os.Stdout
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}

	assetName, err := AssetName(goos, goarch)
	if err != nil {
		return nil, err
	}

	currentVer := trimVersionPrefix(opts.CurrentVersion)
	targetVer := strings.TrimSpace(opts.TargetVersion)

	if targetVer == "" {
		fmt.Fprintf(out, "[airgapbridge] Checking latest release for %s (current: v%s)...\n", repo, currentVer)
	} else {
		fmt.Fprintf(out, "[airgapbridge] Looking up release %s for %s (current: v%s)...\n", normalizeTag(targetVer), repo, currentVer)
	}

	rel, err := fetchRelease(ctx, client, apiBase, repo, targetVer, currentVer)
	if err != nil {
		return nil, err
	}

	latestVer := trimVersionPrefix(rel.TagName)
	if latestVer == "" {
		return nil, errors.New("release metadata returned an empty version tag")
	}

	cmp := CompareVersions(currentVer, latestVer)
	var upToDate bool
	if targetVer == "" {
		upToDate = cmp >= 0
	} else {
		upToDate = cmp == 0
	}

	res := &Result{
		CurrentVersion: currentVer,
		LatestVersion:  latestVer,
		AlreadyLatest:  upToDate,
	}

	if opts.CheckOnly {
		if upToDate {
			fmt.Fprintf(out, "[airgapbridge] %s v%s is already up to date.\n", cliName, currentVer)
		} else if targetVer == "" {
			fmt.Fprintf(out, "[airgapbridge] Update available: v%s -> v%s\n", currentVer, latestVer)
			fmt.Fprintf(out, "[airgapbridge] Run \"%s update\" to install.\n", cliName)
		} else {
			fmt.Fprintf(out, "[airgapbridge] Target version available: v%s (current: v%s)\n", latestVer, currentVer)
			fmt.Fprintf(out, "[airgapbridge] Run \"%s update --version v%s\" to install.\n", cliName, latestVer)
		}
		return res, nil
	}

	if upToDate && !opts.Force {
		fmt.Fprintf(out, "[airgapbridge] %s v%s is already up to date.\n", cliName, currentVer)
		return res, nil
	}

	downloadURL, err := resolveAssetURL(rel, assetName, dlBase, repo)
	if err != nil {
		return nil, err
	}

	exePath, err := resolveExecutablePath(opts.ExecutablePath)
	if err != nil {
		return nil, err
	}
	res.ExecutablePath = exePath

	dir := filepath.Dir(exePath)
	tmpFile, err := os.CreateTemp(dir, ".agb-update-*")
	if err != nil {
		return nil, formatWriteError(err, dir, cliName, goos, targetVer, opts.Force)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	fmt.Fprintf(out, "[airgapbridge] Downloading %s v%s (%s)...\n", cliName, latestVer, assetName)
	if err := downloadToFile(ctx, client, downloadURL, currentVer, tmpFile); err != nil {
		_ = tmpFile.Close()
		return nil, err
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("failed to close temporary binary: %w", err)
	}

	mode := os.FileMode(0o755)
	if info, statErr := os.Stat(exePath); statErr == nil {
		mode = info.Mode().Perm() | 0o111
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return nil, fmt.Errorf("failed to mark downloaded binary executable: %w", err)
	}

	if err := replaceBinary(tmpPath, exePath, goos); err != nil {
		return nil, formatWriteError(err, exePath, cliName, goos, targetVer, opts.Force)
	}
	cleanupTmp = false

	res.Updated = true
	fmt.Fprintf(out, "[airgapbridge] Updated %s: v%s -> v%s (%s)\n", cliName, currentVer, latestVer, exePath)
	return res, nil
}

func fetchRelease(ctx context.Context, client *http.Client, apiBase, repo, targetVer, currentVer string) (*githubRelease, error) {
	var endpoint string
	if targetVer == "" {
		endpoint = fmt.Sprintf("%s/repos/%s/releases/latest", apiBase, repo)
	} else {
		endpoint = fmt.Sprintf("%s/repos/%s/releases/tags/%s", apiBase, repo, normalizeTag(targetVer))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "airgapbridge/"+currentVer)
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to check GitHub releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		if targetVer != "" {
			return nil, fmt.Errorf("release %s not found on GitHub (%s)", normalizeTag(targetVer), repo)
		}
		return nil, fmt.Errorf("no published releases found on GitHub (%s)", repo)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			return nil, fmt.Errorf("GitHub API returned HTTP %d: %s", resp.StatusCode, msg)
		}
		return nil, fmt.Errorf("GitHub API returned HTTP %d", resp.StatusCode)
	}

	var rel githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("failed to decode GitHub release metadata: %w", err)
	}
	return &rel, nil
}

func resolveAssetURL(rel *githubRelease, assetName, dlBase, repo string) (string, error) {
	for _, a := range rel.Assets {
		if a.Name == assetName && strings.TrimSpace(a.BrowserDownloadURL) != "" {
			return a.BrowserDownloadURL, nil
		}
	}
	if len(rel.Assets) > 0 {
		return "", fmt.Errorf("release %s does not include asset %q", rel.TagName, assetName)
	}
	return fmt.Sprintf("%s/%s/releases/download/%s/%s", dlBase, repo, rel.TagName, assetName), nil
}

func downloadToFile(ctx context.Context, client *http.Client, downloadURL, currentVer string, dst *os.File) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "airgapbridge/"+currentVer)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to download release binary: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed with HTTP %d from %s", resp.StatusCode, downloadURL)
	}

	if ct := strings.ToLower(resp.Header.Get("Content-Type")); strings.Contains(ct, "text/html") {
		return fmt.Errorf("download returned unexpected HTML response from %s", downloadURL)
	}

	head := make([]byte, 512)
	n, readErr := io.ReadFull(resp.Body, head)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return fmt.Errorf("failed reading release binary: %w", readErr)
	}
	head = head[:n]
	if len(head) == 0 {
		return errors.New("downloaded binary is empty")
	}
	trimmedHead := bytes.ToLower(bytes.TrimSpace(head))
	if bytes.HasPrefix(trimmedHead, []byte("<!doctype html")) || bytes.HasPrefix(trimmedHead, []byte("<html")) {
		return fmt.Errorf("downloaded file appears to be HTML instead of a binary (%s)", downloadURL)
	}

	if _, err := dst.Write(head); err != nil {
		return fmt.Errorf("failed writing downloaded binary: %w", err)
	}
	if readErr == nil {
		if _, err := io.Copy(dst, resp.Body); err != nil {
			return fmt.Errorf("failed saving downloaded binary: %w", err)
		}
	}
	return nil
}

func resolveExecutablePath(override string) (string, error) {
	p := strings.TrimSpace(override)
	if p == "" {
		var err error
		p, err = os.Executable()
		if err != nil {
			return "", fmt.Errorf("failed to locate current executable: %w", err)
		}
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return p, nil
}

func replaceBinary(tmpPath, targetPath, goos string) error {
	if goos == "windows" {
		oldPath := targetPath + ".old"
		_ = os.Remove(oldPath)

		hadExisting := false
		if _, err := os.Stat(targetPath); err == nil {
			hadExisting = true
			if err := os.Rename(targetPath, oldPath); err != nil {
				return err
			}
		}

		if err := os.Rename(tmpPath, targetPath); err != nil {
			if hadExisting {
				_ = os.Rename(oldPath, targetPath)
			}
			return err
		}
		_ = os.Remove(oldPath)
		return nil
	}

	return os.Rename(tmpPath, targetPath)
}

func formatWriteError(err error, path, cliName, goos, targetVer string, force bool) error {
	if !errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("failed to update %s: %w", path, err)
	}
	if goos == "windows" {
		return fmt.Errorf("permission denied updating %s; retry from an elevated (Administrator) terminal", path)
	}
	cmd := cliName + " update"
	if targetVer != "" {
		cmd += " --version " + normalizeTag(targetVer)
	}
	if force {
		cmd += " --force"
	}
	return fmt.Errorf("permission denied updating %s; retry with: sudo %s", path, cmd)
}

func normalizeTag(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if strings.HasPrefix(v, "v") || strings.HasPrefix(v, "V") {
		return "v" + v[1:]
	}
	return "v" + v
}

func trimVersionPrefix(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	return v
}

// CompareVersions compares two semantic versions (e.g. "1.3.0" vs "v1.4.1").
// Returns -1 if a < b, 0 if a == b, and 1 if a > b.
func CompareVersions(a, b string) int {
	aCore, aPre := splitPrerelease(trimVersionPrefix(a))
	bCore, bPre := splitPrerelease(trimVersionPrefix(b))

	aParts := parseVersionCore(aCore)
	bParts := parseVersionCore(bCore)
	maxLen := len(aParts)
	if len(bParts) > maxLen {
		maxLen = len(bParts)
	}

	for i := 0; i < maxLen; i++ {
		var av, bv int
		if i < len(aParts) {
			av = aParts[i]
		}
		if i < len(bParts) {
			bv = bParts[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}

	if aPre == bPre {
		return 0
	}
	if aPre == "" {
		return 1
	}
	if bPre == "" {
		return -1
	}
	if aPre < bPre {
		return -1
	}
	return 1
}

func splitPrerelease(v string) (string, string) {
	if idx := strings.IndexByte(v, '+'); idx != -1 {
		v = v[:idx]
	}
	if idx := strings.IndexByte(v, '-'); idx != -1 {
		return v[:idx], v[idx+1:]
	}
	return v, ""
}

func parseVersionCore(core string) []int {
	if core == "" {
		return nil
	}
	raw := strings.Split(core, ".")
	parts := make([]int, len(raw))
	for i, s := range raw {
		n, err := strconv.Atoi(s)
		if err != nil {
			parts[i] = 0
			continue
		}
		parts[i] = n
	}
	return parts
}
