// The `tunn dial` C-API logic, kept out of the cgo file so it can be
// unit-tested: a Go test cannot import "C" itself, so the exported shims in
// export.go are one line each and the JSON contract lives here (mirroring
// socksapi.go).
package main

import (
	"errors"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/dialbridge"
)

// dialMu guards dialProxies: a live dial proxy is looked up by the loopback
// address handed to the caller.
var (
	dialMu      sync.Mutex
	dialProxies = map[string]*dialbridge.Proxy{}
)

// errUnknownDialProxy is the reply for an address no live proxy owns.
var errUnknownDialProxy = errors.New("unknown proxy")

// dialStart starts a loopback dial proxy for one tunn.sh target and renders the
// reply the C API returns:
//
//	{"addr":"127.0.0.1:54321"}   on success
//	{"error":"..."}              on failure
//
// keyPEM is the caller's OpenSSH/PEM Ed25519 private key (from the app's
// Keychain); hostKeyLine is the relay's public key in authorized_keys form (the
// pin), or "" to accept any (not for production).
func dialStart(relay, target, port, user, keyPEM, hostKeyLine string) string {
	signer, err := ssh.ParsePrivateKey([]byte(keyPEM))
	if err != nil {
		return errorJSON(err)
	}
	var hostKey ssh.HostKeyCallback
	var hostKeyPin string
	if hostKeyLine != "" {
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostKeyLine))
		if err != nil {
			return errorJSON(err)
		}
		hostKey = ssh.FixedHostKey(pub)
		hostKeyPin = ssh.FingerprintSHA256(pub)
	}
	p, err := dialbridge.Start(dialbridge.Config{
		Relay:      relay,
		User:       user,
		Target:     target,
		Port:       port,
		Signer:     signer,
		HostKey:    hostKey,
		HostKeyPin: hostKeyPin,
	})
	if err != nil {
		return errorJSON(err)
	}
	addr := p.Addr()
	dialMu.Lock()
	dialProxies[addr] = p
	dialMu.Unlock()
	return jsonString(map[string]string{"addr": addr})
}

// dialStop closes the proxy whose loopback address dialStart returned and drops
// it from the registry. It is idempotent.
func dialStop(addr string) {
	dialMu.Lock()
	p := dialProxies[addr]
	delete(dialProxies, addr)
	dialMu.Unlock()
	if p != nil {
		_ = p.Close()
	}
}

// dialStatus renders the live state of the proxy whose loopback address
// dialStart returned, as the JSON object the C API returns:
//
//	{"state":"ready","route":"direct","rtt_ms":12,"link":"up"}   a route is known
//	{"state":"ready","route":"direct","rtt_ms":12,"link":"down"} route known, the
//	                                                            resume link is
//	                                                            detached and
//	                                                            redialing
//	{"state":"pending","link":"up"}                              proxy up, no route yet
//	{"error":"unknown proxy"}                                    the address is unregistered
//
// `link` is present only once the dial engine has reported a link state; it is
// omitted while the state is unknown, so an older engine's reply is unchanged.
// It never blocks: the state is read from the proxy's in-process cache, so the
// caller can poll it on a short timer.
func dialStatus(addr string) string {
	dialMu.Lock()
	p := dialProxies[addr]
	dialMu.Unlock()
	if p == nil {
		return errorJSON(errUnknownDialProxy)
	}
	rt, ok := p.Route()
	linkUp, hasLink := p.Link()
	return dialStatusJSON(rt, ok, linkUp, hasLink)
}

// dialStatusJSON renders the tunn_dial_status contract from a proxy's cached
// route and link state. `state`/`route`/`rtt_ms` are unchanged by the link
// state, so a client that only knows those three keys keeps working, and `link`
// rides alongside them.
func dialStatusJSON(rt dial.Route, hasRoute, linkUp, hasLink bool) string {
	out := map[string]any{}
	if hasRoute {
		out["state"] = "ready"
		out["route"] = rt.Kind
		out["rtt_ms"] = rt.RTT.Milliseconds()
	} else {
		out["state"] = "pending"
	}
	if hasLink {
		if linkUp {
			out["link"] = "up"
		} else {
			out["link"] = "down"
		}
	}
	return jsonString(out)
}
