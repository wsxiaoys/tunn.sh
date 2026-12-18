package listener

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
)

// Defense-in-depth: handleExitQUIC with pathKind == "peer-relay" returns
// immediately without consuming the punch token.
func TestHandleExitQUICRejectsPeerRelayWithoutBurningToken(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	const tok = "exit-handle-peer-relay-reject-tok"
	dl.tokens.add(tok)
	dl.handleExitQUIC(context.Background(), nil, quic.ConnectionState{
		TLS: tls.ConnectionState{ServerName: link.EncodeDirectSNI(tok, 0)},
	}, "peer-relay")
	if !dl.tokens.valid(tok) {
		t.Fatal("handleExitQUIC(peer-relay) consumed punch token instead of returning immediately")
	}
}
