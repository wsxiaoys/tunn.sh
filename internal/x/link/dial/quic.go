package dial

import (
	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
)

// defaultTokenStore caches QUIC address-validation tokens across dials so
// repeat connections skip the server's 3x anti-amplification limit.
// quic.NewLRUTokenStore is goroutine-safe.
var defaultTokenStore = quic.NewLRUTokenStore(64, 4)

// quicConfig is the QUIC configuration for a direct or peer-relay connection the
// caller dials. It matches the node's listener (see netwin) so neither end
// throttles the other on a high-BDP WAN link.
func quicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:                 link.QUICIdleTimeout,
		KeepAlivePeriod:                link.QUICKeepAlive,
		InitialPacketSize:              link.QUICInitialPacketSize,
		InitialStreamReceiveWindow:     link.QUICStreamWindowInitial,
		MaxStreamReceiveWindow:         link.QUICStreamWindowMax,
		InitialConnectionReceiveWindow: link.QUICConnWindowInitial,
		MaxConnectionReceiveWindow:     link.QUICConnWindowMax,
		TokenStore:                     defaultTokenStore,
		EnableDatagrams:                true,
	}
}

// relayQUICConfig is quicConfig tuned for the virtual Geneve PacketConn
// (relayTr): the 8-byte Geneve header shrinks path MTU by 8 bytes and the
// virtual PacketConn cannot set DF or run kernel PMTUD, so PMTUD is disabled
// and InitialPacketSize is capped conservatively at 1200 bytes.
func relayQUICConfig() *quic.Config {
	c := quicConfig()
	c.DisablePathMTUDiscovery = true
	c.InitialPacketSize = 1200
	return c
}
