package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
	"tunn.sh/internal/updatesig"
)

// writeSignedClient lays a tunn-<os>-<arch> binary plus its <binary>.sig sidecar
// produced by the offline release key, returning the signed sidecar.
func writeSignedClient(t *testing.T, dir, name string, body []byte, version uint64) updatesig.SigFile {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	sig, err := updatesig.Sign(priv, platformOf(name), hex.EncodeToString(sum[:]), version)
	if err != nil {
		t.Fatal(err)
	}
	b, err := sig.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".sig", b, 0o644); err != nil {
		t.Fatal(err)
	}
	return sig
}

// platformOf maps a release artifact name tunn-<os>-<arch> to its platform.
func platformOf(name string) string {
	p, _ := parseClientName(name)
	return p
}

// loadClientSet attaches a <binary>.sig sidecar; the version and signature are
// then surfaced to nodes/clients.
func TestLoadClientSetSidecar(t *testing.T) {
	dir := t.TempDir()
	sig := writeSignedClient(t, dir, "tunn-linux-amd64", []byte("client"), 20260101120000)

	cs, err := loadClientSet("", dir)
	if err != nil {
		t.Fatalf("loadClientSet: %v", err)
	}
	c, ok := cs.get("linux/amd64")
	if !ok {
		t.Fatal("linux/amd64 client not loaded")
	}
	if c.version() != sig.Version {
		t.Errorf("version = %d, want %d", c.version(), sig.Version)
	}
	if c.signature() != sig.Sig {
		t.Errorf("signature = %q, want %q", c.signature(), sig.Sig)
	}
	if c.sum() == "" {
		t.Error("client sum should still be computed")
	}
}

// A binary with no sidecar stays unsigned (dev/local): version 0, empty sig.
func TestLoadClientSetUnsigned(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tunn-linux-amd64"), []byte("client"), 0o755); err != nil {
		t.Fatal(err)
	}
	cs, err := loadClientSet("", dir)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := cs.get("linux/amd64")
	if c.version() != 0 || c.signature() != "" {
		t.Errorf("unsigned client = version %d sig %q, want 0/\"\"", c.version(), c.signature())
	}
}

// A sidecar that exists but cannot be parsed is a startup error, not a silently
// unsigned build.
func TestLoadClientSetBadSidecar(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tunn-linux-amd64")
	if err := os.WriteFile(path, []byte("client"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".sig", []byte("{ not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadClientSet("", dir); err == nil {
		t.Fatal("loadClientSet accepted a malformed sidecar")
	}
}

// The server exposes the sidecar through Mesh.ClientSig, and cmdSync includes it
// in its JSON reply alongside the build.
func TestSidecarSurfaced(t *testing.T) {
	dir := t.TempDir()
	sig := writeSignedClient(t, dir, "tunn-linux-amd64", []byte("client"), 7)

	cs, err := loadClientSet("", dir)
	if err != nil {
		t.Fatal(err)
	}

	// server.New wires Mesh.ClientSig from the clientSet.
	s, err := New(Config{
		RoomsDir:    t.TempDir(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
		ClientsDir:  dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	gotVer, gotSig, ok := s.Mesh.ClientSig("linux/amd64")
	if !ok || gotVer != sig.Version || gotSig != sig.Sig {
		t.Errorf("Mesh.ClientSig = %d/%q/%v, want %d/%q/true", gotVer, gotSig, ok, sig.Version, sig.Sig)
	}
	if _, _, ok := s.Mesh.ClientSig("linux/arm64"); ok {
		t.Error("Mesh.ClientSig reported a platform the server does not serve")
	}

	// cmdSync surfaces version + sig.
	st := mustStore(t)
	adminPK, adminKey := sessionKeyPair(t)
	if _, err := st.CreateRoom(adminKey); err != nil {
		t.Fatal(err)
	}
	sc := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh"), clients: cs}
	fake := &keyedSession{pk: adminPK}
	if code := sc.cmdSync(fake, []string{"linux/amd64"}); code != 0 {
		t.Fatalf("cmdSync = %d (stderr %q)", code, fake.err.String())
	}
	var got struct {
		Build   string `json:"build"`
		Version uint64 `json:"version"`
		Sig     string `json:"sig"`
	}
	if err := json.Unmarshal(fake.out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal %q: %v", fake.out.String(), err)
	}
	if got.Build == "" {
		t.Error("cmdSync build is empty")
	}
	if got.Version != sig.Version || got.Sig != sig.Sig {
		t.Errorf("cmdSync version/sig = %d/%q, want %d/%q", got.Version, got.Sig, sig.Version, sig.Sig)
	}
}

func mustStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	return st
}
