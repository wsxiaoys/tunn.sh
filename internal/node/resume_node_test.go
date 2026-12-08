package node

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// resumeEntry is a DialFunc for a resume.Client that feeds each transport into
// the node exactly as a real caller would, over one of its entry points. A kind
// of "" skips the relay stream header and enters at the direct-leg tail (as
// handleQUIC does after its preface, which declared the resume flag); otherwise
// it writes a StreamSSHResume header first.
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
	return runResumeClientWith(t, d, resume.ClientDefaults())
}

// runResumeClientWith starts a resume.Client over d using cfg and returns it
// once its first transport is up.
func runResumeClientWith(t *testing.T, d *resumeEntry, cfg resume.Config) (*resume.Client, context.CancelFunc) {
	t.Helper()
	cl, err := resume.NewClient(d.dial, cfg)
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
	stdout, err := s.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start("head -c 300000 /dev/zero | tr '\\0' z"); err != nil {
		t.Fatal(err)
	}
	const n = 300000
	type res struct {
		b   []byte
		err error
	}
	started := make(chan struct{})
	ch := make(chan res, 1)
	go func() {
		var buf bytes.Buffer
		first := make([]byte, 4096)
		k, rerr := stdout.Read(first)
		if k > 0 {
			buf.Write(first[:k])
		}
		close(started)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			ch <- res{nil, rerr}
			return
		}
		if rerr == nil {
			if _, cerr := io.Copy(&buf, stdout); cerr != nil {
				ch <- res{nil, cerr}
				return
			}
		}
		ch <- res{buf.Bytes(), s.Wait()}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("large command never started streaming")
	}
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
			conn := quicDial(t, dl, srv.hostPriv, "resume-quic", proto.DirectFlagResume)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			st, err := conn.OpenStreamSync(ctx)
			if err != nil {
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
	eventually(t, 5*time.Second, "resume session to detach", func() bool {
		return srv.idle()
	})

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
	t.Parallel()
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

// TestPunchAdvertisesResume checks the PunchResp.Resume capability is set only
// when the node actually serves resumed sessions.
func TestPunchAdvertisesResume(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
		conn := quicDial(t, dl, srv.hostPriv, "slow-direct", proto.DirectFlagResume)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		st, err := conn.OpenStreamSync(ctx)
		if err != nil {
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
