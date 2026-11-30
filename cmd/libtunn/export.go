//go:build cgo

package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"encoding/json"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/dialbridge"
	"tunn.sh/internal/netcheck"
)

// proxies maps a live dial proxy's loopback address back to it, so tunn_dial_stop
// can find and close it. It is keyed by the address handed to the caller.
var (
	mu      sync.Mutex
	proxies = map[string]*dialbridge.Proxy{}
)

// tunn_dial_start starts a loopback dial proxy for one tunn.sh target and
// returns its address as a JSON object.
//
//	{"addr":"127.0.0.1:54321"}   on success
//	{"error":"..."}              on failure
//
// The caller owns the returned string and frees it with tunn_dial_free. keyPEM
// is the caller's OpenSSH/PEM Ed25519 private key (from the app's Keychain);
// relayHostKey is the relay's public key in authorized_keys form (the pin), or
// "" to accept any (not for production).
//
//export tunn_dial_start
func tunn_dial_start(cRelay, cTarget, cPort, cUser, cKey, cHostKey *C.char) *C.char {
	logf := func(err error) *C.char { return result("", err) }

	signer, err := ssh.ParsePrivateKey([]byte(C.GoString(cKey)))
	if err != nil {
		return logf(err)
	}
	var hostKey ssh.HostKeyCallback
	if hk := C.GoString(cHostKey); hk != "" {
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hk))
		if err != nil {
			return logf(err)
		}
		hostKey = ssh.FixedHostKey(pub)
	}
	p, err := dialbridge.Start(dialbridge.Config{
		Relay:   C.GoString(cRelay),
		User:    C.GoString(cUser),
		Target:  C.GoString(cTarget),
		Port:    C.GoString(cPort),
		Signer:  signer,
		HostKey: hostKey,
	})
	if err != nil {
		return logf(err)
	}
	addr := p.Addr()
	mu.Lock()
	proxies[addr] = p
	mu.Unlock()
	return result(addr, nil)
}

// tunn_dial_stop closes the proxy whose address tunn_dial_start returned and
// drops it from the registry. It is idempotent.
//
//export tunn_dial_stop
func tunn_dial_stop(cAddr *C.char) {
	addr := C.GoString(cAddr)
	mu.Lock()
	p := proxies[addr]
	delete(proxies, addr)
	mu.Unlock()
	if p != nil {
		_ = p.Close()
	}
}

// tunn_dial_status returns the live route of the proxy whose loopback address
// tunn_dial_start returned, as a JSON object:
//
//	{"state":"ready","route":"direct","rtt_ms":12}   a route is known
//	{"state":"pending"}                                 proxy up, no route yet
//	{"error":"unknown proxy"}                            the address is not registered
//
// It never blocks: the route is read from the proxy's in-process state, so the
// caller can poll it on a short timer. The caller owns the returned string and
// frees it with tunn_dial_free.
//
//export tunn_dial_status
func tunn_dial_status(cAddr *C.char) *C.char {
	addr := C.GoString(cAddr)
	mu.Lock()
	p := proxies[addr]
	mu.Unlock()
	if p == nil {
		return C.CString(`{"error":"unknown proxy"}`)
	}
	rt, ok := p.Route()
	if !ok {
		return C.CString(`{"state":"pending"}`)
	}
	b, _ := json.Marshal(map[string]any{
		"state":  "ready",
		"route":  rt.Kind,
		"rtt_ms": rt.RTT.Milliseconds(),
	})
	return C.CString(string(b))
}

// tunn_netcheck runs `tunn netcheck` for the given relay ("" => tunn.sh) and
// returns its Result marshalled as JSON. It is BLOCKING, up to ~10s: the check
// gathers the local NAT mapping over STUN and probes the relay edge, so the
// caller must run it off its UI thread (a background isolate on the Dart side).
// A 12s context bounds it. The caller owns the returned string and frees it
// with tunn_dial_free.
//
//export tunn_netcheck
func tunn_netcheck(cRelay *C.char) *C.char {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	res := netcheck.Run(ctx, netcheck.Config{Relay: C.GoString(cRelay)})
	b, err := json.Marshal(res)
	if err != nil {
		return result("", err)
	}
	return C.CString(string(b))
}

// tunn_socks_start starts an in-process SOCKS5 proxy for one room and returns
// its loopback address together with the per-start credentials the browser must
// present (RFC 1929):
//
//	{"addr":"127.0.0.1:54321","user":"<hex>","pass":"<hex>"}   on success
//	{"error":"..."}                                            on failure
//
// nodesJSON is the room's nodes, and every node's host key is required:
//
//	[{"name":"laptop","host_key":"ssh-ed25519 AAAA..."}]
//
// A request for <name>.tunn:<port> is routed to that node's 127.0.0.1:<port>
// over `tunn dial`'s in-process engine; any other request is dialed directly.
// key is the caller's OpenSSH/PEM Ed25519 private key (from the app's
// Keychain), relayHostKey is the relay's public key in authorized_keys form
// (the pin), or "" to accept any (not for production). The caller owns the
// returned string and frees it with tunn_dial_free.
//
//export tunn_socks_start
func tunn_socks_start(cRelay, cUser, cKey, cHostKey, cNodesJSON *C.char) *C.char {
	return C.CString(socksStart(
		C.GoString(cRelay), C.GoString(cUser), C.GoString(cKey),
		C.GoString(cHostKey), C.GoString(cNodesJSON),
	))
}

// tunn_socks_update_nodes replaces the node list of the proxy whose address
// tunn_socks_start returned, without touching its listener or its credentials.
// An empty nodesJSON means "no nodes". It returns {"ok":true} or
// {"error":"..."}. The caller owns the returned string and frees it with
// tunn_dial_free.
//
//export tunn_socks_update_nodes
func tunn_socks_update_nodes(cAddr, cNodesJSON *C.char) *C.char {
	return C.CString(socksUpdateNodes(C.GoString(cAddr), C.GoString(cNodesJSON)))
}

// tunn_socks_reset drops the proxy's pooled node connections while keeping its
// 127.0.0.1 listener serving, so an app returning to the foreground keeps the
// address its browser is configured with and redials on the next request. It
// returns {"ok":true} or {"error":"..."}. The caller owns the returned string
// and frees it with tunn_dial_free.
//
//export tunn_socks_reset
func tunn_socks_reset(cAddr *C.char) *C.char {
	return C.CString(socksReset(C.GoString(cAddr)))
}

// tunn_socks_stop closes the proxy whose address tunn_socks_start returned and
// drops it from the registry. It is idempotent.
//
//export tunn_socks_stop
func tunn_socks_stop(cAddr *C.char) {
	socksStop(C.GoString(cAddr))
}

// tunn_dial_free releases a string returned by tunn_dial_start, tunn_netcheck
// or any tunn_socks_* call.
//
//export tunn_dial_free
func tunn_dial_free(c *C.char) {
	C.free(unsafe.Pointer(c))
}

// result renders the JSON reply the C API returns.
func result(addr string, err error) *C.char {
	var b []byte
	if err != nil {
		b, _ = json.Marshal(map[string]string{"error": err.Error()})
	} else {
		b, _ = json.Marshal(map[string]string{"addr": addr})
	}
	return C.CString(string(b))
}
