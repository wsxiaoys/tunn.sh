package resume

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestHeartbeatDeadLink proves a silently dead transport is detected and the
// session reconnects.
func TestHeartbeatDeadLink(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ccfg := ClientDefaults()
		ccfg.PingInterval = 40 * time.Millisecond
		ccfg.DeadTimeout = 120 * time.Millisecond
		h := newSynctestHarness(t)
		h.start(h.dial, ccfg)
		h.confirmOpen()

		h.stall()

		// This byte is queued while the link is silently dead.
		msg := []byte("after the blip")
		if _, err := h.cl.Conn().Write(msg); err != nil {
			t.Fatal(err)
		}
		// The client's watchdog must sever the dead link and reattach; the byte then
		// arrives on the (same) server-side session.
		if got := readN(t, h.sc, len(msg)); !bytes.Equal(got, msg) {
			t.Fatalf("got %q after heartbeat reconnect", got)
		}
		h.close()
	})
}

// TestProbeNowSeverDeadLink proves a network change/wake probe reconnects a
// blackholed transport within the probe window instead of waiting out the full
// DeadTimeout: the transport goes silently dead (reads block, writes are
// dropped, the sockets stay open) and only ProbeNow may sever it.
func TestProbeNowSeverDeadLink(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ccfg := ClientDefaults()
		ccfg.PingInterval = time.Hour // no periodic ping: only the probe acts
		ccfg.DeadTimeout = time.Hour  // the watchdog must not be what severs it
		ccfg.ProbeTimeout = 150 * time.Millisecond

		h := newSynctestHarness(t)
		h.start(h.dial, ccfg)
		h.confirmOpen()

		h.stall()

		// A byte queued while the link is silently dead.
		msg := []byte("after the roam")
		if _, err := h.cl.Conn().Write(msg); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		h.cl.ProbeNow()

		// The probe severs the dead transport, Run reattaches, and the queued byte
		// arrives on the (same) server-side session — far under DeadTimeout.
		if got := readN(t, h.sc, len(msg)); !bytes.Equal(got, msg) {
			t.Fatalf("got %q after probe reconnect", got)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("probe reconnect took %v, want a couple of probe windows", d)
		}
		h.close()
	})
}

// TestProbeNowHealthyNoDisrupt proves a probe on a live transport is a no-op:
// the PING is answered within the window, so no reconnect happens and the
// session keeps serving.
func TestProbeNowHealthyNoDisrupt(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour
	ccfg.DeadTimeout = time.Hour
	ccfg.ProbeTimeout = 150 * time.Millisecond
	ccfg.now = clock.Now

	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()

	before := h.dials.Load()
	cl.ProbeNow()
	// Advance past the probe window; the probe's resolution is checked via
	// probeStatus (received frame / timestamp), so a healthy probe resolves
	// when the PONG is stamped rather than waiting out the real timer (which
	// remains the deadline for an unanswered probe).
	clock.Advance(4 * ccfg.ProbeTimeout)
	if !waitFor(3*time.Second, func() bool {
		cl.probeMu.Lock()
		defer cl.probeMu.Unlock()
		return cl.activeProbe == nil
	}) {
		t.Fatal("probe did not complete on a healthy transport")
	}

	if got := h.dials.Load(); got != before {
		t.Fatalf("ProbeNow on a healthy transport redialed %d time(s)", got-before)
	}
	if !cl.Connected() {
		t.Fatal("ProbeNow disrupted a healthy transport")
	}

	msg := []byte("still alive")
	if _, err := cc.Write(msg); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, sc, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("got %q after a no-op probe", got)
	}
}

// TestSampleRTTAndLastRTT proves the PING/PONG round-trip is measured and
// exposed both as an on-demand sample and as the last recorded value.
func TestSampleRTTAndLastRTT(t *testing.T) {
	t.Parallel()
	_, cl, _, _ := connect(t, ServerDefaults(), ClientDefaults())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d, ok := cl.SampleRTT(ctx)
	if !ok || d <= 0 {
		t.Fatalf("SampleRTT = %v,%v; want a positive sample", d, ok)
	}
	if got, ok2 := cl.LastRTT(); !ok2 || got <= 0 {
		t.Fatalf("LastRTT = %v,%v; want the recorded sample", got, ok2)
	}
}

