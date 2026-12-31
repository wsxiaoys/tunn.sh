package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/knownhosts"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/x/link/dial"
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
	Name     string     `json:"name"`
	Status   string     `json:"status"`
	Platform string     `json:"platform,omitempty"`
	Note     string     `json:"note,omitempty"`
	HostKey  string     `json:"host_key,omitempty"`
	NAT      string     `json:"nat,omitempty"`
	Relay    bool       `json:"relay,omitempty"`
	Since    *time.Time `json:"since,omitempty"`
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

func newUpExitClientConfig(
	relay string,
	logw io.Writer,
	onBypassIP func(netip.Addr),
	customDial func(relay string, logw io.Writer) exit.DialFunc,
) exit.ClientConfig {
	if strings.TrimSpace(relay) == "" {
		relay = upDefaultRelay
	}
	if logw == nil {
		logw = io.Discard
	}
	if customDial != nil {
		return exit.ClientConfig{
			Dial: customDial(relay, logw),
			Log:  logw,
		}
	}
	return exitdial.NewExitClientConfig(exitdial.ExitClientOptions{
		BuildDialConfig: func(dctx context.Context, target string) dial.Config {
			return buildDesktopDialConfig(dctx, relay, target, logw, onBypassIP, env.CacheDir(), env.StateDir())
		},
		SignerSource:  newDesktopExitSignerSource(relay),
		SubscribeRoam: netmon.Subscribe,
		Log:           logw,
		LogPrefix:     "tunn up",
	})
}

func buildDesktopDialConfig(
	dctx context.Context,
	relay, target string,
	logw io.Writer,
	onBypassIP func(netip.Addr),
	cacheDir, stateDir string,
) dial.Config {
	sshCmd := sshresolve.ResolveTargetSSH(dctx, strings.Fields(os.Getenv("TUNN_SSH")), target)
	dcfg := dial.Config{
		Relay:          relay,
		Target:         target,
		Port:           "22",
		Log:            logw,
		OnPeerEndpoint: onBypassIP,
		RelayTransport: cli.NewTransport(cli.TransportConfig{
			Relay:      relay,
			Target:     target,
			Port:       "22",
			SSH:        sshCmd,
			HideWindow: true,
		}),
	}
	device.ApplyDialEnv(&dcfg, cacheDir, stateDir)
	return dcfg
}

type desktopNodeDialer struct {
	relay      string
	logw       io.Writer
	onBypassIP func(netip.Addr)
	dataDir    func() string
	cacheDir   func() string
	stateDir   func() string
	userHome   func() (string, error)
	signerDeps exitSignerDeps
	buildDial  func(dctx context.Context, target string) dial.Config
	dialFn     func(ctx context.Context, cfg dial.Config) (net.Conn, error)
	ensureKH   func(path, target, port, hostKey string) error
	verifyKH   func(path, target, port string, pub ssh.PublicKey) error
}

var _ exitdial.NodeDialer = (*desktopNodeDialer)(nil)

func newDesktopNodeDialer(relay string, logw io.Writer, onBypassIP func(netip.Addr)) exitdial.NodeDialer {
	if strings.TrimSpace(relay) == "" {
		relay = upDefaultRelay
	}
	if logw == nil {
		logw = io.Discard
	}
	d := &desktopNodeDialer{
		relay:      relay,
		logw:       logw,
		onBypassIP: onBypassIP,
		dataDir:    env.DataDir,
		cacheDir:   env.CacheDir,
		stateDir:   env.StateDir,
		userHome:   os.UserHomeDir,
		signerDeps: appDeps.ExitSigner,
		dialFn:     dial.Dial,
		ensureKH:   knownhosts.Ensure,
		verifyKH:   knownhosts.Verify,
	}
	d.buildDial = func(dctx context.Context, target string) dial.Config {
		return buildDesktopDialConfig(dctx, d.relay, target, d.logw, d.onBypassIP, d.cacheDir(), d.stateDir())
	}
	return d
}

