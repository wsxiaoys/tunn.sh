// SOCKS5 C-API logic, kept out of the cgo file so it can be unit-tested: a Go
// test cannot import "C" itself, so the exported shims in export.go are one
// line each and the JSON contract lives here.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/tnet"
)

const socksSetExitTimeout = 15 * time.Second

type socksEntry struct {
	proxy *tnet.Proxy
	owner *tnet.Client
}

// socksMu guards socksServers: a live SOCKS5 proxy is looked up by the loopback
// address handed to the caller.
// Lock ordering: whenever both tnetMu and socksMu are held, always acquire
// tnetMu before socksMu. Never acquire tnetMu while holding socksMu.
var (
	socksMu      sync.Mutex
	socksServers = map[string]socksEntry{}
)

// errUnknownSocks is the reply for an address no live proxy owns.
var errUnknownSocks = errors.New("unknown socks proxy")

type okReply struct {
	OK bool `json:"ok"`
}

type errorReply struct {
	Error string `json:"error"`
}

type socksStartReply struct {
	Addr string `json:"addr"`
}

type socksSetExitReply struct {
	OK     bool   `json:"ok"`
	Node   string `json:"node"`
	Status string `json:"status"`
}

type socksSetExitRouteReply struct {
	OK    bool   `json:"ok"`
	Route string `json:"route"`
}

type socksResetReply struct {
	OK   bool   `json:"ok"`
	Addr string `json:"addr"`
}

