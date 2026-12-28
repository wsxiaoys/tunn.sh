package linktest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"tunn.sh/internal/x/link"
)

// NopDuplex is a minimal link.Duplex that immediately returns EOF on Read and
// accepts all writes.
type NopDuplex struct{}

func (NopDuplex) Read([]byte) (int, error)    { return 0, io.EOF }
func (NopDuplex) Write(p []byte) (int, error) { return len(p), nil }
func (NopDuplex) CloseWrite() error           { return nil }
func (NopDuplex) Close() error                { return nil }

// HalfClosePipe wraps an io.Pipe pair as a link.Duplex.
type HalfClosePipe struct {
	R *io.PipeReader
	W *io.PipeWriter
}

// NewHalfClosePipe returns a HalfClosePipe reading from r and writing to w.
func NewHalfClosePipe(r *io.PipeReader, w *io.PipeWriter) *HalfClosePipe {
	return &HalfClosePipe{R: r, W: w}
}

func (p *HalfClosePipe) Read(b []byte) (int, error)  { return p.R.Read(b) }
func (p *HalfClosePipe) Write(b []byte) (int, error) { return p.W.Write(b) }
func (p *HalfClosePipe) CloseWrite() error           { return p.W.Close() }
func (p *HalfClosePipe) Close() error {
	_ = p.W.Close()
	return p.R.Close()
}

// EchoRelayPipe returns a link.Duplex that emits banner (if non-empty) and
// echoes all written bytes back to the caller.
func EchoRelayPipe(banner string) link.Duplex {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		defer outW.Close()
		if banner != "" {
			_, _ = io.WriteString(outW, banner)
		}
		_, _ = io.Copy(outW, inR)
	}()
	return &HalfClosePipe{R: outR, W: inW}
}

// PunchFunc adapts a callback into a link.RelayPunch.
type PunchFunc struct {
	ExchangeFn func(link.PunchReq) (link.PunchResp, error)
	CloseFn    func() error
}

func (p *PunchFunc) Exchange(req link.PunchReq) (link.PunchResp, error) {
	if p.ExchangeFn != nil {
		return p.ExchangeFn(req)
	}
	return link.PunchResp{}, errors.New("no punch")
}

func (p *PunchFunc) Close() error {
	if p.CloseFn != nil {
		return p.CloseFn()
	}
	return nil
}

// JSONPunch returns a link.RelayPunch that decodes respJSON on each Exchange.
func JSONPunch(respJSON string) link.RelayPunch {
	return &PunchFunc{
		ExchangeFn: func(link.PunchReq) (link.PunchResp, error) {
			var out link.PunchResp
			if err := json.Unmarshal([]byte(respJSON), &out); err != nil {
				return out, err
			}
			if !out.OK {
				return link.PunchResp{}, errors.New(out.Error)
			}
			return out, nil
		},
	}
}

// StubRelayTransport is a configurable link.RelayTransport (and
// link.StalePoolRetirer) for tests that only need to override one or two
// methods.
type StubRelayTransport struct {
	StartPunchFn      func(context.Context) (link.RelayPunch, error)
	DialRelayFn       func(context.Context) (link.Duplex, error)
	RelayFn           func(context.Context, link.RelayReq) (link.RelayResp, error)
	RelayStreamFn     func(context.Context, link.RelayReq, func(link.RelayOffer) bool) (link.RelayResp, error)
	RetireStalePoolFn func(time.Time)
	Retires           atomic.Int32
}

var _ link.RelayStreamTransport = (*StubRelayTransport)(nil)

func (s *StubRelayTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	if s.StartPunchFn != nil {
		return s.StartPunchFn(ctx)
	}
	return &PunchFunc{}, nil
}

func (s *StubRelayTransport) DialRelay(ctx context.Context) (link.Duplex, error) {
	if s.DialRelayFn != nil {
		return s.DialRelayFn(ctx)
	}
	return NopDuplex{}, nil
}

func (s *StubRelayTransport) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	if s.RelayFn != nil {
		return s.RelayFn(ctx, req)
	}
	return link.RelayResp{Error: "no peer relay"}, nil
}

func (s *StubRelayTransport) RelayStream(ctx context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
	if s.RelayStreamFn != nil {
		return s.RelayStreamFn(ctx, req, onOffer)
	}
	resp, err := s.Relay(ctx, req)
	if err != nil {
		return link.RelayResp{}, err
	}
	if onOffer != nil {
		for _, off := range resp.Relays {
			if !onOffer(off) {
				return link.RelayResp{OK: true}, nil
			}
		}
	}
	return resp, nil
}

func (s *StubRelayTransport) RetireStalePool(before time.Time) {
	s.Retires.Add(1)
	if s.RetireStalePoolFn != nil {
		s.RetireStalePoolFn(before)
	}
}
