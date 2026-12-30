package main

import (
	"time"

	"tunn.sh/cmd/libtunn/internal/tunsession"
	"tunn.sh/internal/tun"
)

const (
	// iosTUNMTU is the local utun MTU between the iOS kernel and in-process
	// gVisor netstack. Traffic is terminated at L4 and re-originated over
	// QUIC/TCP, so 4064 cuts utun syscalls and packet allocations by ~3x under
	// iOS's 50 MiB PacketTunnel memory budget.
	iosTUNMTU = 4064
)

// tunProfile holds platform-specific TUN interface MTU, engine sizing, and
// idle heap release tuning applied to tunsession.Config before Start. Zero
// fields leave internal/tun defaults intact.
type tunProfile struct {
	MTU                        int
	TCPCopyBufferSize          int
	TCPReceiveBufferSize       int
	TCPReceiveBufferMaxSize    int
	TCPSendBufferSize          int
	TCPSendBufferMaxSize       int
	MaxInFlightTCP             int
	MaxInFlightUDP             int
	UDPIdleTimeout             time.Duration
	IdleMemoryReleaseThreshold uint64
}

// iosTUNProfile returns the tighter TUN footprint and utun MTU used inside the
// iOS PacketTunnel Network Extension to stay comfortably under iOS's 50 MiB
// Jetsam ceiling.
func iosTUNProfile() tunProfile {
	return tunProfile{
		MTU:                        iosTUNMTU,
		TCPCopyBufferSize:          16 << 10,
		TCPReceiveBufferSize:       64 << 10,
		TCPReceiveBufferMaxSize:    512 << 10,
		TCPSendBufferSize:          64 << 10,
		TCPSendBufferMaxSize:       512 << 10,
		MaxInFlightTCP:             256,
		MaxInFlightUDP:             128,
		UDPIdleTimeout:             30 * time.Second,
		IdleMemoryReleaseThreshold: 8 << 20,
	}
}

// defaultTUNProfile returns the non-iOS TUN profile using internal/tun.DefaultMTU.
func defaultTUNProfile() tunProfile {
	return tunProfile{
		MTU: tun.DefaultMTU,
	}
}

func (p tunProfile) effectiveMTU() int {
	if p.MTU > 0 {
		return p.MTU
	}
	return tun.DefaultMTU
}

func (p tunProfile) apply(cfg *tunsession.Config) {
	if cfg.MTU <= 0 && p.MTU > 0 {
		cfg.MTU = p.MTU
	}
	if p.TCPCopyBufferSize > 0 {
		cfg.TCPCopyBufferSize = p.TCPCopyBufferSize
	}
	if p.TCPReceiveBufferSize > 0 {
		cfg.TCPReceiveBufferSize = p.TCPReceiveBufferSize
	}
	if p.TCPReceiveBufferMaxSize > 0 {
		cfg.TCPReceiveBufferMaxSize = p.TCPReceiveBufferMaxSize
	}
	if p.TCPSendBufferSize > 0 {
		cfg.TCPSendBufferSize = p.TCPSendBufferSize
	}
	if p.TCPSendBufferMaxSize > 0 {
		cfg.TCPSendBufferMaxSize = p.TCPSendBufferMaxSize
	}
	if p.MaxInFlightTCP > 0 {
		cfg.MaxInFlightTCP = p.MaxInFlightTCP
	}
	if p.MaxInFlightUDP > 0 {
		cfg.MaxInFlightUDP = p.MaxInFlightUDP
	}
	if p.UDPIdleTimeout > 0 {
		cfg.UDPIdleTimeout = p.UDPIdleTimeout
	}
	if p.IdleMemoryReleaseThreshold > 0 {
		cfg.IdleMemoryReleaseThreshold = p.IdleMemoryReleaseThreshold
	}
}
