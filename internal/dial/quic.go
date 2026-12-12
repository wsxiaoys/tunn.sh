package dial

import (
	"github.com/quic-go/quic-go"

	"tunn.sh/internal/netwin"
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
		MaxIdleTimeout:                 netwin.QUICIdleTimeout,
		KeepAlivePeriod:                netwin.QUICKeepAlive,
		InitialPacketSize:              netwin.QUICInitialPacketSize,
		InitialStreamReceiveWindow:     netwin.QUICStreamWindowInitial,
		MaxStreamReceiveWindow:         netwin.QUICStreamWindowMax,
		InitialConnectionReceiveWindow: netwin.QUICConnWindowInitial,
		MaxConnectionReceiveWindow:     netwin.QUICConnWindowMax,
		TokenStore:                     defaultTokenStore,
	}
}
