package server

import (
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
)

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

type duplex struct {
	io.Reader
	io.Writer
}

func (duplex) Close() error { return nil }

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

func diagFixture(t *testing.T, streams []string) (*Server, string, ssh.PublicKey, *yamux.Session) {
	t.Helper()
	s, room, adminPK, _ := newLocalMeshServer(t)
	gpuKey := testKey(t)
	mustAddNode(t, s, room, gpuKey, "gpu")
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", Streams: streams, HostKey: fakeNodeHostKey,
	})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })
	return s, room, adminPK, sess
}

func TestCmdDiagSameEdge(t *testing.T) {
	t.Parallel()
	s, _, adminPK, sess := diagFixture(t, []string{proto.StreamSSH, proto.StreamDiag})
	serveDiagNode(sess)

	toSrv, srvToTest := newMemPipe(), newMemPipe()
	defer toSrv.Close()
	defer srvToTest.Close()
	caller := &testSSHSession{pk: adminPK, r: toSrv, w: srvToTest}

	code := make(chan int, 1)
	go func() { code <- s.cmdDiag(caller, []string{"gpu"}) }()

	client := diag.NewConn(duplex{Reader: srvToTest, Writer: toSrv})
	for i := range 3 {
		if _, err := client.Ping([]byte("diag-central")); err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
	}
	res, err := client.BwDown(60 * time.Millisecond)
	if err != nil || res.Bytes <= 0 {
		t.Fatalf("bw-down = (%+v, %v), want Bytes > 0", res, err)
	}
	if err := client.Bye(); err != nil {
		t.Fatalf("bye: %v", err)
	}
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("cmdDiag = %d, want 0", c)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cmdDiag did not return after bye")
	}
}

func TestCmdDiagErrors(t *testing.T) {
	t.Parallel()
	s, room, adminPK, _ := diagFixture(t, []string{proto.StreamSSH})
	mustAddNode(t, s, room, testKey(t), "cpu")

	caller := &testSSHSession{pk: adminPK, r: newMemPipe(), w: newMemPipe()}
	if code := s.cmdDiag(caller, []string{"gpu"}); code == 0 {
		t.Fatal("diag of node without StreamDiag succeeded")
	}
	if code := s.cmdDiag(caller, []string{"cpu"}); code == 0 {
		t.Fatal("diag of offline node succeeded")
	}
	if code := s.cmdDiag(caller, nil); code != 2 {
		t.Fatalf("diag with no args = %d, want 2", code)
	}

	strangerPK, _ := sessionKeyPair(t)
	stranger := &testSSHSession{pk: strangerPK, r: newMemPipe(), w: newMemPipe()}
	if code := s.cmdDiag(stranger, []string{"gpu"}); code == 0 || !strings.Contains(strings.ToLower(stranger.err.String()), "denied") {
		t.Fatalf("stranger diag = (%d, %q), want denied", code, stranger.err.String())
	}
}

// Not t.Parallel(): mutates package-level diagTimeout.
func TestCmdDiagTimeoutCleanup(t *testing.T) {
	old := diagTimeout
	diagTimeout = 150 * time.Millisecond
	defer func() { diagTimeout = old }()

	s, _, adminPK, sess := diagFixture(t, []string{proto.StreamSSH, proto.StreamDiag})
	tornDown := make(chan struct{})
	go func() {
		defer close(tornDown)
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		if _, err := proto.ReadStreamHeader(st); err != nil {
			st.Close()
			return
		}
		_, _ = io.Copy(io.Discard, st)
	}()

	caller := &testSSHSession{pk: adminPK, r: newMemPipe(), w: newMemPipe()}
	done := make(chan int, 1)
	start := time.Now()
	go func() { done <- s.cmdDiag(caller, []string{"gpu"}) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cmdDiag did not return on diagTimeout")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("cmdDiag blocked %v", d)
	}
	select {
	case <-tornDown:
	case <-time.After(time.Second):
		t.Fatal("node diag stream not torn down on timeout")
	}
}

func TestCmdDiagMetricsAndCallerLifecycle(t *testing.T) {
	t.Parallel()
	s, room, adminPK, sess := diagFixture(t, []string{proto.StreamSSH, proto.StreamDiag})
	s.metrics = metrics.New("")
	s.callers = newCallerSessions(s.Mesh.Store)
	serveDiagNode(sess)

	// 1. Error paths record offline & denied metrics.
	mustAddNode(t, s, room, testKey(t), "cpu")
	if code := s.cmdDiag(&testSSHSession{pk: adminPK, r: newMemPipe(), w: newMemPipe()}, []string{"cpu"}); code == 0 {
		t.Fatal("diag of offline node succeeded")
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "diag", "result": "offline"}); got != 1 {
		t.Fatalf("tunn_signal_total{diag,offline} = %v, want 1", got)
	}
	strangerPK, _ := sessionKeyPair(t)
	if code := s.cmdDiag(&testSSHSession{pk: strangerPK, r: newMemPipe(), w: newMemPipe()}, []string{"gpu"}); code == 0 {
		t.Fatal("diag by stranger succeeded")
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "diag", "result": "denied"}); got != 1 {
		t.Fatalf("tunn_signal_total{diag,denied} = %v, want 1", got)
	}

	// 2. Active diag session registers in s.callers, completes on Bye, records ok.
	toSrv, srvToTest := newMemPipe(), newMemPipe()
	defer toSrv.Close()
	defer srvToTest.Close()
	done := make(chan int, 1)
	go func() { done <- s.cmdDiag(&testSSHSession{pk: adminPK, r: toSrv, w: srvToTest}, []string{"gpu"}) }()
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
	if s.callers.Count() != 0 {
		t.Fatalf("callers.Count() after bye = %d, want 0", s.callers.Count())
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "diag", "result": "ok"}); got != 1 {
		t.Fatalf("tunn_signal_total{diag,ok} = %v, want 1", got)
	}

	// 3. Revoking caller tears down in-flight diag session via s.callers.recheck.
	devPK, devKey := sessionKeyPair(t)
	mustEnrollDevice(t, s, room, devKey, "phone")
	toSrv2, srvToTest2 := newMemPipe(), newMemPipe()
	defer toSrv2.Close()
	defer srvToTest2.Close()
	done2 := make(chan int, 1)
	go func() { done2 <- s.cmdDiag(&testSSHSession{pk: devPK, r: toSrv2, w: srvToTest2}, []string{"gpu"}) }()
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
	if s.callers.Count() != 0 {
		t.Fatalf("callers.Count() after revocation = %d, want 0", s.callers.Count())
	}
}
