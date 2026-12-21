// Pairing C-API logic, kept out of the cgo file so it can be unit-tested: a
// Go test cannot import "C" itself, so the exported shims in export.go are one
// line each and the JSON contract lives here (mirroring roomapi.go / dialapi.go).
package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/tnet"
)

// pairRunner is the underlying pairing function; tests can swap it to verify
// event framing and stop semantics without a live pairing relay.
var pairRunner = func(ctx context.Context, c *tnet.Client, opts tnet.PairOptions) (tnet.Status, error) {
	return c.Pair(ctx, opts)
}

type pairEntry struct {
	cancel  context.CancelFunc
	stopped atomic.Bool
}

var (
	pairMu      sync.Mutex
	pairSeq     uint64
	pairCancels = map[string]*pairEntry{}
)

// pairNoJumpSentinel is passed as tnet.Config.Relay for the short-lived
// pairing client so pairStart can distinguish a relay that omitted `jump` in
// `welcome` (preserving the sentinel) from a relay that explicitly sent
// `jump: "tunn.sh"`.
const pairNoJumpSentinel = "\x00no-jump"

// pairStart starts a background `/v1/pair` WebSocket pairing handshake backed
// by a short-lived tnet.Client (leaving the shared libtunnClient untouched)
// and delivers JSON event messages to post:
//
//	{"type":"pending","fingerprint":"SHA256:..."}
//	{"type":"welcome","room":"...","name":"...","jump":"..."}
//	{"type":"error","error":"...","code":"...","cancelled":true}
//
// It returns synchronously:
//
//	{"id":"p1"}       on start
//	{"error":"..."}   on immediate validation error
//
// If post returns false (e.g. the Dart ReceivePort closed), pairing cancels.
func pairStart(rawLink, keyPEM, label string, post func(string) bool) string {
	rawLink = strings.TrimSpace(rawLink)
	if rawLink == "" {
		return errorJSON(errors.New("pair: empty pairing link"))
	}
	signer, err := ssh.ParsePrivateKey([]byte(keyPEM))
	if err != nil {
		return errorJSON(err)
	}
	client, err := tnet.Open(context.Background(), tnet.Config{
		Relay:  pairNoJumpSentinel,
		Signer: signer,
	})
	if err != nil {
		return errorJSON(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	entry := &pairEntry{cancel: cancel}

	pairMu.Lock()
	pairSeq++
	id := fmt.Sprintf("p%d", pairSeq)
	pairCancels[id] = entry
	pairMu.Unlock()

	runner := pairRunner
	go func() {
		defer func() {
			_ = client.Close()
			pairMu.Lock()
			if cur, ok := pairCancels[id]; ok && cur == entry {
				delete(pairCancels, id)
			}
			pairMu.Unlock()
			cancel()
		}()
		status, err := runner(ctx, client, tnet.PairOptions{
			Link:  rawLink,
			Label: label,
			OnPending: func(fp string) {
				if post != nil && !post(jsonString(map[string]any{
					"type":        "pending",
					"fingerprint": fp,
				})) {
					cancel()
				}
			},
		})
		if post == nil {
			return
		}
		if err != nil {
			if entry.stopped.Load() || errors.Is(err, context.Canceled) {
				post(jsonString(map[string]any{
					"type":      "error",
					"error":     "Pairing cancelled.",
					"cancelled": true,
				}))
				return
			}
			var pe *tnet.PairError
			if errors.As(err, &pe) {
				reply := map[string]any{
					"type":  "error",
					"error": pe.Message,
				}
				if pe.Code != "" {
					reply["code"] = pe.Code
				}
				post(jsonString(reply))
				return
			}
			post(jsonString(map[string]any{
				"type":  "error",
				"error": err.Error(),
			}))
			return
		}
		if entry.stopped.Load() {
			post(jsonString(map[string]any{
				"type":      "error",
				"error":     "Pairing cancelled.",
				"cancelled": true,
			}))
			return
		}
		reply := map[string]any{
			"type": "welcome",
			"room": status.Room,
			"name": status.Self,
		}
		if status.Relay != "" && status.Relay != pairNoJumpSentinel {
			reply["jump"] = status.Relay
		}
		post(jsonString(reply))
	}()

	return jsonString(map[string]string{"id": id})
}

// pairStop cancels the active pairing handshake identified by id. It is
// idempotent.
func pairStop(id string) {
	pairMu.Lock()
	entry, ok := pairCancels[id]
	if ok {
		delete(pairCancels, id)
	}
	pairMu.Unlock()
	if ok {
		entry.stopped.Store(true)
		entry.cancel()
	}
}
