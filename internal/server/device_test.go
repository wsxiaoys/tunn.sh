package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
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
	s, addr := startSSHTestServer(t)

	room, err := s.Mesh.Store.CreateRoom(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	gpu := testKey(t)
	if _, err := s.Mesh.AddNode(room.ID, gpu, "gpu"); err != nil {
		t.Fatal(err)
	}
	echoNode(connectFakeNode(t, s, gpu))
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })

	signer, _ := mintSigner(t)
	d := &deviceServer{s: s, addr: addr, room: room.ID, device: signer}
	d.pair(t)
	return d
}

// pair (re)adds the device to the room, as an approved QR/link claim does.
func (d *deviceServer) pair(t *testing.T) {
	t.Helper()
	mem, err := d.s.Mesh.AddDevice(d.room, string(gossh.MarshalAuthorizedKey(d.device.PublicKey())), "app-ios", store.KindApp)
	if err != nil {
		t.Fatal(err)
	}
	if mem.Kind != store.KindApp {
		t.Fatalf("paired device = %+v; want KindApp", mem)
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
	return dialSSH(t, d.addr, d.device)
}

func (d *deviceServer) run(t *testing.T, c *gossh.Client, cmd string) (string, string, int) {
	t.Helper()
	return runSSH(t, c, cmd)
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
	if info.Room != d.room || len(info.Nodes) != 1 || info.Nodes[0].Name != "gpu" || info.Nodes[0].Status != nodeStatusOnline {
		t.Fatalf("info --json = %+v", info)
	}
	if out, _, code := d.run(t, c, "help"); code != 0 || !strings.Contains(out, "tunn.sh") {
		t.Fatalf("help = %d, %q", code, out)
	}
	// diag reaches its handler: a node without that stream kind is refused by
	// the handler (exit 1), not by the app gate, and a usage error is the
	// handler's own exit 2.
	if _, stderr, _ := d.run(t, c, "diag gpu"); strings.Contains(stderr, "this key is a paired app") {
		t.Errorf("diag gpu refused at the app gate: %q", stderr)
	}
	if _, stderr, code := d.run(t, c, "diag"); code != 2 || strings.Contains(stderr, "this key is a paired app") {
		t.Errorf("diag with no args = %d, %q; want the handler's usage error", code, stderr)
	}
	// signal reads requests until EOF: closing stdin ends it with 0.
	if _, stderr, code := d.run(t, c, "signal"); code != 0 {
		t.Errorf("signal = %d, %q", code, stderr)
	}
	// signal serves resolve/punch/relay for a paired app.
	{
		sess, err := c.NewSession()
		if err != nil {
			t.Fatalf("signal session: %v", err)
		}
		var reqBuf bytes.Buffer
		if err := proto.WriteSignalReq(&reqBuf, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			t.Fatal(err)
		}
		sess.Stdin = &reqBuf
		var outBuf, errBuf bytes.Buffer
		sess.Stdout, sess.Stderr = &outBuf, &errBuf
		if err := sess.Run("signal"); err != nil {
			t.Fatalf("signal resolve gpu: %v (stderr %q)", err, errBuf.String())
		}
		_ = sess.Close()
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(&outBuf, &resp); err != nil || !resp.OK || !strings.Contains(string(resp.Payload), `"gpu"`) {
			t.Fatalf("signal resolve gpu resp = %+v, err=%v", resp, err)
		}
	}

	// A paired app may not open the room TUI (empty args / shell).
	if out, stderr, code := d.run(t, c, ""); code != 1 || out != "" || !strings.Contains(stderr, "access-only") || !strings.Contains(stderr, "cannot open the room TUI") {
		t.Errorf("app TUI = %d, %q, stderr %q; want exit 1 with access-only TUI refusal", code, out, stderr)
	}
	for _, cmd := range []string{"connect", "download linux/amd64", "install", "sync linux/amd64"} {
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
	if _, err := d.s.Mesh.SetNodeNote(d.room, "gpu", "a note"); err != nil {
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
	if err := d.s.Mesh.RemoveDevice(d.room, "app-ios"); err != nil {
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
