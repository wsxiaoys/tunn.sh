package dial

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestSocketControlInvokedAndNilNoOp(t *testing.T) {
	t.Parallel()

	t.Run("nil is no-op", func(t *testing.T) {
		var u udpTransport
		pc, err := u.bind()
		if err != nil {
			t.Fatalf("bind with nil SocketControl: %v", err)
		}
		_ = pc.Close()

		e := &ExitConn{}
		pc2, err := e.bindSocket()
		if err != nil {
			t.Fatalf("ExitConn.bindSocket with nil SocketControl: %v", err)
		}
		_ = pc2.Close()
	})

	t.Run("invoked on udpTransport and ExitConn and Prober", func(t *testing.T) {
		var calls atomic.Int32
		ctrl := func(network, address string, c syscall.RawConn) error {
			calls.Add(1)
			if c == nil {
				return errors.New("nil RawConn")
			}
			return nil
		}

		u := udpTransport{socketControl: ctrl}
		pc, err := u.bind()
		if err != nil {
			t.Fatalf("udpTransport.bind: %v", err)
		}
		_ = pc.Close()

		e := &ExitConn{socketControl: ctrl}
		pc2, err := e.bindSocket()
		if err != nil {
			t.Fatalf("ExitConn.bindSocket: %v", err)
		}
		_ = pc2.Close()

		p := NewProber(ProberConfig{SocketControl: ctrl})
		if err := p.Init(context.Background()); err != nil {
			t.Fatalf("Prober.Init: %v", err)
		}
		p.Close()

		if got := calls.Load(); got != 3 {
			t.Fatalf("SocketControl calls = %d, want 3", got)
		}
	})

	t.Run("error propagates", func(t *testing.T) {
		wantErr := errors.New("protect failed")
		u := udpTransport{
			socketControl: func(network, address string, c syscall.RawConn) error {
				return wantErr
			},
		}
		pc, err := u.bind()
		if err == nil {
			_ = pc.Close()
			t.Fatal("expected error from SocketControl, got nil")
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("got error %v, want %v", err, wantErr)
		}
	})
}
