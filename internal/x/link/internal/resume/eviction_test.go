package resume

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// openRawClient opens a fresh Client against h.m on a controllable transport
// without interfering with h's single-client fields. Returns the client, its
// server-side VirtualConn, a cut function to drop its transport, and a cleanup
// cancel func.
func openTrackedSession(t *testing.T, h *harness, ccfg Config) (cl *Client, sc *VirtualConn, cut func(), allowRedial func(bool), cancel context.CancelFunc) {
	t.Helper()
	var (
		mu      sync.Mutex
		offline bool
		last    *cuttableConn
	)
	dial := func() (net.Conn, error) {
		mu.Lock()
		off := offline
		mu.Unlock()
		if off {
			return nil, errors.New("test: offline")
		}
		cc, scPipe := net.Pipe()
		c := &cuttableConn{Conn: cc}
		mu.Lock()
		last = c
		mu.Unlock()
		go func() { _ = h.m.Serve(scPipe) }()
		return c, nil
	}

	var err error
	cl, err = NewClient(dial, ccfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	var ctx context.Context
	ctx, cancel = context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = cl.Close()
		<-runDone
	})

	select {
	case <-cl.Ready():
	case rerr := <-runDone:
		t.Fatalf("cl.Run exited before Ready: %v", rerr)
	case <-time.After(3 * time.Second):
		t.Fatal("client never became ready")
	}

	sc = h.serverConn(t, 3*time.Second)
	// Confirm OPEN/OK completed on the client before returning.
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := cl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("client never confirmed initial OPEN")
	}

	cut = func() {
		mu.Lock()
		offline = true
		c := last
		mu.Unlock()
		if c != nil {
			c.cut()
		}
	}
	allowRedial = func(v bool) {
		mu.Lock()
		offline = !v
		mu.Unlock()
	}
	return cl, sc, cut, allowRedial, cancel
}

func waitServerDetached(t *testing.T, m *Manager, id SID) {
	t.Helper()
	if !waitFor(2*time.Second, func() bool {
		m.mu.Lock()
		s := m.sessions[id]
		m.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		detached := !s.closed && !s.connected && !s.detachedAt.IsZero()
		s.mu.Unlock()
		return detached
	}) {
		t.Fatalf("session %x never became detached", id)
	}
}

func TestServeOpenEvictsOldestDetachedSession(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		scfg := ServerDefaults()
		scfg.MaxSessions = 2
		scfg.GraceTTL = 15 * time.Minute
		scfg.PreAuthGraceTTL = 15 * time.Minute
		h := newHarness(t, scfg)

		ccfg := ClientDefaults()
		ccfg.GraceTTL = 15 * time.Minute
		ccfg.Backoff = []time.Duration{10 * time.Millisecond}

		// Open two owned sessions A and B, then detach A strictly before B.
		clA, scA, cutA, allowA, _ := openTrackedSession(t, h, ccfg)
		h.m.AttachOwner(scA.SID(), "owner-a")
		clB, scB, cutB, allowB, _ := openTrackedSession(t, h, ccfg)
		h.m.AttachOwner(scB.SID(), "owner-b")

		cutA()
		waitServerDetached(t, h.m, scA.SID())
		time.Sleep(15 * time.Millisecond)
		cutB()
		waitServerDetached(t, h.m, scB.SID())

		if got := h.m.SessionCount(); got != 2 {
			t.Fatalf("SessionCount = %d, want 2", got)
		}

		// Opening C when the table is full must evict the oldest detached session (A).
		clC, scC, _, _, _ := openTrackedSession(t, h, ccfg)
		if got := h.m.SessionCount(); got != 2 {
			t.Fatalf("SessionCount after eviction = %d, want 2", got)
		}

		// Evicted session A's server VirtualConn must terminate cleanly with ErrGraceExpired.
		_ = scA.SetReadDeadline(time.Now().Add(2 * time.Second))
		var buf [16]byte
		if _, err := scA.Read(buf[:]); !errors.Is(err, ErrGraceExpired) {
			t.Fatalf("evicted scA.Read = %v, want ErrGraceExpired", err)
		}

		// Client A trying to reattach must fail with ErrInvalidSession (unknown SID).
		allowA(true)
		if !waitFor(2*time.Second, func() bool { return clA.s.isClosed() }) {
			t.Fatal("evicted client A did not terminate on reattach attempt")
		}
		if err := clA.s.closeErrOf(); !errors.Is(err, ErrInvalidSession) {
			t.Fatalf("evicted client A closeErr = %v, want ErrInvalidSession", err)
		}

		// Newer detached session B must still be intact and able to reattach.
		allowB(true)
		if !waitFor(2*time.Second, func() bool { return clB.s.isConnected() }) {
			t.Fatal("surviving detached session B did not reattach")
		}
		if _, err := clB.Conn().Write([]byte("still-alive-B")); err != nil {
			t.Fatalf("clB Write: %v", err)
		}
		if got := string(readN(t, scB, len("still-alive-B"))); got != "still-alive-B" {
			t.Fatalf("scB read = %q, want %q", got, "still-alive-B")
		}

		// New session C must work cleanly.
		if _, err := clC.Conn().Write([]byte("hello-C")); err != nil {
			t.Fatalf("clC Write: %v", err)
		}
		if got := string(readN(t, scC, len("hello-C"))); got != "hello-C" {
			t.Fatalf("scC read = %q, want %q", got, "hello-C")
		}
	})
}

