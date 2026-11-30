package webclient

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"tunn.sh/internal/webnoise"
	"tunn.sh/internal/webproto"
)

// TestOpenNoiseStepIsRetryable pins the contract the e2e harness relies on: an
// Open that reaches the Noise handshake and finds the stream closed (which is
// what a node does when it refuses an unauthorized — or not-yet-learned —
// browser key) reports ErrNoise, so the caller can retry it, and the failure
// names the step.
func TestOpenNoiseStepIsRetryable(t *testing.T) {
	// A relay that signs the device in, answers open with ready, then closes
	// the stream before the Noise handshake — as the relay does when the node
	// behind it refuses the browser's key and closes.
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		_ = wsjson.Write(ctx, c, webproto.Msg{Type: webproto.TypeChallenge, Nonce: make([]byte, webproto.NonceSize)})
		var m webproto.Msg
		if err := wsjson.Read(ctx, c, &m); err != nil { // hello
			return
		}
		if err := wsjson.Read(ctx, c, &m); err != nil { // open
			return
		}
		_ = wsjson.Write(ctx, c, webproto.Msg{Type: webproto.TypeReady, Node: m.Node})
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	_, nodeKey, _ := ed25519.GenerateKey(rand.Reader)
	hostKey := webnoise.AuthorizedKey(nodeKey.Public().(ed25519.PublicKey))
	_, devKey, _ := ed25519.GenerateKey(rand.Reader)
	d := Device{Key: devKey, Relay: "ws" + strings.TrimPrefix(srv.URL, "http"), Origin: srv.URL}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := d.Open(ctx, "gpu", hostKey, webproto.Size{Cols: 80, Rows: 24})
	if !errors.Is(err, ErrNoise) {
		t.Fatalf("Open = %v; want an error carrying ErrNoise", err)
	}
	if !strings.Contains(err.Error(), "open: noise:") {
		t.Fatalf("failure does not name the step: %v", err)
	}
}
