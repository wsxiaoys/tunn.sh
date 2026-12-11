package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// deviceServer is a real server on a loopback SSH listener, with room
// (created by a device), node gpu (connected through a fake tunnel that echoes every
// ssh stream) and a paired device whose ssh signer is device.
type deviceServer struct {
	s      *Server
	addr   string
	room   string
	device gossh.Signer
}

func newDeviceServer(t *testing.T) *deviceServer {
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
	t.Cleanup(func() { _ = s.SSH.Close() })

	room, err := s.Mesh.Store.CreateRoom(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	gpu := testKey(t)
	if _, err := s.Mesh.AddMember(room.ID, gpu, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	echoNode(connectFakeNode(t, s, gpu))
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	d := &deviceServer{s: s, addr: ln.Addr().String(), room: room.ID, device: signer}
	d.pair(t)
	return d
}

// pair (re)adds the device to the room, as an approved QR/link claim does.
func (d *deviceServer) pair(t *testing.T) {
	t.Helper()
	mem, err := d.s.Mesh.AddDevice(d.room, string(gossh.MarshalAuthorizedKey(d.device.PublicKey())), "app-ios")
	if err != nil {
		t.Fatal(err)
	}
	if mem.Kind != store.KindApp || mem.Node {
		t.Fatalf("paired member = %+v; want a device", mem)
	}
}

// echoNode serves a fake node's tunnel: every ssh stream is echoed back.
func echoNode(sess *yamux.Session) {
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				if h, err := proto.ReadStreamHeader(st); err != nil || h.Kind != proto.StreamSSH {
					return
				}
				_, _ = io.Copy(st, st)
			}()
		}
	}()
}

func (d *deviceServer) client(t *testing.T) *gossh.Client {
	t.Helper()
	c, err := gossh.Dial("tcp", d.addr, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(d.device)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// run runs cmd ("" = a shell) as the device and returns stdout, stderr and the
// exit code.
func (d *deviceServer) run(t *testing.T, c *gossh.Client, cmd string) (string, string, int) {
	t.Helper()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	if cmd == "" {
		err = sess.Shell()
		if err == nil {
			err = sess.Wait()
		}
	} else {
		err = sess.Run(cmd)
	}
	code := 0
	if err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("%q: %v", cmd, err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

// A paired app is access-only: it may use the client surface of the SSH front
// door — discovery, dial, and push commands — but not the room TUI or the node
// and onboarding commands.
func TestDeviceCommands(t *testing.T) {
	t.Parallel()
	d := newDeviceServer(t)
	c := d.client(t)

	out, stderr, code := d.run(t, c, "info --json")
	if code != 0 {
		t.Fatalf("info --json = %d, stderr %q", code, stderr)
	}
	var info infoOutput
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &info); err != nil {
		t.Fatalf("info --json not JSON: %v\n%s", err, out)
	}
	if info.Room != d.room || len(info.Nodes) != 1 || info.Nodes[0].Name != "gpu" || !info.Nodes[0].Online {
		t.Fatalf("info --json = %+v", info)
	}
	if out, stderr, code := d.run(t, c, "resolve gpu"); code != 0 || !strings.Contains(out, `"gpu"`) {
		t.Fatalf("resolve gpu = %d, %q, stderr %q", code, out, stderr)
	}
	if out, _, code := d.run(t, c, "help"); code != 0 || !strings.Contains(out, "tunn.sh") {
		t.Fatalf("help = %d, %q", code, out)
	}
	// punch, relay and diag reach their handler: a node without that stream
	// kind is refused by the handler (exit 1), not by the app gate, and a
	// usage error is the handler's own exit 2.
	for _, cmd := range []string{"punch gpu", "relay gpu", "diag gpu"} {
		if _, stderr, _ := d.run(t, c, cmd); strings.Contains(stderr, "this key is a paired app") {
			t.Errorf("%s refused at the app gate: %q", cmd, stderr)
		}
	}
	if _, stderr, code := d.run(t, c, "punch"); code != 2 || strings.Contains(stderr, "this key is a paired app") {
		t.Errorf("punch with no args = %d, %q; want the handler's usage error", code, stderr)
	}
	// signal reads requests until EOF: closing stdin ends it with 0.
	if _, stderr, code := d.run(t, c, "signal"); code != 0 {
		t.Errorf("signal = %d, %q", code, stderr)
	}

	// A paired app may not open the room TUI (empty args / shell).
	if out, stderr, code := d.run(t, c, ""); code != 1 || out != "" || !strings.Contains(stderr, "access-only") || !strings.Contains(stderr, "cannot open the room TUI") {
		t.Errorf("app TUI = %d, %q, stderr %q; want exit 1 with access-only TUI refusal", code, out, stderr)
	}
	for _, cmd := range []string{"connect", "download linux/amd64", "install", "skill", "sync linux/amd64"} {
		out, stderr, code := d.run(t, c, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, "this key is a paired app (app-ios); it may not run") || strings.Contains(stderr, "open the TUI") {
			t.Errorf("%q = %d, stdout %q, stderr %q; want refused without mentioning TUI access", cmd, code, out, stderr)
		}
	}
}

// directTCPIP opens an ssh -J channel to name and checks a round trip.
func directTCPIP(t *testing.T, c *gossh.Client, name string) net.Conn {
	t.Helper()
	conn, err := c.Dial("tcp", name+":22")
	if err != nil {
		t.Fatalf("direct-tcpip %s: %v", name, err)
	}
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping\n" {
		t.Fatalf("echo through direct-tcpip: %q, %v", buf, err)
	}
	return conn
}

// ended reports whether conn's channel is closed within the bound.
func ended(conn net.Conn) bool {
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := io.ReadAll(conn)
	return err == nil // EOF: the edge closed the channel
}

// A paired device reaches its room's nodes over ssh -J (direct-tcpip), and a
// live session ends at once when the device is revoked or the room closes.
func TestDeviceDirectTCPIP(t *testing.T) {
	t.Parallel()
	d := newDeviceServer(t)
	c := d.client(t)

	if _, err := c.Dial("tcp", "nope:22"); err == nil {
		t.Fatal("direct-tcpip to an unknown node opened")
	}

	conn := directTCPIP(t, c, "gpu")
	// A room change that still admits the device leaves its session alone.
	if _, err := d.s.Mesh.SetNote(d.room, "gpu", "a note"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("more\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "more\n" {
		t.Fatalf("a device's session did not survive an unrelated room change: %q, %v", buf, err)
	}
	if err := d.s.Mesh.RemoveMember(d.room, "app-ios"); err != nil {
		t.Fatal(err)
	}
	if !ended(conn) {
		t.Fatal("a revoked device's direct-tcpip session outlived the revocation")
	}
	if _, err := c.Dial("tcp", "gpu:22"); err == nil {
		t.Fatal("a revoked device opened direct-tcpip")
	}

	d.pair(t)
	conn = directTCPIP(t, c, "gpu")
	if err := d.s.Mesh.CloseRoom(d.room); err != nil {
		t.Fatal(err)
	}
	if !ended(conn) {
		t.Fatal("a device's direct-tcpip session outlived the room")
	}
}