// TestOnRTTReportsOpenAndPing proves Config.OnRTT fires immediately on the
// initial OPEN → OK round trip (before any keepalive ping) and again on each
// periodic PING → PONG.
func TestOnRTTReportsOpenAndPing(t *testing.T) {
	t.Parallel()
	samples := make(chan time.Duration, 16)
	ccfg := ClientDefaults()
	ccfg.PingInterval = 25 * time.Millisecond
	ccfg.OnRTT = func(d time.Duration) {
		select {
		case samples <- d:
		default:
		}
	}
	_, cl, _, _ := connect(t, ServerDefaults(), ccfg)

	// Expect at least two samples: initial OPEN → OK and a subsequent PING → PONG.
	for i := 0; i < 2; i++ {
		select {
		case d := <-samples:
			if d <= 0 {
				t.Fatalf("OnRTT sample %d = %v; want > 0", i, d)
			}
			if i == 0 {
				if last, ok := cl.LastRTT(); !ok || last <= 0 {
					t.Fatalf("LastRTT after OPEN = %v,%v; want a positive sample", last, ok)
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for OnRTT sample %d", i)
		}
	}
}

// TestProbeNowWakesDetachedBackoff proves that calling ProbeNow while a
// session is detached and sleeping in a long reconnect backoff wakes the timer
// immediately and reattaches without waiting out the backoff.
func TestProbeNowWakesDetachedBackoff(t *testing.T) {
	t.Parallel()
	h := newHarness(t, ServerDefaults())

	backoffEntered := make(chan struct{}, 1)
	ccfg := ClientDefaults()
	ccfg.Backoff = []time.Duration{10 * time.Second}
	ccfg.OnReconnect = func(st ReconnectState) {
		if st.Phase == "backoff" {
			select {
			case backoffEntered <- struct{}{}:
			default:
			}
		}
	}
	cl, err := NewClient(h.dial, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cl.Run(ctx) }()
	defer func() {
		cancel()
		_ = cl.Close()
		<-done
	}()

	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	sc := h.serverConn(t, 5*time.Second)

	ev := make(chan bool, 8)
	cl.OnTransport(func(up bool) { ev <- up })
	if !nextTransportEvent(t, ev) {
		t.Fatal("initial transport state = false, want true")
	}

	// Cut while offline so Run enters the 10s backoff timer.
	h.setOffline(true)
	h.cut()
	if nextTransportEvent(t, ev) {
		t.Fatal("expected detach event")
	}
	select {
	case <-backoffEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("client never entered backoff phase")
	}

	// Bring the network back and wake via ProbeNow: reattach must happen far
	// sooner than the 10s backoff.
	h.setOffline(false)
	start := time.Now()
	cl.ProbeNow()

	select {
	case up := <-ev:
		if !up {
			t.Fatal("expected reattach (up=true)")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ProbeNow did not wake detached backoff promptly")
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("reattach took %v, expected < 2s after ProbeNow", elapsed)
	}

	if _, err := cl.Conn().Write([]byte("woke")); err != nil {
		t.Fatalf("write after wake: %v", err)
	}
	if got := string(readN(t, sc, 4)); got != "woke" {
		t.Fatalf("server read = %q, want woke", got)
	}
}

// frameCountConn wraps a client net.Conn and parses the outgoing resume wire
// stream to count emitted frames by type without perturbing the transport.
type frameCountConn struct {
	net.Conn
	mu         sync.Mutex
	magicRem   int
	hdrBuf     [5]byte
	hdrHave    int
	payloadRem uint32
	pings      *atomic.Int64
}

func newFrameCountConn(c net.Conn, pings *atomic.Int64) *frameCountConn {
	return &frameCountConn{Conn: c, magicRem: magicLen, pings: pings}
}

func (c *frameCountConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.observe(p[:n])
	}
	return n, err
}

func (c *frameCountConn) observe(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(b) > 0 {
		if c.magicRem > 0 {
			skip := len(b)
			if skip > c.magicRem {
				skip = c.magicRem
			}
			c.magicRem -= skip
			b = b[skip:]
			continue
		}
		if c.payloadRem > 0 {
			skip := uint32(len(b))
			if skip > c.payloadRem {
				skip = c.payloadRem
			}
			c.payloadRem -= skip
			b = b[skip:]
			continue
		}
		need := 5 - c.hdrHave
		take := len(b)
		if take > need {
			take = need
		}
		copy(c.hdrBuf[c.hdrHave:], b[:take])
		c.hdrHave += take
		b = b[take:]
		if c.hdrHave == 5 {
			if c.hdrBuf[0] == framePing && c.pings != nil {
				c.pings.Add(1)
			}
			c.payloadRem = binary.BigEndian.Uint32(c.hdrBuf[1:5])
			c.hdrHave = 0
		}
	}
}

// TestWriteTriggeredProbeSilentBlackhole verifies that writing data over a
// silently stalled transport triggers an active liveness probe after
// WriteProbeDelay and recovers rapidly without calling ProbeNow() or waiting
// for DeadTimeout, with zero byte loss and zero duplication.
func TestWriteTriggeredProbeSilentBlackhole(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ccfg := ClientDefaults()
		ccfg.PingInterval = time.Hour
		ccfg.DeadTimeout = time.Hour
		ccfg.WriteProbeDelay = 80 * time.Millisecond
		ccfg.ProbeTimeout = 100 * time.Millisecond
		ccfg.Backoff = []time.Duration{10 * time.Millisecond}

		h := newSynctestHarness(t)
		h.start(h.dial, ccfg)
		h.confirmOpen()
		cc := h.cl.Conn()
		sc := h.sc

		// Baseline bidirectional traffic.
		if _, err := cc.Write([]byte("before-")); err != nil {
			t.Fatalf("baseline write: %v", err)
		}
		if got := string(readN(t, sc, len("before-"))); got != "before-" {
			t.Fatalf("baseline read = %q, want %q", got, "before-")
		}
		if _, err := sc.Write([]byte("ok-")); err != nil {
			t.Fatalf("baseline server write: %v", err)
		}
		if got := string(readN(t, cc, len("ok-"))); got != "ok-" {
			t.Fatalf("baseline client read = %q, want %q", got, "ok-")
		}

		// Silently blackhole the transport without calling ProbeNow().
		h.stall()
		start := time.Now()
		if _, err := cc.Write([]byte("after-stall")); err != nil {
			t.Fatalf("write during stall: %v", err)
		}

		got := string(readN(t, sc, len("after-stall")))
		elapsed := time.Since(start)
		if got != "after-stall" {
			t.Fatalf("post-stall server read = %q, want %q", got, "after-stall")
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("recovery took %v, want < 2s (PingInterval/DeadTimeout are 1h)", elapsed)
		}
		if d := h.dials.Load(); d < 2 {
			t.Fatalf("dials = %d, want >= 2 (reattach after silent stall)", d)
		}
		if n := h.m.SessionCount(); n != 1 {
			t.Fatalf("server session count = %d, want 1", n)
		}

		// Verify return direction also works cleanly with zero corruption.
		if _, err := sc.Write([]byte("recovered")); err != nil {
			t.Fatalf("post-recovery server write: %v", err)
		}
		if got := string(readN(t, cc, len("recovered"))); got != "recovered" {
			t.Fatalf("post-recovery client read = %q, want %q", got, "recovered")
		}
		h.close()
	})
}

