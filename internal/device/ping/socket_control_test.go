package ping

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestPingConfigSocketControlPropagatedAndNotShadowed(t *testing.T) {
	t.Parallel()

	t.Run("invoked on prober Init", func(t *testing.T) {
		var calls atomic.Int32
		p, err := newPinger(PingConfig{
			Relay:     "tunn.sh",
			Target:    "node",
			Transport: &fakePingTransport{},
			SocketControl: func(network, address string, c syscall.RawConn) error {
				calls.Add(1)
				if c == nil {
					return errors.New("nil RawConn")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("newPinger: %v", err)
		}
		if err := p.prober.Init(context.Background()); err != nil {
			t.Fatalf("prober.Init: %v", err)
		}
		p.prober.Close()
		if got := calls.Load(); got != 1 {
			t.Fatalf("SocketControl calls = %d, want 1", got)
		}
	})

	t.Run("error propagates from Ping", func(t *testing.T) {
		wantErr := errors.New("protect rejected udp socket")
		var calls atomic.Int32
		_, err := Ping(context.Background(), PingConfig{
			Relay:     "tunn.sh",
			Target:    "node",
			Transport: &fakePingTransport{},
			SocketControl: func(network, address string, c syscall.RawConn) error {
				calls.Add(1)
				return wantErr
			},
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("Ping err = %v, want %v", err, wantErr)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("SocketControl calls = %d, want 1", got)
		}
	})

	t.Run("nil SocketControl is no-op", func(t *testing.T) {
		p, err := newPinger(PingConfig{
			Relay:     "tunn.sh",
			Target:    "node",
			Transport: &fakePingTransport{},
		})
		if err != nil {
			t.Fatalf("newPinger: %v", err)
		}
		if err := p.prober.Init(context.Background()); err != nil {
			t.Fatalf("prober.Init: %v", err)
		}
		p.prober.Close()
	})
}
