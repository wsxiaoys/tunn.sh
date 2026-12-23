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
)

// defaultUpExitDial builds the production exit.DialFunc using
// exitdial.DialExit (dial.DialExitQUIC + exit.DialSession) with desktop SSH
// signer discovery, degraded direct-IP tracking, and netmon-driven QUIC
// auto-migration.
func defaultUpExitDial(relay string, logw io.Writer) exit.DialFunc {
	return newUpExitDial(relay, logw, upExitDegraded, upExitDegradedRelays, false, false, nil)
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
			onConnected = func(ec *dial.ExitConn, sess *exit.Session) func() {
				if ec.PathKind != "direct" && ec.PathKind != "direct-wan" {
					return nil
				}
				target := exitdial.NormalizeTarget(node.Name)
				roamCh, releaseRoam := netmon.Subscribe(ec.Conn.Context())
				ec.StartAutoMigrate(ec.Conn.Context(), dial.ExitMigrateConfig{
					RoamCh:                  roamCh,
					CloseOnRoamFail:         true,
					EnablePortHop:           env.Bool("TUNN_EXIT_PORT_HOP", true),
					CloseOnPortHopExhausted: true,
					OnMigrated: func(probeRTT time.Duration) {
						sess.SetPathKind(ec.PathKind)
						fmt.Fprintf(logw, "tunn up: exit QUIC migrated in %s (%s)\n", probeRTT.Round(time.Millisecond), ec.PathKind)
					},
					OnPortHopExhausted: func(curRTT time.Duration, lossRate float64) {
						ip := ec.PeerIP()
						if degraded != nil {
							degraded.Mark(target, ip)
						}
						fmt.Fprintf(logw, "tunn up: exit QUIC port-hop exhausted (ip=%s rtt=%s loss=%.0f%%, closing for redial)\n", ip, curRTT.Round(time.Millisecond), lossRate*100)
					},
					OnFailed: func(err error) {
						if degraded != nil {
							degraded.Clear()
						}
						if degradedRelays != nil {
							degradedRelays.Clear()
						}
						fmt.Fprintf(logw, "tunn up: exit QUIC roam migrate failed (closing for redial): %v\n", err)
					},
				})
				return releaseRoam
			}
		}
		return exitdial.DialExit(ctx, exitdial.ExitDialConfig{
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
				mergeExcludes := func() []string {
					var out []string
					if degradedRelays != nil {
						out = append(out, degradedRelays.Excluded(target)...)
					}
					out = append(out, exit.ExcludePeerRelaysFromContext(dctx)...)
					return out
				}
				if peerRelayOnly {
					dcfg.PeerRelayOnly = true
					dcfg.ExcludePeerRelays = mergeExcludes()
				} else {
					dcfg.DirectOnly = directOnly
					if degraded != nil {
						dcfg.SkipDirectIPs = degraded.SkippedIPs(target)
					}
					if !directOnly {
						dcfg.ExcludePeerRelays = mergeExcludes()
					}
				}
				return dcfg
			},
			SignerSource: signerSource,
			OnConnected:  onConnected,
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
	args = append(args,
		"-o", "ProxyCommand=none",
		"-o", "BatchMode=yes",
	)
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, host, "info", "--json")
	return args
}

// fetchRoomNodes runs `ssh <relay> info --json` and parses the room node list.
func fetchRoomNodes(ctx context.Context, relay string) ([]exitNodeInfo, error) {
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
	var payload struct {
		Nodes []exitNodeInfo `json:"nodes"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, fmt.Errorf("parse room info: %w", err)
	}
	sortExitNodes(payload.Nodes)
	return payload.Nodes, nil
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

type exitNodesFetchCall struct {
	done  chan struct{}
	nodes []exitNodeInfo
}

func (rt *upRuntime) refreshExitNodes(ctx context.Context, force bool) []exitNodeInfo {
	rt.exitMu.Lock()
	if !force && !rt.exitNodesFetchedAt.IsZero() && time.Since(rt.exitNodesFetchedAt) < exitNodesCacheTTL {
		nodes := append([]exitNodeInfo(nil), rt.exitNodes...)
		rt.exitMu.Unlock()
		return nodes
	}
	call := rt.exitNodesInFlight
	if call == nil {
		if ctx.Err() != nil {
			nodes := append([]exitNodeInfo(nil), rt.exitNodes...)
			rt.exitMu.Unlock()
			return nodes
		}
		call = &exitNodesFetchCall{done: make(chan struct{})}
		rt.exitNodesInFlight = call
		relay := rt.relay
		shutdownCh := rt.shutdownCh
		rt.exitMu.Unlock()

		// Use a detached, bounded context so one caller cancelling its
		// request does not abort the shared fetch for concurrent waiters.
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), exitNodesFetchTimeout)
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
			defer cancel()
			defer close(call.done)
			nodes, err := upFetchExitNodes(fetchCtx, relay)

			rt.exitMu.Lock()
			defer rt.exitMu.Unlock()
			if err != nil {
				rt.exitNodesErr = err.Error()
			} else {
				sorted := filterLocalExitNode(nodes, localNodeName())
				sortExitNodes(sorted)
				rt.exitNodes = sorted
				rt.exitNodesErr = ""
				rt.exitNodesFetchedAt = time.Now()
			}
			call.nodes = append([]exitNodeInfo(nil), rt.exitNodes...)
			if rt.exitNodesInFlight == call {
				rt.exitNodesInFlight = nil
			}
		}()
	} else {
		rt.exitMu.Unlock()
	}

	select {
	case <-call.done:
		return append([]exitNodeInfo(nil), call.nodes...)
	case <-ctx.Done():
		rt.exitMu.Lock()
		nodes := append([]exitNodeInfo(nil), rt.exitNodes...)
		rt.exitMu.Unlock()
		return nodes
	}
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
	nodes := append([]exitNodeInfo(nil), rt.exitNodes...)
	nodesErr := rt.exitNodesErr
	rt.exitMu.Unlock()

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
