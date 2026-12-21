package tun

import (
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

func TestTCPCopyBufferPoolSize(t *testing.T) {
	t.Parallel()

	t.Run("default", func(t *testing.T) {
		h := newTestHarness(t, Config{})
		bp := h.engine.tcpCopyBufPool.Get().(*[]byte)
		defer h.engine.tcpCopyBufPool.Put(bp)
		if got := len(*bp); got != DefaultTCPCopyBufferSize {
			t.Fatalf("default tcpCopyBufPool size = %d, want %d", got, DefaultTCPCopyBufferSize)
		}
	})

	t.Run("custom", func(t *testing.T) {
		const want = 16 << 10
		h := newTestHarness(t, Config{TCPCopyBufferSize: want})
		bp := h.engine.tcpCopyBufPool.Get().(*[]byte)
		defer h.engine.tcpCopyBufPool.Put(bp)
		if got := len(*bp); got != want {
			t.Fatalf("custom tcpCopyBufPool size = %d, want %d", got, want)
		}
	})
}

func TestTCPBufferMaxSizeRange(t *testing.T) {
	t.Parallel()

	t.Run("zero_uses_default_max", func(t *testing.T) {
		h := newTestHarness(t, Config{
			TCPReceiveBufferSize: 64 << 10,
			TCPSendBufferSize:    64 << 10,
		})
		var rcv tcpip.TCPReceiveBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &rcv); err != nil {
			t.Fatalf("get rcv range: %s", err)
		}
		if rcv.Default != 64<<10 || rcv.Max != 2<<20 {
			t.Fatalf("rcv range = %+v, want Default=%d Max=%d", rcv, 64<<10, 2<<20)
		}
		var snd tcpip.TCPSendBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &snd); err != nil {
			t.Fatalf("get snd range: %s", err)
		}
		if snd.Default != 64<<10 || snd.Max != 2<<20 {
			t.Fatalf("snd range = %+v, want Default=%d Max=%d", snd, 64<<10, 2<<20)
		}
	})

	t.Run("explicit_max", func(t *testing.T) {
		h := newTestHarness(t, Config{
			TCPReceiveBufferSize:    64 << 10,
			TCPReceiveBufferMaxSize: 512 << 10,
			TCPSendBufferSize:       64 << 10,
			TCPSendBufferMaxSize:    512 << 10,
		})
		var rcv tcpip.TCPReceiveBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &rcv); err != nil {
			t.Fatalf("get rcv range: %s", err)
		}
		if rcv.Default != 64<<10 || rcv.Max != 512<<10 {
			t.Fatalf("rcv range = %+v, want Default=%d Max=%d", rcv, 64<<10, 512<<10)
		}
		var snd tcpip.TCPSendBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &snd); err != nil {
			t.Fatalf("get snd range: %s", err)
		}
		if snd.Default != 64<<10 || snd.Max != 512<<10 {
			t.Fatalf("snd range = %+v, want Default=%d Max=%d", snd, 64<<10, 512<<10)
		}
	})

	t.Run("clamped_to_default", func(t *testing.T) {
		h := newTestHarness(t, Config{
			TCPReceiveBufferSize:    64 << 10,
			TCPReceiveBufferMaxSize: 16 << 10,
			TCPSendBufferSize:       64 << 10,
			TCPSendBufferMaxSize:    16 << 10,
		})
		var rcv tcpip.TCPReceiveBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &rcv); err != nil {
			t.Fatalf("get rcv range: %s", err)
		}
		if rcv.Default != 64<<10 || rcv.Max != 64<<10 {
			t.Fatalf("rcv range = %+v, want Default=%d Max=%d", rcv, 64<<10, 64<<10)
		}
		var snd tcpip.TCPSendBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &snd); err != nil {
			t.Fatalf("get snd range: %s", err)
		}
		if snd.Default != 64<<10 || snd.Max != 64<<10 {
			t.Fatalf("snd range = %+v, want Default=%d Max=%d", snd, 64<<10, 64<<10)
		}
	})
}
