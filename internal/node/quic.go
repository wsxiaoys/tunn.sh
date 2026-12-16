package node

import (
	"github.com/quic-go/quic-go"

	"tunn.sh/internal/netwin"
)

// quicConfig is the QUIC configuration for a direct or peer-relay connection on
// either end of the node's link. The receive windows are sized for a high-BDP
// WAN link (see netwin) so neither end throttles the other; the node's listener
// and the caller's dialer use the same values.
func quicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:                 netwin.QUICIdleTimeout,
		KeepAlivePeriod:                netwin.QUICKeepAlive,
		InitialPacketSize:              netwin.QUICInitialPacketSize,
		InitialStreamReceiveWindow:     netwin.QUICStreamWindowInitial,
		MaxStreamReceiveWindow:         netwin.QUICStreamWindowMax,
		InitialConnectionReceiveWindow: netwin.QUICConnWindowInitial,
		MaxConnectionReceiveWindow:     netwin.QUICConnWindowMax,
		EnableDatagrams:                true,
	}
}

// quicListenerConfig is quicConfig plus the incoming-stream caps for the node's
// QUIC listener. MaxIncomingStreams is set to netwin.QUICMaxIncomingStreams
// (513 = Stream 0 + 512 outbound exit TCP streams), while handleQUIC still
// enforces at most 1 stream on DirectALPN3 connections and requires Stream 0
// SSH auth before accepting streams 1..N on DirectALPNExit connections.
//
// Allow0RTT lets a repeat DirectALPN3 caller resume its TLS session and send
// the first byte in 0-RTT (see direct_quic.go startQUIC, dial/ticketcache.go).
// DirectALPNExit uses an isolated TLS config with SessionTicketsDisabled so
// 0-RTT never applies to exit connections.
func quicListenerConfig() *quic.Config {
	c := quicConfig()
	c.MaxIncomingStreams = netwin.QUICMaxIncomingStreams
	c.MaxIncomingUniStreams = netwin.QUICMaxIncomingUniStreams
	c.Allow0RTT = true
	return c
}

// relayQUICListenerConfig is quicListenerConfig tuned for the virtual Geneve
// PacketConn (relayTr): the 8-byte Geneve header shrinks path MTU by 8 bytes
// and the virtual PacketConn cannot set DF or run kernel PMTUD, so PMTUD is
// disabled and InitialPacketSize is capped conservatively at 1200 bytes.
func relayQUICListenerConfig() *quic.Config {
	c := quicListenerConfig()
	c.DisablePathMTUDiscovery = true
	c.InitialPacketSize = 1200
	return c
}
