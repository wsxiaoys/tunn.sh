package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClientSetGenericExtensionDiscoveryAndPrecedence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	coreBytes := []byte("core-linux-amd64")
	alphaDisk := []byte("alpha-on-disk")
	if err := os.WriteFile(filepath.Join(dir, "tunn-linux-amd64"), coreBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tunn-alpha-linux-amd64"), alphaDisk, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tunn-my-tool-windows-arm64.exe"), []byte("mytool-win"), 0o755); err != nil {
		t.Fatal(err)
	}

	manifestAlphaLinux := strings.Repeat("1", 64)
	manifestAlphaDarwin := strings.Repeat("2", 64)
	sumsBetaLinux := strings.Repeat("3", 64)
	sumsAlphaDarwin := strings.Repeat("4", 64)

	extManifest := map[string]any{
		"v":          1,
		"release_ts": 1767150000,
		"extensions": map[string]any{
			"alpha": map[string]any{
				"linux/amd64":  map[string]any{"sha256": manifestAlphaLinux, "filename": "tunn-alpha-linux-amd64", "version": "0.1.0"},
				"darwin/arm64": map[string]any{"sha256": manifestAlphaDarwin, "filename": "tunn-alpha-darwin-arm64", "version": "0.1.0"},
			},
		},
	}
	rawExtM, _ := json.Marshal(extManifest)
	if err := os.WriteFile(filepath.Join(dir, "manifest-ext.json"), rawExtM, 0o644); err != nil {
		t.Fatal(err)
	}
	sums := sumsBetaLinux + "  tunn-beta-linux-amd64\n" + sumsAlphaDarwin + "  tunn-alpha-darwin-arm64\n"
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums), 0o644); err != nil {
		t.Fatal(err)
	}

	cs, err := loadClientSet("", dir)
	if err != nil {
		t.Fatalf("loadClientSet: %v", err)
	}

	// Core binary stays separate from extensions.
	if _, ok := cs.get("linux/amd64"); !ok {
		t.Fatal("missing core linux/amd64")
	}

	// On-disk takes precedence over manifest-ext.json.
	alphaLinux, ok := cs.getExt("alpha", "linux/amd64")
	if !ok {
		t.Fatal("missing alpha linux/amd64")
	}
	h := sha256.Sum256(alphaDisk)
	wantDiskSHA := hex.EncodeToString(h[:])
	if alphaLinux.sum() != wantDiskSHA {
		t.Errorf("alpha linux/amd64 sum = %q, want on-disk %q", alphaLinux.sum(), wantDiskSHA)
	}

	// manifest-ext.json takes precedence over SHA256SUMS.
	alphaDarwin, ok := cs.getExt("alpha", "darwin/arm64")
	if !ok {
		t.Fatal("missing alpha darwin/arm64")
	}
	if alphaDarwin.sum() != manifestAlphaDarwin || alphaDarwin.version != "0.1.0" {
		t.Errorf("alpha darwin/arm64 = (%q, %q), want (%q, 0.1.0)", alphaDarwin.sum(), alphaDarwin.version, manifestAlphaDarwin)
	}

	// Hyphenated extension name on Windows (.exe) discovered generically.
	myToolWin, ok := cs.getExt("my-tool", "windows/arm64")
	if !ok || myToolWin.filename != "tunn-my-tool-windows-arm64.exe" {
		t.Errorf("my-tool windows/arm64 = (%+v, %v)", myToolWin, ok)
	}

	// SHA256SUMS fallback discovered generically.
	betaLinux, ok := cs.getExt("beta", "linux/amd64")
	if !ok || betaLinux.sum() != sumsBetaLinux {
		t.Errorf("beta linux/amd64 = (%+v, %v), want sum %q", betaLinux, ok, sumsBetaLinux)
	}
}

