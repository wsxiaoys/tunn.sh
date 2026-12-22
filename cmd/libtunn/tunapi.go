// TUN system-VPN C-API logic, kept out of the cgo file so it can be
// unit-tested: a Go test cannot import "C" itself, so the exported shims in
// export.go are thin wrappers and the JSON/registry contract lives here
// (mirroring socksapi.go).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"tunn.sh/cmd/libtunn/internal/tunsession"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/link"
)

const tunSetExitTimeout = 15 * time.Second

// errUnknownTUN is the reply for a handle no live TUN engine owns.
var errUnknownTUN = errors.New("unknown tun instance")

// openTUNFromFD opens an OS TUN file descriptor as a wireguard-go tun.Device.
// Package var so unit tests can substitute an in-memory mock tun.Device.
var openTUNFromFD = tun.OpenTUNFromFD

// closeOwnedTUNFD closes an OS TUN file descriptor owned by tunStart when
// validation fails before openTUNFromFD takes ownership. Package var so unit
// tests using synthetic fd numbers can stub it.
var closeOwnedTUNFD = func(fd int) {
	if fd > 0 {
		_ = syscall.Close(fd)
	}
}

// tunProtectCallback stores the optional process-wide socket protection hook
// registered by Android (VpnService.protect(fd)) via tunn_tun_set_protect_callback.
// When non-nil, it takes precedence over Darwin's per-instance InterfaceBinder.
var tunProtectCallback atomic.Pointer[func(int) error]

func setTunProtectCallback(fn func(int) error) {
	if fn == nil {
		tunProtectCallback.Store(nil)
		return
	}
	tunProtectCallback.Store(&fn)
}

func currentTunProtectCallback() func(int) error {
	if p := tunProtectCallback.Load(); p != nil {
		return *p
	}
	return nil
}

// tunStatusCallback stores the optional process-wide exit status-change hook
// registered by native VPN hosts via tunn_tun_set_status_callback.
var tunStatusCallback atomic.Pointer[func(id, node, status string)]

func setTunStatusCallback(fn func(id, node, status string)) {
	if fn == nil {
		tunStatusCallback.Store(nil)
		return
	}
	tunStatusCallback.Store(&fn)
}

func currentTunStatusCallback() func(id, node, status string) {
	if p := tunStatusCallback.Load(); p != nil {
		return *p
	}
	return nil
}

// tunOpenClient optionally overrides tunsession.Start's production tnet.Open
// for unit tests. Nil uses tnet.Open.
var tunOpenClient func(tnet.Config) (tunsession.Client, error)

var (
	tunMu        sync.Mutex
	tunSeq       uint64
	tunInstances = map[string]*tunsession.Session{}
)

func lookupTUN(id string) *tunsession.Session {
	tunMu.Lock()
	defer tunMu.Unlock()
	return tunInstances[id]
}

func tunLogf(w io.Writer, format string, args ...any) {
	if w == nil || w == io.Discard {
		return
	}
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}

