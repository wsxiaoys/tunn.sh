// Package netwin holds the transport flow-control windows tunn's data planes
// share.
//
// A muxed stream's throughput is at most window/RTT, so the default windows of
// both transports throttle a high-BDP WAN link long before the link is full: a
// 256 KiB yamux stream window caps a cross-region stream at ~1.7 MB/s at 150 ms
// RTT, and QUIC's 512 KiB initial stream window throttles the first several
// RTTs of any burst (tunn ping --bw, an scp/sftp transfer). The values here are
// tunables, not design decisions: they bound the memory a peer can make tunn
// buffer, and are sized for a 150-200 ms link of 100-500 Mbps (a bandwidth-delay
// product of 2-12 MB).
//
// The package is deliberately dependency-free (standard library only) so every
// data plane — node, dial, mesh, interedge — can share one copy of the numbers
// without pulling a transport implementation into a binary that does not need
// it. The `quic.Config` built from them stays in internal/node and
// internal/dial.
package netwin

import "time"

const (
	// QUICIdleTimeout and QUICKeepAlive keep a direct or peer-relay QUIC leg
	// alive across the quiet stretches of an interactive session. Both ends
	// use the same values, so neither drops a silent splice.
	QUICIdleTimeout = 60 * time.Second
	QUICKeepAlive   = 25 * time.Second

	// The QUIC receive windows. A connection's initial stream window covers
	// the first several RTTs of a burst before the peer can grow it; the max
	// is the ceiling one stream may grow to. The connection windows are larger
	// still so several streams on one connection do not contend.
	QUICStreamWindowInitial = 2 << 20  // 2 MiB
	QUICStreamWindowMax     = 16 << 20 // 16 MiB
	QUICConnWindowInitial   = 4 << 20  // 4 MiB
	QUICConnWindowMax       = 32 << 20 // 32 MiB

	// QUICInitialPacketSize pins the initial UDP payload size to RFC 9000's
	// minimum safe value (1200 B = 1228 B IPv4 / 1248 B IPv6). quic-go v0.66
	// defaults to 1280 B UDP payload (1308 B IPv4), which exceeds standard
	// 1280-MTU VPN/TUN/WireGuard/cellular tunnels (1252 B IPv4 UDP cap) and
	// silently blackholes the handshake when the sender's local NIC has a
	// 1500-byte MTU (no EMSGSIZE). Path MTU Discovery (RFC 8899) stays enabled
	// and probes upward to the true path MTU once the handshake completes.
	QUICInitialPacketSize uint16 = 1200

	// QUICMaxIncomingStreams caps the concurrent bidirectional streams a peer
	// may open on a node's QUIC listener: 513 accommodates an exit connection's
	// Stream 0 control/auth stream plus up to 512 outbound TCP streams (while
	// DirectALPN3 connections still enforce at most 1 stream in handleQUIC).
	// Incoming unidirectional streams are unused and disabled (a negative
	// value means none).
	QUICMaxIncomingStreams    = 513
	QUICMaxIncomingUniStreams = -1

	// SessionStreamWindow is the yamux stream window for the node<->edge
	// tunnel and the inter-edge splice. 4 MiB allows ~27 MB/s at 150 ms where
	// yamux's 256 KiB default would cap the stream at ~1.7 MB/s.
	SessionStreamWindow = 4 << 20

	// SessionKeepAlive detects a dead yamux peer so a pooled session is
	// discarded and redialed.
	SessionKeepAlive = 20 * time.Second
)
