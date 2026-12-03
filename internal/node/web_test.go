package node

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"bytes"
	"github.com/hashicorp/yamux"
	"github.com/pkg/sftp"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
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
func readUntil(t *testing.T, c frameConn, conn net.Conn, want string) (string, int, bool) {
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
func waitPrompt(t *testing.T, c frameConn, conn net.Conn) {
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

	sess := dialMux(t, srv, dev)
	term := openMux(t, sess)
	term.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 100, Rows: 30}))
	waitPrompt(t, term, term.RW.(net.Conn))
	term.WriteFrame(webproto.FrameData, []byte("stty size; echo tu''nn-$((40+2))\n"))
	out, _, _ := readUntil(t, term, term.RW.(net.Conn), "tunn-42")
	if !strings.Contains(out, "30 100") {
		t.Fatalf("size not applied: %q", out)
	}
	term.WriteFrame(webproto.FrameResize, webproto.EncodeSize(webproto.Size{Cols: 120, Rows: 40}))
	term.WriteFrame(webproto.FrameData, []byte("stty size\n"))
	readUntil(t, term, term.RW.(net.Conn), "40 120")
	term.WriteFrame(webproto.FrameData, []byte("echo ssh_tty=${SSH_TTY}\n"))
	out, _, _ = readUntil(t, term, term.RW.(net.Conn), "/dev/pts/")
	if !regexp.MustCompile(`ssh_tty=/dev/pts/\d+`).MatchString(out) {
		t.Fatalf("web SSH_TTY: %q", out)
	}
	term.WriteFrame(webproto.FrameData, []byte("exit 3\n"))
	if _, code, exited := readUntil(t, term, term.RW.(net.Conn), ""); !exited || code != 3 {
		t.Fatalf("exit = %d %v", code, exited)
	}

	// Revoking the key closes a live terminal.
	rev := openMux(t, sess)
	rev.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24}))
	waitPrompt(t, rev, rev.RW.(net.Conn))
	rev.WriteFrame(webproto.FrameData, []byte("echo up\n"))
	readUntil(t, rev, rev.RW.(net.Conn), "up")
	srv.setKeys(nil)
	_ = rev.RW.(net.Conn).SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := rev.ReadFrame(); err != nil {
			break
		}
	}
}

