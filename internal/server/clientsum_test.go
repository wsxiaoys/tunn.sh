package server

import (
	"os"
	"path/filepath"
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
}
