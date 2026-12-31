package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// TestGitHubReleaseDownloadFlow exercises the production manifest.json-only
// deployment mode end-to-end: the server has no client binaries on disk (only
// manifest.json) and points --dl-base-url at a mock release HTTP server.
// It verifies:
//   - GET /dl/{os}/{arch} returns 302 Found to <dl-base-url>/tunn-<os>-<arch>
//   - GET /install.sh embeds the direct release URL
//   - `ssh download` refuses to stream bytes and prints the HTTPS URL
//   - `ssh connect | sh` downloads the client over HTTP from the mock release
//     server, verifies SHA-256, and brings the node online.
func TestGitHubReleaseDownloadFlow(t *testing.T) {
	t.Parallel()

	clientBytes, err := os.ReadFile(clientBin)
	if err != nil {
		t.Fatal(err)
	}
	sumArr := sha256.Sum256(clientBytes)
	sum := hex.EncodeToString(sumArr[:])

	hostFilename := fmt.Sprintf("tunn-%s-%s", runtime.GOOS, runtime.GOARCH)
	var releaseHits atomic.Int32
	releaseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+hostFilename {
			releaseHits.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(clientBytes)
			return
		}
		http.NotFound(w, r)
	}))
	defer releaseSrv.Close()

	// manifest.json-only --clients directory (no binaries on disk).
	sumsDir := t.TempDir()
	hostPlatform := runtime.GOOS + "/" + runtime.GOARCH
	manifest := fmt.Sprintf(`{"v":1,"release_ts":1767150000,"clients":{%q:%q,"windows/amd64":%q},"sig":"test-sig"}`,
		hostPlatform, sum, strings.Repeat("1", 64))
	if err := os.WriteFile(filepath.Join(sumsDir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newMeshOpts(t, func(ms []member) []member { return ms }, true,
		"--clients", sumsDir,
		"--dl-base-url", releaseSrv.URL,
	)

	// 1. GET /dl/{os}/{arch} returns 302 Found to the release server.
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	dlURL := fmt.Sprintf("http://127.0.0.1:%d/dl/%s/%s", m.web, runtime.GOOS, runtime.GOARCH)
	resp, err := noRedirect.Get(dlURL)
	if err != nil {
		t.Fatalf("GET %s: %v", dlURL, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("GET %s = %d, want 302", dlURL, resp.StatusCode)
	}
	wantLoc := releaseSrv.URL + "/" + hostFilename
	if got := resp.Header.Get("Location"); got != wantLoc {
		t.Errorf("Location = %q, want %q", got, wantLoc)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	// 2. GET /install.sh embeds the direct release URL.
	installURL := fmt.Sprintf("http://127.0.0.1:%d/install.sh", m.web)
	resp, err = http.Get(installURL)
	if err != nil {
		t.Fatalf("GET %s: %v", installURL, err)
	}
	shBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /install.sh = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(shBody), `url='`+releaseSrv.URL+`'"/tunn-$os-$arch"`) {
		t.Errorf("/install.sh missing direct release URL:\n%s", shBody)
	}

	// 3. `ssh download` refuses to stream bytes and points to the HTTPS URL.
	res := m.run("admin", "ssh", "", host, "download", runtime.GOOS+"/"+runtime.GOARCH)
	if res.code == 0 {
		t.Fatalf("ssh download succeeded (code 0), want non-zero refusal")
	}
	if res.stdout != "" {
		t.Errorf("ssh download wrote %d bytes to stdout, want 0", len(res.stdout))
	}
	if !strings.Contains(res.stderr, wantLoc) {
		t.Errorf("ssh download stderr = %q, want URL %q", res.stderr, wantLoc)
	}

	// 4. `ssh connect | sh` downloads via curl/wget from the mock release server,
	// verifies SHA-256, and brings node "mac" online.
	m.connect("mac")
	if releaseHits.Load() < 1 {
		t.Errorf("mock release server received %d hits, want >= 1", releaseHits.Load())
	}
	info := m.run("admin", "ssh", "", host, "info")
	if info.code != 0 || !strings.Contains(info.stdout, "mac") {
		t.Errorf("info did not list mac online: %+v", info)
	}
}
