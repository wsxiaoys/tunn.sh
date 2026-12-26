package relayssh

import (
	"bufio"
	"context"
	"encoding/json"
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
		br := bufio.NewReader(ch)
		var wmu sync.Mutex
		write := func(resp proto.SignalResp) {
			wmu.Lock()
			defer wmu.Unlock()
			_ = proto.WriteSignalResp(ch, resp)
		}
		for {
			var req proto.SignalReq
			if err := proto.ReadSignalReq(br, &req); err != nil {
				return
			}
			if req.Op != proto.SignalOpRelay {
				continue
			}
			go func(id uint64) {
				p1, _ := json.Marshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r-fast"}}})
				write(proto.SignalResp{ID: id, OK: true, More: true, Payload: p1})
				<-releaseSecond
				p2, _ := json.Marshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r-slow", Amp: true}}})
				write(proto.SignalResp{ID: id, OK: true, More: true, Payload: p2})
				pt, _ := json.Marshal(link.RelayResp{OK: true})
				write(proto.SignalResp{ID: id, OK: true, More: false, Payload: pt})
			}(req.ID)
		}
	})

	pool := &RelayPool{}
	defer pool.Close()
	cl := NewRelayClient(srv.cfg(t, pool))

	// 1. RelayStream delivers r-fast immediately before releaseSecond is closed.
	gotCh := make(chan link.RelayOffer, 4)
	done := make(chan struct {
		term link.RelayResp
		err  error
	}, 1)
	go func() {
		term, err := cl.RelayStream(t.Context(), link.RelayReq{}, func(off link.RelayOffer) bool {
			gotCh <- off
			return true
		})
		done <- struct {
			term link.RelayResp
			err  error
		}{term, err}
	}()

	select {
	case off1 := <-gotCh:
		if off1.Name != "r-fast" || off1.Amp {
			t.Fatalf("first offer = %+v, want r-fast Amp=false", off1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first streamed offer before second released")
	}

	release()
	select {
	case off2 := <-gotCh:
		if off2.Name != "r-slow" || !off2.Amp {
			t.Fatalf("second offer = %+v, want r-slow Amp=true", off2)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second streamed offer")
	}
	select {
	case res := <-done:
		if res.err != nil || !res.term.OK {
			t.Fatalf("RelayStream terminal = (%+v, %v), want OK", res.term, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RelayStream did not finish after terminal frame")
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
		br := bufio.NewReader(ch)
		for {
			var req proto.SignalReq
			if err := proto.ReadSignalReq(br, &req); err != nil {
				return
			}
			pt, _ := json.Marshal(link.RelayResp{Error: "no peer relay available", Code: link.ErrCodeNoRelay})
			_ = proto.WriteSignalResp(ch, proto.SignalResp{ID: req.ID, OK: true, More: false, Payload: pt})
		}
	})

	pool := &RelayPool{}
	defer pool.Close()
	cl := NewRelayClient(srv.cfg(t, pool))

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
		br := bufio.NewReader(ch)
		var wmu sync.Mutex
		write := func(resp proto.SignalResp) {
			wmu.Lock()
			defer wmu.Unlock()
			_ = proto.WriteSignalResp(ch, resp)
		}
		for {
			var req proto.SignalReq
			if err := proto.ReadSignalReq(br, &req); err != nil {
				return
			}
			switch req.Op {
			case proto.SignalOpRelay:
				go func(id uint64) {
					p1, _ := json.Marshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r1"}}})
					write(proto.SignalResp{ID: id, OK: true, More: true, Payload: p1})
					<-releaseTail
					p2, _ := json.Marshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r2"}}})
					write(proto.SignalResp{ID: id, OK: true, More: true, Payload: p2})
					pt, _ := json.Marshal(link.RelayResp{OK: true})
					write(proto.SignalResp{ID: id, OK: true, More: false, Payload: pt})
				}(req.ID)
			case proto.SignalOpResolve:
				go func(id uint64) {
					b, _ := json.Marshal(proto.ResolveInfo{Name: "gpu", Candidates: []link.Candidate{}})
					write(proto.SignalResp{ID: id, OK: true, Payload: b})
				}(req.ID)
			}
		}
	})

	pool := &RelayPool{}
	defer pool.Close()
	cl := NewRelayClient(srv.cfg(t, pool))

	// 1. Caller cancels context after receiving first More:true offer.
	cancelCtx, cancel := context.WithCancel(t.Context())
	gotFirst := make(chan struct{})
	_, err := cl.RelayStream(cancelCtx, link.RelayReq{}, func(off link.RelayOffer) bool {
		close(gotFirst)
		cancel()
		return true
	})
	<-gotFirst
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RelayStream err = %v, want context.Canceled", err)
	}

	// Sibling Resolve on the exact same shared mux must still succeed without redialing.
	info, err := cl.Resolve(t.Context())
	if err != nil || info.Name != "gpu" {
		t.Fatalf("Resolve after canceled stream = (%+v, %v), want gpu", info, err)
	}

	// 2. Callback returns false (early stop) after first More:true offer.
	var stoppedCount int
	term, err := cl.RelayStream(t.Context(), link.RelayReq{}, func(off link.RelayOffer) bool {
		stoppedCount++
		return false
	})
	if err != nil || !term.OK || stoppedCount != 1 {
		t.Fatalf("early-stop RelayStream = (%+v, %v, count=%d), want OK with 1 offer", term, err, stoppedCount)
	}

	// Release trailing server frames for abandoned IDs; readLoop must ignore them cleanly.
	release()

	info, err = cl.Resolve(t.Context())
	if err != nil || info.Name != "gpu" {
		t.Fatalf("Resolve after early-stop trailing frames = (%+v, %v), want gpu", info, err)
	}
	if got := muxSessions.Load(); got != 1 {
		t.Fatalf("signal mux sessions opened = %d, want 1 (shared mux stayed alive)", got)
	}
}

func TestRelayClientStreamUpstreamEOFMidStream(t *testing.T) {
	t.Parallel()

	var relayReqs atomic.Int32
	srv := startStreamSignalRelay(t, func(connNum int32, ch ssh.Channel) {
		br := bufio.NewReader(ch)
		for {
			var req proto.SignalReq
			if err := proto.ReadSignalReq(br, &req); err != nil {
				return
			}
			if req.Op == proto.SignalOpRelay {
				n := relayReqs.Add(1)
				p1, _ := json.Marshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r-before-eof"}}})
				_ = proto.WriteSignalResp(ch, proto.SignalResp{ID: req.ID, OK: true, More: true, Payload: p1})
				if n == 1 {
					// Drop the stream mid-flight without sending More:false.
					_ = ch.Close()
					return
				}
				pt, _ := json.Marshal(link.RelayResp{OK: true})
				_ = proto.WriteSignalResp(ch, proto.SignalResp{ID: req.ID, OK: true, More: false, Payload: pt})
			}
		}
	})

	pool := &RelayPool{}
	defer pool.Close()
	cl := NewRelayClient(srv.cfg(t, pool))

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
