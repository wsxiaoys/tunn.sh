package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/winconsole"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

const (
	// exitNodesCacheTTL bounds how long cached `ssh <relay> info --json`
	// results are reused before refreshing.
	exitNodesCacheTTL = 30 * time.Second

	// exitNodesFetchTimeout bounds a single `ssh <relay> info --json` call.
	exitNodesFetchTimeout = 10 * time.Second

	// exitSelectTimeout bounds a connect-on-select dial triggered via POST /v1/exit.
	exitSelectTimeout = 20 * time.Second
)

// exitNodeInfo is a room node entry parsed from `ssh <relay> info --json` and
// exposed in LocalAPI exit responses.
type exitNodeInfo struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	Platform string `json:"platform,omitempty"`
	Note     string `json:"note,omitempty"`
	HostKey  string `json:"host_key,omitempty"`
	NAT      string `json:"nat,omitempty"`
	Relay    bool   `json:"relay,omitempty"`
}

// exitStatus is the LocalAPI representation of the local mixed exit proxy and
// active exit node selection.
type exitStatus struct {
	Enabled         bool           `json:"enabled"`
	SelectedNode    string         `json:"selected_node,omitempty"`
	Status          string         `json:"status"`
	LastError       string         `json:"last_error,omitempty"`
	Listen          string         `json:"listen,omitempty"`
	SOCKS5URL       string         `json:"socks5_url,omitempty"`
	HTTPURL         string         `json:"http_url,omitempty"`
	Nodes           []exitNodeInfo `json:"nodes,omitempty"`
	NodesFetchError string         `json:"nodes_fetch_error,omitempty"`
}

