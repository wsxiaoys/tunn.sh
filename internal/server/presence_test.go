package server

import (
	"bytes"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	gossh "golang.org/x/crypto/ssh"
)

// `info` surfaces the lease region for a node held on another edge, exactly
// as it does for one on the caller's own edge; a node whose edge reports no
// region renders without one.
func TestCrossEdgeInfoShowsRegion(t *testing.T) {
	mr := miniredis.RunT(t)
	a := newRedisServerIn(t, mr, freeEdgeAddr(t), "sjc")
	b := newRedisServerIn(t, mr, freeEdgeAddr(t), "")
	waitFor(t, "both edges subscribed", func() bool { return mr.PubSubNumSub("tunn:events")["tunn:events"] == 2 })

	admin, gpu, mac := testKey(t), testKey(t), testKey(t)
	room, err := a.Mesh.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"gpu": gpu, "mac": mac} {
		if _, err := a.Mesh.AddNode(room.ID, key, name); err != nil {
			t.Fatal(err)
		}
	}
	connectFakeNode(t, a, gpu) // held by a, in sjc
	connectFakeNode(t, b, mac) // held by b, no region
	for _, s := range []*Server{a, b} {
		waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })
	}
	me, _, _ := b.Mesh.Store.Lookup(admin)
	for name, s := range map[string]*Server{"A": a, "B": b} {
		var out bytes.Buffer
		s.writeInfo(&out, me.Room, me, s.Mesh.Online(room.ID))
		want := "room " + room.ID + " · you are " + me.Name() + " (2/2 online)\n\n" +
			"gpu   linux/amd64   sjc · up <1m      ssh gpu.tunn\n\n" +
			"mac   linux/amd64   up <1m            ssh mac.tunn\n"
		if out.String() != want {
			t.Errorf("info on %s:\n%s\nwant:\n%s", name, out.String(), want)
		}
	}
}

func startSSHTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s, err := New(Config{HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.Close() })
	return s, ln.Addr().String()
}

func dialSSHTest(t *testing.T, addr string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Unknown SSH public keys may authenticate (for onboarding or command denial),
// but must not be recorded in Mesh's SSHSeen presence table.
func TestSSHSeenIgnoresUnknownKeys(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	unknownSigner, unknownKey := mintSigner(t)
	c := dialSSHTest(t, addr, unknownSigner)

	// Run a session (non-PTY shell prints help and exits 0) while connected.
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	sess.Stdout, sess.Stderr = io.Discard, io.Discard
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	if err := sess.Wait(); err != nil {
		t.Fatal(err)
	}
	_ = sess.Close()

	if on, last := s.Mesh.SSHSeen(unknownKey); on || !last.IsZero() {
		t.Fatalf("while connected: SSHSeen(unknown) = (%v, %v), want (false, zero)", on, last)
	}

	_ = c.Close()

	// Verify after disconnect as well.
	if on, last := s.Mesh.SSHSeen(unknownKey); on || !last.IsZero() {
		t.Fatalf("after disconnect: SSHSeen(unknown) = (%v, %v), want (false, zero)", on, last)
	}
}

// A known room member is marked connected while its SSH connection is open and
// retains a non-zero last-seen timestamp after disconnecting.
func TestSSHSeenTracksKnownMember(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	memberSigner, memberKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(memberKey); err != nil {
		t.Fatal(err)
	}

	c := dialSSHTest(t, addr, memberSigner)
	waitFor(t, "known member connected", func() bool {
		on, last := s.Mesh.SSHSeen(memberKey)
		return on && !last.IsZero()
	})

	_ = c.Close()
	waitFor(t, "known member disconnected with last-seen", func() bool {
		on, last := s.Mesh.SSHSeen(memberKey)
		return !on && !last.IsZero()
	})
}

// A brand-new key that creates a room via PTY shell (`ssh tunn.sh`) is tracked
// as connected during its initial TUI session and records last-seen on exit.
func TestSSHSeenTracksNewRoomCreator(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	newSigner, newKey := mintSigner(t)
	c := dialSSHTest(t, addr, newSigner)
	defer c.Close()

	// Before opening the PTY shell, the unknown key has not created a room yet.
	if on, last := s.Mesh.SSHSeen(newKey); on || !last.IsZero() {
		t.Fatalf("before PTY shell: SSHSeen(newKey) = (%v, %v), want (false, zero)", on, last)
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
		t.Fatalf("expected room to be created for newKey: ok=%v err=%v", ok, err)
	}

	// Quit the TUI cleanly and close the session/connection.
	_, _ = stdin.Write([]byte("q"))
	_ = stdin.Close()
	_ = sess.Close()
	_ = c.Close()

	waitFor(t, "new room creator disconnected with last-seen", func() bool {
		on, last := s.Mesh.SSHSeen(newKey)
		return !on && !last.IsZero()
	})
}

// spoofSigner advertises pub as its public key (so unauthenticated publickey
// query probes succeed) but signs with wrongSigner (so signature verification
// fails on the server).
type spoofSigner struct {
	pub         gossh.PublicKey
	wrongSigner gossh.Signer
}

func (s spoofSigner) PublicKey() gossh.PublicKey { return s.pub }
func (s spoofSigner) Sign(rand io.Reader, data []byte) (*gossh.Signature, error) {
	return s.wrongSigner.Sign(rand, data)
}

// An unauthenticated publickey probe (or failed signature verification) for a
// known room member's public key must not record presence or last-seen.
func TestSSHSeenIgnoresUnverifiedPublicKeyProbe(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	memberSigner, memberKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(memberKey); err != nil {
		t.Fatal(err)
	}
	wrongSigner, _ := mintSigner(t)

	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User: "tunn",
		Auth: []gossh.AuthMethod{gossh.PublicKeys(spoofSigner{
			pub:         memberSigner.PublicKey(),
			wrongSigner: wrongSigner,
		})},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err == nil {
		_ = c.Close()
		t.Fatal("expected SSH dial with spoofed signature to fail")
	}

	if on, last := s.Mesh.SSHSeen(memberKey); on || !last.IsZero() {
		t.Fatalf("after unverified probe: SSHSeen(member) = (%v, %v), want (false, zero)", on, last)
	}
}
