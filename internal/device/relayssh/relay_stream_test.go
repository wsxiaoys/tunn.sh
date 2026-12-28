package relayssh

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

func startStreamSignalRelay(t *testing.T, onSignal func(connNum int32, ch ssh.Channel)) *testSSHRelay {
	t.Helper()
	return startTestSSHRelay(t, testSSHRelayOpts{
		publicKeyAuth: true,
		onExec: func(connNum int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			if r.WantReply {
				_ = r.Reply(true, nil)
			}
			if cmd == "signal" {
				onSignal(connNum, ch)
			}
		},
	})
}

func TestRelayClientStreamTrickleAndAggregate(t *testing.T) {
	t.Parallel()

	releaseSecond := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSecond) }) }
	defer release()

	srv := startStreamSignalRelay(t, func(_ int32, ch ssh.Channel) {
		serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
			if req.Op != proto.SignalOpRelay {
				return true
			}
			go func(id uint64) {
				write(signalRespOK(id, true, link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r-fast"}}}))
				<-releaseSecond
				write(signalRespOK(id, true, link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r-slow", Amp: true}}}))
				write(signalRespOK(id, false, link.RelayResp{OK: true}))
			}(req.ID)
			return true
		})
	})

	cl := NewRelayClient(srv.cfg(t, nil))

	// 1. RelayStream delivers r-fast immediately before releaseSecond is closed.
	gotCh := make(chan link.RelayOffer, 4)
	type streamRes struct {
		term link.RelayResp
		err  error
	}
	done := make(chan streamRes, 1)
	go func() {
		term, err := cl.RelayStream(t.Context(), link.RelayReq{}, func(off link.RelayOffer) bool {
			gotCh <- off
			return true
		})
		done <- streamRes{term, err}
	}()

	if off1 := waitChan(t, gotCh, 2*time.Second, "first streamed offer"); off1.Name != "r-fast" || off1.Amp {
		t.Fatalf("first offer = %+v, want r-fast Amp=false", off1)
	}
	release()
	if off2 := waitChan(t, gotCh, 2*time.Second, "second streamed offer"); off2.Name != "r-slow" || !off2.Amp {
		t.Fatalf("second offer = %+v, want r-slow Amp=true", off2)
	}
	if res := waitChan(t, done, 2*time.Second, "RelayStream terminal frame"); res.err != nil || !res.term.OK {
		t.Fatalf("RelayStream terminal = (%+v, %v), want OK", res.term, res.err)
	}

	// 2. Legacy Relay() aggregates all streamed frames cleanly.
	agg, err := cl.Relay(t.Context(), link.RelayReq{})
	if err != nil {
		t.Fatalf("Relay(): %v", err)
	}
	if !agg.OK || len(agg.Relays) != 2 || agg.Relays[0].Name != "r-fast" || agg.Relays[1].Name != "r-slow" {
		t.Fatalf("Relay() aggregated = %+v, want [r-fast, r-slow]", agg)
	}
}

func TestRelayClientStreamTerminalNoRelay(t *testing.T) {
	t.Parallel()

	srv := startStreamSignalRelay(t, func(_ int32, ch ssh.Channel) {
		serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
			write(signalRespOK(req.ID, false, link.RelayResp{Error: "no peer relay available", Code: link.ErrCodeNoRelay}))
			return true
		})
	})

	cl := NewRelayClient(srv.cfg(t, nil))
	called := 0
	term, err := cl.RelayStream(t.Context(), link.RelayReq{}, func(link.RelayOffer) bool {
		called++
		return true
	})
	if err != nil {
		t.Fatalf("RelayStream err = %v, want nil", err)
	}
	if called != 0 || term.OK || term.Code != link.ErrCodeNoRelay {
		t.Fatalf("RelayStream = (%+v, called=%d), want no_relay with 0 offers", term, called)
	}
}

