package server

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
)

// The one switch (TUNN_REDIS_URL) wires the shared room store, live mesh, and
// pairing to Redis across edges.
func TestTwoServersShareLiveMesh(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	newSrv := func() *Server {
		s := newRedisServer(t, mr, "")
		if !strings.HasPrefix(s.Live, "redis (edge ") {
			t.Fatalf("Live = %q; want redis", s.Live)
		}
		return s
	}
	a, b := newSrv(), newSrv()
	if a.Live == b.Live {
		t.Fatalf("two edges share an id: %q", a.Live)
	}
	waitForTimeout(t, "both edges subscribed", 10*time.Second, func() bool {
		return a.Mesh.Generation() > 0 && b.Mesh.Generation() > 0 &&
			mr.PubSubNumSub("tunn:events")["tunn:events"] == 2
	})

	admin := testKey(t)
	room := mustCreateRoom(t, a, admin)
	if res, ok, _ := b.Mesh.Store.Lookup(admin); !ok || res.Room.ID != room.ID || !res.IsDevice() {
		t.Fatalf("B lookup admin: %v %+v", ok, res)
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
		d, err := a.Mesh.EnrollDevice(room.ID, c.Key, c.Label)
		return d.Name, err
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
	if res, ok, _ := b.Mesh.Store.Lookup(browser); !ok || res.Room.ID != room.ID || res.Name() == "" {
		t.Fatalf("B lookup browser: %v %+v", ok, res)
	}
}

// TestInterEdgeTwoServers verifies the real inter-edge transport: lease
// advertising, pooled session reuse, and cross-edge splice.
func TestInterEdgeTwoServers(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	addrA, addrB := freeEdgeAddr(t), freeEdgeAddr(t)
	a, b := newRedisServer(t, mr, addrA), newRedisServer(t, mr, addrB)
	if a.InterEdge.Addr().String() != addrA || b.InterEdge.Addr().String() != addrB {
		t.Fatalf("bound %s, %s; want %s, %s", a.InterEdge.Addr(), b.InterEdge.Addr(), addrA, addrB)
	}

	admin, gpu := testKey(t), testKey(t)
	room := mustCreateRoom(t, a, admin)
	mustAddNode(t, a, room.ID, gpu, "gpu")
	connectFakeNode(t, a, gpu)
	lease := leaseIn(t, mr, gpu)
	edgeA, _ := lease["edge_id"].(string)
	if lease["edge_addr"] != addrA || edgeA == "" || !strings.Contains(a.Live, edgeA) {
		t.Fatalf("lease %v; want edge %s at exactly %s", lease, a.Live, addrA)
	}
	waitFor(t, "A's advertised address", func() bool { v, _ := mr.Get("tunn:edge:" + edgeA); return v == addrA })

	s1, err := b.Peers.Session(context.Background(), addrA)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Edge != edgeA {
		t.Fatalf("peer edge = %q; want A's %q", s1.Edge, edgeA)
	}
	if _, err := s1.Ping(); err != nil {
		t.Fatalf("ping A over inter-edge session: %v", err)
	}
	s2, err := b.Peers.Session(context.Background(), addrA)
	if err != nil {
		t.Fatal(err)
	}
	if s2 != s1 || a.InterEdge.Accepted() != 1 {
		t.Fatalf("second use: same=%v, accepted=%d; want pooled and 1", s2 == s1, a.InterEdge.Accepted())
	}

	tg, err := b.Mesh.Resolve(admin, mesh.TargetHost("gpu"))
	if err != nil {
		t.Fatalf("B resolves A's node: %v", err)
	}
	st, err := b.Mesh.Open(context.Background(), tg, proto.StreamSSH)
	if err != nil {
		t.Fatalf("B opens A's node: %v", err)
	}
	st.Close()
	if n := a.InterEdge.Streams(); n != 1 {
		t.Fatalf("A's listener served %d splices; want 1", n)
	}
}

func TestNoEdgeAddrNoListener(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	s := newRedisServer(t, mr, "")
	if s.InterEdge != nil || s.Peers != nil {
		t.Fatal("inter-edge listener or pool without --edge-addr")
	}
	admin, gpu := testKey(t), testKey(t)
	room := mustCreateRoom(t, s, admin)
	mustAddNode(t, s, room.ID, gpu, "gpu")
	connectFakeNode(t, s, gpu)
	lease := leaseIn(t, mr, gpu)
	if _, ok := lease["edge_addr"]; ok {
		t.Fatalf("lease %v advertises an address", lease)
	}
	for _, k := range mr.Keys() {
		if strings.HasPrefix(k, "tunn:edge:") && !strings.HasSuffix(k, ":nodes") {
			t.Fatalf("%s written without --edge-addr", k)
		}
	}
}

func TestInterEdgeAndRedisConfigValidation(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{"rooms_and_redis", Config{RoomsDir: t.TempDir(), RedisURL: "redis://127.0.0.1:1"}, "RedisURL"},
		{"wildcard_v4", Config{RedisURL: "redis://" + mr.Addr(), EdgeAddr: "0.0.0.0:7443"}, "wildcard"},
		{"wildcard_v6", Config{RedisURL: "redis://" + mr.Addr(), EdgeAddr: "[::]:7443"}, "wildcard"},
		{"wildcard_empty_host", Config{RedisURL: "redis://" + mr.Addr(), EdgeAddr: ":7443"}, "wildcard"},
		{"edge_addr_needs_redis", Config{RoomsDir: t.TempDir(), EdgeAddr: freeEdgeAddr(t)}, "TUNN_REDIS_URL"},
		{"edge_addr_auto_needs_redis", Config{RoomsDir: t.TempDir(), EdgeAddr: "auto"}, "TUNN_REDIS_URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.HostKeyPath = filepath.Join(t.TempDir(), "host_ed25519")
			cfg.Public = "tunn.sh"
			if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New(%s): err = %v; want error containing %q", tc.name, err, tc.want)
			}
		})
	}
}

