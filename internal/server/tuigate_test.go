package server

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

// Only an ssh device (kind "ssh", including a key that is also a node) may open
// the room TUI. Paired apps (kind "app") are access-only and node-only keys may
// not open the TUI either.
func TestTUIEntryGate(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey) // the creator is an ssh device
	if err != nil {
		t.Fatal(err)
	}
	bothSigner, bothKey := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, bothKey, "laptop", store.KindSSH); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, bothKey, "laptop"); err != nil {
		t.Fatal(err)
	}
	appSigner, appKey := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, appKey, "app", store.KindApp); err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name       string
		signer     gossh.Signer
		open       bool
		wantStderr string
	}{
		{"ssh device", sshSigner, true, ""},
		{"app device", appSigner, false, "access-only"},
		{"ssh device that is also a node", bothSigner, true, ""},
		{"node-only key", nodeSigner, false, "not a device"},
	} {
		out, stderr, code := openTUIShell(t, addr, c.signer)
		if c.open && (code != 0 || !strings.Contains(out, "tunn.sh")) {
			t.Errorf("%s TUI = %d, %q, stderr %q; want the TUI", c.name, code, out, stderr)
		}
		if !c.open && (code != 1 || out != "" || !strings.Contains(stderr, c.wantStderr)) {
			t.Errorf("%s TUI = %d, %q, stderr %q; want exit 1 containing %q", c.name, code, out, stderr, c.wantStderr)
		}
	}

	// Paired app is also refused when requesting a PTY (interactive TUI).
	out, stderr, code := openTUIShellWithPTY(t, addr, appSigner)
	if code != 1 || out != "" || !strings.Contains(stderr, "access-only") || !strings.Contains(stderr, "cannot open the room TUI") {
		t.Errorf("app PTY TUI = %d, %q, stderr %q; want exit 1 with access-only refusal", code, out, stderr)
	}
}

type shellTestSession struct {
	ssh.Session
	pk   ssh.PublicKey
	pty  bool
	out  bytes.Buffer
	err  bytes.Buffer
	code int
}

func (s *shellTestSession) PublicKey() ssh.PublicKey                { return s.pk }
func (s *shellTestSession) Pty() (ssh.Pty, <-chan ssh.Window, bool) { return ssh.Pty{}, nil, s.pty }
func (s *shellTestSession) Write(p []byte) (int, error)             { return s.out.Write(p) }
func (s *shellTestSession) Stderr() io.ReadWriter                   { return &s.err }
func (s *shellTestSession) Exit(code int) error                     { s.code = code; return nil }

// Defense-in-depth: even if shell() is invoked directly without refusedApp,
// KindApp is rejected with exit 1 and a clear access-only message.
func TestShellRejectsKindAppDirectly(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{})
	_, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	appSigner, appKey := mintSigner(t)
	mem, err := s.Mesh.AddDevice(room.ID, appKey, "iphone", store.KindApp)
	if err != nil {
		t.Fatal(err)
	}

	// Direct shell() call with KindApp (both non-PTY and PTY).
	for _, isPty := range []bool{false, true} {
		sess := &shellTestSession{pk: appSigner.PublicKey(), pty: isPty}
		s.shell(sess)
		if sess.code != 1 || sess.out.Len() != 0 || !strings.Contains(sess.err.String(), "access-only") || !strings.Contains(sess.err.String(), "cannot open the room TUI") {
			t.Errorf("shell(KindApp, pty=%v) = code %d, out %q, err %q; want exit 1 with access-only refusal", isPty, sess.code, sess.out.String(), sess.err.String())
		}
	}

	// Direct refusedApp() call with empty args must refuse.
	sess := &shellTestSession{pk: appSigner.PublicKey()}
	if !refusedApp(sess, store.LookupResult{Room: room, Device: &mem}, nil) {
		t.Fatal("refusedApp(KindApp, nil) = false; want true")
	}
	if sess.code != 1 || !strings.Contains(sess.err.String(), "access-only") || !strings.Contains(sess.err.String(), "cannot open the room TUI") {
		t.Errorf("refusedApp(KindApp, nil) = code %d, err %q; want exit 1 with access-only refusal", sess.code, sess.err.String())
	}
}
