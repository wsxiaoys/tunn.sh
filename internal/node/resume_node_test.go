package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
	"tunn.sh/internal/webnoise"
	"tunn.sh/internal/webproto"
)

// resumeEntry is a DialFunc for a resume.Client that feeds each transport into
// the node exactly as a real caller would, over one of its entry points. A kind
// of "" skips the relay stream header and enters at the direct-leg tail (as
// handleQUIC does after its preface, which declared the resume flag); otherwise
// it writes a StreamSSHResume/StreamWeb header first.
type resumeEntry struct {
	t   *testing.T
	srv *innerServer

	mu      sync.Mutex
	kind    string
	kinds   []string // per-attempt kinds, last repeats (cross-transport tests)
	attempt int
	offline bool
	last    net.Conn
	// slowFirstWrite, when positive, delays the first transport Write by that
	// much — a caller whose resume magic arrives after a high-latency RTT.
	slowFirstWrite time.Duration
}

func (d *resumeEntry) dial() (net.Conn, error) {
	d.mu.Lock()
	if d.offline {
		d.mu.Unlock()
		return nil, errors.New("resumeEntry: offline")
	}
	kind := d.kind
	if len(d.kinds) > 0 {
		i := d.attempt
		if i >= len(d.kinds) {
			i = len(d.kinds) - 1
		}
		kind = d.kinds[i]
	}
	d.attempt++
	d.mu.Unlock()

	cc, sc := net.Pipe()
	go func() {
		if kind == "" {
			d.srv.serveResume(sc, d.srv.resume)
			return
		}
		d.srv.serveStream(sc)
	}()
	if kind != "" {
		if err := proto.WriteStreamHeader(cc, kind); err != nil {
			return nil, err
		}
	}
	d.mu.Lock()
	d.last = cc
	slow := d.slowFirstWrite
	d.mu.Unlock()
	if slow > 0 {
		return &slowFirstWrite{Conn: cc, d: slow}, nil
	}
	return cc, nil
}

// slowFirstWrite delays the first Write by d, simulating a high-RTT link where
// a caller's first bytes (its resume magic) arrive late.
type slowFirstWrite struct {
	net.Conn
	d    time.Duration
	once sync.Once
}

func (c *slowFirstWrite) Write(p []byte) (int, error) {
	c.once.Do(func() { time.Sleep(c.d) })
	return c.Conn.Write(p)
}

func (d *resumeEntry) setOffline(v bool) {
	d.mu.Lock()
	d.offline = v
	d.mu.Unlock()
}

// cut severs the current transport, as a link drop would.
func (d *resumeEntry) cut() {
	d.mu.Lock()
	c := d.last
	d.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// runResumeClient starts a resume.Client over d and returns it once its first
// transport is up.
func runResumeClient(t *testing.T, d *resumeEntry) (*resume.Client, context.CancelFunc) {
	t.Helper()
	cl, err := resume.NewClient(d.dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go cl.Run(ctx)
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready")
	}
	return cl, cancel
}

// sshOverResume completes an inner SSH handshake over a resume Client's stream.
func sshOverResume(t *testing.T, cl *resume.Client, srv *innerServer, key ssh.Signer) *ssh.Client {
	t.Helper()
	sc, chans, reqs, err := ssh.NewClientConn(cl.Conn(), "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatalf("inner ssh over resume: %v", err)
	}
	cl2 := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { cl2.Close() })
	return cl2
}

func mustOutput(t *testing.T, cl *ssh.Client, cmd string) string {
	t.Helper()
	s, err := cl.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer s.Close()
	out, err := s.Output(cmd)
	if err != nil {
		t.Fatalf("run %q: %v", cmd, err)
	}
	return string(out)
}