func (d *desktopNodeDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	target := exitdial.NormalizeTarget(node)
	dialCtx, dialCancel := context.WithTimeout(ctx, exitdial.DefaultNodeDialTimeout)
	defer dialCancel()

	dcfg := d.buildDial(dialCtx, target)
	khPath := knownhosts.Path(d.dataDir())

	var (
		hkMu       sync.Mutex
		learnedPub ssh.PublicKey
		hkErr      error
	)
	dcfg.OnHostKey = func(hostKeyLine string) {
		pub, _, opts, rest, err := ssh.ParseAuthorizedKey([]byte(hostKeyLine))
		if err != nil || len(opts) > 0 || len(bytes.TrimSpace(rest)) > 0 || pub.Type() != ssh.KeyAlgoED25519 {
			hkMu.Lock()
			if hkErr == nil {
				if err != nil {
					hkErr = fmt.Errorf("webproxy: parse relay host key for %s: %w", target, err)
				} else {
					hkErr = fmt.Errorf("webproxy: invalid relay host key for %s", target)
				}
			}
			hkMu.Unlock()
			return
		}
		var ensureErr error
		if khPath != "" {
			ensureErr = d.ensureKH(khPath, target, "22", hostKeyLine)
		}
		hkMu.Lock()
		if ensureErr != nil {
			if hkErr == nil {
				hkErr = ensureErr
			}
		} else if learnedPub == nil {
			learnedPub = pub
		}
		hkMu.Unlock()
	}

	conn, err := d.dialFn(dialCtx, dcfg)
	if err != nil {
		return nil, nil, fmt.Errorf("dial(relay=%s target=%s): %w", d.relay, target, err)
	}
	release := func() {
		_ = conn.Close()
	}

	hkMu.Lock()
	pinnedPub := learnedPub
	pinErr := hkErr
	hkMu.Unlock()
	if hostKey == nil && pinErr != nil {
		release()
		return nil, nil, pinErr
	}

	signers, cleanupSigners, err := resolveDesktopTargetSignersWithDeps(dialCtx, d.relay, target, d.signerDeps)
	if err != nil {
		release()
		return nil, nil, err
	}
	defer cleanupSigners()

	expectedPub := hostKey
	if expectedPub == nil {
		expectedPub = pinnedPub
	}

	auth := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback: d.hostKeyCallback(target, khPath, expectedPub),
	}
	cl, err := exitdial.DialSSHConn(dialCtx, conn, target, auth, exitdial.DefaultNodeDialTimeout)
	if err != nil {
		release()
		return nil, nil, err
	}
	return cl, release, nil
}

func (d *desktopNodeDialer) hostKeyCallback(target, khPath string, expectedPub ssh.PublicKey) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, presented ssh.PublicKey) error {
		if expectedPub != nil {
			if bytes.Equal(presented.Marshal(), expectedPub.Marshal()) {
				return nil
			}
			return fmt.Errorf("%w: server key does not match pinned key for %s", knownhosts.ErrHostKeyMismatch, target)
		}
		// No relay host key learned (e.g. pure relay fallback): fail closed
		// against managed known_hosts, checking ~/.ssh/known_hosts only when
		// managed known_hosts has no pin for target.
		if khPath != "" {
			err := d.verifyKH(khPath, target, "22", presented)
			if err == nil {
				return nil
			}
			if !errors.Is(err, knownhosts.ErrHostKeyUnknown) {
				return err
			}
		}
		if d.userHome != nil {
			if home, err := d.userHome(); err == nil && strings.TrimSpace(home) != "" {
				userKH := filepath.Join(home, ".ssh", "known_hosts")
				err := d.verifyKH(userKH, target, "22", presented)
				if err == nil {
					return nil
				}
				if errors.Is(err, knownhosts.ErrHostKeyMismatch) {
					return err
				}
			}
		}
		return fmt.Errorf("%w: no pinned host key for %s", knownhosts.ErrHostKeyUnknown, target)
	}
}

// runRoomInfoJSON executes `info --json` on relay in-process via DialRelaySSH
// using `Host *.tunn`'s resolved identity and Option A relay host-key verification.
func runRoomInfoJSON(ctx context.Context, relay string) ([]byte, error) {
	return runRoomInfoJSONWithDial(ctx, relay, env.DataDir(), strings.Fields(os.Getenv("TUNN_SSH")), sshresolve.DialRelaySSH)
}