func defaultExitListenAddr(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

var (
	upExitDegraded       = exitdial.NewDegradedIPTracker(0)
	upExitDegradedRelays = exitdial.NewDegradedRelayTracker(0)

	upDialExit               = exitdial.DialExit
	upAutoMigrateOnConnected = exitdial.AutoMigrateOnConnected
)

func newUpExitClientConfig(
	relay string,
	logw io.Writer,
	onBypassIP func(netip.Addr),
	customDial func(relay string, logw io.Writer) exit.DialFunc,
) exit.ClientConfig {
	if customDial != nil {
		return exit.ClientConfig{
			Dial: customDial(relay, logw),
			Log:  logw,
		}
	}
	return exit.ClientConfig{
		Dial:           newUpExitDial(relay, logw, upExitDegraded, upExitDegradedRelays, false, false, onBypassIP),
		PeerRelayDial:  newUpExitDial(relay, logw, nil, upExitDegradedRelays, false, true, onBypassIP),
		DirectDial:     newUpExitDial(relay, logw, upExitDegraded, upExitDegradedRelays, true, false, onBypassIP),
		DegradedRelays: upExitDegradedRelays,
		OnReset: func() {
			upExitDegraded.Clear()
		},
		Log: logw,
	}
}

// upExitDirectHosts builds the normalized list of always-direct STUN
// secondary hosts passed to exit.MixedServer so STUN probes measure the
// host's real WAN mapping instead of the exit node's IP. The central relay
// (e.g. tunn.sh) is intentionally omitted so users can browse tunn.sh through
// the exit proxy; STUN UDP/3478 to any host is forced direct at the UDP
// layer, and tunn up excludes its own MixedServer listener from ssh443 proxy
// selection to prevent self-proxy loops.
func upExitDirectHosts() []string {
	hosts := make([]string, 0, len(stun.DefaultSecondaries))
	seen := make(map[string]struct{}, len(stun.DefaultSecondaries))
	for _, raw := range stun.DefaultSecondaries {
		h := strings.TrimSpace(raw)
		if hostOnly, _, err := net.SplitHostPort(h); err == nil {
			h = hostOnly
		}
		h = strings.Trim(strings.TrimSpace(h), "[]")
		h = strings.ToLower(strings.TrimRight(h, "."))
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		hosts = append(hosts, h)
	}
	return hosts
}

func mergeUpExitRelayExcludes(ctx context.Context, target string, degradedRelays *exitdial.DegradedRelayTracker) []string {
	var out []string
	if degradedRelays != nil {
		out = append(out, degradedRelays.Excluded(target)...)
	}
	out = append(out, exit.ExcludePeerRelaysFromContext(ctx)...)
	return exit.CleanRelayNames(out)
}

func newUpExitDial(relay string, logw io.Writer, degraded *exitdial.DegradedIPTracker, degradedRelays *exitdial.DegradedRelayTracker, directOnly, peerRelayOnly bool, onBypassIP func(netip.Addr)) exit.DialFunc {
	if strings.TrimSpace(relay) == "" {
		relay = upDefaultRelay
	}
	if logw == nil {
		logw = io.Discard
	}
	signerSource := newDesktopExitSignerSource(relay)
	return func(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
		sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
		if len(sshCmd) == 0 {
			sshCmd = []string{"ssh"}
		}
		var onConnected func(ec *dial.ExitConn, sess *exit.Session) func()
		if !peerRelayOnly {
			onConnected = upAutoMigrateOnConnected(exitdial.AutoMigrateOptions{
				Target:         node.Name,
				Degraded:       degraded,
				DegradedRelays: degradedRelays,
				SubscribeRoam:  netmon.Subscribe,
				Log:            logw,
				LogPrefix:      "tunn up",
			})
		}
		return upDialExit(ctx, exitdial.ExitDialConfig{
			BuildDialConfig: func(dctx context.Context, target string) dial.Config {
				dcfg := dial.Config{
					Relay:          relay,
					Target:         target,
					Port:           "22",
					Log:            logw,
					OnPeerEndpoint: onBypassIP,
					RelayTransport: cli.NewTransport(cli.TransportConfig{
						Relay:  relay,
						Target: target,
						Port:   "22",
						SSH:    sshCmd,
					}),
				}
				device.ApplyDialEnv(&dcfg, env.CacheDir(), env.StateDir())
				if peerRelayOnly {
					dcfg.PeerRelayOnly = true
					dcfg.ExcludePeerRelays = mergeUpExitRelayExcludes(dctx, target, degradedRelays)
				} else {
					dcfg.DirectOnly = directOnly
					if degraded != nil {
						dcfg.SkipDirectIPs = degraded.SkippedIPs(target)
					}
					if !directOnly {
						dcfg.ExcludePeerRelays = mergeUpExitRelayExcludes(dctx, target, degradedRelays)
					}
				}
				return dcfg
			},
			SignerSource: signerSource,
			OnConnected:  onConnected,
			Degraded:     degraded,
		}, node)
	}
}

// fetchRoomNodesArgsFor builds the OpenSSH arguments for `ssh <relay> info --json`.
// On Unix it reuses cli.ControlSocketPath() with ControlMaster=auto and
// ControlPersist=300 so room discovery rides the warm relay ControlMaster
// alongside `tunn dial` and `tunn _sync`. On Windows, Win32-OpenSSH does not
// support ControlMaster, so those flags are omitted.
func fetchRoomNodesArgsFor(goos, relay string) []string {
	if strings.TrimSpace(relay) == "" {
		relay = upDefaultRelay
	}
	host, port := splitRelayHostPort(relay)
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
	}
	if goos != "windows" {
		args = append(args,
			"-o", "ControlMaster=auto",
			"-o", "ControlPath="+cli.ControlSocketPath(),
			"-o", "ControlPersist=300",
		)
	}
	args = append(args, "-o", "BatchMode=yes")
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, host, "info", "--json")
	return args
}