// TestResumeSSHOverStreamSSH drops a relayed StreamSSH transport mid-session and
// proves the inner SSH session survives the reattach on a fresh stream, with a
// large output crossing the drop delivered byte-for-byte.
func TestResumeSSHOverStreamSSH(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	d := &resumeEntry{t: t, srv: srv, kind: proto.StreamSSHResume}
	cl, _ := runResumeClient(t, d)
	client := sshOverResume(t, cl, srv, k)

	if got := mustOutput(t, client, "echo before"); !strings.Contains(got, "before") {
		t.Fatalf("pre-drop command output = %q", got)
	}

	// A large, deterministic output read while the transport is cut mid-stream:
	// a correct resume replays the missing tail with no loss or duplication, so
	// the exact byte count and content must match.
	s, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const n = 300000
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		b, err := s.Output("head -c 300000 /dev/zero | tr '\\0' z")
		ch <- res{b, err}
	}()
	time.Sleep(25 * time.Millisecond) // let the command start streaming
	d.cut()

	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("large output across drop: %v", r.err)
		}
		if len(r.b) != n || !bytes.Equal(r.b, bytes.Repeat([]byte("z"), n)) {
			t.Fatalf("large output across drop: got %d bytes (want %d, exact match=%v)",
				len(r.b), n, bytes.Equal(r.b, bytes.Repeat([]byte("z"), n)))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("large command never completed after reattach")
	}

	if got := mustOutput(t, client, "echo after"); !strings.Contains(got, "after") {
		t.Fatalf("post-drop command output = %q", got)
	}
}

// TestResumeCrossTransportQUICToStreamSSH opens a resume session over the direct
// QUIC leg, drops it, and reattaches over the relayed StreamSSH leg — proving
// both entry points share one SSH resume manager.
func TestResumeCrossTransportQUICToStreamSSH(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "resume-quic"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	relayed := &resumeEntry{t: t, srv: srv, kind: proto.StreamSSHResume}

	var (
		mu       sync.Mutex
		qconn    *quic.Conn
		attempts int
	)
	dial := func() (net.Conn, error) {
		relayed.mu.Lock()
		off := relayed.offline
		relayed.mu.Unlock()
		if off {
			return nil, errors.New("offline")
		}
		mu.Lock()
		attempts++
		first := attempts == 1
		mu.Unlock()
		if first {
			// First transport: the direct QUIC leg, exactly as a tunn dial
			// direct session would open it.
			conn := quicDial(t, dl, srv.hostPriv)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			st, err := conn.OpenStreamSync(ctx)
			if err != nil {
				return nil, err
			}
			if err := proto.WriteDirectHello(st, "resume-quic", proto.DirectFlagResume); err != nil {
				return nil, err
			}
			if _, err := proto.ReadDirectAck(st); err != nil {
				return nil, err
			}
			qc := conn
			mu.Lock()
			qconn = qc
			mu.Unlock()
			return &quicStreamConn{Stream: st, conn: conn}, nil
		}
		return relayed.dial()
	}

	cl, err := resume.NewClient(dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cl.Run(ctx)
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready")
	}
	client := sshOverResume(t, cl, srv, k)

	if got := mustOutput(t, client, "echo over-quic"); !strings.Contains(got, "over-quic") {
		t.Fatalf("QUIC-leg command output = %q", got)
	}

	// Drop the QUIC transport; the session must reattach over StreamSSH.
	mu.Lock()
	qc := qconn
	mu.Unlock()
	if qc != nil {
		_ = qc.CloseWithError(0, "")
	}
	if got := mustOutput(t, client, "echo over-relay"); !strings.Contains(got, "over-relay") {
		t.Fatalf("post-cross-transport command output = %q", got)
	}
}

// TestResumeWebOverStreamWeb drops a relayed StreamWeb transport mid-session and
// proves the Noise session and its PTY survive the reattach.
func TestResumeWebOverStreamWeb(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", t.TempDir())
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	d := &resumeEntry{t: t, srv: srv, kind: proto.StreamWeb}
	cl, _ := runResumeClient(t, d)

	kp, _ := webnoise.Keypair(dev)
	nc, err := webnoise.Dial(cl.Conn(), kp, srv.noise.Public)
	if err != nil {
		t.Fatalf("noise over resume: %v", err)
	}
	if err := nc.WriteFrame(webproto.FrameMux, nil); err != nil {
		t.Fatal(err)
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false
	sess, err := yamux.Client(&webproto.ByteStream{FC: nc}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	term := &webproto.StreamFrames{RW: st}
	term.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24}))
	waitPrompt(t, term, st)

	term.WriteFrame(webproto.FrameData, []byte("echo before\n"))
	if out, _, _ := readUntil(t, term, st, "before"); !strings.Contains(out, "before") {
		t.Fatalf("pre-drop output = %q", out)
	}

	d.cut()

	term.WriteFrame(webproto.FrameData, []byte("echo after\n"))
	if out, _, _ := readUntil(t, term, st, "after"); !strings.Contains(out, "after") {
		t.Fatalf("post-reattach output = %q", out)
	}
}

