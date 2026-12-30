// TUN system-VPN C-API logic, kept out of the cgo file so it can be
// unit-tested: a Go test cannot import "C" itself, so the exported shims in
// export.go are thin wrappers and the JSON/registry contract lives here
// (mirroring socksapi.go).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"tunn.sh/cmd/libtunn/internal/tunsession"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/link"
)

const tunSetExitTimeout = 15 * time.Second

// errUnknownTUN is the reply for a handle no live TUN engine owns.
var errUnknownTUN = errors.New("unknown tun instance")

type tunNetworkConfigReply struct {
	OK                bool     `json:"ok"`
	MTU               int      `json:"mtu"`
	LocalAddress      string   `json:"local_address"`
	PrefixLength      int      `json:"prefix_length"`
	SubnetMask        string   `json:"subnet_mask"`
	DNSAddress        string   `json:"dns_address"`
	ExcludedIPv4CIDRs []string `json:"excluded_ipv4_cidrs"`
	IncludedIPv4CIDRs []string `json:"included_ipv4_cidrs"`
}

type tunStartConfig struct {
	MTU                   int                  `json:"mtu"`
	Relay                 string               `json:"relay"`
	HostKey               string               `json:"host_key"`
	Nodes                 []exitdial.NodeEntry `json:"nodes"`
	ExitNode              string               `json:"exit_node"`
	RoutePolicy           string               `json:"route_policy"`
	UpstreamDNS           string               `json:"upstream_dns"`
	InitialInterfaceIndex int                  `json:"initial_if_index"`
	RewriteHosts          []string             `json:"rewrite_hosts"`
}

type tunStartReply struct {
	OK     bool   `json:"ok"`
	ID     string `json:"id"`
	Node   string `json:"node"`
	Status string `json:"status"`
	Policy string `json:"policy"`
}

type tunSetExitReply struct {
	OK     bool   `json:"ok"`
	Node   string `json:"node"`
	Status string `json:"status"`
	Policy string `json:"policy"`
}

type tunSetRoutePolicyReply struct {
	OK     bool   `json:"ok"`
	Policy string `json:"policy"`
}

type tunStatsReply struct {
	ActiveTCP   int64  `json:"active_tcp"`
	TotalTCP    uint64 `json:"total_tcp"`
	ActiveUDP   int64  `json:"active_udp"`
	TotalUDP    uint64 `json:"total_udp"`
	DNSQueries  uint64 `json:"dns_queries"`
	FakeIPAlloc uint64 `json:"fake_ip_alloc"`
	RxBytes     uint64 `json:"rx_bytes"`
	TxBytes     uint64 `json:"tx_bytes"`
}

type tunStatusReply struct {
	OK     bool          `json:"ok"`
	Node   string        `json:"node"`
	Status string        `json:"status"`
	Policy string        `json:"policy"`
	Stats  tunStatsReply `json:"stats"`
}

type tunStartParams struct {
	MTU                   int
	Relay                 string
	KeyPEM                string
	HostKeyLine           string
	Nodes                 []exitdial.NodeEntry
	ExitNode              string
	RoutePolicy           string
	UpstreamDNS           string
	InitialInterfaceIndex uint32
	RewriteHosts          []string
}

func tunNetworkConfigForMTU(mtu int) tunNetworkConfigReply {
	cfg := tun.DefaultNetworkConfig(mtu)
	excluded := make([]string, len(cfg.ExcludedIPv4CIDRs))
	for i, p := range cfg.ExcludedIPv4CIDRs {
		excluded[i] = p.String()
	}
	included := make([]string, len(cfg.IncludedIPv4CIDRs))
	for i, p := range cfg.IncludedIPv4CIDRs {
		included[i] = p.String()
	}
	return tunNetworkConfigReply{
		OK:                true,
		MTU:               cfg.MTU,
		LocalAddress:      cfg.LocalAddress.String(),
		PrefixLength:      cfg.PrefixLength,
		SubnetMask:        cfg.SubnetMask.String(),
		DNSAddress:        cfg.DNSAddress.String(),
		ExcludedIPv4CIDRs: excluded,
		IncludedIPv4CIDRs: included,
	}
}