// runRoomInfoJSON runs `ssh <relay> info --json` and returns its stdout bytes.
func runRoomInfoJSON(ctx context.Context, relay string) ([]byte, error) {
	if strings.TrimSpace(relay) == "" {
		relay = upDefaultRelay
	}
	fetchCtx, cancel := context.WithTimeout(ctx, exitNodesFetchTimeout)
	defer cancel()

	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	args := fetchRoomNodesArgsFor(runtime.GOOS, relay)

	cmd := exec.CommandContext(fetchCtx, sshCmd[0], append(append([]string(nil), sshCmd[1:]...), args...)...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			msg := strings.TrimSpace(string(ee.Stderr))
			return nil, fmt.Errorf("ssh %s info --json: %s", relay, msg)
		}
		return nil, fmt.Errorf("ssh %s info --json: %w", relay, err)
	}
	return out, nil
}

// roomInfo is the combined result parsed from a single `ssh <relay> info --json`
// call: caller room roles (nil when undetermined -> fail-open) and room nodes.
type roomInfo struct {
	Roles *roomRoles
	Nodes []exitNodeInfo
}

// parseRoomInfo parses both caller room roles and room nodes from a single
// `ssh <relay> info --json` payload. When neither device nor node role can be
// determined, Roles is left nil (fail-open) while Nodes are still returned.
func parseRoomInfo(raw []byte) (roomInfo, error) {
	var payload struct {
		Self    string             `json:"self"`
		Nodes   []exitNodeInfo     `json:"nodes"`
		Devices *[]json.RawMessage `json:"devices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return roomInfo{}, fmt.Errorf("parse room info: %w", err)
	}
	sortExitNodes(payload.Nodes)

	self := strings.TrimSpace(payload.Self)
	isDevice := payload.Devices != nil
	isNode := false
	if self != "" {
		for _, n := range payload.Nodes {
			if strings.EqualFold(strings.TrimSpace(n.Name), self) {
				isNode = true
				break
			}
		}
	}
	var roles *roomRoles
	if isDevice || isNode {
		roles = &roomRoles{
			Device: isDevice,
			Node:   isNode,
		}
	}
	return roomInfo{
		Roles: roles,
		Nodes: payload.Nodes,
	}, nil
}

// fetchRoomInfo fetches both caller room roles and room nodes in a single
// `ssh <relay> info --json` call.
func fetchRoomInfo(ctx context.Context, relay string) (roomInfo, error) {
	out, err := runRoomInfoJSON(ctx, relay)
	if err != nil {
		return roomInfo{}, err
	}
	return parseRoomInfo(out)
}

// exitNodeRank orders relay-capable, online, non-symmetric nodes first.
func exitNodeRank(n exitNodeInfo) int {
	if !n.Relay {
		return 3
	}
	if n.Status != "online" {
		return 2
	}
	if strings.EqualFold(strings.TrimSpace(n.NAT), "symmetric") {
		return 1
	}
	return 0
}

func sortExitNodes(nodes []exitNodeInfo) {
	sort.SliceStable(nodes, func(i, j int) bool {
		ri, rj := exitNodeRank(nodes[i]), exitNodeRank(nodes[j])
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(nodes[i].Name) < strings.ToLower(nodes[j].Name)
	})
}

func localNodeName() string {
	if upLocalNodeName == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(upLocalNodeName()))
}

func filterLocalExitNode(nodes []exitNodeInfo, local string) []exitNodeInfo {
	if local == "" {
		return append([]exitNodeInfo(nil), nodes...)
	}
	out := make([]exitNodeInfo, 0, len(nodes))
	for _, n := range nodes {
		if strings.EqualFold(strings.TrimSpace(n.Name), local) {
			continue
		}
		out = append(out, n)
	}
	return out
}

func defaultExitNode(nodes []exitNodeInfo) (exitNodeInfo, bool) {
	local := localNodeName()
	var best exitNodeInfo
	bestRank := 3
	found := false
	for _, n := range nodes {
		if !n.Relay {
			continue
		}
		if local != "" && strings.EqualFold(strings.TrimSpace(n.Name), local) {
			continue
		}
		r := exitNodeRank(n)
		if !found || r < bestRank {
			best = n
			bestRank = r
			found = true
		}
	}
	return best, found
}

type roomInfoFetchCall struct {
	relay string
	done  chan struct{}
	nodes []exitNodeInfo
	err   string
}

// roomInfoCache caches both caller room roles and room exit nodes from a single
// `ssh <relay> info --json` poll, deduplicating concurrent callers and
// invalidating cached data whenever the active relay changes.
type roomInfoCache struct {
	shutdownCh   <-chan struct{}
	currentRelay func() string
	fetchFn      func(context.Context, string) (roomInfo, error)
	localNameFn  func() string

	mu             sync.Mutex
	relay          string
	roles          *roomRoles
	rolesFetchedAt time.Time
	nodes          []exitNodeInfo
	nodesErr       string
	nodesFetchedAt time.Time
	inFlight       *roomInfoFetchCall
}

func newRoomInfoCache(
	shutdownCh <-chan struct{},
	currentRelay func() string,
	fetchFn func(context.Context, string) (roomInfo, error),
	localNameFn func() string,
) *roomInfoCache {
	return &roomInfoCache{
		shutdownCh:   shutdownCh,
		currentRelay: currentRelay,
		fetchFn:      fetchFn,
		localNameFn:  localNameFn,
	}
}

func (c *roomInfoCache) startFetchLocked(ctx context.Context, relay string) *roomInfoFetchCall {
	call := &roomInfoFetchCall{
		relay: relay,
		done:  make(chan struct{}),
	}
	c.inFlight = call

	fetchFn := c.fetchFn
	if fetchFn == nil {
		if upFetchRoomInfo != nil {
			fetchFn = upFetchRoomInfo
		} else {
			fetchFn = fetchRoomInfo
		}
	}
	localFn := c.localNameFn
	if localFn == nil {
		localFn = upLocalNodeName
	}
	shutdownCh := c.shutdownCh
	currentRelay := c.currentRelay

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	// Use a detached, bounded context so one caller cancelling its request does
	// not abort the shared fetch for concurrent waiters.
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), exitNodesFetchTimeout)
	if shutdownCh != nil {
		go func() {
			select {
			case <-shutdownCh:
				cancel()
			case <-fetchCtx.Done():
			}
		}()
	}

	go func() {
		defer close(call.done)
		defer cancel()

		info, err := fetchFn(fetchCtx, relay)
		if currentRelay != nil && currentRelay() != relay {
			c.mu.Lock()
			if c.inFlight == call {
				c.inFlight = nil
			}
			c.mu.Unlock()
			return
		}

		now := time.Now()
		c.mu.Lock()
		relayChanged := c.relay != relay
		c.relay = relay
		c.rolesFetchedAt = now
		if err != nil {
			c.roles = nil
			if relayChanged {
				c.nodes = nil
				c.nodesFetchedAt = time.Time{}
			}
			c.nodesErr = err.Error()
		} else {
			if info.Roles != nil {
				cp := *info.Roles
				c.roles = &cp
			} else {
				c.roles = nil
			}
			local := ""
			if localFn != nil {
				local = strings.ToLower(strings.TrimSpace(localFn()))
			}
			sorted := filterLocalExitNode(info.Nodes, local)
			sortExitNodes(sorted)
			c.nodes = sorted
			c.nodesErr = ""
			c.nodesFetchedAt = now
		}
		call.nodes = append([]exitNodeInfo(nil), c.nodes...)
		call.err = c.nodesErr
		if c.inFlight == call {
			c.inFlight = nil
		}
		c.mu.Unlock()
	}()

	return call
}

func (c *roomInfoCache) cachedRoles(ctx context.Context, relay string) *roomRoles {
	c.mu.Lock()
	var cp *roomRoles
	relayChanged := c.relay != relay
	if !relayChanged && c.roles != nil {
		r := *c.roles
		cp = &r
	}
	stale := relayChanged || c.rolesFetchedAt.IsZero() || time.Since(c.rolesFetchedAt) >= exitNodesCacheTTL
	c.mu.Unlock()

	if stale {
		c.refreshAsync(ctx, relay)
	}
	return cp
}

func (c *roomInfoCache) refreshAsync(ctx context.Context, relay string) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	if c.inFlight != nil && c.inFlight.relay == relay {
		c.mu.Unlock()
		return
	}
	c.startFetchLocked(ctx, relay)
	c.mu.Unlock()
}

func (c *roomInfoCache) refreshNodes(ctx context.Context, relay string, force bool) ([]exitNodeInfo, string) {
	c.mu.Lock()
	relayChanged := c.relay != relay
	if !force && !relayChanged && !c.nodesFetchedAt.IsZero() && time.Since(c.nodesFetchedAt) < exitNodesCacheTTL {
		nodes := append([]exitNodeInfo(nil), c.nodes...)
		errStr := c.nodesErr
		c.mu.Unlock()
		return nodes, errStr
	}
	call := c.inFlight
	if call == nil || call.relay != relay {
		if ctx != nil && ctx.Err() != nil {
			var nodes []exitNodeInfo
			var errStr string
			if !relayChanged {
				nodes = append([]exitNodeInfo(nil), c.nodes...)
				errStr = c.nodesErr
			}
			c.mu.Unlock()
			return nodes, errStr
		}
		call = c.startFetchLocked(ctx, relay)
	}
	c.mu.Unlock()

	if ctx == nil {
		<-call.done
		return append([]exitNodeInfo(nil), call.nodes...), call.err
	}
	select {
	case <-call.done:
		return append([]exitNodeInfo(nil), call.nodes...), call.err
	case <-ctx.Done():
		c.mu.Lock()
		var nodes []exitNodeInfo
		var errStr string
		if c.relay == relay {
			nodes = append([]exitNodeInfo(nil), c.nodes...)
			errStr = c.nodesErr
		}
		c.mu.Unlock()
		return nodes, errStr
	}
}

func (c *roomInfoCache) cachedNodes(relay string) ([]exitNodeInfo, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.relay != relay {
		return nil, ""
	}
	return append([]exitNodeInfo(nil), c.nodes...), c.nodesErr
}

func (rt *upRuntime) roomInfo() *roomInfoCache {
	rt.exitMu.Lock()
	if rt.roomCache == nil {
		rt.roomCache = newRoomInfoCache(rt.shutdownCh, nil, rt.deps.FetchRoomInfo, rt.deps.LocalNodeName)
	}
	c := rt.roomCache
	rt.exitMu.Unlock()
	return c
}

func (rt *upRuntime) refreshExitNodes(ctx context.Context, force bool) []exitNodeInfo {
	nodes, _ := rt.roomInfo().refreshNodes(ctx, rt.relay, force)
	return nodes
}

func (rt *upRuntime) exitStatusSnapshot() *exitStatus {
	var st exit.ClientState
	if rt.exitClient != nil {
		st = rt.exitClient.State()
	} else {
		st.Status = exit.StatusIdle
	}
	if st.Status == "" {
		st.Status = exit.StatusIdle
	}

	rt.exitMu.Lock()
	enabled := rt.exitEnabled
	addr := rt.exitAddr
	relay := rt.relay
	c := rt.roomCache
	rt.exitMu.Unlock()

	var nodes []exitNodeInfo
	var nodesErr string
	if c != nil {
		nodes, nodesErr = c.cachedNodes(relay)
	}

	return &exitStatus{
		Enabled:         enabled,
		SelectedNode:    st.Node.Name,
		Status:          string(st.Status),
		LastError:       st.LastError,
		Listen:          addr,
		SOCKS5URL:       exit.SOCKS5ProxyURL(addr),
		HTTPURL:         exit.HTTPProxyURL(addr),
		Nodes:           nodes,
		NodesFetchError: nodesErr,
	}
}