// TestWriteTriggeredProbeCancelledByPeerFrame proves that on a healthy link
// where any peer frame (frameData or framePong) arrives within WriteProbeDelay,
// the pending write-triggered probe is cancelled and zero PING frames are sent
// on the wire.
func TestWriteTriggeredProbeCancelledByPeerFrame(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		replyPong bool
	}{
		{name: "frameData", replyPong: false},
		{name: "framePong", replyPong: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, ServerDefaults())
			var pings atomic.Int64
			dial := func() (net.Conn, error) {
				c, err := h.dial()
				if err != nil {
					return nil, err
				}
				return newFrameCountConn(c, &pings), nil
			}
			clock := newFakeClock(time.Now())
			ccfg := ClientDefaults()
			ccfg.PingInterval = time.Hour
			ccfg.DeadTimeout = time.Hour
			ccfg.WriteProbeDelay = 150 * time.Millisecond
			ccfg.ProbeTimeout = 150 * time.Millisecond
			ccfg.now = clock.Now

			cl, err := NewClient(dial, ccfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- cl.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				_ = cl.Close()
				<-done
			})
			select {
			case <-cl.Ready():
			case <-time.After(5 * time.Second):
				t.Fatal("client never became ready")
			}
			sc := h.serverConn(t, 5*time.Second)
			cc := cl.Conn()
			gen0 := cl.s.genOf()

			for i := 0; i < 5; i++ {
				msg := []byte("hello")
				if _, err := cc.Write(msg); err != nil {
					t.Fatalf("iter %d write: %v", i, err)
				}
				if got := string(readN(t, sc, len(msg))); got != "hello" {
					t.Fatalf("iter %d server read = %q, want hello", i, got)
				}
				if tc.replyPong {
					cl.s.mu.Lock()
					seqBefore := cl.s.recvSeq
					cl.s.mu.Unlock()
					// Queue a control framePong directly from the server session.
					sc.s.mu.Lock()
					sc.s.queueLocked(frame{typ: framePong})
					sc.s.mu.Unlock()
					if !waitFor(3*time.Second, func() bool {
						cl.s.mu.Lock()
						defer cl.s.mu.Unlock()
						return cl.s.recvSeq > seqBefore
					}) {
						t.Fatalf("iter %d client never received server framePong", i)
					}
				} else {
					if _, err := sc.Write(msg); err != nil {
						t.Fatalf("iter %d server echo write: %v", i, err)
					}
					if got := string(readN(t, cc, len(msg))); got != "hello" {
						t.Fatalf("iter %d client echo read = %q, want hello", i, got)
					}
				}
				clock.Advance(ccfg.WriteProbeDelay)
				if due, _ := cl.s.writeProbeDue(gen0); due {
					t.Fatalf("iter %d: stray write-probe after the peer replied", i)
				}
			}

			// Advance past WriteProbeDelay to verify no stray probe fires.
			clock.Advance(ccfg.WriteProbeDelay)
			if due, _ := cl.s.writeProbeDue(gen0); due {
				t.Fatal("stray write-probe after final peer reply")
			}
			if got := pings.Load(); got != 0 {
				t.Fatalf("sent %d PING frames on healthy link (%s replies), want 0", got, tc.name)
			}
		})
	}
}

// TestWriteTriggeredProbeBulkWriteThrottle verifies that sustained high-volume
// one-way writes (>1 MiB across 500+ chunks with no server app replies, only
// PONGs) throttle write-triggered probes via WriteProbeCooldown without
// spamming PINGs or disconnecting.
func TestWriteTriggeredProbeBulkWriteThrottle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		var pings atomic.Int64
		dial := func() (net.Conn, error) {
			c, err := h.dial()
			if err != nil {
				return nil, err
			}
			return newFrameCountConn(c, &pings), nil
		}
		ccfg := ClientDefaults()
		ccfg.PingInterval = time.Hour
		ccfg.DeadTimeout = time.Hour
		ccfg.WriteProbeDelay = 40 * time.Millisecond
		ccfg.ProbeTimeout = 100 * time.Millisecond
		ccfg.WriteProbeCooldown = 160 * time.Millisecond

		h.start(dial, ccfg)
		h.confirmOpen()
		sc := h.sc
		cc := h.cl.Conn()
		gen0 := h.cl.s.genOf()

		const (
			numChunks = 512
			chunkSize = 2048 // 1 MiB total
		)
		totalBytes := numChunks * chunkSize
		recvDone := make(chan []byte, 1)
		go func() {
			buf := make([]byte, totalBytes)
			if _, err := io.ReadFull(sc, buf); err != nil {
				t.Errorf("server ReadFull: %v", err)
				recvDone <- nil
				return
			}
			recvDone <- buf
		}()

		chunk := bytes.Repeat([]byte("A"), chunkSize)
		start := time.Now()
		for i := 0; i < numChunks; i++ {
			if _, err := cc.Write(chunk); err != nil {
				t.Fatalf("chunk %d write: %v", i, err)
			}
			// Spread 512 writes across 32 steps of 15ms (= 480ms virtual time)
			// so several WriteProbeDelay (40ms) and WriteProbeCooldown (160ms)
			// windows elapse and the real write-probe timer fires naturally.
			if i%16 == 0 {
				wantSent := uint64((i + 1) * chunkSize)
				if !waitFor(3*time.Second, func() bool {
					h.cl.s.mu.Lock()
					defer h.cl.s.mu.Unlock()
					return h.cl.s.sentOffset >= wantSent
				}) {
					t.Fatalf("writeLoop never flushed chunk %d (sentOffset < %d)", i, wantSent)
				}
				time.Sleep(15 * time.Millisecond)
			}
		}

		got := <-recvDone
		elapsed := time.Since(start)
		if len(got) != totalBytes {
			t.Fatalf("server received %d bytes, want %d", len(got), totalBytes)
		}
		if d := h.dials.Load(); d != 1 {
			t.Fatalf("dials = %d, want 1 (must not disconnect on healthy one-way stream)", d)
		}
		if g := h.cl.s.genOf(); g != gen0 {
			t.Fatalf("gen changed from %d to %d", gen0, g)
		}
		// Maximum allowed PINGs over 480ms with 160ms cooldown is 480/160 + 2 = 5.
		maxPings := int64(elapsed/ccfg.WriteProbeCooldown) + 2
		gotPings := pings.Load()
		t.Logf("PING count = %d over %v (cooldown %v, max %d)", gotPings, elapsed, ccfg.WriteProbeCooldown, maxPings)
		if gotPings < 1 || gotPings > maxPings {
			t.Fatalf("PING count = %d over %v (cooldown %v), want in [1, %d] (not proportional to %d writes)",
				gotPings, elapsed, ccfg.WriteProbeCooldown, maxPings, numChunks)
		}
		h.close()
	})
}