// TestHerdrPaneReleasedWhileResumeDetached proves the fix end to end on the real
// node: a herdr session over a resume transport releases its pane's attach child
// the moment the transport detaches — freeing the terminal for the next client
// instead of holding it for the whole reattach grace window — and re-attaches
// when the client returns, the pane painting again.
func TestHerdrPaneReleasedWhileResumeDetached(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "herdr")
	srv.enableResume()
	defer srv.closeResume()
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	herdrRunContext(t, `{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`)

	pidDir := t.TempDir()
	var mu sync.Mutex
	n := 0
	restore := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restore })
	herdrAttachSpawn = func(_ string, _ bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		mu.Lock()
		n++
		idx := n
		mu.Unlock()
		pidPath := filepath.Join(pidDir, fmt.Sprintf("child%d.pid", idx))
		// Write a pane marker (the "paint") and our own pid, then linger like a
		// real attached client: only a kill (or the session ending) stops it.
		script := fmt.Sprintf("echo $$ > %s; printf 'PANE-%d\\n'; exec sleep 30", pidPath, idx)
		cmd := exec.Command("sh", "-c", script)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd, nil
	}

	d := &resumeEntry{t: t, srv: srv, kind: proto.StreamSSHResume}
	cl, _ := runResumeClient(t, d)
	client := sshOverResume(t, cl, srv, k)

	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{ssh.ECHO: 0}); err != nil {
		t.Fatalf("request pty: %v", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	// Keep the client's stdin open: with no Stdin, x/crypto/ssh half-closes the
	// channel at once, which the node reads as the caller going away (and would
	// hang our attach child up). A real client holds it open.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	t.Cleanup(func() { _ = stdinW.Close(); _ = stdinR.Close() })
	sess.Stdin = stdinR
	if err := sess.Shell(); err != nil {
		t.Fatalf("shell: %v", err)
	}
	var out paneBuf
	go func() { _, _ = io.Copy(&out, stdout) }()

	// The pane paints on the first attach.
	waitPaneMarker(t, &out, "PANE-1", 10*time.Second)
	pid1 := readChildPid(t, filepath.Join(pidDir, "child1.pid"))

	// The client quits: the transport detaches. The session survives for the
	// grace window, but it must not keep the pane's terminal claimed.
	d.cut()
	waitProcessGone(t, pid1, 10*time.Second)

	// The client reattaches and the pane paints again (a fresh attach child).
	waitPaneMarker(t, &out, "PANE-2", 15*time.Second)
	pid2 := readChildPid(t, filepath.Join(pidDir, "child2.pid"))
	if pid2 == pid1 {
		t.Fatalf("the reattach reused attach child %d; want a fresh one", pid1)
	}

	// Tear the session down and let the node's own attach loop finish before the
	// test returns: the loop reads the herdrAttachSpawn / runContext test globals
	// when it spawns, so restoring them while it is still running is a race.
	// closeResume terminates the resume session (the defer repeats it as a
	// no-op), which ends the inner SSH connection and the session with it.
	srv.closeResume()
	_ = client.Close()
	_ = cl.Close()
	waitProcessGone(t, pid2, 5*time.Second)
	// Observe the loop's child table empty under the node's own lock: that
	// release/acquire pair is what orders the loop's last global read before
	// t.Cleanup writes those globals back (a temporal gap alone is not enough
	// for the race detector).
	waitChildrenReaped(t)
	waitConnGone(t, srv)
}

// waitChildrenReaped fails unless the node's started-child table empties within
// 5s, i.e. the attach loop has reaped its last child.
func waitChildrenReaped(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		children.mu.Lock()
		n := len(children.list)
		children.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the node never reaped its attach child")
}

// waitConnGone fails unless the node has dropped every inner SSH connection
// within 5s, i.e. the session's own goroutines have finished.
func waitConnGone(t *testing.T, srv *innerServer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.RLock()
		n := len(srv.sshConns)
		srv.mu.RUnlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the node never dropped the inner SSH connection")
}

// paneBuf is a goroutine-safe byte sink for a session's pty output.
type paneBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (p *paneBuf) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.b.Write(b)
}

