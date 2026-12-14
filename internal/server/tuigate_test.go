package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

// mintSigner returns an ed25519 ssh signer and its authorized-keys line.
func mintSigner(t *testing.T) (gossh.Signer, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return signer, store.KeyString(pk)
}

// openTUIShell dials the front door as signer and opens a shell (no pty),
// returning stdout, stderr and the exit code.
func openTUIShell(t *testing.T, addr string, signer gossh.Signer) (string, string, int) {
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
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := sess.Wait(); err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

// openTUIShellWithPTY dials the front door as signer, requests a PTY, and opens
// a shell, returning stdout, stderr and the exit code.
func openTUIShellWithPTY(t *testing.T, addr string, signer gossh.Signer) (string, string, int) {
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
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := sess.Wait(); err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

// Only an ssh device (kind "ssh", including a key that is also a node) may open
// the room TUI. Paired apps (kind "app") are access-only and node-only keys may
// not open the TUI either.
func TestTUIEntryGate(t *testing.T) {
	t.Parallel()
	s, err := New(Config{HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.SSH.Close() })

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
		out, stderr, code := openTUIShell(t, ln.Addr().String(), c.signer)
		if c.open && (code != 0 || !strings.Contains(out, "tunn.sh")) {
			t.Errorf("%s TUI = %d, %q, stderr %q; want the TUI", c.name, code, out, stderr)
		}
		if !c.open && (code != 1 || out != "" || !strings.Contains(stderr, c.wantStderr)) {
			t.Errorf("%s TUI = %d, %q, stderr %q; want exit 1 containing %q", c.name, code, out, stderr, c.wantStderr)
		}
	}

	// Paired app is also refused when requesting a PTY (interactive TUI).
	out, stderr, code := openTUIShellWithPTY(t, ln.Addr().String(), appSigner)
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
	s, err := New(Config{HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh"})
	if err != nil {
		t.Fatal(err)
	}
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
