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
func quicListenerConfig() *quic.Config {
	c := quicConfig()
	c.MaxIncomingStreams = netwin.QUICMaxIncomingStreams
	c.MaxIncomingUniStreams = netwin.QUICMaxIncomingUniStreams
	return c
}
