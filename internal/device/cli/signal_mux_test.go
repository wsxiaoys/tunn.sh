package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

// TestSignalMuxCancelInFlightOpenOnDropUpstream proves dropUpstream(nil)
// cancels an in-flight openUp call immediately (releasing upOpenMu without
// lock inversion) so a subsequent caller can open a fresh upstream.
func TestSignalMuxCancelInFlightOpenOnDropUpstream(t *testing.T) {
	t.Parallel()
	ln := newPipeListener()
	t.Cleanup(func() { _ = ln.Close() })

	openEntered := make(chan struct{})
	openCanceled := make(chan struct{})
	var opens atomic.Int32

	p := newSignalMux(context.Background(), ln, nil, func(ctx context.Context) (signalUpstream, func(), error) {
		n := opens.Add(1)
		if n == 1 {
			close(openEntered)
			<-ctx.Done()
			close(openCanceled)
			return nil, nil, ctx.Err()
		}
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		go serveFakeSignalUpstream(remote, func(req proto.SignalReq, write func(proto.SignalResp)) {
			payload, _ := json.Marshal(map[string]string{"target": req.Target, "attempt": "2"})
			write(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
		})
		return local, nil, nil
	}, time.Minute, signalMuxOptions{persistent: true, pingThreshold: -1})
	t.Cleanup(func() { p.stop(context.Canceled) })

	c1, err := ln.dial()
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	t.Cleanup(func() { _ = c1.Close() })

	resp1Ch := make(chan proto.SignalResp, 1)
	go func() {
		resp1Ch <- roundTripConn(t, c1, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
	}()

	select {
	case <-openEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("openUp never started")
	}

	if !p.dropUpstream(nil) {
		t.Fatal("dropUpstream(nil) returned false while openUp was in flight, want true")
	}

	select {
	case <-openCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight openUp context was not canceled by dropUpstream(nil)")
	}

	select {
	case resp1 := <-resp1Ch:
		if resp1.OK || resp1.Error != proto.SignalUnavailable {
			t.Fatalf("caller 1 resp = %+v, want SignalUnavailable", resp1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller 1 did not receive response after dropUpstream(nil)")
	}

	// Next caller immediately opens a fresh upstream and succeeds.
	c2, err := ln.dial()
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()
	resp2 := roundTripConn(t, c2, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
	if !resp2.OK || !strings.Contains(string(resp2.Payload), `"attempt":"2"`) {
		t.Fatalf("caller 2 resp = %+v, want OK attempt 2", resp2)
	}
}

// TestSignalMuxCancelInFlightOpenOnWakeLeavesLiveUpstreamIntact verifies that
// cancelInFlightOpen cancels a blocked in-flight openUp but leaves an already
// live p.up completely untouched.
func TestSignalMuxCancelInFlightOpenOnWakeLeavesLiveUpstreamIntact(t *testing.T) {
	t.Parallel()
	ln := newPipeListener()
	t.Cleanup(func() { _ = ln.Close() })

	openEntered := make(chan struct{})
	openCanceled := make(chan struct{})
	var opens atomic.Int32
	var liveClosed atomic.Bool

	p := newSignalMux(context.Background(), ln, nil, func(ctx context.Context) (signalUpstream, func(), error) {
		n := opens.Add(1)
		if n == 1 {
			close(openEntered)
			<-ctx.Done()
			close(openCanceled)
			return nil, nil, ctx.Err()
		}
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		go serveFakeSignalUpstream(remote, func(req proto.SignalReq, write func(proto.SignalResp)) {
			payload, _ := json.Marshal(map[string]string{"target": req.Target})
			write(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
		})
		return local, func() { liveClosed.Store(true) }, nil
	}, time.Minute, signalMuxOptions{persistent: true, pingThreshold: -1})
	t.Cleanup(func() { p.stop(context.Canceled) })

	// 1. In-flight open is canceled by cancelInFlightOpen().
	c1, err := ln.dial()
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer c1.Close()
	resp1Ch := make(chan proto.SignalResp, 1)
	go func() {
		resp1Ch <- roundTripConn(t, c1, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
	}()
	select {
	case <-openEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("openUp never started")
	}
	if !p.cancelInFlightOpen() {
		t.Fatal("cancelInFlightOpen() returned false while openUp was in flight")
	}
	select {
	case <-openCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("openUp ctx not canceled by cancelInFlightOpen")
	}
	<-resp1Ch

	// 2. Live upstream is NOT dropped by cancelInFlightOpen().
	c2, err := ln.dial()
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()
	resp2 := roundTripConn(t, c2, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "node-1"})
	if !resp2.OK {
		t.Fatalf("resp2 = %+v, want OK", resp2)
	}
	if p.cancelInFlightOpen() {
		t.Fatal("cancelInFlightOpen() returned true when p.up is already live")
	}
	if liveClosed.Load() {
		t.Fatal("cancelInFlightOpen() closed already-live upstream")
	}
	resp3 := roundTripConn(t, c2, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "node-2"})
	if !resp3.OK {
		t.Fatalf("resp3 = %+v, want OK on live upstream", resp3)
	}
	if got := opens.Load(); got != 2 {
		t.Fatalf("opens = %d, want 2 (live upstream must be reused)", got)
	}
}

// TestSignalMuxCancelInFlightOpenOnRetire verifies signalOpRetire cancels a
// stale in-flight openUp (unconditional when Before.IsZero, or respecting
// openStarted against Before when non-zero) without touching a fresher open.
func TestSignalMuxCancelInFlightOpenOnRetire(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("before_zero_unconditional", func(t *testing.T) {
		t.Parallel()
		ln := newPipeListener()
		t.Cleanup(func() { _ = ln.Close() })

		openEntered := make(chan struct{})
		openCanceled := make(chan struct{})
		var wakeCalls atomic.Int32

		p := newSignalMux(context.Background(), ln, nil, func(ctx context.Context) (signalUpstream, func(), error) {
			close(openEntered)
			<-ctx.Done()
			close(openCanceled)
			return nil, nil, ctx.Err()
		}, time.Minute, signalMuxOptions{
			persistent:    true,
			pingThreshold: -1,
			now:           func() time.Time { return t0 },
			onRetireWake:  func() { wakeCalls.Add(1) },
		})
		t.Cleanup(func() { p.stop(context.Canceled) })

		c1, _ := ln.dial()
		defer c1.Close()
		resp1Ch := make(chan proto.SignalResp, 1)
		go func() {
			resp1Ch <- roundTripConn(t, c1, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		}()
		<-openEntered

		rc, _ := ln.dial()
		defer rc.Close()
		raw, _ := json.Marshal(signalRetireReq{})
		rresp := roundTripConn(t, rc, proto.SignalReq{ID: 1, Op: signalOpRetire, Payload: raw})
		var parsed signalRetireResp
		if !rresp.OK || json.Unmarshal(rresp.Payload, &parsed) != nil || !parsed.Retired || !parsed.Persistent {
			t.Fatalf("retire resp = %+v (parsed=%+v), want OK Retired=true Persistent=true", rresp, parsed)
		}
		select {
		case <-openCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("openUp not canceled by unconditional retire")
		}
		if wakeCalls.Load() != 1 {
			t.Fatalf("onRetireWake calls = %d, want 1", wakeCalls.Load())
		}
		resp1 := <-resp1Ch
		if resp1.OK {
			t.Fatalf("canceled caller unexpectedly succeeded: %+v", resp1)
		}
	})

	t.Run("before_respects_open_started", func(t *testing.T) {
		t.Parallel()
		ln := newPipeListener()
		t.Cleanup(func() { _ = ln.Close() })

		openEntered := make(chan struct{})
		releaseOpen := make(chan struct{})
		openCanceled := make(chan struct{})
		var wakeCalls atomic.Int32

		p := newSignalMux(context.Background(), ln, nil, func(ctx context.Context) (signalUpstream, func(), error) {
			close(openEntered)
			select {
			case <-ctx.Done():
				close(openCanceled)
				return nil, nil, ctx.Err()
			case <-releaseOpen:
				local, remote := net.Pipe()
				t.Cleanup(func() { _ = remote.Close() })
				go serveFakeSignalUpstream(remote, func(req proto.SignalReq, write func(proto.SignalResp)) {
					write(proto.SignalResp{ID: req.ID, OK: true})
				})
				return local, nil, nil
			}
		}, time.Minute, signalMuxOptions{
			persistent:    true,
			pingThreshold: -1,
			now:           func() time.Time { return t0 },
			onRetireWake:  func() { wakeCalls.Add(1) },
		})
		t.Cleanup(func() { p.stop(context.Canceled) })

		c1, _ := ln.dial()
		defer c1.Close()
		resp1Ch := make(chan proto.SignalResp, 1)
		go func() {
			resp1Ch <- roundTripConn(t, c1, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		}()
		<-openEntered

		// Retire with Before < openStarted must NOT cancel the fresher open.
		rc, _ := ln.dial()
		defer rc.Close()
		rawEarlier, _ := json.Marshal(signalRetireReq{Before: t0.Add(-time.Second)})
		r1 := roundTripConn(t, rc, proto.SignalReq{ID: 1, Op: signalOpRetire, Payload: rawEarlier})
		var parsed1 signalRetireResp
		if !r1.OK || json.Unmarshal(r1.Payload, &parsed1) != nil || parsed1.Retired || !parsed1.Persistent {
			t.Fatalf("earlier retire resp = %+v (parsed=%+v), want Retired=false Persistent=true", r1, parsed1)
		}
		if wakeCalls.Load() != 0 {
			t.Fatalf("onRetireWake called %d times on non-stale retire, want 0", wakeCalls.Load())
		}
		select {
		case <-openCanceled:
			t.Fatal("openUp was canceled despite Before < openStarted")
		default:
		}

		// Retire with Before > openStarted MUST cancel the stale open.
		rawLater, _ := json.Marshal(signalRetireReq{Before: t0.Add(time.Second)})
		r2 := roundTripConn(t, rc, proto.SignalReq{ID: 2, Op: signalOpRetire, Payload: rawLater})
		var parsed2 signalRetireResp
		if !r2.OK || json.Unmarshal(r2.Payload, &parsed2) != nil || !parsed2.Retired || !parsed2.Persistent {
			t.Fatalf("later retire resp = %+v (parsed=%+v), want Retired=true Persistent=true", r2, parsed2)
		}
		select {
		case <-openCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("openUp not canceled when Before > openStarted")
		}
		if wakeCalls.Load() != 1 {
			t.Fatalf("onRetireWake calls = %d, want 1", wakeCalls.Load())
		}
		resp1 := <-resp1Ch
		if resp1.OK {
			t.Fatalf("canceled caller unexpectedly succeeded: %+v", resp1)
		}
	})
}

// TestSignalMuxGenerationFencingDiscardsRacingOpen verifies that if openUp
// ignores context cancellation and returns a valid upstream after openGen was
// bumped, ensureUpstream refuses to install it, closes it, and runs onClose.
func TestSignalMuxGenerationFencingDiscardsRacingOpen(t *testing.T) {
	t.Parallel()
	ln := newPipeListener()
	t.Cleanup(func() { _ = ln.Close() })

	openEntered := make(chan struct{})
	allowStaleReturn := make(chan struct{})
	var staleOnCloseCalled atomic.Bool
	var staleConnClosed atomic.Bool
	var opens atomic.Int32

	p := newSignalMux(context.Background(), ln, nil, func(context.Context) (signalUpstream, func(), error) {
		n := opens.Add(1)
		if n == 1 {
			close(openEntered)
			<-allowStaleReturn
			local, remote := net.Pipe()
			go func() {
				var buf [1]byte
				_, _ = remote.Read(buf[:])
				staleConnClosed.Store(true)
				_ = remote.Close()
			}()
			return local, func() { staleOnCloseCalled.Store(true) }, nil
		}
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = remote.Close() })
		go serveFakeSignalUpstream(remote, func(req proto.SignalReq, write func(proto.SignalResp)) {
			payload, _ := json.Marshal(map[string]string{"gen": "fresh"})
			write(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
		})
		return local, nil, nil
	}, time.Minute, signalMuxOptions{persistent: true, pingThreshold: -1})
	t.Cleanup(func() { p.stop(context.Canceled) })

	c1, _ := ln.dial()
	defer c1.Close()
	resp1Ch := make(chan proto.SignalResp, 1)
	go func() {
		resp1Ch <- roundTripConn(t, c1, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
	}()

	<-openEntered
	if !p.dropUpstream(nil) {
		t.Fatal("dropUpstream(nil) returned false during open")
	}
	close(allowStaleReturn)

	resp1 := <-resp1Ch
	if resp1.OK || resp1.Error != proto.SignalUnavailable {
		t.Fatalf("stale racing open resp = %+v, want SignalUnavailable", resp1)
	}
	if !staleOnCloseCalled.Load() {
		t.Fatal("stale racing open onClose was not invoked")
	}
	eventually(t, 2*time.Second, "stale racing open stream closed", staleConnClosed.Load)

	// Subsequent caller opens a fresh upstream cleanly.
	c2, _ := ln.dial()
	defer c2.Close()
	resp2 := roundTripConn(t, c2, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
	if !resp2.OK || !strings.Contains(string(resp2.Payload), `"gen":"fresh"`) {
		t.Fatalf("fresh caller resp = %+v, want OK gen=fresh", resp2)
	}
}

// TestSignalMuxStopCancelsInFlightOpen verifies stop() cancels a blocked
// openUp without acquiring upOpenMu (no lock inversion / deadlock).
func TestSignalMuxStopCancelsInFlightOpen(t *testing.T) {
	t.Parallel()
	ln := newPipeListener()
	t.Cleanup(func() { _ = ln.Close() })

	openEntered := make(chan struct{})
	openDone := make(chan struct{})
	var wg sync.WaitGroup

	p := newSignalMux(context.Background(), ln, nil, func(ctx context.Context) (signalUpstream, func(), error) {
		close(openEntered)
		<-ctx.Done()
		close(openDone)
		return nil, nil, ctx.Err()
	}, time.Minute, signalMuxOptions{persistent: true, pingThreshold: -1})

	c1, _ := ln.dial()
	defer c1.Close()
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = proto.WriteSignalReq(c1, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		var resp proto.SignalResp
		_ = proto.ReadSignalResp(c1, &resp)
	}()

	<-openEntered
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- p.stop(errors.New("shutdown"))
	}()

	select {
	case <-openDone:
	case <-time.After(2 * time.Second):
		t.Fatal("openUp not canceled by stop()")
	}
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("stop() deadlocked while openUp held upOpenMu")
	}
	wg.Wait()
}
