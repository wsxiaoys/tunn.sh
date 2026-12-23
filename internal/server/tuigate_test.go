package server

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// Any device key (whether added explicitly, enrolled via pairing, or also a
// node) may open the room TUI; node-only keys may not.
func TestTUIEntryGate(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	bothSigner, bothKey := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, bothKey, "laptop"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, bothKey, "laptop"); err != nil {
		t.Fatal(err)
	}
	enrolledSigner, enrolledKey := mintSigner(t)
	if _, err := s.Mesh.EnrollDevice(room.ID, enrolledKey, "iphone"); err != nil {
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
		{"creator device", sshSigner, true, ""},
		{"enrolled device", enrolledSigner, true, ""},
		{"device that is also a node", bothSigner, true, ""},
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

	// Node-only key is also refused when requesting a PTY (interactive TUI).
	out, stderr, code := openTUIShellWithPTY(t, addr, nodeSigner)
	if code != 1 || out != "" || !strings.Contains(stderr, "not a device") {
		t.Errorf("node-only PTY TUI = %d, %q, stderr %q; want exit 1 with node-only refusal", code, out, stderr)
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

// Direct shell() call rejects node-only keys with exit 1 and accepts enrolled
// devices.
func TestShellGateDirectly(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{})
	_, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	enrolledSigner, enrolledKey := mintSigner(t)
	if _, err := s.Mesh.EnrollDevice(room.ID, enrolledKey, "iphone"); err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}

	// Enrolled device passes shell() (non-PTY prints help and exits 0).
	sess := &shellTestSession{pk: enrolledSigner.PublicKey()}
	s.shell(sess)
	if sess.code != 0 || !strings.Contains(sess.out.String(), "tunn.sh") {
		t.Errorf("shell(enrolled device) = code %d, out %q, err %q; want exit 0 with help", sess.code, sess.out.String(), sess.err.String())
	}

	// Node-only key is rejected (both non-PTY and PTY).
	for _, isPty := range []bool{false, true} {
		sess := &shellTestSession{pk: nodeSigner.PublicKey(), pty: isPty}
		s.shell(sess)
		if sess.code != 1 || sess.out.Len() != 0 || !strings.Contains(sess.err.String(), "not a device") {
			t.Errorf("shell(node-only, pty=%v) = code %d, out %q, err %q; want exit 1 with node-only refusal", isPty, sess.code, sess.out.String(), sess.err.String())
		}
	}
}
