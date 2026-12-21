package main

import (
	"time"

	"tunn.sh/cmd/libtunn/internal/tunsession"
)

// tunProfile holds platform-specific TUN engine sizing and idle heap release
// tuning applied to tunsession.Config before Start. Zero fields leave
// internal/tun defaults intact.
type tunProfile struct {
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

// iosTUNProfile returns the tighter TUN footprint used inside the iOS
// PacketTunnel Network Extension to stay comfortably under iOS's 50 MiB
// Jetsam ceiling.
func iosTUNProfile() tunProfile {
	return tunProfile{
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

func (p tunProfile) apply(cfg *tunsession.Config) {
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
