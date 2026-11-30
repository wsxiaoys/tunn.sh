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

	// QUICMaxIncomingStreams caps the streams a peer may open before the
	// preface times out: each direct or peer-relay connection carries exactly
	// one bidirectional stream, so a small cap denies an idle-stream flood.
	// Incoming unidirectional streams are unused and disabled (a negative
	// value means none).
	QUICMaxIncomingStreams    = 4
	QUICMaxIncomingUniStreams = -1

	// SessionStreamWindow is the yamux stream window for the node<->edge
	// tunnel and the inter-edge splice. 4 MiB allows ~27 MB/s at 150 ms where
	// yamux's 256 KiB default would cap the stream at ~1.7 MB/s.
	SessionStreamWindow = 4 << 20

	// SessionKeepAlive detects a dead yamux peer so a pooled session is
	// discarded and redialed.
	SessionKeepAlive = 20 * time.Second
)