// TestWriteTriggeredProbeHighLatencyNoFalseSever proves that when a healthy
// link has RTT > WriteProbeDelay and ProbeTimeout, RTT-aware adaptation scales
// both timeouts upward so writes complete with zero reconnects.
func TestWriteTriggeredProbeHighLatencyNoFalseSever(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)
		const oneWay = 110 * time.Millisecond // ~220ms RTT
		dial := func() (net.Conn, error) {
			h.dials.Add(1)
			cc, sc := newDelayedPipe(oneWay)
			h.track(cc)
			h.serve(sc)
			return cc, nil
		}

		ccfg := ClientDefaults()
		ccfg.PingInterval = time.Hour
		ccfg.DeadTimeout = 5 * time.Second
		ccfg.WriteProbeDelay = 60 * time.Millisecond // deliberately < 220ms RTT
		ccfg.ProbeTimeout = 80 * time.Millisecond    // deliberately < 220ms RTT

		h.start(dial, ccfg)
		h.confirmOpen()
		sc := h.sc
		cc := h.cl.Conn()
		gen0 := h.cl.s.genOf()

		// Send several interactive writes and echo them back over the ~220ms RTT link.
		for i := 0; i < 3; i++ {
			msg := []byte("high-rtt-msg")
			if _, err := cc.Write(msg); err != nil {
				t.Fatalf("iter %d write: %v", i, err)
			}
			if got := string(readN(t, sc, len(msg))); got != "high-rtt-msg" {
				t.Fatalf("iter %d server read = %q", i, got)
			}
			if _, err := sc.Write(msg); err != nil {
				t.Fatalf("iter %d server write: %v", i, err)
			}
			if got := string(readN(t, cc, len(msg))); got != "high-rtt-msg" {
				t.Fatalf("iter %d client read = %q", i, got)
			}
		}

		if d := h.dials.Load(); d != 1 {
			t.Fatalf("dials = %d, want 1 (high-latency healthy link must not be severed)", d)
		}
		if g := h.cl.s.genOf(); g != gen0 {
			t.Fatalf("gen changed from %d to %d", gen0, g)
		}
		h.close()
	})
}

// TestWriteTriggeredProbeBackpressureNoFalseSever proves that when the client's
// incoming MaxInbuf is full (local reader paused), writing outgoing data does
// not falsely sever the transport even past WriteProbeDelay + ProbeTimeout.
func TestWriteTriggeredProbeBackpressureNoFalseSever(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	ccfg := ClientDefaults()
	ccfg.MaxInbuf = 1024
	ccfg.PingInterval = time.Hour
	ccfg.DeadTimeout = time.Hour
	ccfg.WriteProbeDelay = 50 * time.Millisecond
	ccfg.ProbeTimeout = 60 * time.Millisecond
	ccfg.now = clock.Now

	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()
	gen0 := cl.s.genOf()

	// Fill the client's incoming buffer while the client is not reading.
	serverPayload := bytes.Repeat([]byte("S"), 16*1024)
	srvWriteDone := make(chan error, 1)
	go func() {
		_, err := sc.Write(serverPayload)
		srvWriteDone <- err
	}()
	if !waitFor(3*time.Second, cl.s.backpressured) {
		t.Fatal("client never entered incoming backpressure")
	}

	// Write from client while backpressured, wait for writeLoop to flush the
	// chunk to the wire (where it would arm awaitingPeer if not backpressured),
	// then advance well past WriteProbeDelay + ProbeTimeout.
	clientPayload := []byte("client-while-backpressured")
	if _, err := cc.Write(clientPayload); err != nil {
		t.Fatalf("client write while backpressured: %v", err)
	}
	if !waitFor(3*time.Second, func() bool {
		cl.s.mu.Lock()
		defer cl.s.mu.Unlock()
		return cl.s.sentOffset >= uint64(len(clientPayload))
	}) {
		t.Fatal("client writeLoop never sent payload while backpressured")
	}
	clock.Advance(ccfg.WriteProbeDelay + ccfg.ProbeTimeout)
	if due, _ := cl.s.writeProbeDue(gen0); due {
		t.Fatal("probed under incoming backpressure")
	}

	if d := h.dials.Load(); d != 1 {
		t.Fatalf("dials = %d, want 1 (must not sever under incoming backpressure)", d)
	}
	if g := cl.s.genOf(); g != gen0 {
		t.Fatalf("gen changed from %d to %d", gen0, g)
	}

	// Drain both directions and verify zero dropped or corrupted bytes.
	gotServer := readN(t, cc, len(serverPayload))
	if !bytes.Equal(gotServer, serverPayload) {
		t.Fatal("server->client payload mismatch after backpressure drain")
	}
	if err := <-srvWriteDone; err != nil {
		t.Fatalf("server write: %v", err)
	}
	gotClient := readN(t, sc, len(clientPayload))
	if !bytes.Equal(gotClient, clientPayload) {
		t.Fatalf("client->server payload = %q, want %q", gotClient, clientPayload)
	}
}

