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
		assertDeliver(t, h.cl.Conn(), h.sc, "after the blip")
		h.close()
	})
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
			skip := min(len(b), c.magicRem)
			c.magicRem -= skip
			b = b[skip:]
			continue
		}
		if c.payloadRem > 0 {
			skip := min(uint32(len(b)), c.payloadRem)
			c.payloadRem -= skip
			b = b[skip:]
			continue
		}
		take := min(len(b), 5-c.hdrHave)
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
		ccfg := quietClientConfig()
		ccfg.WriteProbeDelay = 80 * time.Millisecond
		ccfg.ProbeTimeout = 100 * time.Millisecond
		ccfg.Backoff = []time.Duration{10 * time.Millisecond}

		h := newSynctestHarness(t)
		h.start(h.dial, ccfg)
		h.confirmOpen()
		cc := h.cl.Conn()
		sc := h.sc

		assertDeliver(t, cc, sc, "before-")
		assertDeliver(t, sc, cc, "ok-")

		// Silently blackhole the transport without calling ProbeNow().
		h.stall()
		start := time.Now()
		assertDeliver(t, cc, sc, "after-stall")
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("recovery took %v, want < 2s (PingInterval/DeadTimeout are 1h)", elapsed)
		}
		if d := h.dials.Load(); d < 2 {
			t.Fatalf("dials = %d, want >= 2 (reattach after silent stall)", d)
		}
		if n := h.m.SessionCount(); n != 1 {
			t.Fatalf("server session count = %d, want 1", n)
		}

		assertDeliver(t, sc, cc, "recovered")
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
			var pings atomic.Int64
			clock := newFakeClock(time.Now())
			ccfg := quietClientConfig()
			ccfg.WriteProbeDelay = 150 * time.Millisecond
			ccfg.ProbeTimeout = 150 * time.Millisecond
			ccfg.now = clock.Now

			_, cl, sc, _, _ := connectWithDial(t, ServerDefaults(), ccfg, func(h *harness) DialFunc {
				return func() (net.Conn, error) {
					c, err := h.dial()
					if err != nil {
						return nil, err
					}
					return newFrameCountConn(c, &pings), nil
				}
			})
			cc := cl.Conn()
			gen0 := cl.s.genOf()

			for i := 0; i < 5; i++ {
				assertDeliver(t, cc, sc, "hello")
				if tc.replyPong {
					seqBefore := snapSession(cl.s).recvSeq
					sc.s.mu.Lock()
					sc.s.queueLocked(frame{typ: framePong})
					sc.s.mu.Unlock()
					if !waitFor(3*time.Second, func() bool {
						return snapSession(cl.s).recvSeq > seqBefore
					}) {
						t.Fatalf("iter %d client never received server framePong", i)
					}
				} else {
					assertDeliver(t, sc, cc, "hello")
				}
				clock.Advance(ccfg.WriteProbeDelay)
				if due, _ := cl.s.writeProbeDue(gen0); due {
					t.Fatalf("iter %d: stray write-probe after the peer replied", i)
				}
			}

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
		ccfg := quietClientConfig()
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
			if i%16 == 0 {
				wantSent := uint64((i + 1) * chunkSize)
				if !waitFor(3*time.Second, func() bool {
					return snapSession(h.cl.s).sent >= wantSent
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

		ccfg := quietClientConfig()
		ccfg.DeadTimeout = 5 * time.Second
		ccfg.WriteProbeDelay = 60 * time.Millisecond // deliberately < 220ms RTT
		ccfg.ProbeTimeout = 80 * time.Millisecond    // deliberately < 220ms RTT

		h.start(dial, ccfg)
		h.confirmOpen()
		sc := h.sc
		cc := h.cl.Conn()
		gen0 := h.cl.s.genOf()

		for range 3 {
			assertDeliver(t, cc, sc, "high-rtt-msg")
			assertDeliver(t, sc, cc, "high-rtt-msg")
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
	ccfg := quietClientConfig()
	ccfg.MaxInbuf = 1024
	ccfg.WriteProbeDelay = 50 * time.Millisecond
	ccfg.ProbeTimeout = 60 * time.Millisecond
	ccfg.now = clock.Now

	h, cl, sc, _ := connect(t, ServerDefaults(), ccfg)
	cc := cl.Conn()
	gen0 := cl.s.genOf()

	serverPayload := bytes.Repeat([]byte("S"), 16*1024)
	srvWriteDone := make(chan error, 1)
	go func() {
		_, err := sc.Write(serverPayload)
		srvWriteDone <- err
	}()
	if !waitFor(3*time.Second, cl.s.backpressured) {
		t.Fatal("client never entered incoming backpressure")
	}

	clientPayload := []byte("client-while-backpressured")
	if _, err := cc.Write(clientPayload); err != nil {
		t.Fatalf("client write while backpressured: %v", err)
	}
	if !waitFor(3*time.Second, func() bool {
		return snapSession(cl.s).sent >= uint64(len(clientPayload))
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

	if gotServer := readN(t, cc, len(serverPayload)); !bytes.Equal(gotServer, serverPayload) {
		t.Fatal("server->client payload mismatch after backpressure drain")
	}
	if err := <-srvWriteDone; err != nil {
		t.Fatalf("server write: %v", err)
	}
	if gotClient := readN(t, sc, len(clientPayload)); !bytes.Equal(gotClient, clientPayload) {
		t.Fatalf("client->server payload = %q, want %q", gotClient, clientPayload)
	}
}

// TestOverlappingPingsFIFORTT proves overlapping PING frames match their PONGs
// in FIFO order (via OnRTT and SampleRTT) and cap pending timestamps cleanly.
func TestOverlappingPingsFIFORTT(t *testing.T) {
	t.Parallel()
	c1, s1 := net.Pipe()
	gp := newGatePongConn(s1)
	t.Cleanup(gp.releaseNow)

	clock := newFakeClock(time.Now())
	rttCh := make(chan time.Duration, 16)
	ccfg := quietClientConfig()
	ccfg.OnRTT = func(d time.Duration) { rttCh <- d }
	ccfg.now = clock.Now

	_, cl, _, _, _ := connectWithDial(t, ServerDefaults(), ccfg, func(h *harness) DialFunc {
		go func() { _ = h.m.Serve(gp) }()
		return oneShotDial(c1)
	})
	// Drain initial OPEN OnRTT sample.
	select {
	case <-rttCh:
	case <-time.After(2 * time.Second):
		t.Fatal("missing initial OPEN OnRTT sample")
	}

	// Send PING #1 and wait until server starts writing PONG #1 (gated).
	cl.s.queuePing()
	waitSig(t, gp.seenCh, 2*time.Second, "server never sent PONG #1")

	// Advance 120ms before sending overlapping PING #2 via SampleRTT, then 30ms
	// after PING #2 is queued: when both PONGs arrive at T0+150ms, PING #1 sees
	// d1 = 150ms (>= 100ms) and PING #2 sees d2 = 30ms (> 0 and < d1-50ms).
	clock.Advance(120 * time.Millisecond)
	sampleCh := make(chan time.Duration, 1)
	go func() {
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer scancel()
		if d, ok := cl.SampleRTT(sctx); ok {
			sampleCh <- d
		}
	}()

	if !waitFor(2*time.Second, func() bool {
		cl.s.mu.Lock()
		defer cl.s.mu.Unlock()
		return len(cl.s.pingSent) >= 2
	}) {
		t.Fatal("timed out waiting for 2 overlapping PINGs in pingSent")
	}
	clock.Advance(30 * time.Millisecond)
	gp.releaseNow()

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

	// Verify bounded FIFO capacity (maxPendingPings = 16).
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
// initial 0-RTT OPEN is still awaiting frameOK (s.openPending == true).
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
			cfg := quietClientConfig()
			cfg.HandshakeTimeout = 10 * time.Second
			cfg.ProbeTimeout = 500 * time.Millisecond
			cfg.HedgeDelay = 100 * time.Millisecond
			cfg.Backoff = []time.Duration{50 * time.Millisecond}
			cfg.HedgeDial = func(context.Context) (net.Conn, func(), error) {
				hedgeCalls.Add(1)
				return nil, nil, errors.New("unexpected HedgeDial during openPending")
			}

			h.newClient(func() (net.Conn, error) {
				if dialN.Add(1) == 1 {
					c1, s1 := net.Pipe()
					h.track(c1, s1)
					h.serveWG.Add(1)
					go func() {
						defer h.serveWG.Done()
						br := bufio.NewReader(s1)
						if err := readMagic(br); err != nil {
							return
						}
						if _, _, err := readFrame(br); err != nil {
							return
						}
						close(openRead)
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
			const msg = "pipelined-before-ok"
			if _, err := h.cl.Conn().Write([]byte(msg)); err != nil {
				t.Fatalf("pipelined write: %v", err)
			}
			if !snapSession(h.cl.s).openPend {
				t.Fatal("expected openPending=true before ProbeNow")
			}

			probeStart := time.Now()
			h.cl.ProbeNow()

			sc := h.accept()
			if elapsed := time.Since(probeStart); elapsed >= 2*time.Second {
				t.Fatalf("reconnect after openPending ProbeNow took %v, want ~ProbeTimeout (500ms)", elapsed)
			}
			if got := string(readN(t, sc, len(msg))); got != msg {
				t.Fatalf("server read = %q, want %q", got, msg)
			}
			if h.cl.SID() == sidBefore {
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
			cfg := quietClientConfig()
			cfg.HandshakeTimeout = 10 * time.Second
			cfg.ProbeTimeout = 500 * time.Millisecond
			cfg.HedgeDelay = 100 * time.Millisecond
			cfg.HedgeDial = func(context.Context) (net.Conn, func(), error) {
				hedgeCalls.Add(1)
				return nil, nil, errors.New("unexpected HedgeDial during openPending")
			}

			c1, s1 := net.Pipe()
			h.track(c1)
			h.serve(delayOK(s1, 150*time.Millisecond, nil))

			h.newClient(func() (net.Conn, error) {
				if dialN.Add(1) > 1 {
					return nil, errors.New("unexpected redial")
				}
				return c1, nil
			}, cfg)
			h.run()
			h.waitReady()

			if !snapSession(h.cl.s).openPend {
				t.Fatal("expected openPending=true before frameOK")
			}
			gen0 := h.cl.s.genOf()

			h.cl.ProbeNow()
			h.accept()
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

// TestProbeNowWithAlive covers ProbeNow / ProbeNowWithAlive across healthy
// links, blackholed links, hedged-dial supersession, joining an in-flight
// probe, and waking a detached session from backoff.
func TestProbeNowWithAlive(t *testing.T) {
	t.Parallel()

	t.Run("Healthy", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ccfg := quietClientConfig()
			ccfg.ProbeTimeout = 150 * time.Millisecond
			ccfg.HedgeDelay = -1

			h := newSynctestHarness(t)
			h.start(h.dial, ccfg)
			h.confirmOpen()

			dialsBefore := h.dials.Load()
			alive := make(chan struct{}, 1)
			h.cl.ProbeNowWithAlive(func() { alive <- struct{}{} })

			waitSig(t, alive, time.Second, "onAlive did not fire on healthy transport")
			synctest.Wait()

			h.cl.probeMu.Lock()
			active := h.cl.activeProbe
			h.cl.probeMu.Unlock()
			if active != nil {
				t.Fatal("probe did not clear activeProbe on healthy transport")
			}
			if got := h.dials.Load(); got != dialsBefore {
				t.Fatalf("ProbeNow on healthy transport redialed %d time(s)", got-dialsBefore)
			}
			if !h.cl.Connected() {
				t.Fatal("ProbeNow disrupted a healthy transport")
			}
			assertDeliver(t, h.cl.Conn(), h.sc, "still alive")
			h.close()
		})
	})

	t.Run("BlackholedTimeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ccfg := quietClientConfig()
			ccfg.ProbeTimeout = 150 * time.Millisecond
			ccfg.HedgeDelay = -1

			h := newSynctestHarness(t)
			h.start(h.dial, ccfg)
			h.confirmOpen()
			h.stall()

			var aliveCount atomic.Int32
			start := time.Now()
			h.cl.ProbeNowWithAlive(func() { aliveCount.Add(1) })

			// Probe severs the dead transport and Run reattaches far under DeadTimeout.
			assertDeliver(t, h.cl.Conn(), h.sc, "after the roam")
			if d := time.Since(start); d > 3*time.Second {
				t.Fatalf("probe reconnect took %v, want a couple of probe windows", d)
			}
			synctest.Wait()
			if got := h.dials.Load(); got < 2 {
				t.Fatalf("dials = %d, want >= 2 after blackhole sever", got)
			}
			if got := aliveCount.Load(); got != 0 {
				t.Fatalf("onAlive fired %d time(s) on blackholed transport, want 0", got)
			}
			h.close()
		})
	})

	t.Run("SupersededByHedgedDial", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ccfg := quietClientConfig()
			ccfg.ProbeTimeout = 500 * time.Millisecond
			ccfg.HedgeDelay = 50 * time.Millisecond

			h := newSynctestHarness(t)
			var hedged atomic.Int32
			committed := make(chan struct{}, 1)
			ccfg.HedgeDial = func(context.Context) (net.Conn, func(), error) {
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

			waitSig(t, committed, ccfg.ProbeTimeout, "hedged dial did not commit before ProbeTimeout")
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
			ccfg := quietClientConfig()
			ccfg.ProbeTimeout = 500 * time.Millisecond
			ccfg.HedgeDelay = -1

			h := newSynctestHarness(t)
			c1, s1 := net.Pipe()
			h.track(c1)
			release := make(chan struct{})
			var passed atomic.Bool
			h.serve(&hookConn{
				Conn: s1,
				onRead: func([]byte) (int, error, bool) {
					if passed.Swap(true) {
						<-release
					}
					return 0, nil, false
				},
			})
			h.start(oneShotDial(c1), ccfg)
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
			waitSig(t, cb1Done, time.Second, "cb1 did not fire after releasing PONG")
			waitSig(t, cb2Done, time.Second, "cb2 did not fire after releasing PONG")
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
			ccfg := quietClientConfig()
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
			h.start(h.dial, ccfg)
			h.confirmOpen()

			ev := make(chan bool, 8)
			h.cl.OnTransport(func(up bool) { ev <- up })
			defer h.cl.OnTransport(nil)
			if !<-ev {
				t.Fatal("expected initial transport state up=true")
			}

			// Detach while offline so Run parks in the 10s backoff timer.
			h.setOffline(true)
			h.cut()
			select {
			case up := <-ev:
				if up {
					t.Fatal("expected detach event (up=false)")
				}
			case <-time.After(time.Second):
				t.Fatal("client did not detach")
			}
			waitSig(t, backoffEntered, time.Second, "client did not enter backoff")
			synctest.Wait()
			if h.cl.Connected() {
				t.Fatal("expected client detached")
			}

			var aliveCount atomic.Int32
			h.setOffline(false)
			start := time.Now()
			h.cl.ProbeNowWithAlive(func() { aliveCount.Add(1) })
			// Should wake retry immediately (far sooner than 10s backoff) without firing onAlive.
			select {
			case up := <-ev:
				if !up {
					t.Fatal("expected reattach event (up=true)")
				}
			case <-time.After(time.Second):
				t.Fatal("expected ProbeNowWithAlive to wake detached backoff")
			}
			if elapsed := time.Since(start); elapsed >= 2*time.Second {
				t.Fatalf("reattach took %v, expected < 2s after ProbeNow", elapsed)
			}
			synctest.Wait()
			if !h.cl.Connected() {
				t.Fatal("expected ProbeNowWithAlive to wake detached backoff")
			}
			if got := aliveCount.Load(); got != 0 {
				t.Fatalf("onAlive fired %d time(s) when detached, want 0", got)
			}
			assertDeliver(t, h.cl.Conn(), h.sc, "woke")
			h.close()
		})
	})
}

// TestWriteTriggeredProbeNotCancelledByStalePong verifies that an in-flight
// framePong replying to a PING sent before a data write does not cancel the
// write-triggered liveness probe when the transport silently blackholes.
func TestWriteTriggeredProbeNotCancelledByStalePong(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ccfg := quietClientConfig()
		ccfg.WriteProbeDelay = 80 * time.Millisecond
		ccfg.ProbeTimeout = 100 * time.Millisecond
		ccfg.Backoff = []time.Duration{10 * time.Millisecond}

		h := newSynctestHarness(t)
		releasePong := make(chan struct{})
		var (
			armPong  atomic.Bool
			holdOnce sync.Once
		)
		dial := func() (net.Conn, error) {
			c, err := h.dial()
			if err != nil {
				return nil, err
			}
			if h.dials.Load() == 1 {
				return &hookConn{
					Conn: c,
					afterRead: func(int, error) {
						if armPong.Load() {
							holdOnce.Do(func() { <-releasePong })
						}
					},
				}, nil
			}
			return c, nil
		}
		h.start(dial, ccfg)
		h.confirmOpen()

		// Arm the in-flight framePong trap on the client's first transport,
		// then send a PING at t0.
		armPong.Store(true)
		h.cl.s.queuePing()
		synctest.Wait()

		// Advance past t0, blackhole the transport, and write application data
		// at t1 > t0 so writeLoop arms awaitingSince = t1.
		time.Sleep(5 * time.Millisecond)
		h.stall()
		start := time.Now()
		if _, err := h.cl.Conn().Write([]byte("after-stall")); err != nil {
			t.Fatalf("write during stall: %v", err)
		}
		synctest.Wait()

		// Deliver the stale in-flight framePong (for the t0 PING) at t2 > t1.
		time.Sleep(2 * time.Millisecond)
		close(releasePong)
		synctest.Wait()

		if got := string(readN(t, h.sc, len("after-stall"))); got != "after-stall" {
			t.Fatalf("post-stall server read = %q, want %q", got, "after-stall")
		}
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("recovery took %v, want < 2s (PingInterval/DeadTimeout are 1h)", elapsed)
		}
		if d := h.dials.Load(); d < 2 {
			t.Fatalf("dials = %d, want >= 2 (reattach after silent stall)", d)
		}
		h.close()
	})
}