func TestServeOpenEvictsUnownedDetachedBeforeOlderOwnedDetached(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		scfg := ServerDefaults()
		scfg.MaxSessions = 2
		scfg.GraceTTL = 15 * time.Minute
		scfg.PreAuthGraceTTL = 15 * time.Minute
		h := newHarness(t, scfg)

		ccfg := ClientDefaults()
		ccfg.GraceTTL = 15 * time.Minute
		ccfg.Backoff = []time.Duration{10 * time.Millisecond}

		// Session A is owned and detached FIRST (older).
		clA, scA, cutA, allowA, _ := openTrackedSession(t, h, ccfg)
		h.m.AttachOwner(scA.SID(), "owner-a")
		cutA()
		waitServerDetached(t, h.m, scA.SID())

		time.Sleep(15 * time.Millisecond)

		// Session B is unowned (pre-auth) and detached SECOND (newer).
		_, scB, cutB, _, _ := openTrackedSession(t, h, ccfg)
		cutB()
		waitServerDetached(t, h.m, scB.SID())

		// Session C opens on full table: must prefer evicting unowned B even though A is older.
		clC, scC, _, _, _ := openTrackedSession(t, h, ccfg)
		if got := h.m.SessionCount(); got != 2 {
			t.Fatalf("SessionCount = %d, want 2", got)
		}

		_ = scB.SetReadDeadline(time.Now().Add(2 * time.Second))
		var buf [16]byte
		if _, err := scB.Read(buf[:]); !errors.Is(err, ErrGraceExpired) {
			t.Fatalf("evicted unowned scB.Read = %v, want ErrGraceExpired", err)
		}

		// Owned session A must still survive and reattach.
		allowA(true)
		if !waitFor(2*time.Second, func() bool { return clA.s.isConnected() }) {
			t.Fatal("owned session A did not survive and reattach")
		}
		if _, err := clA.Conn().Write([]byte("owned-A-lives")); err != nil {
			t.Fatalf("clA Write: %v", err)
		}
		if got := string(readN(t, scA, len("owned-A-lives"))); got != "owned-A-lives" {
			t.Fatalf("scA read = %q, want %q", got, "owned-A-lives")
		}

		if _, err := clC.Conn().Write([]byte("new-C")); err != nil {
			t.Fatalf("clC Write: %v", err)
		}
		if got := string(readN(t, scC, len("new-C"))); got != "new-C" {
			t.Fatalf("scC read = %q, want %q", got, "new-C")
		}
	})
}