// TestOverlappingPingsFIFORTT proves overlapping PING frames match their PONGs
// in FIFO order (via OnRTT and SampleRTT) and cap pending timestamps cleanly.
func TestOverlappingPingsFIFORTT(t *testing.T) {
	t.Parallel()
	m := NewManager(ServerDefaults())
	defer m.Close()

	c1, s1 := net.Pipe()
	gp := &gatePongConn{
		Conn:    s1,
		seenCh:  make(chan struct{}),
		release: make(chan struct{}),
	}
	go func() { _ = m.Serve(gp) }()

	clock := newFakeClock(time.Now())
	rttCh := make(chan time.Duration, 16)
	ccfg := ClientDefaults()
	ccfg.PingInterval = time.Hour
	ccfg.OnRTT = func(d time.Duration) { rttCh <- d }
	ccfg.now = clock.Now

	var dialed atomic.Bool
	cl, err := NewClient(func() (net.Conn, error) {
		if dialed.Swap(true) {
			return nil, errors.New("unexpected redial")
		}
		return c1, nil
	}, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = cl.Run(ctx) }()
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	sc, err := m.Accept()
	if err != nil {
		t.Fatalf("m.Accept: %v", err)
	}
	defer sc.Close()
	// Drain initial OPEN OnRTT sample.
	select {
	case <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("missing initial OPEN OnRTT sample")
	}

	// Send PING #1 and wait until server starts writing PONG #1 (gated).
	cl.s.queuePing()
	select {
	case <-gp.seenCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server never sent PONG #1")
	}

	// Advance 120ms before sending overlapping PING #2 via SampleRTT, then 30ms
	// after PING #2 is queued: when both PONGs arrive at T0+150ms, PING #1 sees
	// d1 = 150ms (>= 100ms) and PING #2 sees d2 = 30ms (> 0 and < d1-50ms).
	clock.Advance(120 * time.Millisecond)
	sampleCh := make(chan time.Duration, 1)
	go func() {
		sctx, scancel := context.WithTimeout(ctx, 3*time.Second)
		defer scancel()
		d, ok := cl.SampleRTT(sctx)
		if !ok {
			return
		}
		sampleCh <- d
	}()

	// Let PING #2 flush out of writeLoop while PONG #1 is still gated.
	if !waitFor(2*time.Second, func() bool {
		cl.s.mu.Lock()
		defer cl.s.mu.Unlock()
		return len(cl.s.pingSent) >= 2
	}) {
		t.Fatal("timed out waiting for 2 overlapping PINGs in pingSent")
	}
	clock.Advance(30 * time.Millisecond)
	close(gp.release)

	var d1, d2 time.Duration
	select {
	case d1 = <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnRTT #1")
	}
	select {
	case d2 = <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnRTT #2 (second PONG was dropped)")
	}
	select {
	case sd := <-sampleCh:
		if sd != d1 {
			t.Fatalf("SampleRTT = %s, want %s (first FIFO PONG)", sd, d1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SampleRTT did not receive PONG")
	}
	if d1 < 100*time.Millisecond {
		t.Fatalf("first PING RTT = %s, want >= 100ms (FIFO must not be overwritten by second PING)", d1)
	}
	if d2 <= 0 || d2 >= d1-50*time.Millisecond {
		t.Fatalf("second PING RTT = %s (first = %s), want positive and substantially shorter than first", d2, d1)
	}

	// Also verify bounded FIFO capacity (maxPendingPings = 16).
	s := newSession(SID{}, make([]byte, 32), ClientDefaults(), roleClient)
	s.mu.Lock()
	for range maxPendingPings + 4 {
		s.pushPingLocked(time.Now())
	}
	if len(s.pingSent) != maxPendingPings {
		s.mu.Unlock()
		t.Fatalf("len(pingSent) = %d, want %d", len(s.pingSent), maxPendingPings)
	}
	for i := range maxPendingPings {
		if _, ok := s.notePongLocked(); !ok {
			s.mu.Unlock()
			t.Fatalf("notePongLocked %d returned false", i)
		}
	}
	if _, ok := s.notePongLocked(); ok {
		s.mu.Unlock()
		t.Fatal("extra notePongLocked returned true after draining bounded FIFO")
	}
	if s.pingSent != nil {
		s.mu.Unlock()
		t.Fatalf("pingSent = %v, want nil after draining", s.pingSent)
	}
	s.mu.Unlock()
}

// TestProbeNowDuringOpenPending (B18) proves that ProbeNow() works while the
// initial 0-RTT OPEN is still awaiting frameOK (s.openPending == true):
//   - On a blackholed initial transport it does NOT launch HedgeDial, severs at
//     ProbeTimeout (well before HandshakeTimeout), rotates SID, and reconnects
//     cleanly delivering pipelined bytes.
//   - When frameOK arrives before ProbeTimeout, the probe resolves without
//     severing or redialing.
func TestProbeNowDuringOpenPending(t *testing.T) {
	t.Parallel()

	t.Run("blackholed-open-severs-at-probe-timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)

			var (
				dialN      atomic.Int32
				hedgeCalls atomic.Int32
				openRead   = make(chan struct{})
			)
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.HandshakeTimeout = 10 * time.Second
			cfg.ProbeTimeout = 500 * time.Millisecond
			cfg.HedgeDelay = 100 * time.Millisecond
			cfg.Backoff = []time.Duration{50 * time.Millisecond}
			cfg.HedgeDial = func(ctx context.Context) (net.Conn, func(), error) {
				hedgeCalls.Add(1)
				return nil, nil, errors.New("unexpected HedgeDial during openPending")
			}

			h.newClient(func() (net.Conn, error) {
				if dialN.Add(1) == 1 {
					// Blackhole initial transport: read frameOpen, never send frameOK.
					c1, s1 := net.Pipe()
					h.track(c1, s1)
					go func() {
						br := bufio.NewReader(s1)
						if err := readMagic(br); err != nil {
							return
						}
						if _, _, err := readFrame(br); err != nil {
							return
						}
						close(openRead)
						// Drain any pipelined DATA frames without replying.
						for {
							if _, _, err := readFrame(br); err != nil {
								return
							}
						}
					}()
					return c1, nil
				}
				c2, s2 := net.Pipe()
				h.track(c2)
				h.serve(s2)
				return c2, nil
			}, cfg)
			h.run()
			h.waitReady()
			<-openRead

			sidBefore := h.cl.SID()
			// Pipeline data while openPending is true.
			const msg = "pipelined-before-ok"
			if _, err := h.cl.Conn().Write([]byte(msg)); err != nil {
				t.Fatalf("pipelined write: %v", err)
			}

			// Verify openPending is true before calling ProbeNow.
			if _, openPending, _ := h.cl.s.connectedAndGen(); !openPending {
				t.Fatal("expected openPending=true before ProbeNow")
			}

			probeStart := time.Now()
			h.cl.ProbeNow()

			// Accept on the second (healthy) transport; must happen well before
			// HandshakeTimeout (10s).
			sc := h.accept()
			elapsed := time.Since(probeStart)
			if elapsed >= 2*time.Second {
				t.Fatalf("reconnect after openPending ProbeNow took %v, want ~ProbeTimeout (500ms)", elapsed)
			}
			if got := string(readN(t, sc, len(msg))); got != msg {
				t.Fatalf("server read = %q, want %q", got, msg)
			}
			if sidAfter := h.cl.SID(); sidAfter == sidBefore {
				t.Fatal("SID was not rotated after unconfirmed openPending sever")
			}
			if got := hedgeCalls.Load(); got != 0 {
				t.Fatalf("HedgeDial called %d times during openPending, want 0", got)
			}

			h.close()
		})
	})

	t.Run("frameOK-before-probe-timeout-resolves", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h := newSynctestHarness(t)

			var (
				dialN      atomic.Int32
				hedgeCalls atomic.Int32
			)
			cfg := ClientDefaults()
			cfg.PingInterval = time.Hour
			cfg.DeadTimeout = time.Hour
			cfg.HandshakeTimeout = 10 * time.Second
			cfg.ProbeTimeout = 500 * time.Millisecond
			cfg.HedgeDelay = 100 * time.Millisecond
			cfg.HedgeDial = func(ctx context.Context) (net.Conn, func(), error) {
				hedgeCalls.Add(1)
				return nil, nil, errors.New("unexpected HedgeDial during openPending")
			}

			// Delay frameOK by 150ms (< 500ms ProbeTimeout, > 100ms HedgeDelay).
			c1, s1 := net.Pipe()
			h.track(c1)
			h.serve(&delayOKConn{Conn: s1, delay: 150 * time.Millisecond})

			h.newClient(func() (net.Conn, error) {
				if dialN.Add(1) > 1 {
					return nil, errors.New("unexpected redial")
				}
				return c1, nil
			}, cfg)
			h.run()
			h.waitReady()

			if _, openPending, _ := h.cl.s.connectedAndGen(); !openPending {
				t.Fatal("expected openPending=true before frameOK")
			}
			gen0 := h.cl.s.genOf()

			h.cl.ProbeNow()
			h.accept()

			// Wait well past ProbeTimeout (500ms): frameOK arrived at 150ms so
			// the probe must have resolved without severing or hedging.
			time.Sleep(time.Second)

			if g := h.cl.s.genOf(); g != gen0 {
				t.Fatalf("gen changed from %d to %d after frameOK arrived before ProbeTimeout", gen0, g)
			}
			if !h.cl.Connected() {
				t.Fatal("session detached despite frameOK arriving before ProbeTimeout")
			}
			if got := dialN.Load(); got != 1 {
				t.Fatalf("dialN = %d, want 1", got)
			}
			if got := hedgeCalls.Load(); got != 0 {
				t.Fatalf("HedgeDial called %d times during openPending, want 0", got)
			}

			h.close()
		})
	})
}

