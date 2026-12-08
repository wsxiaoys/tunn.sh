package server

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// memPipe is a one-way, blocking, in-memory byte pipe: a Read waits until a
// Write provides bytes or the pipe is closed, so it stands in for the caller's
// ssh session stdio without needing a real socket.
type memPipe struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	closed bool
}

func newMemPipe() *memPipe {
	p := &memPipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *memPipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buf) == 0 && !p.closed {
		p.cond.Wait()
	}
	if len(p.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(b, p.buf)
	p.buf = p.buf[n:]
	return n, nil
}

func (p *memPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	p.buf = append(p.buf, b...)
	p.cond.Broadcast()
	return len(b), nil
}

func (p *memPipe) Close() error {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	return nil
}

// duplex joins a reader and a writer into one ReadWriteCloser for the diag
// client.
type duplex struct {
	io.Reader
	io.Writer
}

func (duplex) Close() error { return nil }

// diagSession is an ssh.Session whose stdio is the caller's side of the diag
// exchange: reads come from r (the caller's bytes) and writes go to w (the
// node's answer). The remaining methods are stubbed as punchSession does.
type diagSession struct {
	ssh.Session
	pk     ssh.PublicKey
	r      io.Reader
	w      io.Writer
	stderr bytes.Buffer
}

func (s *diagSession) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *diagSession) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s *diagSession) Stderr() io.ReadWriter       { return &s.stderr }
func (s *diagSession) PublicKey() ssh.PublicKey    { return s.pk }
func (s *diagSession) Close() error                { return nil }

// serveDiagNode serves every StreamDiag stream a node opens by running the real
// diag handler, as the node's serveStream would.
func serveDiagNode(sess *yamux.Session) {
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			h, err := proto.ReadStreamHeader(st)
			if err != nil || h.Kind != proto.StreamDiag {
				st.Close()
				continue
			}
			go func() { _ = diag.Serve(st); _ = st.Close() }()
		}
	}()
}

// diagFixture brings up a server with an authorized gpu node (the given
// advertised streams) and an admin caller, and returns the pieces a test needs.
func diagFixture(t *testing.T, streams []string) (*Server, string, ssh.PublicKey, *yamux.Session) {
	t.Helper()
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddMember(room, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: streams, HostKey: fakeNodeHostKey})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })
	return s, room, adminPK, sess
}

// An authorized caller runs a diagnostic session against a same-edge node: the
// echo pings and a bounded bandwidth phase round-trip over the StreamDiag proxy,
// with no SSH session.
func TestCmdDiagSameEdge(t *testing.T) {
	t.Parallel()
	s, _, adminPK, sess := diagFixture(t, []string{proto.StreamSSH, proto.StreamDiag})
	serveDiagNode(sess)

	toSrv, srvToTest := newMemPipe(), newMemPipe()
	defer toSrv.Close()
	defer srvToTest.Close()
	caller := &diagSession{pk: adminPK, r: toSrv, w: srvToTest}

	code := make(chan int, 1)
	go func() { code <- s.cmdDiag(caller, []string{"gpu"}) }()

	client := diag.NewConn(duplex{Reader: srvToTest, Writer: toSrv})
	for i := 0; i < 3; i++ {
		if _, err := client.Ping([]byte("diag-central")); err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
	}
	res, err := client.BwDown(60 * time.Millisecond)
	if err != nil {
		t.Fatalf("bw-down: %v", err)
	}
	if res.Bytes <= 0 {
		t.Fatalf("bw-down Bytes = %d, want > 0", res.Bytes)
	}

	// End the session: the caller says bye, the node's handler returns and
	// closes its stream, so cmdDiag returns.
	if err := client.Bye(); err != nil {
		t.Fatalf("bye: %v", err)
	}
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("cmdDiag = %d, want 0", c)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cmdDiag did not return after the caller said bye")
	}
}

// cmdDiag fails cleanly — a non-zero exit and the reason on stderr — for a node
// without StreamDiag (an old client), an offline node, an unauthorized caller
// and a missing argument, so a caller learns diagnostics are unsupported.
func TestCmdDiagErrors(t *testing.T) {
	s, room, adminPK, _ := diagFixture(t, []string{proto.StreamSSH})

	caller := &diagSession{pk: adminPK, r: newMemPipe(), w: newMemPipe()}
	if code := s.cmdDiag(caller, []string{"gpu"}); code == 0 {
		t.Fatal("diag of a node without StreamDiag succeeded")
	}

	if _, err := s.Mesh.AddMember(room, testKey(t), "cpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if code := s.cmdDiag(caller, []string{"cpu"}); code == 0 {
		t.Fatal("diag of an offline node succeeded")
	}

	strangerPK, _ := sessionKeyPair(t)
	stranger := &diagSession{pk: strangerPK, r: newMemPipe(), w: newMemPipe()}
	if code := s.cmdDiag(stranger, []string{"gpu"}); code == 0 {
		t.Fatal("diag by a key in no room succeeded")
	}
	if !strings.Contains(strings.ToLower(stranger.stderr.String()), "denied") {
		t.Fatalf("unexpected denied stderr %q", stranger.stderr.String())
	}

	if code := s.cmdDiag(caller, nil); code != 2 {
		t.Fatalf("diag with no args = %d, want 2", code)
	}
}

// A node that accepts the diagnostic stream and never answers does not pin it:
// the session is bounded by diagTimeout.
func TestCmdDiagTimeoutCleanup(t *testing.T) {
	old := diagTimeout
	diagTimeout = 150 * time.Millisecond
	defer func() { diagTimeout = old }()

	s, _, adminPK, sess := diagFixture(t, []string{proto.StreamSSH, proto.StreamDiag})
	// Accept the stream and read it, never answer.
	tornDown := make(chan struct{})
	go func() {
		st, err := sess.AcceptStream()
		if err != nil {
			close(tornDown)
			return
		}
		if _, err := proto.ReadStreamHeader(st); err != nil {
			st.Close()
			close(tornDown)
			return
		}
		_, _ = io.Copy(io.Discard, st) // read the pings, never answer
		close(tornDown)
	}()

	toSrv, srvToTest := newMemPipe(), newMemPipe()
	caller := &diagSession{pk: adminPK, r: toSrv, w: srvToTest}
	// The caller sends nothing and blocks reading its answer: cmdDiag's copies
	// must be torn down by diagTimeout.
	done := make(chan int, 1)
	start := time.Now()
	go func() { done <- s.cmdDiag(caller, []string{"gpu"}) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cmdDiag did not return; diagTimeout did not tear the stream down")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("cmdDiag blocked %v", d)
	}
	select {
	case <-tornDown:
	case <-time.After(time.Second):
		t.Fatal("the node's diag stream was not torn down on timeout")
	}
}