// tunNetworkConfig returns the authoritative platform TUN network parameters
// as JSON. Pure and stateless: never calls applyTUNMemoryLimit, never opens
// tnet, and never allocates gVisor or registry state.
func tunNetworkConfig() string {
	return jsonString(tunNetworkConfigForMTU(platformTUNProfile().effectiveMTU()))
}

// sanitizeOSUpstreamDNS parses a comma-separated list of raw OS DNS resolver
// literals (bare IPv4/IPv6, bracketed IPv6, optional :port, optional %zone),
// unmaps ::ffff: IPv4-mapped IPv6 addresses, rejects loop and unusable ranges
// (0.0.0.0/8, 127.0.0.0/8, 169.254.0.0/16, 198.18.0.0/15, 224.0.0.0/3, ::,
// ::1, fe80::/10, ff00::/8), deduplicates while preserving order, formats each
// entry as host:port (defaulting port 53), and appends "default" when at least
// one usable server remains. Returns "" when no usable OS resolvers remain.
func sanitizeOSUpstreamDNS(rawCSV string) string {
	if strings.TrimSpace(rawCSV) == "" {
		return ""
	}
	parts := strings.Split(rawCSV, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts)+1)
	for _, raw := range parts {
		norm, ok := sanitizeOSUpstreamDNSEntry(raw)
		if !ok {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	if len(out) == 0 {
		return ""
	}
	out = append(out, "default")
	return strings.Join(out, ",")
}

func sanitizeOSUpstreamDNSEntry(raw string) (string, bool) {
	entry := strings.TrimSpace(raw)
	if entry == "" || strings.EqualFold(entry, "default") {
		return "", false
	}

	host := entry
	var port uint16 = 53

	if strings.HasPrefix(entry, "[") {
		closeIdx := strings.IndexByte(entry, ']')
		if closeIdx < 0 {
			return "", false
		}
		host = entry[1:closeIdx]
		rest := entry[closeIdx+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", false
			}
			portStr := rest[1:]
			if portStr != "" {
				p, err := strconv.ParseUint(portStr, 10, 16)
				if err != nil || p == 0 {
					return "", false
				}
				port = uint16(p)
			}
		}
	} else if strings.Count(entry, ":") == 1 {
		colonIdx := strings.LastIndexByte(entry, ':')
		host = entry[:colonIdx]
		portStr := entry[colonIdx+1:]
		if portStr != "" {
			p, err := strconv.ParseUint(portStr, 10, 16)
			if err != nil || p == 0 {
				return "", false
			}
			port = uint16(p)
		}
	}

	if pctIdx := strings.IndexByte(host, '%'); pctIdx >= 0 {
		host = host[:pctIdx]
	}
	if host == "" {
		return "", false
	}

	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "", false
	}
	addr = addr.WithZone("").Unmap()
	if !isUsableOSUpstreamDNS(addr) {
		return "", false
	}
	return netip.AddrPortFrom(addr, port).String(), true
}

