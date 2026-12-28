package resume

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestServeOpenEvictionPolicy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		ownerA    string
		ownerB    string
		evictB    bool // false = A evicted (oldest), true = B evicted (unowned preferred over older owned)
		checkReat bool // verify evicted client fails reattach with ErrInvalidSession
	}{
		{
			name:      "oldest_detached",
			ownerA:    "owner-a",
			ownerB:    "owner-b",
			evictB:    false,
			checkReat: true,
		},
		{
			name:   "unowned_before_older_owned",
			ownerA: "owner-a",
			ownerB: "",
			evictB: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

				// Open sessions A and B, attaching configured owners, and detach A strictly before B.
				a := openTrackedSession(t, h, ccfg)
				if tc.ownerA != "" {
					h.m.AttachOwner(a.sc.SID(), tc.ownerA)
				}
				if tc.evictB {
					a.cut()
					waitServerDetached(t, h.m, a.sc.SID())
					time.Sleep(15 * time.Millisecond)
				}
				b := openTrackedSession(t, h, ccfg)
				if tc.ownerB != "" {
					h.m.AttachOwner(b.sc.SID(), tc.ownerB)
				}
				if !tc.evictB {
					a.cut()
					waitServerDetached(t, h.m, a.sc.SID())
					time.Sleep(15 * time.Millisecond)
				}
				b.cut()
				waitServerDetached(t, h.m, b.sc.SID())

				if got := h.m.SessionCount(); got != 2 {
					t.Fatalf("SessionCount = %d, want 2", got)
				}

				// Opening C on a full table must evict the expected victim.
				c := openTrackedSession(t, h, ccfg)
				if got := h.m.SessionCount(); got != 2 {
					t.Fatalf("SessionCount after eviction = %d, want 2", got)
				}

				evicted, survivor := a, b
				if tc.evictB {
					evicted, survivor = b, a
				}

				// Evicted server VirtualConn terminates cleanly with ErrGraceExpired.
				assertReadErr(t, evicted.sc, 2*time.Second, ErrGraceExpired)

				if tc.checkReat {
					evicted.allowRedial(true)
					if !waitFor(2*time.Second, func() bool { return evicted.cl.s.isClosed() }) {
						t.Fatal("evicted client did not terminate on reattach attempt")
					}
					if err := evicted.cl.s.closeErrOf(); !errors.Is(err, ErrInvalidSession) {
						t.Fatalf("evicted client closeErr = %v, want ErrInvalidSession", err)
					}
				}

				// Surviving detached session must still be intact and reattach cleanly.
				survivor.allowRedial(true)
				if !waitFor(2*time.Second, func() bool { return survivor.cl.s.isConnected() }) {
					t.Fatal("surviving detached session did not reattach")
				}
				assertDeliver(t, survivor.cl.Conn(), survivor.sc, "survivor-lives")
				assertDeliver(t, c.cl.Conn(), c.sc, "hello-C")
			})
		})
	}
}

func TestServeOpenRejectsFullTableWhenAllConnected(t *testing.T) {
	t.Parallel()
	scfg := ServerDefaults()
	scfg.MaxSessions = 2
	scfg.GraceTTL = 15 * time.Minute
	h := newHarness(t, scfg)

	ccfg := ClientDefaults()
	a := openTrackedSession(t, h, ccfg)
	b := openTrackedSession(t, h, ccfg)

	// Both slots are actively connected: a 3rd OPEN must fail fast with ErrSessionTableFull.
	serveErrCh := make(chan error, 1)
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
	if runErr := clC.Run(ctxC); !errors.Is(runErr, ErrSessionTableFull) {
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
	assertDeliver(t, a.cl.Conn(), a.sc, "active-A")
	assertDeliver(t, b.cl.Conn(), b.sc, "active-B")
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
	serveEchoAccept(m)

	// Pre-fill all slots with detached sessions, then hammer concurrent OPENs
	// that simultaneously trigger eviction and detach.
	openAndDetach := func(owned bool) {
		cc, sc := net.Pipe()
		serveDone := make(chan error, 1)
		go func() { serveDone <- m.Serve(sc) }()

		var sid SID
		secret := make([]byte, SecretLen)
		_, _ = rand.Read(sid[:])
		_, _ = rand.Read(secret)

		payload := encodeOpenPayload(sid, secret, DefaultClientMaxBackup)
		if err := writeMagicAndFrame(cc, frameOpen, payload); err != nil {
			_ = cc.Close()
			<-serveDone
			return
		}
		_ = cc.SetReadDeadline(time.Now().Add(2 * time.Second))
		typ, _, err := readFrame(bufio.NewReader(cc))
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
	const workers, iters = 16, 8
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