func TestProbeNowWithAlive(t *testing.T) {
	t.Parallel()

	t.Run("Healthy", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ccfg := ClientDefaults()
			ccfg.PingInterval = time.Hour
			ccfg.DeadTimeout = time.Hour
			ccfg.ProbeTimeout = 200 * time.Millisecond
			ccfg.HedgeDelay = -1

			h := newSynctestHarness(t)
			h.start(h.dial, ccfg)
			h.confirmOpen()

			alive := make(chan struct{}, 1)
			h.cl.ProbeNowWithAlive(func() { alive <- struct{}{} })

			select {
			case <-alive:
			case <-time.After(time.Second):
				t.Fatal("onAlive did not fire on healthy transport")
			}
			h.close()
		})
	})

	t.Run("BlackholedTimeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ccfg := ClientDefaults()
			ccfg.PingInterval = time.Hour
			ccfg.DeadTimeout = time.Hour
			ccfg.ProbeTimeout = 150 * time.Millisecond
			ccfg.HedgeDelay = -1

			h := newSynctestHarness(t)
			h.start(h.dial, ccfg)
			h.confirmOpen()
			h.stall()

			var aliveCount atomic.Int32
			h.cl.ProbeNowWithAlive(func() { aliveCount.Add(1) })

			// Wait for ProbeTimeout to sever and Run to reattach.
			msg := []byte("recovered")
			if _, err := h.cl.Conn().Write(msg); err != nil {
				t.Fatal(err)
			}
			if got := readN(t, h.sc, len(msg)); !bytes.Equal(got, msg) {
				t.Fatalf("got %q, want %q", got, msg)
			}
			synctest.Wait()
			if got := aliveCount.Load(); got != 0 {
				t.Fatalf("onAlive fired %d time(s) on blackholed transport, want 0", got)
			}
			h.close()
		})
	})

	t.Run("SupersededByHedgedDial", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ccfg := ClientDefaults()
			ccfg.PingInterval = time.Hour
			ccfg.DeadTimeout = time.Hour
			ccfg.ProbeTimeout = 500 * time.Millisecond
			ccfg.HedgeDelay = 50 * time.Millisecond

			h := newSynctestHarness(t)
			var hedged atomic.Int32
			committed := make(chan struct{}, 1)
			ccfg.HedgeDial = func(ctx context.Context) (net.Conn, func(), error) {
				hedged.Add(1)
				c, err := h.dial()
				return c, func() {
					select {
					case committed <- struct{}{}:
					default:
					}
				}, err
			}
			h.start(h.dial, ccfg)
			h.confirmOpen()
			gen0 := h.cl.s.genOf()
			h.stall()

			var aliveCount atomic.Int32
			h.cl.ProbeNowWithAlive(func() { aliveCount.Add(1) })

			// Wait for the hedged dial to swap and commit before ProbeTimeout.
			select {
			case <-committed:
			case <-time.After(ccfg.ProbeTimeout):
				t.Fatal("hedged dial did not commit before ProbeTimeout")
			}
			synctest.Wait()

			if hedged.Load() == 0 {
				t.Fatal("expected HedgeDial to run")
			}
			if g := h.cl.s.genOf(); g == gen0 {
				t.Fatalf("gen stayed %d, expected hedged swap to advance generation", g)
			}
			if got := aliveCount.Load(); got != 0 {
				t.Fatalf("onAlive fired %d time(s) when superseded by hedged dial, want 0", got)
			}
			h.close()
		})
	})

	t.Run("JoinsInFlightProbe", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ccfg := ClientDefaults()
			ccfg.PingInterval = time.Hour
			ccfg.DeadTimeout = time.Hour
			ccfg.ProbeTimeout = 500 * time.Millisecond
			ccfg.HedgeDelay = -1

			h := newSynctestHarness(t)
			// Delay server responses slightly so the first probe stays in flight
			// when the second ProbeNowWithAlive joins it.
			var dialN atomic.Int32
			c1, s1 := net.Pipe()
			h.track(c1)
			release := make(chan struct{})
			go func() {
				// Forward OPEN/OK immediately, then gate subsequent client->server
				// frames until release is closed.
				h.serve(&gatedReadConn{Conn: s1, gate: release})
			}()
			h.start(func() (net.Conn, error) {
				if dialN.Add(1) > 1 {
					return nil, errors.New("unexpected redial")
				}
				return c1, nil
			}, ccfg)
			h.confirmOpen()

			var cb1, cb2 atomic.Int32
			cb1Done := make(chan struct{}, 1)
			cb2Done := make(chan struct{}, 1)
			h.cl.ProbeNowWithAlive(func() {
				if cb1.Add(1) == 1 {
					cb1Done <- struct{}{}
				}
			})
			synctest.Wait()
			// Second call while first probe is still in flight joins it.
			h.cl.ProbeNowWithAlive(func() {
				if cb2.Add(1) == 1 {
					cb2Done <- struct{}{}
				}
			})
			synctest.Wait()

			if cb1.Load() != 0 || cb2.Load() != 0 {
				t.Fatalf("callbacks fired prematurely: cb1=%d cb2=%d", cb1.Load(), cb2.Load())
			}

			close(release)
			for name, ch := range map[string]<-chan struct{}{"cb1": cb1Done, "cb2": cb2Done} {
				select {
				case <-ch:
				case <-time.After(time.Second):
					t.Fatalf("%s did not fire after releasing PONG", name)
				}
			}
			synctest.Wait()

			if cb1.Load() != 1 || cb2.Load() != 1 {
				t.Fatalf("callbacks = (%d, %d), want (1, 1)", cb1.Load(), cb2.Load())
			}
			h.close()
		})
	})

	t.Run("AlreadyDetached", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			backoffEntered := make(chan struct{}, 1)
			ccfg := ClientDefaults()
			ccfg.PingInterval = time.Hour
			ccfg.DeadTimeout = time.Hour
			ccfg.ProbeTimeout = 150 * time.Millisecond
			ccfg.HedgeDelay = -1
			ccfg.Backoff = []time.Duration{10 * time.Second}
			ccfg.OnReconnect = func(st ReconnectState) {
				if st.Phase == "backoff" {
					select {
					case backoffEntered <- struct{}{}:
					default:
					}
				}
			}

			h := newSynctestHarness(t)
			var allowDial atomic.Bool
			allowDial.Store(true)
			h.start(func() (net.Conn, error) {
				if !allowDial.Load() {
					return nil, errors.New("offline")
				}
				return h.dial()
			}, ccfg)
			h.confirmOpen()

			ev := make(chan bool, 8)
			h.cl.OnTransport(func(up bool) { ev <- up })
			defer h.cl.OnTransport(nil)
			if !<-ev {
				t.Fatal("expected initial transport state up=true")
			}

			// Detach the transport while dial fails so client parks in backoff.
			allowDial.Store(false)
			h.cut()
			select {
			case up := <-ev:
				if up {
					t.Fatal("expected detach event (up=false)")
				}
			case <-time.After(time.Second):
				t.Fatal("client did not detach")
			}
			select {
			case <-backoffEntered:
			case <-time.After(time.Second):
				t.Fatal("client did not enter backoff")
			}
			synctest.Wait()
			if h.cl.Connected() {
				t.Fatal("expected client detached")
			}

			var aliveCount atomic.Int32
			allowDial.Store(true)
			h.cl.ProbeNowWithAlive(func() { aliveCount.Add(1) })
			// Should wake retry immediately (well before 10s backoff) without firing onAlive.
			select {
			case up := <-ev:
				if !up {
					t.Fatal("expected reattach event (up=true)")
				}
			case <-time.After(time.Second):
				t.Fatal("expected ProbeNowWithAlive to wake detached backoff")
			}
			synctest.Wait()
			if !h.cl.Connected() {
				t.Fatal("expected ProbeNowWithAlive to wake detached backoff")
			}
			if got := aliveCount.Load(); got != 0 {
				t.Fatalf("onAlive fired %d time(s) when detached, want 0", got)
			}
			h.close()
		})
	})
}