func isUsableOSUpstreamDNS(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	if addr.Is4() {
		b := addr.As4()
		// Reject 0.0.0.0/8, 127.0.0.0/8, 224.0.0.0/3 (multicast & reserved).
		if b[0] == 0 || b[0] == 127 || b[0] >= 224 {
			return false
		}
		// Reject 169.254.0.0/16 (link-local).
		if b[0] == 169 && b[1] == 254 {
			return false
		}
		// Reject 198.18.0.0/15 (TUN virtual DNS, local IP, and Fake-IP subnet).
		if b[0] == 198 && (b[1]&0xfe) == 18 {
			return false
		}
		return true
	}
	// Reject ::, ::1, fe80::/10, ff00::/8.
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() {
		return false
	}
	return true
}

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
//	{"ok":true,"id":"tun-1","node":"<exitNode>","status":"<status>","policy":"<policy>"}   on success
//	{"error":"..."}                                                                        on failure
//
// Ownership of fd (> 0) transfers unconditionally to tunStart: on any error
// path (including argument validation before openTUNFromFD), fd is closed so
// native callers never leak or double-close the descriptor.
func tunStart(fd, mtu int, relay, keyPEM, hostKeyLine, nodesJSON, exitNode, routePolicy, upstreamDNS string) string {
	fdOwned := true
	defer func() {
		if fdOwned && fd > 0 {
			closeOwnedTUNFD(fd)
		}
	}()

	nodes, err := parseNodes(nodesJSON)
	if err != nil {
		return errorJSON(err)
	}

	fdOwned = false
	return tunStartWithParams(fd, tunStartParams{
		MTU:         mtu,
		Relay:       relay,
		KeyPEM:      keyPEM,
		HostKeyLine: hostKeyLine,
		Nodes:       nodes,
		ExitNode:    exitNode,
		RoutePolicy: routePolicy,
		UpstreamDNS: upstreamDNS,
	})
}

// tunStartJSON atomically starts a pure-Go L3/L4 TUN engine from a JSON
// configuration payload with keyPEM passed separately (never embedded in
// configJSON). It sanitizes upstream_dns via sanitizeOSUpstreamDNS, binds
// initial_if_index before opening tnet/TUN/exit, configures rewrite_hosts
// before selecting exit_node, and unconditionally closes fd (> 0) on any error.
func tunStartJSON(fd int, keyPEM, configJSON string) string {
	fdOwned := true
	defer func() {
		if fdOwned && fd > 0 {
			closeOwnedTUNFD(fd)
		}
	}()

	trimmed := strings.TrimSpace(configJSON)
	if trimmed == "" || trimmed[0] != '{' {
		return errorJSON(errors.New("tun: config must be a JSON object"))
	}
	var req tunStartConfig
	if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
		return errorJSON(fmt.Errorf("tun: config: %w", err))
	}
	if req.MTU < 0 {
		return errorJSON(fmt.Errorf("tun: invalid mtu %d", req.MTU))
	}
	if req.InitialInterfaceIndex < 0 || uint64(req.InitialInterfaceIndex) > math.MaxUint32 {
		return errorJSON(fmt.Errorf("tun: invalid initial_if_index %d", req.InitialInterfaceIndex))
	}
	mtu := req.MTU
	if mtu == 0 {
		mtu = platformTUNProfile().effectiveMTU()
	}

	fdOwned = false
	return tunStartWithParams(fd, tunStartParams{
		MTU:                   mtu,
		Relay:                 req.Relay,
		KeyPEM:                keyPEM,
		HostKeyLine:           req.HostKey,
		Nodes:                 req.Nodes,
		ExitNode:              req.ExitNode,
		RoutePolicy:           req.RoutePolicy,
		UpstreamDNS:           sanitizeOSUpstreamDNS(req.UpstreamDNS),
		InitialInterfaceIndex: uint32(req.InitialInterfaceIndex),
		RewriteHosts:          req.RewriteHosts,
	})
}

