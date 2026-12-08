package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// A device — an ssh key added from the TUI (kind "ssh"), a paired app (kind
// "app"), or a key that is both a device and a node — may open the TUI, the
// room's manage surface. A node-only key may not.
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
	if _, err := s.Mesh.AddMember(room.ID, bothKey, "laptop", store.Access{Kind: store.KindSSH, Node: true}); err != nil {
		t.Fatal(err)
	}
	appSigner, appKey := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, appKey, "app"); err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddMember(room.ID, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name   string
		signer gossh.Signer
		open   bool
	}{
		{"ssh device", sshSigner, true},
		{"app device", appSigner, true},
		{"ssh device that is also a node", bothSigner, true},
		{"node-only key", nodeSigner, false},
	} {
		out, stderr, code := openTUIShell(t, ln.Addr().String(), c.signer)
		if c.open && (code != 0 || !strings.Contains(out, "tunn.sh")) {
			t.Errorf("%s TUI = %d, %q, stderr %q; want the TUI", c.name, code, out, stderr)
		}
		if !c.open && (code == 0 || !strings.Contains(stderr, "not a device")) {
			t.Errorf("%s TUI = %d, %q, stderr %q; want refused", c.name, code, out, stderr)
		}
	}
}