func runRoomInfoJSONWithDial(
	ctx context.Context,
	relay, dataDir string,
	sshCmd []string,
	dialFn relayDialFunc,
) ([]byte, error) {
	if dialFn == nil {
		dialFn = sshresolve.DialRelaySSH
	}
	relay = strings.TrimSpace(relay)
	if relay == "" {
		relay = upDefaultRelay
	}
	fetchCtx, cancel := context.WithTimeout(ctx, exitNodesFetchTimeout)
	defer cancel()

	client, _, err := dialFn(fetchCtx, sshresolve.RelayDialOptions{
		Relay:            relay,
		User:             "tunn",
		SSH:              sshCmd,
		ConfigHost:       sshresolve.DefaultTargetProbeHost,
		DataDir:          dataDir,
		HandshakeTimeout: exitNodesFetchTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("ssh %s info --json: %w", relay, err)
	}
	defer client.Close()
	stop := context.AfterFunc(fetchCtx, func() { _ = client.Close() })
	defer stop()

	sess, err := client.NewSession()
	if err != nil {
		if fetchCtx.Err() != nil {
			return nil, fmt.Errorf("ssh %s info --json: %w", relay, fetchCtx.Err())
		}
		return nil, fmt.Errorf("ssh %s info --json: %w", relay, err)
	}
	defer sess.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	sess.Stdout = &stdoutBuf
	sess.Stderr = &stderrBuf
	if err := sess.Run("info --json"); err != nil {
		if msg := strings.TrimSpace(stderrBuf.String()); msg != "" {
			return nil, fmt.Errorf("ssh %s info --json: %s", relay, msg)
		}
		if fetchCtx.Err() != nil {
			return nil, fmt.Errorf("ssh %s info --json: %w", relay, fetchCtx.Err())
		}
		return nil, fmt.Errorf("ssh %s info --json: %w", relay, err)
	}
	return stdoutBuf.Bytes(), nil
}

// roomInfo is the combined result parsed from a single `ssh <relay> info --json`
// call: caller room roles (nil when undetermined -> fail-open) and room nodes.
type roomInfo struct {
	Roles *roomRoles
	Nodes []exitNodeInfo
}

// parseRoomInfo parses caller room roles and room nodes from a single
// `ssh <relay> info --json` payload. When neither device nor node role can be
// determined, Roles is left nil (fail-open) while Nodes are still returned.
func parseRoomInfo(raw []byte) (roomInfo, error) {
	var payload struct {
		Self    string         `json:"self"`
		Nodes   []exitNodeInfo `json:"nodes"`
		Devices *[]struct {
			Fingerprint string `json:"fingerprint"`
			Self        bool   `json:"self"`
		} `json:"devices"`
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

// fetchRoomInfo fetches caller room roles and room nodes in a single
// in-process `info --json` SSH call.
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

func defaultExitNode(nodes []exitNodeInfo, local string) (exitNodeInfo, bool) {
	local = strings.ToLower(strings.TrimSpace(local))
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
	relay      string
	done       chan struct{}
	nodes      []exitNodeInfo
	err        string
	staleRelay bool
}

// roomInfoCache caches both caller room roles and room exit nodes from a single
// `ssh <relay> info --json` poll, deduplicating concurrent callers and
// invalidating cached data whenever the active relay changes.
type roomInfoCache struct {
	shutdownCh   <-chan struct{}
	currentRelay func() string
	fetchFn      func(context.Context, string) (roomInfo, error)
	localNameFn  func() string

	mu              sync.Mutex
	relay           string
	roles           *roomRoles
	rolesFetchedAt  time.Time
	nodes           []exitNodeInfo
	nodesErr        string
	nodesFetchedAt  time.Time
	lastOnlineSince map[string]time.Time
	onNodesUpdate   func(nodes []exitNodeInfo, prevOnlineSince map[string]time.Time)
	inFlight        *roomInfoFetchCall
}

func (c *roomInfoCache) setOnNodesUpdate(fn func(nodes []exitNodeInfo, prevOnlineSince map[string]time.Time)) {
	c.mu.Lock()
	c.onNodesUpdate = fn
	c.mu.Unlock()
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
		fetchFn = fetchRoomInfo
	}
	localFn := c.localNameFn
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
		if currentRelay != nil {
			if active := currentRelay(); active != relay {
				c.mu.Lock()
				call.staleRelay = true
				if active == "" {
					call.err = fmt.Sprintf("relay cleared during fetch (%s)", relay)
				} else {
					call.err = fmt.Sprintf("relay changed during fetch (%s -> %s)", relay, active)
				}
				if c.inFlight == call {
					c.inFlight = nil
				}
				c.mu.Unlock()
				return
			}
		}

		now := time.Now()
		var (
			onUpdate        func(nodes []exitNodeInfo, prevOnlineSince map[string]time.Time)
			prevOnlineSince map[string]time.Time
			nodesSnap       []exitNodeInfo
		)
		c.mu.Lock()
		relayChanged := c.relay != relay
		c.relay = relay
		c.rolesFetchedAt = now
		if err != nil {
			c.roles = nil
			if relayChanged {
				c.nodes = nil
				c.nodesFetchedAt = time.Time{}
				c.lastOnlineSince = nil
			}
			c.nodesErr = err.Error()
		} else {
			if relayChanged {
				c.lastOnlineSince = nil
			}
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
			if len(c.lastOnlineSince) > 0 {
				prevOnlineSince = make(map[string]time.Time, len(c.lastOnlineSince))
				for k, v := range c.lastOnlineSince {
					prevOnlineSince[k] = v
				}
			}
			nextOnlineSince := make(map[string]time.Time, len(sorted))
			for _, n := range sorted {
				if n.Status == "online" && n.Since != nil && !n.Since.IsZero() {
					if key := strings.ToLower(strings.TrimSpace(n.Name)); key != "" {
						nextOnlineSince[key] = *n.Since
					}
				}
			}
			c.lastOnlineSince = nextOnlineSince
			c.nodes = sorted
			c.nodesErr = ""
			c.nodesFetchedAt = now
			onUpdate = c.onNodesUpdate
			nodesSnap = append([]exitNodeInfo(nil), c.nodes...)
		}
		call.nodes = append([]exitNodeInfo(nil), c.nodes...)
		call.err = c.nodesErr
		if c.inFlight == call {
			c.inFlight = nil
		}
		c.mu.Unlock()
		if onUpdate != nil {
			onUpdate(nodesSnap, prevOnlineSince)
		}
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

const maxRoomInfoRelayRetries = 2

func (c *roomInfoCache) refreshNodes(ctx context.Context, relay string, force bool) ([]exitNodeInfo, string) {
	for attempt := 0; ; attempt++ {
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
		} else {
			select {
			case <-call.done:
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
		if call.staleRelay {
			if attempt < maxRoomInfoRelayRetries && c.currentRelay != nil {
				if next := c.currentRelay(); next != "" && (ctx == nil || ctx.Err() == nil) {
					relay = next
					continue
				}
			}
			return nil, call.err
		}
		return append([]exitNodeInfo(nil), call.nodes...), call.err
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

// reconcileExitClientWithRoomNodes proactively evicts an active exit transport
// when a fresh roomInfoCache snapshot observes the selected exit node turn
// offline/absent or restart with a changed lease timestamp (since), covering
// idle LAN sessions well before the 25s QUICKeepAlive / 60s idle timeout.
func reconcileExitClientWithRoomNodes(exitClient *exit.Client, nodes []exitNodeInfo, prevOnlineSince map[string]time.Time) {
	if exitClient == nil {
		return
	}
	st := exitClient.State()
	if st.Node.Name == "" || st.Status == exit.StatusIdle || st.Status == exit.StatusUDPBlocked {
		return
	}
	want := strings.ToLower(strings.TrimSpace(st.Node.Name))
	for _, n := range nodes {
		if strings.ToLower(strings.TrimSpace(n.Name)) != want {
			continue
		}
		if n.Status != "online" {
			exitClient.EvictNodeSession(st.Node.Name, fmt.Errorf("exit node %s is %s", st.Node.Name, n.Status))
			return
		}
		if n.Since != nil && !n.Since.IsZero() {
			if prev, ok := prevOnlineSince[want]; ok && !n.Since.Equal(prev) {
				exitClient.EvictNodeSession(st.Node.Name, fmt.Errorf("exit node %s restarted", st.Node.Name))
			}
		}
		return
	}
	exitClient.EvictNodeSession(st.Node.Name, fmt.Errorf("exit node %s is no longer available", st.Node.Name))
}

func (rt *upRuntime) roomInfo() *roomInfoCache {
	rt.exitMu.Lock()
	if rt.roomCache == nil {
		deps := rt.deps.resolve()
		c := newRoomInfoCache(rt.shutdownCh, nil, deps.FetchRoomInfo, deps.LocalNodeName)
		c.setOnNodesUpdate(func(nodes []exitNodeInfo, prevOnlineSince map[string]time.Time) {
			reconcileExitClientWithRoomNodes(rt.exitClient, nodes, prevOnlineSince)
		})
		rt.roomCache = c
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