// tunStart starts a pure-Go L3/L4 TUN engine on fd and returns:
//
//	{"id":"tun-1","node":"<exitNode>","status":"<status>"}   on success
//	{"error":"..."}                                          on failure
//
// Ownership of fd (> 0) transfers unconditionally to tunStart: on any error
// path (including argument validation before openTUNFromFD), fd is closed so
// native callers never leak or double-close the descriptor.
func tunStart(fd, mtu int, relay, user, keyPEM, hostKeyLine, nodesJSON, exitNode, routePolicy, upstreamDNS string) string {
	fdOwned := true
	defer func() {
		if fdOwned && fd > 0 {
			closeOwnedTUNFD(fd)
		}
	}()

	cfg, err := relayConfig(relay, user, keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	nodes, err := parseNodes(nodesJSON)
	if err != nil {
		return errorJSON(err)
	}
	policy, err := exitroute.ParsePolicy(routePolicy)
	if err != nil {
		return errorJSON(err)
	}
	fdOwned = false
	dev, err := openTUNFromFD(fd, mtu)
	if err != nil {
		return errorJSON(err)
	}

	var cache link.CacheStore
	if libtunnCache != nil {
		cache = libtunnCache
	}
	logw := appDebugLog.writerFor("tun")
	applyTUNMemoryLimit(logw)

	tunMu.Lock()
	tunSeq++
	id := fmt.Sprintf("tun-%d", tunSeq)
	tunMu.Unlock()

	sessCfg := tunsession.Config{
		Device:          dev,
		MTU:             mtu,
		Relay:           cfg.Relay,
		User:            cfg.User,
		Signer:          cfg.Signer,
		HostKeyPin:      hostKeyLine,
		Nodes:           nodes,
		ExitNode:        exitNode,
		RoutePolicy:     policy,
		UpstreamDNS:     upstreamDNS,
		Cache:           cache,
		SetExitTimeout:  tunSetExitTimeout,
		Log:             logw,
		ProtectOverride: currentTunProtectCallback,
		OnExitStatus: func(node string, status exit.Status) {
			if cb := currentTunStatusCallback(); cb != nil {
				cb(id, node, string(status))
			}
		},
		OpenClient: tunOpenClient,
	}
	platformTUNProfile().apply(&sessCfg)
	sess, err := tunsession.Start(sessCfg)
	if err != nil {
		return errorJSON(err)
	}

	tunMu.Lock()
	tunInstances[id] = sess
	tunMu.Unlock()

	return jsonString(map[string]any{
		"id":     id,
		"node":   sess.SelectedExitNode(),
		"status": string(sess.ExitStatus()),
	})
}

// tunStop idempotently stops and removes the TUN engine identified by id.
func tunStop(id string) string {
	tunMu.Lock()
	sess := tunInstances[id]
	delete(tunInstances, id)
	tunMu.Unlock()
	if sess != nil {
		tunLogf(sess.LogWriter(), "tun: stop")
		sess.Close()
	}
	return okJSON()
}

// tunUpdateNodes updates the room node list on the running TUN engine.
func tunUpdateNodes(id, nodesJSON string) string {
	sess := lookupTUN(id)
	if sess == nil {
		return errorJSON(errUnknownTUN)
	}
	nodes, err := parseNodes(nodesJSON)
	if err != nil {
		return errorJSON(err)
	}
	sess.UpdateNodes(nodes)
	return okJSON()
}

// tunSetExit selects (or clears, when nodeName is empty) the exit node on the
// running TUN engine.
func tunSetExit(id, nodeName string) string {
	sess := lookupTUN(id)
	if sess == nil {
		return errorJSON(errUnknownTUN)
	}
	trimmed := strings.TrimSpace(nodeName)
	tunLogf(sess.LogWriter(), "tun: set exit node=%s", trimmed)
	ctx, cancel := context.WithTimeout(sess.Context(), tunSetExitTimeout)
	defer cancel()
	selected, st, err := sess.SetExit(ctx, nodeName)
	if err != nil {
		tunLogf(sess.LogWriter(), "tun: set exit failed node=%s err=%v", trimmed, err)
		return errorJSON(err)
	}
	tunLogf(sess.LogWriter(), "tun: set exit ok node=%s status=%s", selected, st)
	return jsonString(map[string]any{
		"ok":     true,
		"node":   selected,
		"status": string(st),
	})
}

// tunSetRoutePolicy parses and atomically updates the exit routing policy on
// the running TUN engine.
func tunSetRoutePolicy(id, policy string) string {
	sess := lookupTUN(id)
	if sess == nil {
		return errorJSON(errUnknownTUN)
	}
	canonical, err := sess.SetRoutePolicy(policy)
	if err != nil {
		return errorJSON(err)
	}
	return jsonString(map[string]any{
		"ok":     true,
		"policy": canonical,
	})
}

// tunSetRewriteHosts replaces the set of <node>.tunn:<port> origins whose HTTP
// Host/Origin/Referer/Location headers are rewritten to localhost on the
// running TUN engine. An empty originsJSON or "[]" clears the set.
func tunSetRewriteHosts(id, originsJSON string) string {
	sess := lookupTUN(id)
	if sess == nil {
		return errorJSON(errUnknownTUN)
	}
	origins, err := parseOrigins(originsJSON)
	if err != nil {
		return errorJSON(err)
	}
	sess.SetRewriteHosts(origins)
	return okJSON()
}

// tunSetDefaultInterface updates the Darwin InterfaceBinder physical interface
// index (IP_BOUND_IF / IPV6_BOUND_IF) on the running TUN engine.
func tunSetDefaultInterface(id string, ifIndex uint32) string {
	sess := lookupTUN(id)
	if sess == nil {
		return errorJSON(errUnknownTUN)
	}
	sess.SetDefaultInterface(ifIndex)
	return okJSON()
}

// tunStatus returns a live JSON status snapshot for the running TUN engine.
func tunStatus(id string) string {
	sess := lookupTUN(id)
	if sess == nil {
		return errorJSON(errUnknownTUN)
	}
	snap := sess.Status()
	return jsonString(map[string]any{
		"ok":     true,
		"node":   snap.Node,
		"status": string(snap.Status),
		"policy": snap.Policy,
		"stats": map[string]any{
			"active_tcp":    snap.Stats.ActiveTCP,
			"total_tcp":     snap.Stats.TotalTCP,
			"active_udp":    snap.Stats.ActiveUDP,
			"total_udp":     snap.Stats.TotalUDP,
			"dns_queries":   snap.Stats.DNSQueries,
			"fake_ip_alloc": snap.Stats.FakeIPAlloc,
			"rx_bytes":      snap.Stats.RxBytes,
			"tx_bytes":      snap.Stats.TxBytes,
		},
	})
}