func TestCrossEdgeInfoShowsRegion(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	a := newRedisServerIn(t, mr, freeEdgeAddr(t), "sjc")
	b := newRedisServerIn(t, mr, freeEdgeAddr(t), "")
	waitForTimeout(t, "both edges subscribed", 10*time.Second, func() bool {
		return a.Mesh.Generation() > 0 && b.Mesh.Generation() > 0 &&
			mr.PubSubNumSub("tunn:events")["tunn:events"] == 2
	})

	admin, gpu, mac := testKey(t), testKey(t), testKey(t)
	room := mustCreateRoom(t, a, admin)
	mustAddNode(t, a, room.ID, gpu, "gpu")
	mustAddNode(t, a, room.ID, mac, "mac")
	connectFakeNode(t, a, gpu)
	connectFakeNode(t, b, mac)
	for _, s := range []*Server{a, b} {
		waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })
	}
	me, _, _ := b.Mesh.Store.Lookup(admin)
	want := "room " + room.ID + " · you are " + me.Name() + " (2/2 online)\n\n" +
		"gpu   linux/amd64   sjc · up <1m      ssh gpu.tunn\n\n" +
		"mac   linux/amd64   up <1m            ssh mac.tunn\n"
	for name, s := range map[string]*Server{"A": a, "B": b} {
		var out bytes.Buffer
		s.writeInfo(&out, me.Room, me, s.Mesh.Online(room.ID))
		if out.String() != want {
			t.Errorf("info on %s:\n%s\nwant:\n%s", name, out.String(), want)
		}
	}
}

func TestSSHSeenPresence(t *testing.T) {
	t.Parallel()

	t.Run("ignores_unknown_keys", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		unknownSigner, unknownKey := mintSigner(t)
		c := dialSSH(t, addr, unknownSigner)
		if _, _, code := runSSH(t, c, ""); code != 0 {
			t.Fatalf("unknown non-PTY shell exit = %d, want 0", code)
		}
		if on, last := s.Mesh.SSHSeen(unknownKey); on || !last.IsZero() {
			t.Fatalf("while connected: SSHSeen = (%v, %v), want (false, zero)", on, last)
		}
		_ = c.Close()
		if on, last := s.Mesh.SSHSeen(unknownKey); on || !last.IsZero() {
			t.Fatalf("after disconnect: SSHSeen = (%v, %v), want (false, zero)", on, last)
		}
	})

	t.Run("tracks_known_member", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		memberSigner, memberKey := mintSigner(t)
		mustCreateRoom(t, s, memberKey)

		c := dialSSH(t, addr, memberSigner)
		waitFor(t, "known member connected", func() bool {
			on, last := s.Mesh.SSHSeen(memberKey)
			return on && !last.IsZero()
		})
		_ = c.Close()
		waitFor(t, "known member disconnected with last-seen", func() bool {
			on, last := s.Mesh.SSHSeen(memberKey)
			return !on && !last.IsZero()
		})
	})

	t.Run("tracks_new_room_creator", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		newSigner, newKey := mintSigner(t)
		c := dialSSH(t, addr, newSigner)

		if on, last := s.Mesh.SSHSeen(newKey); on || !last.IsZero() {
			t.Fatalf("before PTY shell: SSHSeen = (%v, %v), want (false, zero)", on, last)
		}
		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			t.Fatal(err)
		}
		stdin, err := sess.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		sess.Stdout, sess.Stderr = io.Discard, io.Discard
		if err := sess.Shell(); err != nil {
			t.Fatal(err)
		}

		waitFor(t, "new room creator connected during TUI", func() bool {
			on, last := s.Mesh.SSHSeen(newKey)
			return on && !last.IsZero()
		})
		if _, ok, err := s.Mesh.Store.Lookup(newKey); err != nil || !ok {
			t.Fatalf("expected room created: ok=%v err=%v", ok, err)
		}
		_, _ = stdin.Write([]byte("q"))
		_ = stdin.Close()
		_ = sess.Close()
		_ = c.Close()

		waitFor(t, "new room creator disconnected with last-seen", func() bool {
			on, last := s.Mesh.SSHSeen(newKey)
			return !on && !last.IsZero()
		})
	})

	t.Run("ignores_unverified_publickey_probe", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		memberSigner, memberKey := mintSigner(t)
		mustCreateRoom(t, s, memberKey)
		wrongSigner, _ := mintSigner(t)

		c, err := gossh.Dial("tcp", addr, sshClientConfig(badAuthSigner{
			pub:         memberSigner.PublicKey(),
			wrongSigner: wrongSigner,
		}))
		if err == nil {
			_ = c.Close()
			t.Fatal("expected SSH dial with spoofed signature to fail")
		}
		if on, last := s.Mesh.SSHSeen(memberKey); on || !last.IsZero() {
			t.Fatalf("after unverified probe: SSHSeen = (%v, %v), want (false, zero)", on, last)
		}
	})
}
