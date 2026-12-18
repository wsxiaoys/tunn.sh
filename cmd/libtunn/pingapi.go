// The `tunn ping` C-API logic, kept out of the cgo file so it can be
// unit-tested: a Go test cannot import "C" itself, so the exported shim in
// export.go is one line and the JSON contract lives here (mirroring
// dialapi.go / roomapi.go / socksapi.go).
package main

import (
	"context"
	"errors"
	"time"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/device/relayssh"
)

// libtunnCache is the process-wide in-memory CacheStore shared by libtunn's
// embedded dial and ping sessions (no filesystem I/O inside mobile sandboxes).
var libtunnCache = device.NewMemStore()

// errNoTarget is the reply for a ping with no node name.
var errNoTarget = errors.New("tunn.sh: ping needs a target node")

// pingTimeout bounds one whole `tunn ping` run: the four routes are probed
// independently and each echo probe carries its own per-probe deadline, so the
// comparison (resolve + STUN gather + punch + 5 echoes per route) gets a
// generous bound. Flutter runs it in a background isolate.
const pingTimeout = 25 * time.Second

// pingNode runs `tunn ping` over the embedded in-process relay transport and
// renders the reply the C API returns: the PingResult marshalled as JSON on
// success, {"error":"..."} on failure. It never returns an empty string and
// never panics.
//
// Unlike the desktop `tunn ping` (which execs stock ssh), this drives the
// shared in-process relayssh.RelayClient over DefaultRelayPool() — the same warm
// relay connection tunn_dial_start and tunn_room_info reuse — so it works
// where there is no ssh binary (the iOS sandbox). keyPEM is the caller's
// OpenSSH/PEM Ed25519 private key; hostKeyLine is the relay's public key in
// authorized_keys form (the pin), or "" to accept any (not for production).
func pingNode(relay, target, user, keyPEM, hostKeyLine string) string {
	if target == "" {
		return errorJSON(errNoTarget)
	}
	cfg, err := relayConfig(relay, user, keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	// NewRelayClient normalizes Relay/User in relayPoolKey and shares
	// DefaultRelayPool(), so this rides the same warm connection a terminal
	// open or room refresh already dialed.
	cfg.Target = target
	rc := relayssh.NewRelayClient(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	res, err := ping.Ping(ctx, ping.PingConfig{
		Relay:     relay,
		Target:    target,
		Cache:     libtunnCache,
		Count:     5,
		Bw:        false,
		Transport: rc,
	})
	if err != nil {
		return errorJSON(err)
	}
	return jsonString(res)
}