func TestServeOpenRejectsFullTableWhenAllConnected(t *testing.T) {
	t.Parallel()
	scfg := ServerDefaults()
	scfg.MaxSessions = 2
	scfg.GraceTTL = 15 * time.Minute
	h := newHarness(t, scfg)

	ccfg := ClientDefaults()
	clA, scA, _, _, _ := openTrackedSession(t, h, ccfg)
	clB, scB, _, _, _ := openTrackedSession(t, h, ccfg)

	// Both slots are actively connected: a 3rd OPEN must fail fast with ErrSessionTableFull.
	var serveErrCh = make(chan error, 1)
	clC, err := NewClient(func() (net.Conn, error) {
		cc, scPipe := net.Pipe()
		go func() { serveErrCh <- h.m.Serve(scPipe) }()
		return cc, nil
	}, ccfg)
	if err != nil {
		t.Fatalf("NewClient(C): %v", err)
	}
	ctxC, cancelC := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelC()
	runErr := clC.Run(ctxC)
	if !errors.Is(runErr, ErrSessionTableFull) {
		t.Fatalf("clC.Run = %v, want ErrSessionTableFull", runErr)
	}
	select {
	case serr := <-serveErrCh:
		if !errors.Is(serr, ErrSessionLimit) {
			t.Fatalf("Manager.Serve = %v, want ErrSessionLimit", serr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Manager.Serve did not return after codeFull rejection")
	}

	// Active sessions A and B must remain completely undisturbed.
	if got := h.m.SessionCount(); got != 2 {
		t.Fatalf("SessionCount = %d, want 2", got)
	}
	for _, tc := range []struct {
		name string
		cl   *Client
		sc   *VirtualConn
	}{
		{"A", clA, scA},
		{"B", clB, scB},
	} {
		msg := fmt.Sprintf("active-%s", tc.name)
		if _, err := tc.cl.Conn().Write([]byte(msg)); err != nil {
			t.Fatalf("%s Write: %v", tc.name, err)
		}
		if got := string(readN(t, tc.sc, len(msg))); got != msg {
			t.Fatalf("%s read = %q, want %q", tc.name, got, msg)
		}
	}
}

func TestServeOpenEvictionConcurrentRace(t *testing.T) {
	t.Parallel()
	const maxSessions = 4
	scfg := ServerDefaults()
	scfg.MaxSessions = maxSessions
	scfg.GraceTTL = 15 * time.Minute
	scfg.PreAuthGraceTTL = 15 * time.Minute

	m := NewManager(scfg)
	t.Cleanup(func() { _ = m.Close() })

	// Drain accepted sessions asynchronously.
	go func() {
		for {
			vc, err := m.Accept()
			if err != nil {
				return
			}
			go func(c *VirtualConn) {
				defer c.Close()
				_, _ = io.Copy(io.Discard, c)
			}(vc)
		}
	}()

	// Pre-fill all slots with detached sessions, then hammer concurrent OPENs
	// that simultaneously trigger eviction and detach.
	openAndDetach := func(owned bool) {
		cc, sc := net.Pipe()
		serveDone := make(chan error, 1)
		go func() { serveDone <- m.Serve(sc) }()

		var sid SID
		secret := make([]byte, SecretLen)
		// Unique per call via pointer/time + random.
		_, _ = rand.Read(sid[:])
		_, _ = rand.Read(secret)

		payload := encodeOpenPayload(sid, secret, DefaultClientMaxBackup)
		if err := writeMagic(cc); err != nil {
			_ = cc.Close()
			<-serveDone
			return
		}
		if err := writeFrame(cc, frameOpen, payload); err != nil {
			_ = cc.Close()
			<-serveDone
			return
		}
		_ = cc.SetReadDeadline(time.Now().Add(2 * time.Second))
		br := bufio.NewReader(cc)
		typ, _, err := readFrame(br)
		if err == nil && typ == frameOK && owned {
			m.AttachOwner(sid, "concurrent-owner")
		}
		_ = cc.Close()
		<-serveDone
	}

	for i := range maxSessions {
		openAndDetach(i%2 == 0)
	}

	var wg sync.WaitGroup
	const workers = 16
	const iters = 8
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range iters {
				openAndDetach((w+i)%2 == 0)
				if got := m.SessionCount(); got > maxSessions {
					t.Errorf("SessionCount = %d, exceeded MaxSessions=%d", got, maxSessions)
				}
			}
		}(w)
	}
	wg.Wait()

	if got := m.SessionCount(); got > maxSessions {
		t.Fatalf("final SessionCount = %d, want <= %d", got, maxSessions)
	}
}