// socksStart starts an in-process unauthenticated loopback SOCKS5 proxy for
// one room and renders the reply the C API returns:
//
//	{"addr":"127.0.0.1:54321"}   on success
//	{"error":"..."}              on failure
//
// nodesJSON is the room's nodes, each with the host key it must present:
//
//	[{"name":"laptop","host_key":"ssh-ed25519 AAAA..."}]
func socksStart(relay, keyPEM, hostKeyLine, nodesJSON string) string {
	nodes, err := parseNodes(nodesJSON)
	if err != nil {
		return errorJSON(err)
	}
	client, err := libtunnClient(relay, keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	proxy, err := client.ListenProxy(context.Background(), "")
	if err != nil {
		return errorJSON(err)
	}
	proxy.UpdateNodes(nodeEntriesToTnet(nodes))
	addr := proxy.Addr()
	tnetMu.Lock()
	if tnetCurClient != client {
		tnetMu.Unlock()
		_ = proxy.Close()
		return errorJSON(tnet.ErrClosed)
	}
	socksMu.Lock()
	socksServers[addr] = socksEntry{proxy: proxy, owner: client}
	socksMu.Unlock()
	tnetMu.Unlock()
	return jsonString(socksStartReply{Addr: addr})
}

// socksUpdateNodes replaces the node list of the running proxy. An empty
// nodesJSON means "no nodes".
func socksUpdateNodes(addr, nodesJSON string) string {
	proxy := lookupSocks(addr)
	if proxy == nil {
		return errorJSON(errUnknownSocks)
	}
	nodes, err := parseNodes(nodesJSON)
	if err != nil {
		return errorJSON(err)
	}
	proxy.UpdateNodes(nodeEntriesToTnet(nodes))
	return okJSON()
}

// socksSetRewriteHosts replaces the set of <node>.tunn:<port> origins whose
// HTTP Host/Origin/Referer headers are rewritten to localhost on the running
// proxy. An empty originsJSON means "no origins".
func socksSetRewriteHosts(addr, originsJSON string) string {
	proxy := lookupSocks(addr)
	if proxy == nil {
		return errorJSON(errUnknownSocks)
	}
	origins, err := parseOrigins(originsJSON)
	if err != nil {
		return errorJSON(err)
	}
	proxy.SetRewriteHosts(origins)
	return okJSON()
}

// socksSetExit selects (or clears, when nodeName is empty) the exit node on the
// running SOCKS5 proxy at addr. It returns:
//
//	{"ok":true,"node":"<name>","status":"<status>"}   on success
//	{"error":"..."}                                   on failure
func socksSetExit(addr, nodeName string) string {
	proxy := lookupSocks(addr)
	if proxy == nil {
		return errorJSON(errUnknownSocks)
	}
	ctx, cancel := context.WithTimeout(context.Background(), socksSetExitTimeout)
	defer cancel()
	st, err := proxy.SetExit(ctx, nodeName)
	if err != nil {
		return errorJSON(err)
	}
	return jsonString(socksSetExitReply{
		OK:     true,
		Node:   proxy.SelectedExitNode(),
		Status: string(st),
	})
}

// socksSetExitRoute updates the exit routing policy on the running SOCKS5 proxy
// at addr (e.g. "", "all", "bypass:86", "only:86"). It returns:
//
//	{"ok":true,"route":"<canonical>"}   on success
//	{"error":"..."}                     on failure
func socksSetExitRoute(addr, route string) string {
	proxy := lookupSocks(addr)
	if proxy == nil {
		return errorJSON(errUnknownSocks)
	}
	canonical, err := proxy.SetExitRoute(route)
	if err != nil {
		return errorJSON(err)
	}
	return jsonString(socksSetExitRouteReply{
		OK:    true,
		Route: canonical,
	})
}

// socksReset drops the proxy's pooled node connections, closes its stale
// loopback connections, and re-binds its listener, rendering the reply the C API
// returns:
//
//	{"ok":true,"addr":"127.0.0.1:54321"}   the address in effect afterwards
//	{"error":"..."}                        on failure
//
// The address is normally the same one the proxy was registered under; when the
// port could not be rebound, it is a fresh one, and the registry key is moved so
// every later verb (and stop) still finds the proxy.
func socksReset(addr string) string {
	proxy := lookupSocks(addr)
	if proxy == nil {
		return errorJSON(errUnknownSocks)
	}
	newAddr, err := proxy.Reset()
	if err != nil {
		return errorJSON(err)
	}
	return socksSyncAddrReply(proxy, newAddr)
}

// socksResume probes the proxy's loopback listener and pooled node SSH clients
// after a background -> foreground transition without tearing down healthy
// streams, falling back to a full rebind and pool reset only when the listener
// was reclaimed. It returns the same JSON contract as socksReset:
//
//	{"ok":true,"addr":"127.0.0.1:54321"}   the address in effect afterwards
//	{"error":"..."}                        on failure
func socksResume(addr string) string {
	proxy := lookupSocks(addr)
	if proxy == nil {
		return errorJSON(errUnknownSocks)
	}
	newAddr, err := proxy.Resume()
	if err != nil {
		return errorJSON(err)
	}
	return socksSyncAddrReply(proxy, newAddr)
}

func socksSyncAddrReply(proxy *tnet.Proxy, newAddr string) string {
	socksMu.Lock()
	for k, v := range socksServers {
		if v.proxy == proxy {
			curAddr := proxy.Addr()
			if k != curAddr {
				delete(socksServers, k)
				socksServers[curAddr] = v
			}
			newAddr = curAddr
			break
		}
	}
	socksMu.Unlock()
	return jsonString(socksResetReply{OK: true, Addr: newAddr})
}

// socksStop closes the proxy and drops it from the registry. It is idempotent.
func socksStop(addr string) {
	socksMu.Lock()
	entry := socksServers[addr]
	delete(socksServers, addr)
	socksMu.Unlock()
	if entry.proxy != nil {
		_ = entry.proxy.Close()
	}
}

// evictSocksOwnedBy drops all registered proxies owned by old. The proxies
// themselves are closed when old.Close cancels the client's root context.
func evictSocksOwnedBy(old *tnet.Client) {
	if old == nil {
		return
	}
	socksMu.Lock()
	for k, v := range socksServers {
		if v.owner == old {
			delete(socksServers, k)
		}
	}
	socksMu.Unlock()
}

// lookupSocks returns the live proxy registered under addr, or nil.
func lookupSocks(addr string) *tnet.Proxy {
	socksMu.Lock()
	defer socksMu.Unlock()
	return socksServers[addr].proxy
}

// parseNodes decodes the nodes JSON the C API takes.
func parseNodes(raw string) ([]exitdial.NodeEntry, error) {
	if raw == "" {
		return nil, nil
	}
	var nodes []exitdial.NodeEntry
	if err := json.Unmarshal([]byte(raw), &nodes); err != nil {
		return nil, fmt.Errorf("nodes: %w", err)
	}
	return nodes, nil
}

func nodeEntriesToTnet(entries []exitdial.NodeEntry) []tnet.Node {
	nodes := make([]tnet.Node, len(entries))
	for i, e := range entries {
		nodes[i] = tnet.Node{
			Name:    e.Name,
			HostKey: e.HostKey,
		}
	}
	return nodes
}

// parseOrigins decodes the rewrite-host origins JSON array the C API takes.
func parseOrigins(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	var origins []string
	if err := json.Unmarshal([]byte(raw), &origins); err != nil {
		return nil, fmt.Errorf("origins: %w", err)
	}
	return origins, nil
}

// jsonString renders any JSON reply the C API returns.
func jsonString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"error":"marshal failed"}`
	}
	return string(b)
}

// okJSON is the {"ok":true} reply of the success-only verbs.
func okJSON() string { return jsonString(okReply{OK: true}) }

// errorJSON is the {"error":"..."} reply.
func errorJSON(err error) string {
	return jsonString(errorReply{Error: err.Error()})
}
