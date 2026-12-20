// Shared internal/tnet client lifecycle for cmd/libtunn's FFI surfaces
// (socks, room info/watch/exec, ping, and dial). Kept out of export.go (no
// import "C") so every caller can be unit-tested directly.
package main

import (
	"context"
	"fmt"
	"sync"

	"tunn.sh/internal/tnet"
)

type tnetClientKey struct {
	relay       string
	keyPEM      string
	hostKeyLine string
}

var (
	tnetMu        sync.Mutex
	tnetCurKey    tnetClientKey
	tnetCurClient *tnet.Client
)

// libtunnClient returns the memoized *tnet.Client for (relay, keyPEM,
// hostKeyLine). When any of those inputs change, the previous client is closed
// and a new one is opened with its own scoped relay and node pools.
func libtunnClient(relay, keyPEM, hostKeyLine string) (*tnet.Client, error) {
	key := tnetClientKey{
		relay:       relay,
		keyPEM:      keyPEM,
		hostKeyLine: hostKeyLine,
	}

	tnetMu.Lock()
	if tnetCurClient != nil && tnetCurKey == key {
		c := tnetCurClient
		tnetMu.Unlock()
		return c, nil
	}
	tnetMu.Unlock()

	cfg, err := relayConfig(relay, "tunn", keyPEM, hostKeyLine)
	if err != nil {
		return nil, err
	}
	next, err := tnet.Open(context.Background(), tnet.Config{
		Relay:      relay,
		Signer:     cfg.Signer,
		HostKeyPin: hostKeyLine,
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
	tnetMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}
