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
	if _, err := d.s.Mesh.EnrollDevice(d.room, string(gossh.MarshalAuthorizedKey(d.device.PublicKey())), "app-ios"); err != nil {
		t.Fatal(err)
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

// An enrolled device has full device authority: discovery, dial, TUI, and node
// management commands all succeed.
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
	// diag reaches its handler: a usage error is the handler's own exit 2.
	if _, stderr, code := d.run(t, c, "diag"); code != 2 {
		t.Errorf("diag with no args = %d, %q; want the handler's usage error", code, stderr)
	}
	// signal reads requests until EOF: closing stdin ends it with 0.
	if _, stderr, code := d.run(t, c, "signal"); code != 0 {
		t.Errorf("signal = %d, %q", code, stderr)
	}
	// signal serves resolve/punch/relay for an enrolled device.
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

	// An enrolled device may open the room TUI (non-PTY empty args prints help, exit 0)
	// and administer nodes.
	if out, stderr, code := d.run(t, c, ""); code != 0 || !strings.Contains(out, "tunn.sh") {
		t.Errorf("enrolled device TUI = %d, %q, stderr %q; want exit 0 with help", code, out, stderr)
	}
	if out, stderr, code := d.run(t, c, "node edit gpu --note managed-by-enrolled"); code != 0 || stderr != "" || out != "updated gpu\n" {
		t.Errorf("enrolled device node edit = %d, %q, stderr %q; want exit 0", code, out, stderr)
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