func tunStartWithParams(fd int, params tunStartParams) string {
	fdOwned := true
	defer func() {
		if fdOwned && fd > 0 {
			closeOwnedTUNFD(fd)
		}
	}()

	cfg, err := relayConfig(params.Relay, params.KeyPEM, params.HostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	policy, err := exitroute.ParsePolicy(params.RoutePolicy)
	if err != nil {
		return errorJSON(err)
	}
	fdOwned = false
	dev, err := openTUNFromFD(fd, params.MTU)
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

	// Buffer status notifications emitted during tunsession.Start until
	// tunInstances[id] is registered so native callbacks that synchronously
	// query tunStatus(id) or call tunStop(id) never see an unregistered id,
	// and failed starts never emit stale notifications.
	type statusEvent struct {
		node   string
		status exit.Status
	}
	var (
		gateMu  sync.Mutex
		ready   bool
		aborted bool
		pending []statusEvent
	)

	sessCfg := tunsession.Config{
		Device:                dev,
		MTU:                   params.MTU,
		Relay:                 cfg.Relay,
		Signer:                cfg.Signer,
		HostKeyPin:            params.HostKeyLine,
		Nodes:                 params.Nodes,
		ExitNode:              params.ExitNode,
		RoutePolicy:           policy,
		UpstreamDNS:           params.UpstreamDNS,
		InitialInterfaceIndex: params.InitialInterfaceIndex,
		RewriteHosts:          params.RewriteHosts,
		Cache:                 cache,
		SetExitTimeout:        tunSetExitTimeout,
		Log:                   logw,
		ProtectOverride:       currentTunProtectCallback,
		OnExitStatus: func(node string, status exit.Status) {
			gateMu.Lock()
			if aborted {
				gateMu.Unlock()
				return
			}
			if !ready {
				pending = append(pending, statusEvent{node: node, status: status})
				gateMu.Unlock()
				return
			}
			gateMu.Unlock()
			if cb := currentTunStatusCallback(); cb != nil {
				cb(id, node, string(status))
			}
		},
		OpenClient: tunOpenClient,
	}
	platformTUNProfile().apply(&sessCfg)
	sess, err := tunsession.Start(sessCfg)
	if err != nil {
		gateMu.Lock()
		aborted = true
		pending = nil
		gateMu.Unlock()
		return errorJSON(err)
	}

	initialNode := sess.SelectedExitNode()
	initialStatus := string(sess.ExitStatus())
	initialPolicy := sess.RoutePolicy()

	tunMu.Lock()
	tunInstances[id] = sess
	tunMu.Unlock()

	for {
		gateMu.Lock()
		if len(pending) == 0 {
			ready = true
			gateMu.Unlock()
			break
		}
		batch := pending
		pending = nil
		gateMu.Unlock()

		stopped := false
		for _, ev := range batch {
			if lookupTUN(id) != sess {
				stopped = true
				break
			}
			if cb := currentTunStatusCallback(); cb != nil {
				cb(id, ev.node, string(ev.status))
			}
		}
		if stopped {
			gateMu.Lock()
			aborted = true
			pending = nil
			gateMu.Unlock()
			break
		}
	}

	return jsonString(tunStartReply{
		OK:     true,
		ID:     id,
		Node:   initialNode,
		Status: initialStatus,
		Policy: initialPolicy,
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
	return jsonString(tunSetExitReply{
		OK:     true,
		Node:   selected,
		Status: string(st),
		Policy: sess.RoutePolicy(),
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
	return jsonString(tunSetRoutePolicyReply{
		OK:     true,
		Policy: canonical,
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

// tunNotifyNetworkChange notifies the running TUN engine of an underlying
// physical network change (e.g. Android Wi-Fi <-> Cellular switch), refreshing
// direct-host IPs, resetting pooled relay/node connections, and resetting the
// active exit transport while preserving the selected exit node.
func tunNotifyNetworkChange(id string) string {
	sess := lookupTUN(id)
	if sess == nil {
		return errorJSON(errUnknownTUN)
	}
	sess.NotifyNetworkChange()
	return okJSON()
}

// tunStatus returns a live JSON status snapshot for the running TUN engine.
func tunStatus(id string) string {
	sess := lookupTUN(id)
	if sess == nil {
		return errorJSON(errUnknownTUN)
	}
	snap := sess.Status()
	return jsonString(tunStatusReply{
		OK:     true,
		Node:   snap.Node,
		Status: string(snap.Status),
		Policy: snap.Policy,
		Stats: tunStatsReply{
			ActiveTCP:   snap.Stats.ActiveTCP,
			TotalTCP:    snap.Stats.TotalTCP,
			ActiveUDP:   snap.Stats.ActiveUDP,
			TotalUDP:    snap.Stats.TotalUDP,
			DNSQueries:  snap.Stats.DNSQueries,
			FakeIPAlloc: snap.Stats.FakeIPAlloc,
			RxBytes:     snap.Stats.RxBytes,
			TxBytes:     snap.Stats.TxBytes,
		},
	})
}