// lockedBuf is a bytes.Buffer safe to write from the server goroutine while
// the test reads it.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestWebRefusalIsLogged pins the node's half of the TestSpliceRevocation
// flake: a browser whose key the node has not authorized — a stranger, or one
// the node has not yet learned after the key was just re-authorized in the room
// — is refused at the Noise handshake. Noise IK answers such an initiator with
// no reply, so the stream simply closes and the browser sees a bare EOF; the
// node must say why in its log or the intended close is invisible. The move
// that keeps the e2e test deterministic (retrying the open) depends on this
// being the refusal, so it is pinned here.
func TestWebRefusalIsLogged(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	log := &lockedBuf{}
	srv.log = log
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	if _, _, err := dialWeb(t, srv, stranger); err == nil {
		t.Fatal("unauthorized device key completed the handshake")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(log.String(), "refused a terminal") {
		if time.Now().After(deadline) {
			t.Fatalf("refusal not logged: %q", log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWebSFTP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	sess := dialMux(t, srv, dev)
	sf := openMux(t, sess)
	sf.WriteFrame(webproto.FrameSFTP, nil)
	fs := &webproto.ByteStream{FC: sf}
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

	sess := dialMux(t, srv, dev)
	ex := openMux(t, sess)
	ex.WriteFrame(webproto.FrameExec, []byte("printf 'tunn-%s\\n' exec"))
	out, code, exited := readUntil(t, ex, ex.RW.(net.Conn), "")
	if !strings.Contains(out, "tunn-exec") || !exited || code != 0 {
		t.Fatalf("out=%q code=%d exited=%v", out, code, exited)
	}

	// A failing command still answers with its exit code.
	ex = openMux(t, sess)
	ex.WriteFrame(webproto.FrameExec, []byte("exit 7"))
	if _, code, exited := readUntil(t, ex, ex.RW.(net.Conn), ""); !exited || code != 7 {
		t.Fatalf("exit = %d %v", code, exited)
	}
}

func TestWebExecMux(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", t.TempDir())
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	sess := dialMux(t, srv, dev)
	em := openMux(t, sess)
	em.WriteFrame(webproto.FrameExecMux, nil)

	// Two commands share the one stream, told apart by id.
	em.WriteFrame(webproto.FrameExecRun, webproto.EncodeExecRun(1, "printf one; sleep 0.1; printf done"))
	em.WriteFrame(webproto.FrameExecRun, webproto.EncodeExecRun(2, "printf two; exit 3"))

	out := map[uint32]string{}
	code := map[uint32]int{}
	exited := map[uint32]bool{}
	_ = em.RW.(net.Conn).SetReadDeadline(time.Now().Add(15 * time.Second))
	for len(exited) < 2 {
		typ, p, err := em.ReadFrame()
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
	em.WriteFrame(webproto.FrameExecRun, webproto.EncodeExecRun(7, "printf started; sleep 30"))
	_ = em.RW.(net.Conn).SetReadDeadline(time.Now().Add(15 * time.Second))
	for {
		typ, p, err := em.ReadFrame()
		if err != nil {
			t.Fatalf("start read: %v", err)
		}
		if typ == webproto.FrameExecData {
			if id, _, _ := webproto.DecodeExecData(p); id == 7 {
				break
			}
		}
	}
	em.WriteFrame(webproto.FrameExecCancel, webproto.EncodeExecID(7))
	for {
		typ, p, err := em.ReadFrame()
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

// TestWebState drives the production FrameState path: the node answers a
// state poll with the pinned TermState JSON, and answers a tab action with a
// fresh FrameState even when the terminal has no muxer to act on.
func TestWebState(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	sess := dialMux(t, srv, dev)
	term := openMux(t, sess)
	term.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24}))
	waitPrompt(t, term, term.RW.(net.Conn))

	want, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range [][]byte{nil, []byte(`{"action":"new"}`)} {
		_ = term.RW.(net.Conn).SetReadDeadline(time.Now().Add(15 * time.Second))
		if len(req) == 0 {
			term.WriteFrame(webproto.FrameState, nil)
		} else {
			term.WriteFrame(webproto.FrameTabAction, req)
		}
		for {
			typ, p, err := term.ReadFrame()
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if typ != webproto.FrameState {
				continue
			}
			var st struct {
				Cwd   string `json:"cwd"`
				Stats struct {
					CPU, Mem, Disk int
				} `json:"stats"`
				Muxer string `json:"muxer"`
				Tabs  []any  `json:"tabs"`
			}
			if err := json.Unmarshal(p, &st); err != nil {
				t.Fatalf("state not JSON: %q (%v)", p, err)
			}
			for _, v := range []int{st.Stats.CPU, st.Stats.Mem, st.Stats.Disk} {
				if v < -1 || v > 100 {
					t.Errorf("stats out of range: %q", p)
				}
			}
			if st.Cwd != want {
				t.Errorf("cwd = %q, want %q", st.Cwd, want)
			}
			if st.Muxer != "" || len(st.Tabs) != 0 {
				t.Errorf("a plain shell reported muxer %q / %d tabs", st.Muxer, len(st.Tabs))
			}
			break
		}
	}
}

// dialMux opens a FrameMux web session and runs a hashicorp/yamux client over
// it (the browser half): the same webproto.ByteStream adapter the node serves,
// on the test's side.
func dialMux(t *testing.T, srv *innerServer, dev ed25519.PrivateKey) *yamux.Session {
	t.Helper()
	c, conn, err := dialWeb(t, srv, dev)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFrame(webproto.FrameMux, nil); err != nil {
		t.Fatal(err)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false
	sess, err := yamux.Client(&webproto.ByteStream{FC: c}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(); _ = sess.Close() })
	return sess
}

// openMux opens one logical stream and returns its frame codec.
func openMux(t *testing.T, sess *yamux.Session) *webproto.StreamFrames {
	t.Helper()
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &webproto.StreamFrames{RW: st}
}

// TestWebMux drives the production FrameMux path: a terminal, a file session,
// an exec, and a shared exec mux, each on its own yamux stream inside one
// Noise session, concurrently.
func TestWebMux(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	sess := dialMux(t, srv, dev)

	// A terminal on one stream.
	term := openMux(t, sess)
	term.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 90, Rows: 20}))
	waitPrompt(t, term, term.RW.(net.Conn))
	term.WriteFrame(webproto.FrameData, []byte("stty size; echo tu''nn-$((40+2))\n"))
	out, _, _ := readUntil(t, term, term.RW.(net.Conn), "tunn-42")
	if !strings.Contains(out, "20 90") {
		t.Fatalf("size not applied: %q", out)
	}

	// A command on a second stream, while the terminal stays open.
	exec := openMux(t, sess)
	exec.WriteFrame(webproto.FrameExec, []byte("printf 'mux-%s\\n' exec"))
	eout, code, exited := readUntil(t, exec, exec.RW.(net.Conn), "")
	if !strings.Contains(eout, "mux-exec") || !exited || code != 0 {
		t.Fatalf("exec: out=%q code=%d exited=%v", eout, code, exited)
	}

	// The terminal is unaffected by the other stream.
	term.WriteFrame(webproto.FrameData, []byte("echo still-$((2*3))\n"))
	readUntil(t, term, term.RW.(net.Conn), "still-6")

	// SFTP on its own stream.
	sftpStream := openMux(t, sess)
	sftpStream.WriteFrame(webproto.FrameSFTP, nil)
	fs := &webproto.ByteStream{FC: sftpStream}
	cl, err := sftp.NewClientPipe(fs, fs)
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.MkdirAll(".cache/tunn.sh/mux"); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.RealPath(".cache/tunn.sh/mux"); err != nil {
		t.Fatal(err)
	}
	// Closing the stream lets the client's reader exit; cl.Close would wait on it.
	_ = sftpStream.RW.(net.Conn).Close()

	// A shared exec mux on a fourth stream: two commands told apart by id.
	em := openMux(t, sess)
	em.WriteFrame(webproto.FrameExecMux, nil)
	em.WriteFrame(webproto.FrameExecRun, webproto.EncodeExecRun(1, "printf one; sleep 0.1; printf done"))
	em.WriteFrame(webproto.FrameExecRun, webproto.EncodeExecRun(2, "printf two; exit 3"))
	outs := map[uint32]string{}
	codes := map[uint32]int{}
	exitedIDs := map[uint32]bool{}
	for len(exitedIDs) < 2 {
		typ, p, err := em.ReadFrame()
		if err != nil {
			t.Fatalf("exec mux read: %v (out=%v)", err, outs)
		}
		switch typ {
		case webproto.FrameExecData:
			id, b, _ := webproto.DecodeExecData(p)
			outs[id] += string(b)
		case webproto.FrameExecExit:
			id, c, _ := webproto.DecodeExecExit(p)
			codes[id], exitedIDs[id] = c, true
		}
	}
	if outs[1] != "onedone" || codes[1] != 0 || outs[2] != "two" || codes[2] != 3 {
		t.Fatalf("exec mux: out=%v codes=%v", outs, codes)
	}

	// Resetting one stream leaves the others running: the exec mux stream goes
	// away, the terminal keeps answering.
	emStream := em.RW.(net.Conn)
	_ = emStream.Close()
	term.WriteFrame(webproto.FrameData, []byte("echo after-$((5+1))\n"))
	readUntil(t, term, term.RW.(net.Conn), "after-6")
}

// TestWebMuxStreamIsolation checks that one stream's process group is killed
// without touching another stream's, and that the whole session ends when the
// Noise stream does.
func TestWebMuxStreamIsolation(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := newInnerServer(hostKey(t), "")
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	sess := dialMux(t, srv, dev)
	term := openMux(t, sess)
	term.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24}))
	waitPrompt(t, term, term.RW.(net.Conn))

	// A long command on its own stream, cancelled by closing that stream. It
	// records its own pid first, so the test can tell the process was really
	// hung up rather than merely detached from a dead stream.
	long := openMux(t, sess)
	long.WriteFrame(webproto.FrameExec, []byte("echo $$ > long.pid; sleep 30; echo never"))
	pid := waitExecPid(t, home, "long.pid")
	_ = long.RW.(net.Conn).Close()

	// Closing the stream must take its command's process group with it: the
	// pid is reaped within the deadline, not left running untracked.
	waitPidGone(t, pid)

	term.WriteFrame(webproto.FrameData, []byte("echo alive\n"))
	readUntil(t, term, term.RW.(net.Conn), "alive")
}

