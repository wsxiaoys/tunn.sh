package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/prefs"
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
	Online   bool   `json:"online"`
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

// exitConnSession wraps an authenticated *exit.Session and its owning
// *dial.ExitConn so Close tears down both the session and underlying UDP/QUIC
// transports cleanly.
type exitConnSession struct {
	sess *exit.Session
	ec   *dial.ExitConn
}

func (w *exitConnSession) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return w.sess.DialTCP(ctx, host, port)
}

func (w *exitConnSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return w.sess.OpenUDP()
}

func (w *exitConnSession) Close() error {
	serr := w.sess.Close()
	cerr := w.ec.Close()
	if serr != nil {
		return serr
	}
	return cerr
}

func defaultExitListenAddr(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

// defaultUpExitDial builds the production exit.DialFunc using
// dial.DialExitQUIC and exit.DialSession with desktop SSH signer discovery.
func defaultUpExitDial(relay string, logw io.Writer) exit.DialFunc {
	if strings.TrimSpace(relay) == "" {
		relay = upDefaultRelay
	}
	if logw == nil {
		logw = io.Discard
	}
	signerSource := newDesktopExitSignerSource(relay)
	return func(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
		target := strings.TrimSpace(node.Name)
		if target == "" {
			return exit.DialResult{}, exit.ErrNoExitNode
		}
		if !strings.HasSuffix(strings.ToLower(target), ".tunn") {
			target += ".tunn"
		}
		sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
		if len(sshCmd) == 0 {
			sshCmd = []string{"ssh"}
		}
		ec, err := dial.DialExitQUIC(ctx, dial.Config{
			Relay:    relay,
			Target:   target,
			Port:     "22",
			CacheDir: env.CacheDir(),
			StateDir: env.StateDir(),
			Log:      logw,
			RelayTransport: dialcli.NewTransport(dialcli.TransportConfig{
				Relay:  relay,
				Target: target,
				Port:   "22",
				SSH:    sshCmd,
			}),
		})
		if err != nil {
			// When all direct / direct-wan / peer-relay QUIC candidates fail
			// (noPathError), surface ErrUDPBlocked so exit.Client reports
			// StatusUDPBlocked ("UDP blocked").
			if strings.Contains(err.Error(), "no path to ") {
				return exit.DialResult{}, fmt.Errorf("%w: %v", exit.ErrUDPBlocked, err)
			}
			return exit.DialResult{}, err
		}
		sess, err := exit.DialSession(ctx, ec.Conn, nil, signerSource)
		if err != nil {
			_ = ec.Close()
			return exit.DialResult{}, err
		}
		sess.SetPathKind(ec.PathKind)
		return exit.DialResult{
			Session:  &exitConnSession{sess: sess, ec: ec},
			PathKind: ec.PathKind,
		}, nil
	}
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
	host, port := splitRelayHostPort(relay)
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
		"-o", "BatchMode=yes",
	}
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, host, "info", "--json")

	cmd := exec.CommandContext(fetchCtx, sshCmd[0], append(append([]string(nil), sshCmd[1:]...), args...)...)
	cmd.Env = env.SubprocessEnv()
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
	if !n.Online {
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

func defaultExitNode(nodes []exitNodeInfo) (exitNodeInfo, bool) {
	var best exitNodeInfo
	bestRank := 3
	found := false
	for _, n := range nodes {
		if !n.Relay {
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

func updateExitPortPref(port int) error {
	dataDir := env.DataDir()
	p, err := prefs.Load(dataDir)
	if err != nil {
		return err
	}
	p.ExitPort = port
	return prefs.Save(dataDir, p)
}

func (rt *upRuntime) refreshExitNodes(ctx context.Context, force bool) []exitNodeInfo {
	rt.exitMu.Lock()
	if !force && !rt.exitNodesFetchedAt.IsZero() && time.Since(rt.exitNodesFetchedAt) < exitNodesCacheTTL {
		nodes := append([]exitNodeInfo(nil), rt.exitNodes...)
		rt.exitMu.Unlock()
		return nodes
	}
	relay := rt.relay
	rt.exitMu.Unlock()

	nodes, err := upFetchExitNodes(ctx, relay)

	rt.exitMu.Lock()
	defer rt.exitMu.Unlock()
	if err != nil {
		rt.exitNodesErr = err.Error()
		return append([]exitNodeInfo(nil), rt.exitNodes...)
	}
	sorted := append([]exitNodeInfo(nil), nodes...)
	sortExitNodes(sorted)
	rt.exitNodes = sorted
	rt.exitNodesErr = ""
	rt.exitNodesFetchedAt = time.Now()
	return append([]exitNodeInfo(nil), rt.exitNodes...)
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

// syncExitPAC updates the served /proxy.pac exit clause and, when browser proxy
// is enabled and the effective PAC state changed, bumps the PAC URL version
// (?v=N) and re-applies the system PAC under rt.webMu.
func (rt *upRuntime) syncExitPAC(exitActive bool) {
	rt.webMu.Lock()
	defer rt.webMu.Unlock()

	select {
	case <-rt.shutdownCh:
		return
	default:
	}

	if rt.proxy != nil {
		if exitActive {
			rt.proxy.SetExitPAC(rt.exitAddr)
		} else {
			rt.proxy.SetExitPAC("")
		}
	}

	if !rt.webEnabled {
		return
	}
	if rt.pacExitApplied == exitActive {
		return
	}

	prevVersion := rt.pacVersion
	prevExitApplied := rt.pacExitApplied
	rt.pacVersion++
	rt.pacExitApplied = exitActive
	pacURL := rt.pacURLLocked()

	if _, _, rerr := upRestorePAC(upPACStatePath()); rerr != nil {
		fmt.Fprintf(rt.logw, "tunn up: exit PAC restore error: %v\n", rerr)
	}
	res, aerr := upApplyPAC(pacURL, upPACStatePath())
	if aerr != nil {
		rt.pacVersion = prevVersion
		rt.pacExitApplied = prevExitApplied
		fmt.Fprintf(rt.logw, "tunn up: exit PAC apply error: %v\n", aerr)
		return
	}
	rt.pacResult = res
}
