package server

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestHTTPInstallEndpointsAndE2E(t *testing.T) {
	t.Parallel()

	clientsDir := t.TempDir()
	// Create fake client binaries for unix + windows, plus the host platform
	// as a runnable shell script that records its invocation.
	hostName := "tunn-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		hostName += ".exe"
	}
	hostScript := []byte("#!/bin/sh\necho \"$@\" > \"$TUNN_TEST_OUT\"\necho \"TUNN_CACHE=$TUNN_CACHE\" >> \"$TUNN_TEST_OUT\"\n")
	winBytes := []byte("MZ-fake-windows-amd64-binary")
	darwinBytes := []byte("macho-fake-darwin-arm64-binary")
	linuxBytes := []byte("elf-fake-linux-amd64-binary")

	files := map[string][]byte{
		"tunn-linux-amd64":       linuxBytes,
		"tunn-darwin-arm64":      darwinBytes,
		"tunn-windows-amd64.exe": winBytes,
	}
	files[hostName] = hostScript

	for name, data := range files {
		if err := os.WriteFile(filepath.Join(clientsDir, name), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srv, err := New(Config{
		Addr:        "127.0.0.1:2222",
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		WebAddr:     "127.0.0.1:0",
		Public:      "tunn.sh",
		ClientsDir:  clientsDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv.Web.Handler)
	defer ts.Close()

	// 1. GET /dl/{os}/{arch} serves each binary and 404s unknown platforms.
	for _, tc := range []struct {
		path string
		want []byte
	}{
		{"/dl/windows/amd64", winBytes},
		{"/dl/" + runtime.GOOS + "/" + runtime.GOARCH, hostScript},
	} {
		resp, err := http.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", tc.path, resp.StatusCode)
		}
		if string(got) != string(tc.want) {
			t.Fatalf("GET %s body mismatch", tc.path)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
			t.Errorf("GET %s Content-Type = %q", tc.path, ct)
		}
	}
	resp404, err := http.Get(ts.URL + "/dl/freebsd/amd64")
	if err != nil {
		t.Fatal(err)
	}
	resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Errorf("GET /dl/freebsd/amd64 = %d, want 404", resp404.StatusCode)
	}

	// 2. GET /install.sh embeds unix checksums, excludes windows, uses curl/wget
	//    (not ssh), passes `sh -n`, and works end-to-end against ts.URL.
	respSH, err := http.Get(ts.URL + "/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	shBytes, err := io.ReadAll(respSH.Body)
	respSH.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if respSH.StatusCode != http.StatusOK {
		t.Fatalf("GET /install.sh = %d, want 200", respSH.StatusCode)
	}
	shScript := string(shBytes)
	for _, want := range []string{
		"#!/bin/sh",
		"curl -fsSL " + ts.URL + "/install.sh | sh",
		sha256Hex(hostScript),
		"/dl/$os/$arch",
		"curl -fsSL",
		"wget -qO",
		`exec "$cache/tunn" install --relay 'tunn.sh'`,
	} {
		if !strings.Contains(shScript, want) {
			t.Errorf("/install.sh missing %q:\n%s", want, shScript)
		}
	}
	if strings.Contains(shScript, "windows/amd64") {
		t.Errorf("/install.sh must not include windows/amd64:\n%s", shScript)
	}
	if strings.Contains(shScript, `download "$platform"`) {
		t.Errorf("/install.sh must not download via ssh:\n%s", shScript)
	}

	// Syntax check with sh -n and run e2e on Unix when curl or wget is present.
	if runtime.GOOS != "windows" {
		check := exec.Command("sh", "-n")
		check.Stdin = strings.NewReader(shScript)
		if out, err := check.CombinedOutput(); err != nil {
			t.Fatalf("sh -n failed: %v\n%s", err, out)
		}

		if _, err := exec.LookPath("curl"); err == nil {
			home := t.TempDir()
			cache := filepath.Join(home, ".cache", "tunn.sh")
			if err := os.MkdirAll(cache, 0o700); err != nil {
				t.Fatal(err)
			}
			// Plant an old versioned tunn-<64-hex> file to verify cleanup.
			oldVersioned := filepath.Join(cache, "tunn-"+strings.Repeat("a", 64))
			if err := os.WriteFile(oldVersioned, []byte("old"), 0o755); err != nil {
				t.Fatal(err)
			}
			outFile := filepath.Join(home, "invoked.txt")

			cmd := exec.Command("sh")
			cmd.Stdin = strings.NewReader(shScript)
			cmd.Env = append(os.Environ(),
				"HOME="+home,
				"TUNN_CACHE="+cache,
				"TUNN_TEST_OUT="+outFile,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("e2e /install.sh failed: %v\n%s", err, out)
			}

			gotBin, err := os.ReadFile(filepath.Join(cache, "tunn"))
			if err != nil {
				t.Fatalf("installed binary missing: %v", err)
			}
			if string(gotBin) != string(hostScript) {
				t.Errorf("installed binary content mismatch")
			}
			if _, err := os.Stat(oldVersioned); !os.IsNotExist(err) {
				t.Errorf("old versioned binary was not cleaned up")
			}
			linkTarget, err := os.Readlink(filepath.Join(home, ".local", "bin", "tunn"))
			if err != nil || linkTarget != filepath.Join(cache, "tunn") {
				t.Errorf("symlink = %q (err=%v), want %q", linkTarget, err, filepath.Join(cache, "tunn"))
			}
			invoked, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatalf("fake tunn was not exec'd: %v", err)
			}
			if !strings.Contains(string(invoked), "install --relay tunn.sh") {
				t.Errorf("tunn invocation = %q, want install --relay tunn.sh", string(invoked))
			}
		}
	}

	// 3. GET /install.ps1 embeds windows checksums, excludes unix, uses
	//    Invoke-WebRequest -UseBasicParsing + TLS 1.2, and wraps in & { ... }.
	respPS1, err := http.Get(ts.URL + "/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	ps1Bytes, err := io.ReadAll(respPS1.Body)
	respPS1.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if respPS1.StatusCode != http.StatusOK {
		t.Fatalf("GET /install.ps1 = %d, want 200", respPS1.StatusCode)
	}
	ps1Script := string(ps1Bytes)
	for _, want := range []string{
		"irm " + ts.URL + "/install.ps1 | iex",
		"\n& {\n",
		"$ErrorActionPreference = 'Stop'",
		"$ProgressPreference = 'SilentlyContinue'",
		"'windows/amd64' = '" + sha256Hex(winBytes) + "'",
		"[Net.SecurityProtocolType]::Tls12",
		"Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $tmp",
		`/dl/windows/$arch`,
		`& $bin install --relay 'tunn.sh'`,
		"}\n",
	} {
		if !strings.Contains(ps1Script, want) {
			t.Errorf("/install.ps1 missing %q:\n%s", want, ps1Script)
		}
	}
	if strings.Contains(ps1Script, "linux/amd64") || strings.Contains(ps1Script, "darwin/arm64") {
		t.Errorf("/install.ps1 must not include unix platforms:\n%s", ps1Script)
	}
}

func TestHTTPInstallSHFallbackWhenNoClient(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}

	srv, err := New(Config{
		Addr:        "127.0.0.1:2222",
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		WebAddr:     "127.0.0.1:0",
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv.Web.Handler)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	cmd := exec.Command("sh")
	cmd.Stdin = strings.NewReader(string(body))
	cmd.Env = append(os.Environ(), "HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fallback /install.sh failed: %v\n%s", err, out)
	}
	cfg, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		t.Fatalf("fallback did not write ~/.ssh/config: %v", err)
	}
	absInc := filepath.ToSlash(filepath.Join(home, ".ssh", "config.d", "tunn.conf"))
	hasInclude := false
	for _, line := range strings.Split(string(cfg), "\n") {
		line = strings.TrimSpace(line)
		if line == "Include config.d/tunn.conf" ||
			line == "Include "+absInc ||
			line == `Include "`+absInc+`"` {
			hasInclude = true
			break
		}
	}
	if !hasInclude {
		t.Errorf("fallback ~/.ssh/config missing Include for tunn.conf:\n%s", cfg)
	}

	incCfg, err := os.ReadFile(filepath.Join(home, ".ssh", "config.d", "tunn.conf"))
	if err != nil {
		t.Fatalf("fallback did not write ~/.ssh/config.d/tunn.conf: %v", err)
	}
	if !strings.Contains(string(incCfg), "ProxyJump tunn.sh") {
		t.Errorf("fallback ssh config.d/tunn.conf missing ProxyJump:\n%s", incCfg)
	}
}

