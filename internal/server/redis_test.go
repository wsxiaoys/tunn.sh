package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

func testKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return store.KeyString(pk)
}

// Two servers on one Redis (TUNN_REDIS_URL) share their rooms: a room created
// on A resolves on B, and a member added on B is visible on A (PLAN-M9 M9.2).
func TestTwoServersShareRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	newServer := func() *Server {
		s, err := New(Config{RedisURL: "redis://" + mr.Addr(), HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh"})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := newServer(), newServer()

	admin := testKey(t)
	room, err := a.Mesh.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if r, m, ok := b.Mesh.Store.Lookup(admin); !ok || r.ID != room.ID || !m.Admin {
		t.Fatalf("B lookup: %v %+v %+v", ok, r, m)
	}
	box := testKey(t)
	if _, err := b.Mesh.Store.AddMember(room.ID, box, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if r, m, ok := a.Mesh.Store.Lookup(box); !ok || r.ID != room.ID || m.Name != "gpu" {
		t.Fatalf("A lookup: %v %+v", ok, m)
	}
}

// RoomsDir and RedisURL are two sources for the rooms: refuse rather than
// pick one silently.
func TestRoomsAndRedisRejected(t *testing.T) {
	_, err := New(Config{RoomsDir: t.TempDir(), RedisURL: "redis://127.0.0.1:1", Public: "tunn.sh"})
	if err == nil || !strings.Contains(err.Error(), "RedisURL") {
		t.Fatalf("RoomsDir + RedisURL: err = %v; want an error naming the conflict", err)
	}
}
