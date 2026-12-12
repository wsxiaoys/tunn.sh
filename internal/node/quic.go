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
	}
}

// quicListenerConfig is quicConfig plus the incoming-stream caps for the node's
// QUIC listener. Each direct or peer-relay connection opens exactly one
// bidirectional stream, so a peer that opens more is flooding and is refused
// rather than allowed to pin goroutines until the preface timeout.
//
// Allow0RTT lets a repeat direct caller resume its TLS session and send the
// first byte in 0-RTT (see direct.go startQUIC, dial/ticketcache.go). The
// security boundary is unchanged: GetConfigForClient still validates the
// one-time punch token on the ClientHello, handleQUIC3 still consumes it, and
// real authorization stays in the inner SSH keys / resume nonce.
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