func (p *paneBuf) contains(sub string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Contains(p.b.String(), sub)
}

// waitPaneMarker fails unless the accumulated pane output contains sub within d.
func waitPaneMarker(t *testing.T, p *paneBuf, sub string, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if p.contains(sub) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the pane never showed %q (got %q)", sub, p.String())
}

func (p *paneBuf) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.b.String()
}

// TestRevokeDetachedResumeSession proves setKeys terminates a *detached* resumed
// session at once and that a later reattach is refused with INVALID_SESSION.
func TestRevokeDetachedResumeSession(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	d := &resumeEntry{t: t, srv: srv, kind: proto.StreamSSHResume}
	cl, err := resume.NewClient(d.dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- cl.Run(ctx) }()
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready")
	}
	client := sshOverResume(t, cl, srv, k)
	if got := mustOutput(t, client, "echo live"); !strings.Contains(got, "live") {
		t.Fatalf("live command output = %q", got)
	}

	// Detach and keep it detached: cut the transport and refuse to reconnect.
	d.setOffline(true)
	d.cut()
	time.Sleep(300 * time.Millisecond) // let the session detach

	srv.setKeys(nil) // revoke the key

	// Let the client try to reattach: it must be told the session is gone.
	d.setOffline(false)
	select {
	case err := <-runErr:
		if !errors.Is(err, resume.ErrInvalidSession) {
			t.Fatalf("client Run = %v, want ErrInvalidSession", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("client never failed after revoking a detached session")
	}
}

// TestServeStreamBareSSHResumeEnabled proves an ordinary relayed SSH stream (no
// resume preface) is served unchanged when resume is enabled.
func TestServeStreamBareSSHResumeEnabled(t *testing.T) {
	srv := newInnerServer(hostKey(t), `printf ok`)
	srv.enableResume()
	defer srv.closeResume()
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if a, err := l.Accept(); err == nil {
			srv.serveStream(a)
		}
	}()
	b, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteStreamHeader(b, proto.StreamSSH); err != nil {
		t.Fatal(err)
	}
	sc, chans, reqs, err := ssh.NewClientConn(b, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatalf("bare ssh with resume enabled: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	defer cl.Close()
	if got := mustOutput(t, cl, "echo plain"); !strings.Contains(got, "plain") {
		t.Fatalf("bare ssh output = %q", got)
	}
}

// TestWebLegacyResumeEnabled proves a legacy browser Noise handshake (no resume
// preface) still connects and runs a terminal when resume is enabled.
func TestWebLegacyResumeEnabled(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HOME", t.TempDir())
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	_, dev, _ := ed25519.GenerateKey(rand.Reader)
	srv.setKeys([]string{webnoise.AuthorizedKey(dev.Public().(ed25519.PublicKey))})

	sess := dialMux(t, srv, dev) // dialWeb uses serveStream → the peek path
	term := openMux(t, sess)
	term.WriteFrame(webproto.FrameOpen, webproto.EncodeSize(webproto.Size{Cols: 80, Rows: 24}))
	waitPrompt(t, term, term.RW.(net.Conn))
	term.WriteFrame(webproto.FrameData, []byte("echo legacy-$((6*7))\n"))
	out, _, _ := readUntil(t, term, term.RW.(net.Conn), "legacy-42")
	if !strings.Contains(out, "legacy-42") {
		t.Fatalf("legacy web output = %q", out)
	}
}

// TestPunchAdvertisesResume checks the PunchResp.Resume capability is set only
// when the node actually serves resumed sessions.
func TestPunchAdvertisesResume(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "no-resume"}); r.Resume {
		t.Fatal("resume advertised while resume is disabled")
	}
	srv.enableResume()
	defer srv.closeResume()
	if r := punch(t, srv, proto.PunchReq{Token: "resume"}); !r.Resume {
		t.Fatal("resume not advertised with resume enabled")
	}
}

