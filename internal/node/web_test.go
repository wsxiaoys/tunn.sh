package node

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"bytes"
	"github.com/pkg/sftp"
	"os"
	"path/filepath"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/webnoise"
	"tunn.sh/internal/webproto"
)

// dialWeb opens a web stream (header + Noise IK) to srv as device key dev.
func dialWeb(t *testing.T, srv *innerServer, dev ed25519.PrivateKey) (*webnoise.Conn, net.Conn, error) {
	t.Helper()
	a, b := net.Pipe()
	go srv.serveStream(b)
	if err := proto.WriteStreamHeader(a, proto.StreamWeb); err != nil {
		t.Fatal(err)
	}
	kp, _ := webnoise.Keypair(dev)
	_ = a.SetDeadline(time.Now().Add(5 * time.Second))
	c, err := webnoise.Dial(a, kp, srv.noise.Public)
	_ = a.SetDeadline(time.Time{})
	if err != nil {
		a.Close()
		return nil, nil, err
	}
	t.Cleanup(func() { a.Close() })
	return c, a, nil
}

// readUntil collects data frames until want appears (or exit / timeout).
func readUntil(t *testing.T, c *webnoise.Conn, conn net.Conn, want string) (string, int, bool) {
	t.Helper()
	var out strings.Builder
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	defer conn.SetReadDeadline(time.Time{})
	for {
		typ, p, err := c.ReadFrame()
		if err != nil {
			t.Fatalf("read: %v (so far %q)", err, out.String())
		}
		switch typ {
		case webproto.FrameData:
			out.Write(p)
			if want != "" && strings.Contains(out.String(), want) {
				return out.String(), 0, false
			}
		case webproto.FrameExit:
			code, _ := webproto.DecodeExit(p)
			return out.String(), code, true
		}
	}
}

// waitPrompt waits for the shell's first output and a quiet moment: input
// typed before an interactive shell is ready may be discarded by it.
func waitPrompt(t *testing.T, c *webnoise.Conn, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, _, err := c.ReadFrame(); err != nil {
		t.Fatal(err)
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, _, err := c.ReadFrame(); err != nil {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
}

func TestWebTerminal(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	if _, _, err := dialWeb(t, srv, stranger); err == nil {
		t.Fatal("unauthorized device key completed the handshake")
	}

	c, conn, err := dialWeb(t, srv, dev)
	if err != nil {
		t.Fatal(err)
	}
	c.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 100, Rows: 30}))
	waitPrompt(t, c, conn)
	c.WriteFrame(webproto.FrameData, []byte("stty size; echo tu''nn-$((40+2))\n"))
	out, _, _ := readUntil(t, c, conn, "tunn-42")
	if !strings.Contains(out, "30 100") {
		t.Fatalf("size not applied: %q", out)
	}
	c.WriteFrame(webproto.FrameResize, webproto.EncodeSize(webproto.Size{Cols: 120, Rows: 40}))
	c.WriteFrame(webproto.FrameData, []byte("stty size\n"))
	readUntil(t, c, conn, "40 120")
	c.WriteFrame(webproto.FrameData, []byte("exit 3\n"))
	if _, code, exited := readUntil(t, c, conn, ""); !exited || code != 3 {
		t.Fatalf("exit = %d %v", code, exited)
	}

	// Revoking the key closes a live terminal.
	c, conn, err = dialWeb(t, srv, dev)
	if err != nil {
		t.Fatal(err)
	}
	c.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24}))
	waitPrompt(t, c, conn)
	c.WriteFrame(webproto.FrameData, []byte("echo up\n"))
	readUntil(t, c, conn, "up")
	srv.setKeys(nil)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := c.ReadFrame(); err != nil {
			break
		}
	}
}

