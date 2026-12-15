package server

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The server must advertise, per platform, the sha256 of the client it serves,
// so a node learns in its welcome that a newer build exists.
func TestServerAdvertisesClientBuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := filepath.Join(dir, "tunn-linux-amd64")
	if err := os.WriteFile(client, []byte("fake tunn client\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{
		RoomsDir:    t.TempDir(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
		ClientsDir:  dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum, ok := s.Mesh.ClientSum("linux/amd64")
	if !ok || len(sum) != 64 {
		t.Fatalf("ClientSum(linux/amd64) = %q, %v; want a sha256", sum, ok)
	}
	if _, ok := s.Mesh.ClientSum("linux/arm64"); ok {
		t.Fatal("ClientSum reported a build for a platform the server does not serve")
	}
	if s.DownloadBaseURL != "" {
		t.Errorf("DownloadBaseURL = %q, want empty when local files exist and flag unset", s.DownloadBaseURL)
	}
	if got := s.Mesh.ClientDownloadURL("linux/amd64"); got != "" {
		t.Errorf("ClientDownloadURL = %q, want empty when DownloadBaseURL is unset", got)
	}
}

func TestSHA256SUMSOnlyMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	linuxSum := strings.Repeat("a", 64)
	winSum := strings.Repeat("b", 64)
	serverSum := strings.Repeat("c", 64)
	manifest := "# comment line\n\n" +
		serverSum + "  tunn.sh-linux-amd64\n" +
		strings.ToUpper(linuxSum) + "  tunn-linux-amd64\n" +
		winSum + " *tunn-windows-amd64.exe\n"
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := New(Config{
		RoomsDir:    t.TempDir(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
		ClientsDir:  dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	// SHA256SUMS-only mode defaults DownloadBaseURL to DefaultDownloadBaseURL.
	if s.DownloadBaseURL != DefaultDownloadBaseURL {
		t.Fatalf("DownloadBaseURL = %q, want %q", s.DownloadBaseURL, DefaultDownloadBaseURL)
	}
	if got, ok := s.Mesh.ClientSum("linux/amd64"); !ok || got != linuxSum {
		t.Errorf("ClientSum(linux/amd64) = %q, %v; want %q, true", got, ok, linuxSum)
	}
	if got, ok := s.Mesh.ClientSum("windows/amd64"); !ok || got != winSum {
		t.Errorf("ClientSum(windows/amd64) = %q, %v; want %q, true", got, ok, winSum)
	}
	if got := s.Mesh.ClientDownloadURL("linux/amd64"); got != DefaultDownloadBaseURL+"/tunn-linux-amd64" {
		t.Errorf("ClientDownloadURL(linux/amd64) = %q", got)
	}
	if got := s.Mesh.ClientDownloadURL("windows/amd64"); got != DefaultDownloadBaseURL+"/tunn-windows-amd64.exe" {
		t.Errorf("ClientDownloadURL(windows/amd64) = %q", got)
	}
	if got := s.Mesh.ClientDownloadURL("darwin/arm64"); got != "" {
		t.Errorf("ClientDownloadURL(darwin/arm64) = %q, want empty for absent platform", got)
	}
}

func TestOnDiskBinaryOverridesSHA256SUMS(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	diskPayload := []byte("on-disk-client-binary")
	diskSumArr := sha256.Sum256(diskPayload)
	diskSum := hex.EncodeToString(diskSumArr[:])
	if err := os.WriteFile(filepath.Join(dir, "tunn-linux-amd64"), diskPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := strings.Repeat("f", 64) + "  tunn-linux-amd64\n" +
		strings.Repeat("e", 64) + "  tunn-darwin-arm64\n"
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	cs, err := loadClientSet("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !cs.hasLocalFiles() {
		t.Fatal("hasLocalFiles() = false, want true")
	}
	c, ok := cs.get("linux/amd64")
	if !ok || c.sum() != diskSum {
		t.Errorf("linux/amd64 sum = %q, want on-disk sum %q", c.sum(), diskSum)
	}
	c2, ok := cs.get("darwin/arm64")
	if !ok || c2.sum() != strings.Repeat("e", 64) {
		t.Errorf("darwin/arm64 sum = %q, want SHA256SUMS entry", c2.sum())
	}
}

func TestLoadClientSetErrors(t *testing.T) {
	t.Parallel()
	// Empty dir fails.
	if _, err := loadClientSet("", t.TempDir()); err == nil {
		t.Fatal("expected error for empty clientsDir")
	}
	// SHA256SUMS with only server entries fails.
	onlyServer := t.TempDir()
	if err := os.WriteFile(filepath.Join(onlyServer, "SHA256SUMS"), []byte(strings.Repeat("a", 64)+"  tunn.sh-linux-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadClientSet("", onlyServer); err == nil {
		t.Fatal("expected error for SHA256SUMS with no client entries")
	}
	// Invalid hex in SHA256SUMS fails.
	badHex := t.TempDir()
	if err := os.WriteFile(filepath.Join(badHex, "SHA256SUMS"), []byte("not-a-sha256  tunn-linux-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadClientSet("", badHex); err == nil {
		t.Fatal("expected error for invalid sha256 in SHA256SUMS")
	}
}

func TestDownloadBaseURLValidation(t *testing.T) {
	t.Parallel()
	bad := []string{
		"ftp://example.com/releases",
		"https://",
		"https://user:pass@example.com/releases",
		"https://example.com/releases?foo=bar",
		"https://example.com/releases#frag",
		"https://example.com/releases\nrm -rf /",
		"https://example.com/releases with space",
	}
	for _, u := range bad {
		if _, err := New(Config{
			RoomsDir:        t.TempDir(),
			HostKeyPath:     filepath.Join(t.TempDir(), "host_ed25519"),
			Public:          "tunn.sh",
			DownloadBaseURL: u,
		}); err == nil {
			t.Errorf("New accepted invalid DownloadBaseURL %q", u)
		}
	}
	// Trailing slash is trimmed.
	s, err := New(Config{
		RoomsDir:        t.TempDir(),
		HostKeyPath:     filepath.Join(t.TempDir(), "host_ed25519"),
		Public:          "tunn.sh",
		DownloadBaseURL: "https://example.com/dl/",
	})
	if err != nil {
		t.Fatalf("New rejected valid DownloadBaseURL: %v", err)
	}
	if s.DownloadBaseURL != "https://example.com/dl" {
		t.Errorf("DownloadBaseURL = %q, want trimmed %q", s.DownloadBaseURL, "https://example.com/dl")
	}
}
