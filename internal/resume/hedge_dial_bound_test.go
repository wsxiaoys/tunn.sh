package resume

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestHedgeDialTimeoutBoundsReconnect verifies that a speculative hedged dial
// that hangs is aborted after hedgeDialTimeout so it cannot hold up Run's
// reconnect dial past that window (for example, up to internal/dial's 5s
// relaySetupTimeout on a half-open pooled relay connection).
func TestHedgeDialTimeoutBoundsReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSynctestHarness(t)

		var (
			pongSeen    = make(chan struct{})
			releasePong = make(chan struct{})
			releaseOnce sync.Once
			hedgeAt     = make(chan time.Time, 1)
			hedgeErr    = make(chan error, 1)
			redialAt    = make(chan time.Time, 1)
		)
		unblockPong := func() { releaseOnce.Do(func() { close(releasePong) }) }
		defer unblockPong()

		cfg := ClientDefaults()
		cfg.PingInterval = time.Hour
		cfg.DeadTimeout = time.Hour
		cfg.ProbeTimeout = 2 * time.Second
		cfg.HedgeDelay = 400 * time.Millisecond
		cfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
			hedgeAt <- time.Now()
			<-hctx.Done()
			err := hctx.Err()
			hedgeErr <- err
			return nil, nil, err
		}

		var dialNum atomic.Int32
		h.start(func() (net.Conn, error) {
			switch dialNum.Add(1) {
			case 1:
				c1, s1 := net.Pipe()
				h.track(c1, s1)
				h.serve(&gatePongConn{Conn: s1, seenCh: pongSeen, release: releasePong})
				return c1, nil
			case 2:
				redialAt <- time.Now()
				c2, s2 := net.Pipe()
				h.track(c2, s2)
				h.serve(s2)
				return c2, nil
			default:
				return nil, errors.New("unexpected third dial")
			}
		}, cfg)
		h.confirmOpen()

		h.cl.ProbeNow()
		select {
		case <-pongSeen:
		case <-time.After(time.Second):
			t.Fatal("server never saw probe PING")
		}
		var hStart time.Time
		select {
		case hStart = <-hedgeAt:
		case <-time.After(time.Second):
			t.Fatal("HedgeDial did not start after HedgeDelay")
		}

		// 5s is internal/dial.relaySetupTimeout, the duration an unbounded
		// hedged dial stuck on a half-open pooled connection holds Run for.
		var rStart time.Time
		select {
		case rStart = <-redialAt:
		case <-time.After(5 * time.Second):
			t.Fatal("Run's reconnect dial stalled past 5s (internal/dial.relaySetupTimeout): hedged dial outlived its bound")
		}

		elapsed := rStart.Sub(hStart)
		if elapsed > hedgeDialTimeout+50*time.Millisecond || elapsed >= 4*time.Second {
			t.Fatalf("elapsed from hedge start to Run reconnect dial = %s, want <= %s and < 4s",
				elapsed, hedgeDialTimeout+50*time.Millisecond)
		}

		var hErr error
		select {
		case hErr = <-hedgeErr:
		case <-time.After(time.Second):
			t.Fatal("HedgeDial did not report its context error")
		}
		if !errors.Is(hErr, context.DeadlineExceeded) {
			t.Fatalf("HedgeDial hctx.Err() = %v, want context.DeadlineExceeded", hErr)
		}

		unblockPong()
		h.close()
	})
}
