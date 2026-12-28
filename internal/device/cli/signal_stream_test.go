package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/x/link"
)

func newDirectSockTransport(t *testing.T, onUpstream func(upRemote net.Conn)) *Transport {
	t.Helper()
	rtDir := shortTempDir(t, "sigcli")
	tr := &Transport{
		relay:  "tunn.sh",
		target: "gpu.tunn",
		signal: signalClient{
			runtimeDir: rtDir,
			sshCmd:     []string{"ssh"},
			spawnFn: func(string, string) error {
				return errors.New("unexpected proxy spawn")
			},
		},
	}
	sock := tr.signal.socketPath(tr.relay)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	t.Cleanup(func() { _ = upRemote.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveSignalMux(ctx, ln, upLocal, time.Minute, nil) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	go onUpstream(upRemote)
	return tr
}

func TestCLISignalMuxAndTransportRelayStreamTrickle(t *testing.T) {
	t.Parallel()

	releaseSecond := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSecond) }) }
	defer release()

	tr := newDirectSockTransport(t, func(upRemote net.Conn) {
		br := bufio.NewReader(upRemote)
		var wmu sync.Mutex
		write := func(resp proto.SignalResp) {
			wmu.Lock()
			defer wmu.Unlock()
			_ = proto.WriteSignalResp(upRemote, resp)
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
				p1, _ := json.Marshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "inroom-1"}}})
				write(proto.SignalResp{ID: id, OK: true, More: true, Payload: p1})
				<-releaseSecond
				p2, _ := json.Marshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "amp-1", Amp: true}}})
				write(proto.SignalResp{ID: id, OK: true, More: true, Payload: p2})
				pt, _ := json.Marshal(link.RelayResp{OK: true})
				write(proto.SignalResp{ID: id, OK: true, More: false, Payload: pt})
			}(req.ID)
		}
	})

	gotCh := make(chan link.RelayOffer, 4)
	done := make(chan struct {
		term link.RelayResp
		err  error
	}, 1)
	go func() {
		term, err := tr.RelayStream(t.Context(), link.RelayReq{}, func(off link.RelayOffer) bool {
			gotCh <- off
			return true
		})
		done <- struct {
			term link.RelayResp
			err  error
		}{term, err}
	}()

	// First offer must arrive before second is released.
	select {
	case off := <-gotCh:
		if off.Name != "inroom-1" || off.Amp {
			t.Fatalf("first offer = %+v, want inroom-1 Amp=false", off)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first streamed offer through cli signalMux")
	}

	release()
	select {
	case off := <-gotCh:
		if off.Name != "amp-1" || !off.Amp {
			t.Fatalf("second offer = %+v, want amp-1 Amp=true", off)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second streamed offer through cli signalMux")
	}
	select {
	case res := <-done:
		if res.err != nil || !res.term.OK {
			t.Fatalf("RelayStream terminal = (%+v, %v), want OK", res.term, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RelayStream did not complete after terminal frame")
	}

	// Legacy Relay() aggregates streamed offers cleanly.
	agg, err := tr.Relay(t.Context(), link.RelayReq{})
	if err != nil {
		t.Fatalf("Transport.Relay(): %v", err)
	}
	if !agg.OK || len(agg.Relays) != 2 || agg.Relays[0].Name != "inroom-1" || agg.Relays[1].Name != "amp-1" {
		t.Fatalf("Transport.Relay() = %+v, want [inroom-1, amp-1]", agg)
	}
}

func TestCLISignalStreamTerminalNoRelay(t *testing.T) {
	t.Parallel()

	tr := newDirectSockTransport(t, func(upRemote net.Conn) {
		br := bufio.NewReader(upRemote)
		for {
			var req proto.SignalReq
			if err := proto.ReadSignalReq(br, &req); err != nil {
				return
			}
			pt, _ := json.Marshal(link.RelayResp{Error: "no peer relay available", Code: link.ErrCodeNoRelay})
			_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: req.ID, OK: true, More: false, Payload: pt})
		}
	})

	called := 0
	term, err := tr.RelayStream(t.Context(), link.RelayReq{}, func(link.RelayOffer) bool {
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

func TestCLISignalStreamCancelKeepsSharedMuxHealthy(t *testing.T) {
	t.Parallel()

	releaseTail := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTail) }) }
	defer release()

	tr := newDirectSockTransport(t, func(upRemote net.Conn) {
		br := bufio.NewReader(upRemote)
		var wmu sync.Mutex
		write := func(resp proto.SignalResp) {
			wmu.Lock()
			defer wmu.Unlock()
			_ = proto.WriteSignalResp(upRemote, resp)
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

	// 1. Cancel caller context mid-stream.
	cancelCtx, cancel := context.WithCancel(t.Context())
	_, err := tr.RelayStream(cancelCtx, link.RelayReq{}, func(off link.RelayOffer) bool {
		cancel()
		return true
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RelayStream err = %v, want context.Canceled", err)
	}

	// 2. Early stop via callback returning false.
	var stopped int
	term, err := tr.RelayStream(t.Context(), link.RelayReq{}, func(off link.RelayOffer) bool {
		stopped++
		return false
	})
	if err != nil || !term.OK || stopped != 1 {
		t.Fatalf("early-stop RelayStream = (%+v, %v, stopped=%d), want OK with 1 offer", term, err, stopped)
	}

	// Release trailing frames for the canceled/stopped streams, then verify the
	// shared mux still answers sibling Resolve RPCs cleanly.
	release()
	info, err := tr.Resolve(t.Context())
	if err != nil || info.Name != "gpu" {
		t.Fatalf("Resolve after canceled/stopped streams = (%+v, %v), want gpu", info, err)
	}
}

func TestCLISignalStreamUpstreamEOFMidStream(t *testing.T) {
	t.Parallel()

	var spawnCalled atomic.Int32
	rtDir := shortTempDir(t, "sigeof")
	tr := &Transport{
		relay:  "tunn.sh",
		target: "gpu.tunn",
		signal: signalClient{
			runtimeDir: rtDir,
			sshCmd:     []string{"ssh"},
			spawnFn: func(string, string) error {
				spawnCalled.Add(1)
				return errors.New("should not respawn mid-stream")
			},
		},
	}
	sock := tr.signal.socketPath(tr.relay)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	t.Cleanup(func() { _ = upRemote.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveSignalMux(ctx, ln, upLocal, time.Minute, nil) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	go func() {
		br := bufio.NewReader(upRemote)
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			return
		}
		p1, _ := json.Marshal(link.RelayResp{OK: true, Relays: []link.RelayOffer{{Name: "r-partial"}}})
		_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: req.ID, OK: true, More: true, Payload: p1})
		// Close upstream mid-stream before More:false.
		_ = upRemote.Close()
	}()

	var got []string
	_, err = tr.RelayStream(t.Context(), link.RelayReq{}, func(off link.RelayOffer) bool {
		got = append(got, off.Name)
		return true
	})
	if err == nil {
		t.Fatal("mid-stream upstream EOF returned nil error, want error")
	}
	if len(got) != 1 || got[0] != "r-partial" {
		t.Fatalf("offers before EOF = %v, want [r-partial]", got)
	}
	if spawnCalled.Load() != 0 {
		t.Fatalf("spawnCalled = %d, want 0 (must not respawn/retry mid-stream)", spawnCalled.Load())
	}
}

func TestResolveCachesCallerFP(t *testing.T) {
	stateDir := t.TempDir()
	rtDir := t.TempDir()
	tr := &Transport{
		relay:    "tunn.sh",
		target:   "gpu.tunn",
		stateDir: stateDir,
		signal: signalClient{
			runtimeDir: rtDir,
			sshCmd:     []string{"ssh"},
		},
	}
	sock := tr.signal.socketPath(tr.relay)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	t.Cleanup(func() { _ = upRemote.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveSignalMux(ctx, ln, upLocal, time.Minute, nil) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	const wantFP = "SHA256:resolve-seeded-caller-fp"
	go func() {
		br := bufio.NewReader(upRemote)
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			return
		}
		payload, _ := json.Marshal(proto.ResolveInfo{
			Name:       "gpu",
			Candidates: []link.Candidate{},
			CallerFP:   wantFP,
		})
		_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
	}()

	info, err := tr.Resolve(t.Context())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if info.CallerFP != wantFP {
		t.Fatalf("Resolve CallerFP = %q, want %q", info.CallerFP, wantFP)
	}
	if got := ssh443.LoadCachedCallerFP(stateDir, "tunn.sh"); got != wantFP {
		t.Fatalf("LoadCachedCallerFP = %q, want %q", got, wantFP)
	}
}
