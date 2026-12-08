package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/pair"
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
// on A resolves on B, and a member added on B is visible on A.
func TestTwoServersShareRedis(t *testing.T) {
	t.Parallel()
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
	if r, m, ok, _ := b.Mesh.Store.Lookup(admin); !ok || r.ID != room.ID || m.Kind == "" {
		t.Fatalf("B lookup: %v %+v %+v", ok, r, m)
	}
	box := testKey(t)
	if _, err := b.Mesh.Store.AddMember(room.ID, box, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if r, m, ok, _ := a.Mesh.Store.Lookup(box); !ok || r.ID != room.ID || m.Name != "gpu" {
		t.Fatalf("A lookup: %v %+v", ok, m)
	}
}

// The one switch wires the live mesh and pairing to Redis too, not just the
// store: a browser pairing link minted on A is claimed
// through B and approved on A, and the approval's room change reaches B's
// change feed. With either still in-process, B would not know the link and
// would never see A's change.
func TestTwoServersShareLiveMesh(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	newServer := func() *Server {
		s, err := New(Config{RedisURL: "redis://" + mr.Addr(), HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(s.Live, "redis (edge ") {
			t.Fatalf("Live = %q; want redis", s.Live)
		}
		return s
	}
	a, b := newServer(), newServer()
	if a.Live == b.Live {
		t.Fatalf("two edges share an id: %q", a.Live)
	}
	waitFor(t, "both edges subscribed", func() bool { return mr.PubSubNumSub("tunn:events")["tunn:events"] == 2 })

	room, err := a.Mesh.Store.CreateRoom(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	link := a.Pair.Create(room.ID, pair.KindDevice)
	defer link.Cancel()
	browser := testKey(t)
	type result struct {
		room, name string
		err        error
	}
	got := make(chan result, 1)
	go func() {
		r, n, err := b.Pair.Claim(t.Context(), link.Secret, pair.Claim{Kind: pair.KindDevice, Key: browser, Label: "chrome-macos"}, nil)
		got <- result{r, n, err}
	}()
	waitFor(t, "claim pending on A", func() bool { _, ok := link.Pending(); return ok })

	changed := b.Mesh.Watch()
	if err := link.Approve(func(c pair.Claim) (string, error) {
		m, err := a.Mesh.AddDevice(room.ID, c.Key, c.Label)
		return m.Name, err
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("B's change feed did not fire on A's room change")
	}
	select {
	case r := <-got:
		if r.err != nil || r.room != room.ID || r.name == "" {
			t.Fatalf("claim on B: %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("claim on B did not resolve")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// RoomsDir and RedisURL are two sources for the rooms: refuse rather than
// pick one silently.
func TestRoomsAndRedisRejected(t *testing.T) {
	t.Parallel()
	_, err := New(Config{RoomsDir: t.TempDir(), RedisURL: "redis://127.0.0.1:1", Public: "tunn.sh"})
	if err == nil || !strings.Contains(err.Error(), "RedisURL") {
		t.Fatalf("RoomsDir + RedisURL: err = %v; want an error naming the conflict", err)
	}
}