// gatedReadConn passes reads through until gate is created and closed; after
// the first read (OPEN) completes, subsequent reads block until gate closes.
type gatedReadConn struct {
	net.Conn
	gate     <-chan struct{}
	passOnce sync.Once
	passed   atomic.Bool
}

func (g *gatedReadConn) Read(b []byte) (int, error) {
	if g.passed.Load() {
		<-g.gate
	} else {
		g.passOnce.Do(func() { g.passed.Store(true) })
	}
	return g.Conn.Read(b)
}

// holdNextReadConn buffers one Read result from the underlying conn and holds
// returning it until release is closed, simulating an in-flight peer frame.
type holdNextReadConn struct {
	net.Conn
	arm     atomic.Bool
	release chan struct{}
	once    sync.Once
}

func (c *holdNextReadConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.arm.Load() {
		c.once.Do(func() { <-c.release })
	}
	return n, err
}

// TestWriteTriggeredProbeNotCancelledByStalePong verifies that an in-flight
// framePong replying to a PING sent before a data write does not cancel the
// write-triggered liveness probe when the transport silently blackholes.
func TestWriteTriggeredProbeNotCancelledByStalePong(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ccfg := ClientDefaults()
		ccfg.PingInterval = time.Hour
		ccfg.DeadTimeout = time.Hour
		ccfg.WriteProbeDelay = 80 * time.Millisecond
		ccfg.ProbeTimeout = 100 * time.Millisecond
		ccfg.Backoff = []time.Duration{10 * time.Millisecond}

		h := newSynctestHarness(t)
		releasePong := make(chan struct{})
		var firstConn *holdNextReadConn
		dial := func() (net.Conn, error) {
			c, err := h.dial()
			if err != nil {
				return nil, err
			}
			if h.dials.Load() == 1 {
				firstConn = &holdNextReadConn{Conn: c, release: releasePong}
				return firstConn, nil
			}
			return c, nil
		}
		h.start(dial, ccfg)
		h.confirmOpen()
		cc := h.cl.Conn()
		sc := h.sc

		// Arm the in-flight framePong trap on the client's first transport,
		// then send a PING at t0. The server replies with framePong, which
		// blocks in firstConn.Read until releasePong is closed.
		firstConn.arm.Store(true)
		h.cl.s.queuePing()
		synctest.Wait()

		// Advance past t0, blackhole the transport, and write application data
		// at t1 > t0 so writeLoop arms awaitingSince = t1.
		time.Sleep(5 * time.Millisecond)
		h.stall()
		start := time.Now()
		if _, err := cc.Write([]byte("after-stall")); err != nil {
			t.Fatalf("write during stall: %v", err)
		}
		synctest.Wait()

		// Deliver the stale in-flight framePong (for the t0 PING) at t2 > t1.
		time.Sleep(2 * time.Millisecond)
		close(releasePong)
		synctest.Wait()

		got := string(readN(t, sc, len("after-stall")))
		elapsed := time.Since(start)
		if got != "after-stall" {
			t.Fatalf("post-stall server read = %q, want %q", got, "after-stall")
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("recovery took %v, want < 2s (PingInterval/DeadTimeout are 1h)", elapsed)
		}
		if d := h.dials.Load(); d < 2 {
			t.Fatalf("dials = %d, want >= 2 (reattach after silent stall)", d)
		}
		h.close()
	})
}