func TestCmdDownloadExtAndSyncExtensions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	coreBin := []byte("fake core client\n")
	extBin := []byte("fake widget ext\n")
	if err := os.WriteFile(filepath.Join(dir, "tunn-linux-amd64"), coreBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tunn-widget-linux-amd64"), extBin, 0o755); err != nil {
		t.Fatal(err)
	}
	cs, err := loadClientSet("", dir)
	if err != nil {
		t.Fatalf("loadClientSet: %v", err)
	}

	s, roomID, adminPK, _ := newLocalMeshServer(t)
	s.clients = cs

	// 1. Local SSH download ext streams the binary when DownloadBaseURL == "".
	dl := &testSSHSession{pk: adminPK}
	if code := s.cmdDownload(dl, []string{"ext", "widget", "linux/amd64"}); code != 0 || dl.out.String() != string(extBin) {
		t.Fatalf("cmdDownload ext = (%d, out=%q, err=%q), want (0, %q)", code, dl.out.String(), dl.err.String(), string(extBin))
	}

	// Missing extension -> exit 1.
	miss := &testSSHSession{pk: adminPK}
	if code := s.cmdDownload(miss, []string{"ext", "unknown", "linux/amd64"}); code != 1 {
		t.Fatalf("cmdDownload ext missing = %d, want 1", code)
	}

	// Invalid extension name -> exit 2.
	badName := &testSSHSession{pk: adminPK}
	if code := s.cmdDownload(badName, []string{"ext", "../bad", "linux/amd64"}); code != 2 {
		t.Fatalf("cmdDownload ext invalid = %d, want 2", code)
	}

	// 2. sync reports extensions map with SHA-256 (and download_base_url when set).
	syncSess := &testSSHSession{pk: adminPK}
	if code := s.cmdSync(syncSess, []string{"linux/amd64"}); code != 0 {
		t.Fatalf("cmdSync = %d, stderr=%q", code, syncSess.err.String())
	}
	var reply struct {
		Build           string                  `json:"build"`
		DownloadBaseURL string                  `json:"download_base_url"`
		Extensions      map[string]syncExtEntry `json:"extensions"`
		Room            string                  `json:"room"`
	}
	if err := json.Unmarshal(syncSess.out.Bytes(), &reply); err != nil {
		t.Fatalf("unmarshal sync: %v", err)
	}
	if reply.Room != roomID {
		t.Errorf("room = %q, want %q", reply.Room, roomID)
	}
	h := sha256.Sum256(extBin)
	wantExtSHA := hex.EncodeToString(h[:])
	if reply.Extensions["widget"].Build != wantExtSHA || reply.Extensions["widget"].DownloadURL != "" {
		t.Errorf("sync extensions[widget] = %+v, want build=%q dlURL=\"\"", reply.Extensions["widget"], wantExtSHA)
	}

	// 3. With DownloadBaseURL configured, SSH download ext is refused and sync includes HTTPS URLs.
	s.DownloadBaseURL = "https://github.com/wsxiaoys/tunn.sh/releases/download/prod"
	dlBase := &testSSHSession{pk: adminPK}
	wantExtURL := s.DownloadBaseURL + "/tunn-widget-linux-amd64"
	if code := s.cmdDownload(dlBase, []string{"ext", "widget", "linux/amd64"}); code != 1 || dlBase.out.Len() != 0 || !strings.Contains(dlBase.err.String(), wantExtURL) {
		t.Fatalf("cmdDownload ext w/ baseURL = (%d, out=%d, err=%q), want exit 1 mentioning %q", code, dlBase.out.Len(), dlBase.err.String(), wantExtURL)
	}

	syncSess2 := &testSSHSession{pk: adminPK}
	if code := s.cmdSync(syncSess2, []string{"linux/amd64"}); code != 0 {
		t.Fatalf("cmdSync2 = %d", code)
	}
	var reply2 struct {
		DownloadBaseURL string                  `json:"download_base_url"`
		Extensions      map[string]syncExtEntry `json:"extensions"`
	}
	if err := json.Unmarshal(syncSess2.out.Bytes(), &reply2); err != nil {
		t.Fatalf("unmarshal sync2: %v", err)
	}
	if reply2.DownloadBaseURL != s.DownloadBaseURL || reply2.Extensions["widget"].DownloadURL != wantExtURL {
		t.Errorf("sync2 = %+v, want base=%q extURL=%q", reply2, s.DownloadBaseURL, wantExtURL)
	}
}

func TestConnectServerRejectsExtFlagsAndBootstrapPureTunn(t *testing.T) {
	t.Parallel()

	// Zero --ext or --no-ext flags allowed on server-side `ssh tunn.sh connect`.
	for _, raw := range []string{
		"connect --ext app",
		"connect --ext=app",
		"connect --no-ext",
		"connect --no-ext=app",
	} {
		if _, err := parseConnectArgs(raw); err == nil {
			t.Errorf("parseConnectArgs(%q) succeeded, want error (no --ext/--no-ext flags allowed)", raw)
		}
	}

	// Bootstrap scripts (sh and ps1) must remain pure tunn with zero --ext/--no-ext flags.
	cs := newClientSet()
	cs.addSum("linux/amd64", "tunn-linux-amd64", strings.Repeat("a", 64))
	cs.addSum("windows/amd64", "tunn-windows-amd64.exe", strings.Repeat("b", 64))
	cs.addExtSum("app", "linux/amd64", "tunn-app-linux-amd64", strings.Repeat("c", 64), "")

	pub := ParsePublic("tunn.sh")
	sh := connectScript(pub, cs, "https://github.com/wsxiaoys/tunn.sh/releases/download/prod", connectOpts{})
	ps1 := connectScript(pub, cs, "https://github.com/wsxiaoys/tunn.sh/releases/download/prod", connectOpts{ps1: true})
	for label, script := range map[string]string{"sh": sh, "ps1": ps1} {
		for _, forbidden := range []string{"--ext", "--no-ext", "tunn-app"} {
			if strings.Contains(script, forbidden) {
				t.Errorf("%s bootstrap script unexpectedly contains %q", label, forbidden)
			}
		}
	}
}

func TestClientSetHasLocalFilesIncludesExtensions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	extPath := filepath.Join(dir, "tunn-widget-linux-amd64")
	if err := os.WriteFile(extPath, []byte("widget"), 0o755); err != nil {
		t.Fatal(err)
	}

	csLocal, err := loadClientSet("", dir)
	if err != nil {
		t.Fatalf("loadClientSet: %v", err)
	}
	if csLocal.empty() {
		t.Fatal("expected extension-only local clientSet to be non-empty")
	}
	if !csLocal.hasLocalFiles() {
		t.Fatal("hasLocalFiles() = false for extension-only local clientSet, want true")
	}

	csRemote := newClientSet()
	csRemote.addExtSum("widget", "linux/amd64", "tunn-widget-linux-amd64", strings.Repeat("a", 64), "0.1.0")
	if csRemote.empty() {
		t.Fatal("expected extension-only manifest clientSet to be non-empty")
	}
	if csRemote.hasLocalFiles() {
		t.Fatal("hasLocalFiles() = true for manifest-only extension clientSet, want false")
	}
}
