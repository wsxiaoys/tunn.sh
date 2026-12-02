// Room-info C-API logic, kept out of the cgo file so it can be unit-tested: a
// Go test cannot import "C" itself, so the exported shims in export.go are one
// line each and the JSON contract lives here (mirroring dialapi.go / socksapi.go).
package main

import (
	"context"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/dial"
)

// roomInfoTimeout bounds the relay's `info --json` exchange.
const roomInfoTimeout = 20 * time.Second

// relayConfig parses the caller identity and relay pin the room-info path
// shares with tunn_dial_start / tunn_socks_start.
func relayConfig(relay, user, keyPEM, hostKeyLine string) (dial.RelayClientConfig, error) {
	signer, err := ssh.ParsePrivateKey([]byte(keyPEM))
	if err != nil {
		return dial.RelayClientConfig{}, err
	}
	cfg := dial.RelayClientConfig{Relay: relay, User: user, Signer: signer}
	if hostKeyLine != "" {
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostKeyLine))
		if err != nil {
			return dial.RelayClientConfig{}, err
		}
		cfg.HostKey = ssh.FixedHostKey(pub)
	}
	return cfg, nil
}

// roomInfo runs `info --json` over the shared relay connection and renders the
// reply the C API returns:
//
//	{"output":"<raw room json>"}   on success
//	{"error":"..."}                on failure
//
// It warms DefaultRelayPool(), so a later tunn_dial_start (a terminal open) or
// node dial reuses the same warm relay *ssh.Client instead of a fresh TCP + SSH
// handshake. keyPEM is the caller's OpenSSH/PEM Ed25519 private key; hostKeyLine
// is the relay's public key in authorized_keys form (the pin), or "" to accept
// any (not for production).
func roomInfo(relay, user, keyPEM, hostKeyLine string) string {
	cfg, err := relayConfig(relay, user, keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), roomInfoTimeout)
	defer cancel()
	out, err := dial.RoomInfo(ctx, cfg)
	if err != nil {
		return errorJSON(err)
	}
	return jsonString(map[string]string{"output": string(out)})
}

// relayReset drops every pooled relay connection so an app returning from the
// iOS background, or switching networks, does not stall on a half-open socket.
// The next dial / room-info call dials fresh. It renders {"ok":true}.
func relayReset() string {
	dial.DefaultRelayPool().Reset()
	return okJSON()
}
