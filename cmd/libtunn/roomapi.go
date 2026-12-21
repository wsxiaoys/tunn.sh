// Room-info C-API logic, kept out of the cgo file so it can be unit-tested: a
// Go test cannot import "C" itself, so the exported shims in export.go are one
// line each and the JSON contract lives here (mirroring dialapi.go / socksapi.go).
package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/tnet"
)

// roomInfoTimeout bounds the relay's `info --json` exchange.
const roomInfoTimeout = 20 * time.Second

// roomInfoRunner is the underlying room-info function; tests can swap it to
// verify relay/pool wiring without a live SSH relay.
var roomInfoRunner = relayssh.RoomInfoWithHostKey

// relayConfig parses the caller identity and relay pin the room-info path
// shares with tunn_dial_start / tunn_socks_start / tunn_tun_start.
func relayConfig(relay, user, keyPEM, hostKeyLine string) (relayssh.RelayClientConfig, error) {
	signer, err := ssh.ParsePrivateKey([]byte(keyPEM))
	if err != nil {
		return relayssh.RelayClientConfig{}, err
	}
	cfg := relayssh.RelayClientConfig{Relay: normalizeRelay(relay), User: user, Signer: signer}
	trimmedHostKey := strings.TrimSpace(hostKeyLine)
	if trimmedHostKey != "" {
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(trimmedHostKey))
		if err != nil {
			return relayssh.RelayClientConfig{}, err
		}
		cfg.HostKey = ssh.FixedHostKey(pub)
		cfg.HostKeyPin = ssh.FingerprintSHA256(pub)
	}
	return cfg, nil
}

// roomInfo runs `info --json` over the shared tnet client's relay pool and
// renders the reply the C API returns:
//
//	{"output":"<raw room json>","relay_host_key":"ssh-ed25519 ..."}   on success
//	{"error":"..."}                                                   on failure
//
// It warms the shared tnet client's relay pool, so a later tunn_dial_start (a
// terminal open), ping, or node dial reuses the same warm relay *ssh.Client
// instead of a fresh TCP + SSH handshake. keyPEM is the caller's OpenSSH/PEM
// Ed25519 private key; hostKeyLine is the relay's public key in authorized_keys
// form (the pin), or "" for TOFU.
func roomInfo(relay, user, keyPEM, hostKeyLine string) string {
	_ = user // relay authorizes by key; tnet defaults SSH user to "tunn"
	normalizedRelay := normalizeRelay(relay)
	client, err := libtunnClient(normalizedRelay, keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	cfg, err := relayConfig(normalizedRelay, "tunn", keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	cfg.Pool = client.RelayPool()
	ctx, cancel := context.WithTimeout(context.Background(), roomInfoTimeout)
	defer cancel()
	out, observedHostKey, err := roomInfoRunner(ctx, cfg)
	if err != nil {
		return errorJSON(err)
	}
	reply := map[string]string{"output": string(out)}
	if observedHostKey != "" {
		reply["relay_host_key"] = observedHostKey
	}
	return jsonString(reply)
}

// relayExec implements tunn_relay_exec: it runs a single relay SSH command
// (e.g. `push register ...` or `push unregister`) over the shared tnet client's
// relay pool and renders the reply the C API returns:
//
//	{"ok":true,"stdout":"..."}   on success
//	{"ok":false,"error":"..."}   on failure
//
// It reuses the shared tnet client's relay pool so registration rides the same
// warm relay *ssh.Client as roomInfo and terminal dials.
func relayExec(relay, user, keyPEM, hostKeyLine, cmd string) string {
	_ = user // relay authorizes by key; tnet defaults SSH user to "tunn"
	if strings.TrimSpace(cmd) == "" {
		return jsonString(map[string]any{"ok": false, "error": "relay: empty command"})
	}
	normalizedRelay := normalizeRelay(relay)
	client, err := libtunnClient(normalizedRelay, keyPEM, hostKeyLine)
	if err != nil {
		return jsonString(map[string]any{"ok": false, "error": err.Error()})
	}
	cfg, err := relayConfig(normalizedRelay, "tunn", keyPEM, hostKeyLine)
	if err != nil {
		return jsonString(map[string]any{"ok": false, "error": err.Error()})
	}
	cfg.Pool = client.RelayPool()
	ctx, cancel := context.WithTimeout(context.Background(), roomInfoTimeout)
	defer cancel()
	out, err := relayssh.RelayExec(ctx, cfg, cmd)
	if err != nil {
		return jsonString(map[string]any{"ok": false, "error": err.Error()})
	}
	return jsonString(map[string]any{"ok": true, "stdout": string(out)})
}

// relayReset drops every pooled relay and node connection on the shared tnet
// client so an app returning from the iOS background, or switching networks,
// does not stall on a half-open socket. The next dial / room-info call dials
// fresh. It renders {"ok":true}.
func relayReset() string {
	if c := libtunnCurrentClient(); c != nil {
		c.NotifyNetworkChange()
	}
	return okJSON()
}

// roomWatchRunner is the underlying watch stream function; tests can swap it to
// verify line framing and stop semantics without a live SSH relay.
var roomWatchRunner = func(ctx context.Context, c *tnet.Client, onLine func([]byte)) error {
	return c.WatchNodes(ctx, onLine)
}

var (
	watchMu      sync.Mutex
	watchSeq     uint64
	watchCancels = map[string]context.CancelFunc{}
)

// roomWatchStart starts a background `info --json --watch` stream over the
// shared tnet client's relay pool and delivers each JSON line to post. It
// returns:
//
//	{"id":"w1"}       on start
//	{"error":"..."}   if config parsing fails
//
// If post returns false (e.g. the Dart ReceivePort closed), the watch stops.
// If the stream terminates with a non-cancellation error, an {"error":"..."}
// line is posted once before exit so the listener can reconnect.
func roomWatchStart(relay, user, keyPEM, hostKeyLine string, post func(string) bool) string {
	_ = user // relay authorizes by key; tnet defaults SSH user to "tunn"
	normalizedRelay := normalizeRelay(relay)
	client, err := libtunnClient(normalizedRelay, keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	watchMu.Lock()
	watchSeq++
	id := fmt.Sprintf("w%d", watchSeq)
	watchCancels[id] = cancel
	watchMu.Unlock()

	runner := roomWatchRunner
	go func() {
		defer func() {
			watchMu.Lock()
			if cur, ok := watchCancels[id]; ok {
				delete(watchCancels, id)
				cur()
			}
			watchMu.Unlock()
		}()
		err := runner(ctx, client, func(line []byte) {
			if post != nil && !post(string(line)) {
				cancel()
			}
		})
		if ctx.Err() == nil && post != nil {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			post(errorJSON(err))
		}
	}()
	return jsonString(map[string]string{"id": id})
}

// roomWatchStop cancels the active watch identified by id. It is idempotent.
func roomWatchStop(id string) {
	watchMu.Lock()
	cancel, ok := watchCancels[id]
	if ok {
		delete(watchCancels, id)
	}
	watchMu.Unlock()
	if ok {
		cancel()
	}
}