func TestInstallSnippetHTTPSanitizesNewlines(t *testing.T) {
	t.Parallel()
	pub := ParsePublic("tunn.sh")
	sh := installSnippetHTTP(pub, nil, "", "https://tunn.sh\nrm -rf /")
	if strings.Contains(sh, "\nrm -rf /") {
		t.Errorf("newline injected into installSnippetHTTP:\n%s", sh)
	}
	ps1 := installSnippetHTTPPS1(pub, nil, "", "https://tunn.sh\r\nWrite-Host pwned")
	if strings.Contains(ps1, "\nWrite-Host pwned") {
		t.Errorf("newline injected into installSnippetHTTPPS1:\n%s", ps1)
	}
}

func TestHTTPInstallWithDownloadBaseURL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	linuxSum := strings.Repeat("a", 64)
	winSum := strings.Repeat("b", 64)
	manifest := linuxSum + "  tunn-linux-amd64\n" + winSum + "  tunn-windows-amd64.exe\n"
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	const dlBase = "https://releases.example.com/prod"
	srv, err := New(Config{
		Addr:            "127.0.0.1:2222",
		HostKeyPath:     filepath.Join(t.TempDir(), "host_ed25519"),
		WebAddr:         "127.0.0.1:0",
		Public:          "tunn.sh",
		ClientsDir:      dir,
		DownloadBaseURL: dlBase,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	ts := httptest.NewServer(srv.Web.Handler)
	defer ts.Close()

	// GET /dl/{os}/{arch} returns 302 Found to <dlBase>/<filename>.
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := noRedirect.Get(ts.URL + "/dl/linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("GET /dl/linux/amd64 = %d, want 302", resp.StatusCode)
	}
	if got := resp.Header.Get("Location"); got != dlBase+"/tunn-linux-amd64" {
		t.Errorf("Location = %q, want %q", got, dlBase+"/tunn-linux-amd64")
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	// GET /dl/windows/amd64 redirects to .exe filename.
	resp, err = noRedirect.Get(ts.URL + "/dl/windows/amd64")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != dlBase+"/tunn-windows-amd64.exe" {
		t.Errorf("GET /dl/windows/amd64 = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// GET /install.sh uses direct <dlBase>/tunn-$os-$arch URL.
	resp, err = http.Get(ts.URL + "/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	shBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(shBody), `url='`+dlBase+`'"/tunn-$os-$arch"`) {
		t.Errorf("/install.sh missing direct dlBaseURL:\n%s", shBody)
	}
	if strings.Contains(string(shBody), "/dl/$os/$arch") {
		t.Errorf("/install.sh should not use /dl/ when dlBaseURL is set:\n%s", shBody)
	}

	// GET /install.ps1 uses direct <dlBase>/tunn-windows-$arch.exe URL.
	resp, err = http.Get(ts.URL + "/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	ps1Body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ps1Body), `$url = '`+dlBase+`' + "/tunn-windows-$arch.exe"`) {
		t.Errorf("/install.ps1 missing direct dlBaseURL:\n%s", ps1Body)
	}
	if strings.Contains(string(ps1Body), "/dl/windows/$arch") {
		t.Errorf("/install.ps1 should not use /dl/ when dlBaseURL is set:\n%s", ps1Body)
	}
}