// TestServeStreamSilentClientServed guards the legacy server-speaks-first path:
// a caller that writes nothing (as `tunn dial`'s `ssh -W` relay fallback does,
// waiting for the node's banner for readiness) is served on a plain StreamSSH
// with no preface sniff — the node's sshd writes the banner first, immediately.
func TestServeStreamSilentClientServed(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	a, b := net.Pipe()
	go srv.serveStream(b)
	if err := proto.WriteStreamHeader(a, proto.StreamSSH); err != nil {
		t.Fatal(err)
	}
	// Write nothing: the node must break the silence with its SSH banner.
	_ = a.SetReadDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(a).ReadString('\n')
	if err != nil {
		t.Fatalf("node sent no banner to a silent legacy client: %v", err)
	}
	if !strings.HasPrefix(line, "SSH-2.0-") {
		t.Fatalf("first server bytes = %q, want an SSH banner", line)
	}
}

// TestPeekConnReplaysPrefix guards the peek helper: the buffered bytes are
// returned before the underlying conn is read.
func TestPeekConnReplaysPrefix(t *testing.T) {
	cc, sc := net.Pipe()
	defer cc.Close()
	defer sc.Close()
	go func() { _, _ = sc.Write([]byte("tunnres!rest")) }()
	pc := peekResume(cc, time.Second)
	if !resume.IsMagic(pc.prefix) {
		t.Fatalf("peeked prefix %q is not the resume magic", pc.prefix)
	}
	got := make([]byte, 12)
	if _, err := io.ReadFull(pc, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "tunnres!rest" {
		t.Fatalf("replayed bytes = %q, want %q", got, "tunnres!rest")
	}
}

// TestResumeRelayedSlowFirstByte proves a resumed StreamSSHResume stream is
// routed to the resume engine with no timer: even when the caller's resume
// magic arrives 500ms late — a >250ms RTT the old preface-peek window missed —
// the session opens on the first try.
func TestResumeRelayedSlowFirstByte(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	d := &resumeEntry{t: t, srv: srv, kind: proto.StreamSSHResume, slowFirstWrite: 500 * time.Millisecond}
	cl, _ := runResumeClient(t, d)
	client := sshOverResume(t, cl, srv, k)
	if got := mustOutput(t, client, "echo late"); !strings.Contains(got, "late") {
		t.Fatalf("slow-first-byte relayed session output = %q", got)
	}
}

// TestResumeDirectSlowFirstByte proves the direct-QUIC leg routes a resume-
// flagged hello straight to the resume engine with no timer: a caller whose
// resume magic arrives 500ms late still opens on the first try over real QUIC.
func TestResumeDirectSlowFirstByte(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "slow-direct"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	dial := func() (net.Conn, error) {
		conn := quicDial(t, dl, srv.hostPriv)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st, err := conn.OpenStreamSync(ctx)
		if err != nil {
			return nil, err
		}
		if err := proto.WriteDirectHello(st, "slow-direct", proto.DirectFlagResume); err != nil {
			return nil, err
		}
		if _, err := proto.ReadDirectAck(st); err != nil {
			return nil, err
		}
		return &slowFirstWrite{Conn: &quicStreamConn{Stream: st, conn: conn}, d: 500 * time.Millisecond}, nil
	}
	cl, err := resume.NewClient(dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cl.Run(ctx)
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready over the direct leg")
	}

	client := sshOverResume(t, cl, srv, k)
	if got := mustOutput(t, client, "echo late-quic"); !strings.Contains(got, "late-quic") {
		t.Fatalf("slow-first-byte direct-QUIC session output = %q", got)
	}
}