func TestWebSFTP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	c, conn, err := dialWeb(t, srv, dev)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c.WriteFrame(webproto.FrameSFTP, nil)
	fs := &frameStream{nc: c}
	cl, err := sftp.NewClientPipe(fs, fs)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	// Relative paths start at home; a big file crosses many frames.
	data := bytes.Repeat([]byte("tunn"), 50_000)
	if err := cl.MkdirAll(".cache/tunn.sh/uploads"); err != nil {
		t.Fatal(err)
	}
	f, err := cl.OpenFile(".cache/tunn.sh/uploads/a.png", os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	f.Close()
	got, err := os.ReadFile(filepath.Join(home, ".cache/tunn.sh/uploads/a.png"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("saved %d bytes, %v", len(got), err)
	}
	if _, err := cl.OpenFile(".cache/tunn.sh/uploads/a.png", os.O_WRONLY|os.O_CREATE|os.O_EXCL); err == nil {
		t.Fatal("O_EXCL overwrote an existing file")
	}
	if p, err := cl.RealPath(".cache"); err != nil || p != filepath.Join(home, ".cache") {
		t.Fatalf("realpath = %q, %v", p, err)
	}

	// Revoking the key ends the session.
	srv.setKeys(nil)
	if _, err := cl.Stat("."); err == nil {
		t.Fatal("session outlived its key")
	}
}

func TestWebExec(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", t.TempDir())
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	c, conn, err := dialWeb(t, srv, dev)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c.WriteFrame(webproto.FrameExec, []byte("printf 'tunn-%s\\n' exec"))
	out, code, exited := readUntil(t, c, conn, "")
	if !strings.Contains(out, "tunn-exec") || !exited || code != 0 {
		t.Fatalf("out=%q code=%d exited=%v", out, code, exited)
	}

	// A failing command still answers with its exit code.
	c, conn, err = dialWeb(t, srv, dev)
	if err != nil {
		t.Fatal(err)
	}
	c.WriteFrame(webproto.FrameExec, []byte("exit 7"))
	if _, code, exited := readUntil(t, c, conn, ""); !exited || code != 7 {
		t.Fatalf("exit = %d %v", code, exited)
	}
}

func TestWebExecMux(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", t.TempDir())
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	c, conn, err := dialWeb(t, srv, dev)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c.WriteFrame(webproto.FrameExecMux, nil)

	// Two commands share the one stream, told apart by id.
	c.WriteFrame(webproto.FrameExecRun, webproto.EncodeExecRun(1, "printf one; sleep 0.1; printf done"))
	c.WriteFrame(webproto.FrameExecRun, webproto.EncodeExecRun(2, "printf two; exit 3"))

	out := map[uint32]string{}
	code := map[uint32]int{}
	exited := map[uint32]bool{}
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	for len(exited) < 2 {
		typ, p, err := c.ReadFrame()
		if err != nil {
			t.Fatalf("read: %v (out=%v)", err, out)
		}
		switch typ {
		case webproto.FrameExecData:
			id, b, err := webproto.DecodeExecData(p)
			if err != nil {
				t.Fatal(err)
			}
			out[id] += string(b)
		case webproto.FrameExecExit:
			id, c, err := webproto.DecodeExecExit(p)
			if err != nil {
				t.Fatal(err)
			}
			code[id], exited[id] = c, true
		}
	}
	if out[1] != "onedone" || code[1] != 0 || !exited[1] {
		t.Errorf("id 1: out=%q code=%d exited=%v", out[1], code[1], exited[1])
	}
	if out[2] != "two" || code[2] != 3 || !exited[2] {
		t.Errorf("id 2: out=%q code=%d exited=%v", out[2], code[2], exited[2])
	}

	// Cancel kills a running command's process group, so its exit comes now.
	c.WriteFrame(webproto.FrameExecRun, webproto.EncodeExecRun(7, "printf started; sleep 30"))
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	for {
		typ, p, err := c.ReadFrame()
		if err != nil {
			t.Fatalf("start read: %v", err)
		}
		if typ == webproto.FrameExecData {
			if id, _, _ := webproto.DecodeExecData(p); id == 7 {
				break
			}
		}
	}
	c.WriteFrame(webproto.FrameExecCancel, webproto.EncodeExecID(7))
	for {
		typ, p, err := c.ReadFrame()
		if err != nil {
			t.Fatalf("cancel read: %v", err)
		}
		if typ == webproto.FrameExecExit {
			if id, _, _ := webproto.DecodeExecExit(p); id == 7 {
				break
			}
		}
	}
}

func TestWebStats(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", t.TempDir())
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	c, conn, err := dialWeb(t, srv, dev)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24}))
	waitPrompt(t, c, conn)

	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	c.WriteFrame(webproto.FrameStats, nil)
	for {
		typ, p, err := c.ReadFrame()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if typ != webproto.FrameStats {
			continue
		}
		var s struct{ CPU, Mem, Disk int }
		if err := json.Unmarshal(p, &s); err != nil {
			t.Fatalf("stats not JSON: %q (%v)", p, err)
		}
		for _, v := range []int{s.CPU, s.Mem, s.Disk} {
			if v < -1 || v > 100 {
				t.Errorf("stats out of range: %q", p)
			}
		}
		return
	}
}
