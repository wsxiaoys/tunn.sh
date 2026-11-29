//go:build cgo

package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"sync"
	"unsafe"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/dialbridge"
)

// proxies maps a live proxy's loopback address back to it, so tunn_dial_stop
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

// tunn_dial_free releases a string returned by tunn_dial_start.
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