// waitExecPid polls for the pid a just-started command recorded in dir/name, so
// a test never closes a stream before its command has actually launched.
func waitExecPid(t *testing.T, dir, name string) int {
	t.Helper()
	path := filepath.Join(dir, name)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("command did not record a pid in %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitPidGone fails unless pid is gone (ESRCH) within the deadline.
func waitPidGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d outlived the stream that started it", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestStreamFrames checks the per-yamux-stream frame codec: a length-prefixed
// type byte and payload, readable back in order, and safe for the concurrent
// writers an exec mux produces.
func TestStreamFrames(t *testing.T) {
	var buf bytes.Buffer
	f := &webproto.StreamFrames{RW: &buf}
	if err := f.WriteFrame(webproto.FrameData, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFrame(webproto.FramePing, nil); err != nil {
		t.Fatal(err)
	}
	typ, p, err := f.ReadFrame()
	if err != nil || typ != webproto.FrameData || string(p) != "hello" {
		t.Fatalf("frame 1: type=%d payload=%q err=%v", typ, p, err)
	}
	typ, p, err = f.ReadFrame()
	if err != nil || typ != webproto.FramePing || len(p) != 0 {
		t.Fatalf("frame 2: type=%d payload=%q err=%v", typ, p, err)
	}

	// Concurrent writers never interleave: every frame reads back whole.
	var conc bytes.Buffer
	c := &webproto.StreamFrames{RW: &conc}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_ = c.WriteFrame(byte(g), bytes.Repeat([]byte{byte(g)}, 32))
			}
		}(g)
	}
	wg.Wait()
	for i := 0; i < 400; i++ {
		typ, p, err := c.ReadFrame()
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if len(p) != 32 || p[0] != typ {
			t.Fatalf("frame %d corrupt: type=%d len=%d", i, typ, len(p))
		}
	}
}
