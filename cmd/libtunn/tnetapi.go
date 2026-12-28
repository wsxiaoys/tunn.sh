// Shared internal/tnet client lifecycle for cmd/libtunn's FFI surfaces
// (socks, room info/watch/exec, ping, and dial). Kept out of export.go (no
// import "C") so every caller can be unit-tested directly.
package main

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/tnet"
)

type tnetClientKey struct {
	relay      string
	signerFP   string
	hwKeyID    string
	hostKeyPin string
}

// Lock ordering: whenever both tnetMu and socksMu are held, always acquire
// tnetMu before socksMu.
var (
	tnetMu        sync.Mutex
	tnetCurKey    tnetClientKey
	tnetCurClient *tnet.Client
)

// normalizeRelay canonicalizes an FFI relay argument to match
// relayssh.relayPoolKey: whitespace is trimmed, an empty string defaults to
// "tunn.sh", an omitted port defaults to "22", and the host is lowercased.
func normalizeRelay(relay string) string {
	relay = strings.TrimSpace(relay)
	if relay == "" {
		relay = "tunn.sh"
	}
	host, port := ssh443.SplitRelay(relay)
	if port == "" {
		if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
			host = host[1 : len(host)-1]
		}
		port = "22"
	}
	return net.JoinHostPort(strings.ToLower(host), port)
}

// libtunnClient returns the memoized *tnet.Client for the canonical
// (relay, signer public key, host-key pin) tuple. When any of those canonical
// fields change, the previous client is closed and a new one is opened with
// its own scoped relay and node pools.
func libtunnClient(relay, keyPEM, hostKeyLine string) (*tnet.Client, error) {
	normalizedRelay := normalizeRelay(relay)
	trimmedHostKeyLine := strings.TrimSpace(hostKeyLine)

	cfg, err := relayConfig(normalizedRelay, keyPEM, trimmedHostKeyLine)
	if err != nil {
		return nil, err
	}
	key := tnetClientKey{
		relay:      normalizedRelay,
		signerFP:   ssh.FingerprintSHA256(cfg.Signer.PublicKey()),
		hwKeyID:    signerHardwareKeyID(cfg.Signer),
		hostKeyPin: cfg.HostKeyPin,
	}

	tnetMu.Lock()
	if tnetCurClient != nil && tnetCurKey == key {
		c := tnetCurClient
		tnetMu.Unlock()
		return c, nil
	}
	tnetMu.Unlock()

	next, err := tnet.Open(context.Background(), tnet.Config{
		Relay:      normalizedRelay,
		Signer:     cfg.Signer,
		HostKeyPin: trimmedHostKeyLine,
		Cache:      libtunnCache,
		Logf: func(format string, args ...any) {
			appDebugLog.writeLine("socks", fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		return nil, err
	}

	tnetMu.Lock()
	if tnetCurClient != nil && tnetCurKey == key {
		c := tnetCurClient
		tnetMu.Unlock()
		_ = next.Close()
		return c, nil
	}
	old := tnetCurClient
	tnetCurClient = next
	tnetCurKey = key
	if old != nil {
		evictSocksOwnedBy(old)
	}
	tnetMu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	return next, nil
}

// libtunnCurrentClient returns the currently memoized *tnet.Client, or nil if
// none has been opened yet.
func libtunnCurrentClient() *tnet.Client {
	tnetMu.Lock()
	c := tnetCurClient
	tnetMu.Unlock()
	return c
}

// resetLibtunnClient closes and clears the memoized *tnet.Client.
func resetLibtunnClient() {
	tnetMu.Lock()
	old := tnetCurClient
	tnetCurClient = nil
	tnetCurKey = tnetClientKey{}
	if old != nil {
		evictSocksOwnedBy(old)
	}
	tnetMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}
