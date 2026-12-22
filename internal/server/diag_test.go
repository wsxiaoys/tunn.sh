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
	"tunn.sh/internal/metrics"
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
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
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

	if _, err := s.Mesh.AddNode(room, testKey(t), "cpu"); err != nil {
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

func TestCmdDiagMetricsAndCallerLifecycle(t *testing.T) {
	t.Parallel()

	s, room, adminPK, sess := diagFixture(t, []string{proto.StreamSSH, proto.StreamDiag})
	s.metrics = metrics.New("")
	s.callers = newCallerSessions(s.Mesh.Store)
	serveDiagNode(sess)

	// 1. Error paths record diag signal metrics (offline, denied).
	if _, err := s.Mesh.AddNode(room, testKey(t), "cpu"); err != nil {
		t.Fatal(err)
	}
	errCaller := &diagSession{pk: adminPK, r: newMemPipe(), w: newMemPipe()}
	if code := s.cmdDiag(errCaller, []string{"cpu"}); code == 0 {
		t.Fatal("diag of offline node succeeded")
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "diag", "result": "offline"}); got != 1 {
		t.Fatalf("tunn_signal_total{diag,offline} = %v, want 1", got)
	}

	strangerPK, _ := sessionKeyPair(t)
	stranger := &diagSession{pk: strangerPK, r: newMemPipe(), w: newMemPipe()}
	if code := s.cmdDiag(stranger, []string{"gpu"}); code == 0 {
		t.Fatal("diag by stranger succeeded")
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "diag", "result": "denied"}); got != 1 {
		t.Fatalf("tunn_signal_total{diag,denied} = %v, want 1", got)
	}

	// 2. Active diag session registers in s.callers, completes cleanly on Bye,
	//    unregisters, and records result="ok".
	toSrv, srvToTest := newMemPipe(), newMemPipe()
	defer toSrv.Close()
	defer srvToTest.Close()
	caller := &diagSession{pk: adminPK, r: toSrv, w: srvToTest}
	done := make(chan int, 1)
	go func() { done <- s.cmdDiag(caller, []string{"gpu"}) }()

	waitFor(t, "diag caller registered", func() bool { return s.callers.Count() == 1 })
	client := diag.NewConn(duplex{Reader: srvToTest, Writer: toSrv})
	if _, err := client.Ping([]byte("ok")); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if err := client.Bye(); err != nil {
		t.Fatalf("bye: %v", err)
	}
	select {
	case c := <-done:
		if c != 0 {
			t.Fatalf("cmdDiag = %d, want 0", c)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cmdDiag did not return after bye")
	}
	// A clean close leaves the still-admitted session unsettled until the next
	// recheck confirms it was not a revocation and removes it.
	s.callers.recheck(room)
	if got := s.callers.Count(); got != 0 {
		t.Fatalf("s.callers.Count() after bye = %d, want 0", got)
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "diag", "result": "ok"}); got != 1 {
		t.Fatalf("tunn_signal_total{diag,ok} = %v, want 1", got)
	}

	// 3. Revoking a caller tears down its in-flight diag session via s.callers.recheck.
	devPK, devKey := sessionKeyPair(t)
	if _, err := s.Mesh.AddDevice(room, devKey, "phone", store.KindApp); err != nil {
		t.Fatal(err)
	}
	toSrv2, srvToTest2 := newMemPipe(), newMemPipe()
	defer toSrv2.Close()
	defer srvToTest2.Close()
	devCaller := &diagSession{pk: devPK, r: toSrv2, w: srvToTest2}
	done2 := make(chan int, 1)
	go func() { done2 <- s.cmdDiag(devCaller, []string{"gpu"}) }()

	waitFor(t, "second diag caller registered", func() bool { return s.callers.Count() == 1 })
	if err := s.Mesh.RemoveDevice(room, "phone"); err != nil {
		t.Fatal(err)
	}
	s.callers.recheck(room)

	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		t.Fatal("cmdDiag did not terminate when caller was revoked")
	}
	if got := s.callers.Count(); got != 0 {
		t.Fatalf("s.callers.Count() after revocation = %d, want 0", got)
	}
}