func TestRelayClientStreamCancelAndEarlyStopKeepSharedMuxHealthy(t *testing.T) {
	t.Parallel()

	var muxSessions atomic.Int32
	releaseTail := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTail) }) }
	defer release()

	srv := startStreamSignalRelay(t, func(_ int32, ch ssh.Channel) {
		muxSessions.Add(1)
		serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
			switch req.Op {
			case proto.SignalOpRelay:
				go func(id uint64) {
					write(signalRespOK(id, true, link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r1"}}}))
					<-releaseTail
					write(signalRespOK(id, true, link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r2"}}}))
					write(signalRespOK(id, false, link.RelayResp{OK: true}))
				}(req.ID)
			case proto.SignalOpResolve:
				go func(id uint64) {
					write(signalRespOK(id, false, proto.ResolveInfo{Name: "gpu", Candidates: []link.Candidate{}}))
				}(req.ID)
			}
			return true
		})
	})

	cl := NewRelayClient(srv.cfg(t, nil))

	// 1. Caller cancels context after receiving first More:true offer.
	cancelCtx, cancel := context.WithCancel(t.Context())
	gotFirst := make(chan struct{})
	_, err := cl.RelayStream(cancelCtx, link.RelayReq{}, func(link.RelayOffer) bool {
		close(gotFirst)
		cancel()
		return true
	})
	<-gotFirst
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RelayStream err = %v, want context.Canceled", err)
	}

	// Sibling Resolve on the exact same shared mux must still succeed without redialing.
	if info, err := cl.Resolve(t.Context()); err != nil || info.Name != "gpu" {
		t.Fatalf("Resolve after canceled stream = (%+v, %v), want gpu", info, err)
	}

	// 2. Callback returns false (early stop) after first More:true offer.
	var stoppedCount int
	term, err := cl.RelayStream(t.Context(), link.RelayReq{}, func(link.RelayOffer) bool {
		stoppedCount++
		return false
	})
	if err != nil || !term.OK || stoppedCount != 1 {
		t.Fatalf("early-stop RelayStream = (%+v, %v, count=%d), want OK with 1 offer", term, err, stoppedCount)
	}

	// Release trailing server frames for abandoned IDs; readLoop must ignore them cleanly.
	release()
	if info, err := cl.Resolve(t.Context()); err != nil || info.Name != "gpu" {
		t.Fatalf("Resolve after early-stop trailing frames = (%+v, %v), want gpu", info, err)
	}
	if got := muxSessions.Load(); got != 1 {
		t.Fatalf("signal mux sessions opened = %d, want 1 (shared mux stayed alive)", got)
	}
}

func TestRelayClientStreamUpstreamEOFMidStream(t *testing.T) {
	t.Parallel()

	var relayReqs atomic.Int32
	srv := startStreamSignalRelay(t, func(_ int32, ch ssh.Channel) {
		serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
			if req.Op != proto.SignalOpRelay {
				return true
			}
			n := relayReqs.Add(1)
			write(signalRespOK(req.ID, true, link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r-before-eof"}}}))
			if n == 1 {
				_ = ch.Close()
				return false
			}
			write(signalRespOK(req.ID, false, link.RelayResp{OK: true}))
			return true
		})
	})

	cl := NewRelayClient(srv.cfg(t, nil))

	var got []string
	_, err := cl.RelayStream(t.Context(), link.RelayReq{}, func(off link.RelayOffer) bool {
		got = append(got, off.Name)
		return true
	})
	if err == nil {
		t.Fatal("mid-stream EOF returned nil error, want upstream error")
	}
	if len(got) != 1 || got[0] != "r-before-eof" {
		t.Fatalf("offers before EOF = %v, want [r-before-eof]", got)
	}
	if relayReqs.Load() != 1 {
		t.Fatalf("relay requests issued = %d, want 1 (must not retry mid-stream after emitting offers)", relayReqs.Load())
	}

	// Subsequent call must reconnect cleanly on a fresh connection.
	got = nil
	term, err := cl.RelayStream(t.Context(), link.RelayReq{}, func(off link.RelayOffer) bool {
		got = append(got, off.Name)
		return true
	})
	if err != nil || !term.OK || len(got) != 1 || got[0] != "r-before-eof" {
		t.Fatalf("follow-up RelayStream = (%+v, %v, %v), want clean reconnect", term, err, got)
	}
}
