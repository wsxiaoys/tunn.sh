package main

import (
	"testing"
	"time"

	"tunn.sh/cmd/libtunn/internal/tunsession"
	"tunn.sh/internal/tun"
)

func TestIOSTUNProfile(t *testing.T) {
	t.Parallel()
	p := iosTUNProfile()
	if p.MTU != 4064 || p.effectiveMTU() != 4064 {
		t.Fatalf("iosTUNProfile MTU = %d / effective = %d, want 4064", p.MTU, p.effectiveMTU())
	}

	var cfg tunsession.Config
	p.apply(&cfg)

	if cfg.MTU != 4064 {
		t.Errorf("MTU = %d, want 4064", cfg.MTU)
	}
	if cfg.TCPCopyBufferSize != 16<<10 {
		t.Errorf("TCPCopyBufferSize = %d, want %d", cfg.TCPCopyBufferSize, 16<<10)
	}
	if cfg.TCPReceiveBufferSize != 64<<10 {
		t.Errorf("TCPReceiveBufferSize = %d, want %d", cfg.TCPReceiveBufferSize, 64<<10)
	}
	if cfg.TCPReceiveBufferMaxSize != 512<<10 {
		t.Errorf("TCPReceiveBufferMaxSize = %d, want %d", cfg.TCPReceiveBufferMaxSize, 512<<10)
	}
	if cfg.TCPSendBufferSize != 64<<10 {
		t.Errorf("TCPSendBufferSize = %d, want %d", cfg.TCPSendBufferSize, 64<<10)
	}
	if cfg.TCPSendBufferMaxSize != 512<<10 {
		t.Errorf("TCPSendBufferMaxSize = %d, want %d", cfg.TCPSendBufferMaxSize, 512<<10)
	}
	if cfg.MaxInFlightTCP != 256 {
		t.Errorf("MaxInFlightTCP = %d, want 256", cfg.MaxInFlightTCP)
	}
	if cfg.MaxInFlightUDP != 128 {
		t.Errorf("MaxInFlightUDP = %d, want 128", cfg.MaxInFlightUDP)
	}
	if cfg.UDPIdleTimeout != 30*time.Second {
		t.Errorf("UDPIdleTimeout = %v, want 30s", cfg.UDPIdleTimeout)
	}
	if cfg.IdleMemoryReleaseThreshold != 8<<20 {
		t.Errorf("IdleMemoryReleaseThreshold = %d, want %d", cfg.IdleMemoryReleaseThreshold, uint64(8<<20))
	}

	// Explicit positive MTU on cfg is preserved.
	custom := tunsession.Config{MTU: 1500}
	p.apply(&custom)
	if custom.MTU != 1500 {
		t.Errorf("apply overwrote explicit MTU: got %d, want 1500", custom.MTU)
	}
}

func TestDefaultTUNProfile(t *testing.T) {
	t.Parallel()
	p := defaultTUNProfile()
	if p.MTU != tun.DefaultMTU || p.effectiveMTU() != tun.DefaultMTU {
		t.Fatalf("defaultTUNProfile MTU = %d / effective = %d, want %d", p.MTU, p.effectiveMTU(), tun.DefaultMTU)
	}
	var cfg tunsession.Config
	p.apply(&cfg)
	if cfg.MTU != tun.DefaultMTU {
		t.Errorf("cfg.MTU = %d, want %d", cfg.MTU, tun.DefaultMTU)
	}
}

func TestZeroTUNProfileLeavesDefaults(t *testing.T) {
	t.Parallel()
	var cfg tunsession.Config
	(tunProfile{}).apply(&cfg)

	if cfg.MTU != 0 ||
		cfg.TCPCopyBufferSize != 0 ||
		cfg.TCPReceiveBufferSize != 0 ||
		cfg.TCPReceiveBufferMaxSize != 0 ||
		cfg.TCPSendBufferSize != 0 ||
		cfg.TCPSendBufferMaxSize != 0 ||
		cfg.MaxInFlightTCP != 0 ||
		cfg.MaxInFlightUDP != 0 ||
		cfg.UDPIdleTimeout != 0 ||
		cfg.IdleMemoryReleaseThreshold != 0 {
		t.Fatalf("zero tunProfile mutated Config: %+v", cfg)
	}
	if got := (tunProfile{}).effectiveMTU(); got != tun.DefaultMTU {
		t.Fatalf("zero tunProfile effectiveMTU = %d, want %d", got, tun.DefaultMTU)
	}
}
