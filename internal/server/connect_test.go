package server

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

type connectHarness struct {
	t           *testing.T
	s           *Server
	addr        string
	room        store.Room
	adminSigner gossh.Signer
	adminKey    string
}

func newConnectHarness(t *testing.T) *connectHarness {
	t.Helper()
	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ClientPath:  clientBin,
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.SSH.Serve(ln) }()
	t.Cleanup(func() { _ = s.SSH.Close() })

	adminSigner := newTestSigner(t)
	adminKey := store.KeyString(adminSigner.PublicKey())
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	return &connectHarness{
		t:           t,
		s:           s,
		addr:        ln.Addr().String(),
		room:        room,
		adminSigner: adminSigner,
		adminKey:    adminKey,
	}
}

// An ssh device of a room may enroll itself as a node with `connect` and no
// invite code: stdout is the real bootstrapper and the room persists the key
// with Node=true and Kind=KindSSH.
func TestConnectSSHDeviceWithoutCode(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	c := dialSSH(t, h.addr, h.adminSigner)
	out, stderr, code := runSSH(t, c, "connect")
	if code != 0 {
		t.Fatalf("connect exit = %d, stderr %q, stdout:\n%s", code, stderr, out)
	}
	if !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("expected bootstrapper in stdout, got:\n%s", out)
	}
	if strings.Contains(out, "not authorized as a node") {
		t.Fatalf("unexpected denial in stdout:\n%s", out)
	}

	room, ok, err := h.s.Mesh.Store.Room(h.room.ID)
	if err != nil || !ok {
		t.Fatalf("Store.Room: ok=%v err=%v", ok, err)
	}
	var found *store.Member
	for i := range room.Members {
		if room.Members[i].Key == h.adminKey {
			found = &room.Members[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("admin key missing from room %s", h.room.ID)
	}
	if !found.Node || found.Kind != store.KindSSH {
		t.Fatalf("room member = %+v; want Node=true and Kind=%q", *found, store.KindSSH)
	}
}

// An unknown key running `connect` without a code is still refused with the
// denial script and stays in no room.
func TestConnectUnknownKeyWithoutCode(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	unknown := newTestSigner(t)
	unknownKey := store.KeyString(unknown.PublicKey())
	c := dialSSH(t, h.addr, unknown)
	out, _, code := runSSH(t, c, "connect")
	if code != 0 {
		t.Fatalf("connect exit = %d, stdout:\n%s", code, out)
	}
	if !strings.Contains(out, "not authorized as a node") {
		t.Fatalf("expected denial script, got:\n%s", out)
	}
	if strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("unknown key got bootstrapper:\n%s", out)
	}
	if _, _, ok, err := h.s.Mesh.Store.Lookup(unknownKey); err != nil || ok {
		t.Fatalf("unknown key Lookup = ok=%v err=%v; want not in any room", ok, err)
	}
}

// A paired app (KindApp) running `connect` is still refused at the door by
// refusedApp (exit 1).
func TestConnectPairedAppRefused(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	appSigner := newTestSigner(t)
	appKey := string(gossh.MarshalAuthorizedKey(appSigner.PublicKey()))
	if _, err := h.s.Mesh.AddDevice(h.room.ID, appKey, "app-ios"); err != nil {
		t.Fatal(err)
	}
	c := dialSSH(t, h.addr, appSigner)
	out, stderr, code := runSSH(t, c, "connect")
	if code != 1 || out != "" || !strings.Contains(stderr, `may not run "connect"`) {
		t.Fatalf("app connect = code %d, stdout %q, stderr %q; want exit 1 with refusedApp", code, out, stderr)
	}
}

// An ssh device that passes --code still goes down the cmdInvite path (explicit
// code wins and requires TUI approval) rather than auto-enrolling.
func TestConnectSSHDeviceWithCodeUsesInvite(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	type result struct {
		out    string
		stderr string
		code   int
	}
	done := make(chan result, 1)
	c := dialSSH(t, h.addr, h.adminSigner)
	go func() {
		out, stderr, code := runSSH(t, c, "connect --code "+link.Secret)
		done <- result{out: out, stderr: stderr, code: code}
	}()

	// Wait for the claim to land on the invite link, proving it reached cmdInvite
	// instead of being answered immediately by the no-code ssh-device branch.
	deadline := time.Now().Add(5 * time.Second)
	var claim pair.Claim
	for {
		var ok bool
		if claim, ok = link.Pending(); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("connect --code did not register a pending invite claim")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if claim.Key != h.adminKey {
		t.Fatalf("pending claim key = %q, want %q", claim.Key, h.adminKey)
	}

	// While waiting for approval, the device key must not have been enrolled yet.
	if _, mem, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || mem.Node {
		t.Fatalf("while invite pending, Lookup = (%+v, ok=%v, err=%v); want Node=false", mem, ok, err)
	}

	// Denying the invite refuses the join and leaves the device key non-node.
	link.Deny()
	res := <-done
	if res.code != 0 || !strings.Contains(res.out, "the invite was denied") {
		t.Fatalf("denied invite = code %d, stderr %q, stdout:\n%s", res.code, res.stderr, res.out)
	}
	if _, mem, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || mem.Node {
		t.Fatalf("after denied invite, Lookup = (%+v, ok=%v, err=%v); want Node=false", mem, ok, err)
	}
}
