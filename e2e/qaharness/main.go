// Command qaharness stands up an isolated cross-stack tunn.sh QA environment:
//   - in-process local tunn.sh relay (reusing internal/server)
//   - userspace TCP netfault proxy in front of the relay hop the client dials
//   - isolated hc, rex, herdr, or tuios muxer instance (never touching host defaults)
//   - real `tunn` node subprocess (--tunn-bin) connected to the relay
//
// It writes env.json and netfault.jsonl into --out, optionally executes a test
// command after `--`, tears everything down cleanly, and writes report.md.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"tunn.sh/internal/server"
	"tunn.sh/internal/store"
)

// EnvManifest is written to <out>/env.json for the Dart QA test (or any
// external driver) to consume.
type EnvManifest struct {
	RelayAddr     string `json:"relay_addr"`
	ProxyAddr     string `json:"proxy_addr"`
	UDPProxyAddr  string `json:"udp_proxy_addr,omitempty"`
	CallerKeyPath string `json:"caller_key_path"`
	NodeName      string `json:"node_name"`
	Muxer         string `json:"muxer"`
	NetProfile    string `json:"net_profile"`
	FaultCtrlURL  string `json:"fault_ctrl_url"`
	OutDir        string `json:"out_dir"`
	TunnBin       string `json:"tunn_bin"`
}

func main() {
	os.Exit(runMain(os.Args[1:]))
}

func runMain(args []string) int {
	// Split optional `-- <cmd...>` before flag.Parse so child flags pass through.
	var harnessArgs, childCmd []string
	for i, a := range args {
		if a == "--" {
			harnessArgs = args[:i]
			childCmd = args[i+1:]
			break
		}
	}
	if harnessArgs == nil {
		harnessArgs = args
	}

	fs := flag.NewFlagSet("qaharness", flag.ContinueOnError)
	muxerName := fs.String("muxer", "hc", "muxer to run (hc|rex|herdr|tuios)")
	netName := fs.String("net", "clean", "netfault profile (clean|slow|blackhole|drop)")
	tunnBin := fs.String("tunn-bin", "bin/tunn", "path to tunn node binary")
	outDir := fs.String("out", "", "output directory for evidence (default /tmp/tunn-qa/<ts>-<muxer>-<net>)")
	nodeName := fs.String("node-name", "qa-node", "node name in the isolated room")
	workdir := fs.String("workdir", "", "working directory for the child command after --")
	if err := fs.Parse(harnessArgs); err != nil {
		return 2
	}

	profile, err := parseProfile(*netName)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness:", err)
		return 2
	}

	absTunnBin, err := filepath.Abs(*tunnBin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: resolve tunn-bin:", err)
		return 2
	}

	if *outDir == "" {
		ts := time.Now().UTC().Format("20060102-150405")
		*outDir = filepath.Join("/tmp/tunn-qa", fmt.Sprintf("%s-%s-%s", ts, *muxerName, *netName))
	}
	absOutDir, err := filepath.Abs(*outDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: resolve out:", err)
		return 2
	}
	if err := os.MkdirAll(absOutDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: mkdir out:", err)
		return 1
	}

	// Missing or unknown muxer => SKIP (exit 0), never PASS and never FAIL.
	if !isSupportedMuxer(*muxerName) {
		return recordSkip(absOutDir, absTunnBin, *muxerName, string(profile),
			"binary not found",
			fmt.Sprintf("unknown muxer %q (supported: hc|rex|herdr|tuios)", *muxerName))
	}
	if _, err := resolveMuxerBinary(*muxerName); err != nil {
		if errors.Is(err, errMuxerNotFound) {
			return recordSkip(absOutDir, absTunnBin, *muxerName, string(profile),
				"binary not found", err.Error())
		}
		fmt.Fprintln(os.Stderr, "qaharness: resolve muxer:", err)
		return 1
	}

	if info, err := os.Stat(absTunnBin); err != nil || info.IsDir() {
		fmt.Fprintf(os.Stderr, "qaharness: tunn-bin %q is not a regular file\n", absTunnBin)
		return 2
	}

	scratchDir, err := os.MkdirTemp("/tmp", "tqa-work-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: mkdirtemp:", err)
		return 1
	}
	defer os.RemoveAll(scratchDir)

	// 1. Start isolated local tunn.sh relay.
	relayPort, err := freePort()
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: freePort:", err)
		return 1
	}
	relayAddr := fmt.Sprintf("127.0.0.1:%d", relayPort)
	srv, err := server.New(server.Config{
		Addr:        relayAddr,
		HostKeyPath: filepath.Join(scratchDir, "relay_host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: server.New:", err)
		return 1
	}
	go func() { _ = srv.SSH.ListenAndServe() }()
	defer srv.SSH.Close()
	if err := waitTCP(relayAddr, 10*time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: relay did not start:", err)
		return 1
	}

	// 2. Generate caller + node ed25519 keys and enroll in an isolated room.
	adminKey := filepath.Join(absOutDir, "caller_ed25519")
	nodeKey := filepath.Join(scratchDir, "node_ed25519")
	if err := genSSHKey(adminKey, "caller@qa"); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: gen caller key:", err)
		return 1
	}
	if err := genSSHKey(nodeKey, *nodeName+"@qa"); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: gen node key:", err)
		return 1
	}
	adminPub, err := os.ReadFile(adminKey + ".pub")
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: read admin pub:", err)
		return 1
	}
	nodePub, err := os.ReadFile(nodeKey + ".pub")
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: read node pub:", err)
		return 1
	}
	room, err := srv.Mesh.Store.CreateRoom(strings.TrimSpace(string(adminPub)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: CreateRoom:", err)
		return 1
	}
	if _, err := srv.Mesh.AddMember(room.ID, strings.TrimSpace(string(nodePub)), *nodeName, store.Access{Node: true}); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: AddMember:", err)
		return 1
	}

	// 3. Start userspace TCP netfault proxy in front of the relay hop, plus the
	// userspace UDP fault proxy that qa-node advertises for Direct QUIC links.
	netfaultLog := filepath.Join(absOutDir, "netfault.jsonl")
	proxy, err := StartNetFaultProxy(relayAddr, profile, netfaultLog)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: StartNetFaultProxy:", err)
		return 1
	}
	defer proxy.Close()

	udpProxy, err := StartUDPFaultProxy("", proxy.logEvent)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: StartUDPFaultProxy:", err)
		return 1
	}
	defer udpProxy.Close()
	proxy.AttachUDP(udpProxy)

	// 4. Start isolated muxer (hc, rex, herdr, or tuios).
	mux, err := startIsolatedMuxer(*muxerName)
	if err != nil {
		if errors.Is(err, errMuxerNotFound) {
			return recordSkip(absOutDir, absTunnBin, *muxerName, string(profile),
				"binary not found", err.Error())
		}
		fmt.Fprintln(os.Stderr, "qaharness: startIsolatedMuxer:", err)
		return 1
	}
	defer mux.Close()

	// 5. Start real `tunn` node subprocess against the local relay.
	nodeSSHConfig := filepath.Join(scratchDir, "node-ssh-config")
	sshCfgBody := "Host *\n" +
		"  IdentityFile " + nodeKey + "\n" +
		"  IdentitiesOnly yes\n" +
		"  StrictHostKeyChecking no\n" +
		"  UserKnownHostsFile /dev/null\n" +
		"  LogLevel ERROR\n" +
		"  BatchMode yes\n" +
		"  ConnectTimeout 10\n"
	if err := os.WriteFile(nodeSSHConfig, []byte(sshCfgBody), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: write node ssh config:", err)
		return 1
	}

	nodeLogPath := filepath.Join(absOutDir, "node.log")
	nodeLogFile, err := os.OpenFile(nodeLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: open node.log:", err)
		return 1
	}
	defer nodeLogFile.Close()

	nodeCache := filepath.Join(scratchDir, "node-cache")
	nodeState := filepath.Join(scratchDir, "node-state")
	nodeData := filepath.Join(scratchDir, "node-data")
	nodeRT := filepath.Join(scratchDir, "node-rt")
	for _, d := range []string{nodeCache, nodeState, nodeData, nodeRT} {
		_ = os.MkdirAll(d, 0o700)
	}

	nodeCmd := exec.Command(absTunnBin, "daemon", "--relay", relayAddr, "--peer-relay=false", "--shell", mux.ShellCmd)
	nodePath := os.Getenv("PATH")
	if mux.ExtraPath != "" {
		nodePath = mux.ExtraPath + ":" + nodePath
	}
	nodeOverrides := append([]string{
		"PATH=" + nodePath,
		"TUNN_SSH=ssh -F " + nodeSSHConfig,
		"TUNN_CACHE=" + nodeCache,
		"TUNN_STATE=" + nodeState,
		"TUNN_DATA=" + nodeData,
		"TUNN_RUNTIME=" + nodeRT,
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
		"TUNN_DIRECT_ADVERTISE=" + udpProxy.ListenAddr(),
		"TUNN_SYNC=false",
		"TUNN_DEBUG=1",
	}, mux.Env...)
	nodeBaseEnv := stripEnvPrefixes(os.Environ(), mux.StripEnvPrefixes...)
	nodeCmd.Env = mergeEnv(nodeBaseEnv, nodeOverrides)
	nodeCmd.Stdout = nodeLogFile
	nodeCmd.Stderr = nodeLogFile
	if err := nodeCmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: start tunn node:", err)
		return 1
	}
	nodeDone := make(chan error, 1)
	go func() {
		nodeDone <- nodeCmd.Wait()
	}()
	var nodeStopped bool
	var nodeExitDesc string
	stopNode := func() {
		if nodeStopped || nodeCmd.Process == nil {
			return
		}
		nodeStopped = true
		var waitErr error
		select {
		case waitErr = <-nodeDone:
		default:
			_ = nodeCmd.Process.Signal(syscall.SIGTERM)
			select {
			case waitErr = <-nodeDone:
			case <-time.After(3 * time.Second):
				_ = nodeCmd.Process.Kill()
				waitErr = <-nodeDone
			}
		}
		nodeExitDesc = formatProcessExit(nodeCmd.ProcessState, waitErr)
	}
	defer stopNode()

	if err := waitNodeOnline(srv, room.ID, *nodeName, 20*time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness:", err)
		return 1
	}
	directPort, err := waitNodeDirectPort(filepath.Join(nodeState, "daemon.json"), 5*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness:", err)
		return 1
	}
	if err := udpProxy.SetUpstream(fmt.Sprintf("127.0.0.1:%d", directPort)); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: udpProxy.SetUpstream:", err)
		return 1
	}
	baselineFDs := openFDCount(nodeCmd.Process.Pid)

	// 6. Write env.json manifest.
	manifest := EnvManifest{
		RelayAddr:     relayAddr,
		ProxyAddr:     proxy.ListenAddr(),
		UDPProxyAddr:  udpProxy.ListenAddr(),
		CallerKeyPath: adminKey,
		NodeName:      *nodeName,
		Muxer:         *muxerName,
		NetProfile:    string(profile),
		FaultCtrlURL:  proxy.ControlURL(),
		OutDir:        absOutDir,
		TunnBin:       absTunnBin,
	}
	envPath := filepath.Join(absOutDir, "env.json")
	envJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: marshal env.json:", err)
		return 1
	}
	if err := os.WriteFile(envPath, append(envJSON, '\n'), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: write env.json:", err)
		return 1
	}

	// 7. Either run the child command or block until signal.
	clientCache := filepath.Join(scratchDir, "client-cache")
	if err := os.MkdirAll(clientCache, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: mkdir client-cache:", err)
		return 1
	}
	exitCode := 0
	if len(childCmd) > 0 {
		c := exec.Command(childCmd[0], childCmd[1:]...)
		if *workdir != "" {
			c.Dir = *workdir
		}
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		c.Stdin = os.Stdin
		c.Env = mergeEnv(os.Environ(), []string{
			"TUNN_QA_ENV=" + envPath,
			"TUNN_CACHE=" + clientCache,
			"TUNN_STUN=off",
			"TUNN_STUN_SECONDARY=off",
			"TUNN_UPGRADE=false",
			"TUNN_PEER_RELAY=false",
		})
		if err := c.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				exitCode = ee.ExitCode()
			} else {
				fmt.Fprintln(os.Stderr, "qaharness: child command error:", err)
				exitCode = 1
			}
		}
	} else {
		fmt.Printf("qaharness ready: env=%s relay=%s proxy=%s udp_proxy=%s ctrl=%s muxer=%s net=%s\n",
			envPath, relayAddr, proxy.ListenAddr(), udpProxy.ListenAddr(), proxy.ControlURL(), *muxerName, profile)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
	}

	// Collect real post-run node/muxer/harness evidence before tearing down the node.
	aliveBeforeTeardown := true
	select {
	case err := <-nodeDone:
		aliveBeforeTeardown = false
		nodeStopped = true
		nodeExitDesc = formatProcessExit(nodeCmd.ProcessState, err)
	default:
	}
	postRunFDs := -1
	if aliveBeforeTeardown && nodeCmd.Process != nil {
		postRunFDs = openFDCount(nodeCmd.Process.Pid)
	}
	daemonJSON := readTrimmed(filepath.Join(nodeState, "daemon.json"))
	muxSummary := mux.PostRunSummary()
	var relayBytesIn, relayBytesOut int64
	nodeOnlineAtEnd := false
	for _, n := range srv.Mesh.Online(room.ID) {
		if n.Name == *nodeName {
			nodeOnlineAtEnd = true
			relayBytesIn = n.BytesIn
			relayBytesOut = n.BytesOut
			break
		}
	}

	// Stop the node and flush its log before scanning for race/panic and writing report.md.
	stopNode()
	_ = nodeLogFile.Sync()

	fatalNodeLines := scanNodeLogForFatal(nodeLogPath)
	if len(fatalNodeLines) > 0 {
		fmt.Fprintf(os.Stderr, "qaharness: FATAL detected in node.log (%d match(es)): %s\n", len(fatalNodeLines), fatalNodeLines[0])
		if exitCode == 0 {
			exitCode = 1
		}
	}

	var post strings.Builder
	post.WriteString("\n=== post-run node & harness evidence ===\n")
	if daemonJSON != "" {
		fmt.Fprintf(&post, "[node-state] daemon.json: %s\n", daemonJSON)
	} else {
		post.WriteString("[node-state] daemon.json: (absent)\n")
	}
	for _, l := range muxSummary {
		fmt.Fprintf(&post, "%s\n", l)
	}
	outcomeLabel := "PASS"
	if exitCode != 0 {
		outcomeLabel = "FAIL"
	}
	fdDelta := -1
	if baselineFDs >= 0 && postRunFDs >= 0 {
		fdDelta = postRunFDs - baselineFDs
	}
	fmt.Fprintf(&post, "[harness] node process pid=%d alive_before_teardown=%v online_in_relay=%v relay_bytes_in=%d relay_bytes_out=%d fds_baseline=%d fds_post=%d fds_delta=%d; teardown=%s\n",
		nodeCmd.Process.Pid, aliveBeforeTeardown, nodeOnlineAtEnd, relayBytesIn, relayBytesOut, baselineFDs, postRunFDs, fdDelta, nodeExitDesc)
	for _, fl := range fatalNodeLines {
		fmt.Fprintf(&post, "[harness] FATAL in node.log: %s\n", fl)
	}
	fmt.Fprintf(&post, "[harness] session-log note: tunn daemon (internal/node/session.go) emits no per-session open/close/retarget log; client_result=%s (exit=%d)\n",
		outcomeLabel, exitCode)
	_, _ = nodeLogFile.WriteString(post.String())
	_ = nodeLogFile.Sync()

	// 8. Write compact report.md.
	if err := writeReport(manifest, exitCode == 0); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: writeReport:", err)
	}

	return exitCode
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// openFDCount returns the number of open file descriptors for pid, or -1 if
// unavailable on this host.
func openFDCount(pid int) int {
	if pid <= 0 {
		return -1
	}
	if runtime.GOOS == "linux" {
		entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
		if err != nil {
			return -1
		}
		return len(entries)
	}
	out, err := exec.Command("lsof", "-n", "-P", "-p", fmt.Sprintf("%d", pid), "-F", "f").Output()
	if err != nil {
		return -1
	}
	count := 0
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "f") {
			count++
		}
	}
	return count
}

// scanNodeLogForFatal scans node.log for Go race detector warnings, panics, or
// runtime fatal errors. Returns up to 5 matching lines.
func scanNodeLogForFatal(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var matches []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[harness]") {
			continue
		}
		if strings.Contains(line, "WARNING: DATA RACE") ||
			strings.HasPrefix(line, "panic:") ||
			strings.HasPrefix(line, "fatal error:") {
			matches = append(matches, line)
			if len(matches) >= 5 {
				break
			}
		}
	}
	return matches
}

func formatProcessExit(ps *os.ProcessState, waitErr error) string {
	if ps == nil {
		if waitErr != nil {
			return fmt.Sprintf("err=%v", waitErr)
		}
		return "unknown"
	}
	code := ps.ExitCode()
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return fmt.Sprintf("code=%d signal=%s", code, ws.Signal())
	}
	return fmt.Sprintf("code=%d signal=none", code)
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func waitTCP(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for %s", addr)
}

func waitNodeOnline(srv *server.Server, roomID, nodeName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, n := range srv.Mesh.Online(roomID) {
			if n.Name == nodeName {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("node %q did not come online in room %s within %s", nodeName, roomID, timeout)
}

func waitNodeDirectPort(daemonJSONPath string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(daemonJSONPath); err == nil {
			var st struct {
				DirectPort int `json:"direct_port"`
			}
			if err := json.Unmarshal(b, &st); err == nil && st.DirectPort > 0 {
				return st.DirectPort, nil
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	return 0, fmt.Errorf("node did not write direct_port to %s within %s", daemonJSONPath, timeout)
}

func genSSHKey(path, comment string) error {
	_ = os.Remove(path)
	_ = os.Remove(path + ".pub")
	cmd := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", comment, "-f", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ssh-keygen: %w\n%s", err, string(out))
	}
	return nil
}

func recordSkip(outDir, tunnBin, muxerName, netProfile, reason, detail string) int {
	nodeLogPath := filepath.Join(outDir, "node.log")
	_ = os.WriteFile(nodeLogPath, []byte(fmt.Sprintf("[harness] SKIP: %s\n", detail)), 0o644)

	manifest := EnvManifest{
		Muxer:      muxerName,
		NetProfile: netProfile,
		OutDir:     outDir,
		TunnBin:    tunnBin,
	}
	if err := writeSkipReport(manifest, reason); err != nil {
		fmt.Fprintln(os.Stderr, "qaharness: writeSkipReport:", err)
	}
	fmt.Fprintf(os.Stderr, "qaharness: SKIP muxer=%s net=%s (%s)\n", muxerName, netProfile, detail)
	return 0
}

func writeSkipReport(m EnvManifest, reason string) error {
	timeline := buildTimeline(m.OutDir, 10)
	repro := fmt.Sprintf("make qa QA_TUNN_BIN=%s QA_MUXERS=%s QA_NETS=%s", m.TunnBin, m.Muxer, m.NetProfile)
	if seed := strings.TrimSpace(os.Getenv("QA_SEED")); seed != "" {
		repro += " QA_SEED=" + seed
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# QA Report: SKIP\n\n")
	fmt.Fprintf(&b, "- **Result**: SKIP (%s)\n", reason)
	fmt.Fprintf(&b, "- **Muxer**: `%s`\n", m.Muxer)
	fmt.Fprintf(&b, "- **Net Profile**: `%s`\n", m.NetProfile)
	fmt.Fprintf(&b, "- **Node Binary**: `%s`\n", m.TunnBin)
	fmt.Fprintf(&b, "- **Evidence Dir**: `%s`\n", m.OutDir)
	fmt.Fprintf(&b, "- **Repro**: `%s`\n\n", repro)
	fmt.Fprintf(&b, "## Key Timeline\n\n")
	if len(timeline) == 0 {
		fmt.Fprintf(&b, "_No client events recorded._\n")
	} else {
		for _, line := range timeline {
			fmt.Fprintf(&b, "- %s\n", line)
		}
	}
	return os.WriteFile(filepath.Join(m.OutDir, "report.md"), []byte(b.String()), 0o644)
}

func writeReport(m EnvManifest, passed bool) error {
	status := "FAIL"
	if passed {
		status = "PASS"
	}

	timeline := buildTimeline(m.OutDir, 10)
	repro := fmt.Sprintf("make qa QA_TUNN_BIN=%s QA_MUXERS=%s QA_NETS=%s", m.TunnBin, m.Muxer, m.NetProfile)
	if seed := strings.TrimSpace(os.Getenv("QA_SEED")); seed != "" {
		repro += " QA_SEED=" + seed
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# QA Report: %s\n\n", status)
	fmt.Fprintf(&b, "- **Result**: `%s`\n", status)
	fmt.Fprintf(&b, "- **Muxer**: `%s`\n", m.Muxer)
	fmt.Fprintf(&b, "- **Net Profile**: `%s`\n", m.NetProfile)
	fmt.Fprintf(&b, "- **Node Binary**: `%s`\n", m.TunnBin)
	fmt.Fprintf(&b, "- **Evidence Dir**: `%s`\n", m.OutDir)
	fmt.Fprintf(&b, "- **Repro**: `%s`\n\n", repro)
	fmt.Fprintf(&b, "## Key Timeline\n\n")
	if len(timeline) == 0 {
		fmt.Fprintf(&b, "_No client events recorded._\n")
	} else {
		for _, line := range timeline {
			fmt.Fprintf(&b, "- %s\n", line)
		}
	}
	return os.WriteFile(filepath.Join(m.OutDir, "report.md"), []byte(b.String()), 0o644)
}

// formatStructuredFields renders a TerminalEvent's fields map as sorted,
// compact key=value pairs (skipping nil values) trimmed to maxLen.
func formatStructuredFields(fields map[string]any, maxLen int) string {
	if len(fields) == 0 {
		return ""
	}
	keys := make([]string, 0, len(fields))
	for k, v := range fields {
		if v == nil {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := fields[k]
		var val string
		switch tv := v.(type) {
		case string:
			val = strings.TrimSpace(tv)
		case float64:
			if tv == float64(int64(tv)) {
				val = fmt.Sprintf("%d", int64(tv))
			} else {
				val = fmt.Sprintf("%g", tv)
			}
		default:
			if raw, err := json.Marshal(tv); err == nil {
				val = string(raw)
			} else {
				val = fmt.Sprintf("%v", tv)
			}
		}
		parts = append(parts, fmt.Sprintf("%s=%s", k, val))
	}
	out := strings.Join(parts, " ")
	if maxLen > 0 && len(out) > maxLen {
		return out[:maxLen] + "..."
	}
	return out
}

// buildTimeline extracts up to maxLines key events from client_events.jsonl
// (both legacy {ts,event,detail} and structured {ts,kind,fields} shapes) and
// notable lines from node.log. Every [muxer-state] line is always preserved;
// other notable node.log lines are capped at 2. Identical assert_fail entries
// are deduplicated.
func buildTimeline(outDir string, maxLines int) []string {
	var clientLines []string
	seenAssertFail := make(map[string]bool)
	if f, err := os.Open(filepath.Join(outDir, "client_events.jsonl")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var ev map[string]any
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				continue
			}
			ts, _ := ev["ts"].(string)
			if len(ts) > 19 {
				ts = ts[11:19]
			}
			if legacy, _ := ev["event"].(string); legacy != "" {
				switch legacy {
				case "status", "step", "tab_action", "assert_fail", "summary":
					detail, _ := ev["detail"].(string)
					if detail == "" {
						if raw, err := json.Marshal(ev); err == nil {
							detail = string(raw)
						}
					}
					if legacy == "assert_fail" {
						if seenAssertFail[detail] {
							continue
						}
						seenAssertFail[detail] = true
					}
					clientLines = append(clientLines, fmt.Sprintf("`%s` [%s] %s", ts, legacy, detail))
				}
				continue
			}
			if kind, _ := ev["kind"].(string); kind != "" {
				switch kind {
				case "status", "link", "ctrl_open", "ctrl_req", "ctrl_error",
					"ctrl_degraded", "ctrl_recovered", "tab_action", "state_applied":
					fields, _ := ev["fields"].(map[string]any)
					rendered := formatStructuredFields(fields, 160)
					if rendered != "" {
						clientLines = append(clientLines, fmt.Sprintf("`%s` [%s] %s", ts, kind, rendered))
					} else {
						clientLines = append(clientLines, fmt.Sprintf("`%s` [%s]", ts, kind))
					}
				}
			}
		}
		_ = f.Close()
	}

	var muxerStateLines []string
	var fatalNodeLines []string
	var otherNodeLines []string
	if f, err := os.Open(filepath.Join(outDir, "node.log")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			txt := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(txt, "[muxer-state]") {
				muxerStateLines = append(muxerStateLines, fmt.Sprintf("[node.log] %s", txt))
				continue
			}
			if strings.HasPrefix(txt, "[harness] FATAL") ||
				strings.Contains(txt, "WARNING: DATA RACE") ||
				strings.HasPrefix(txt, "panic:") ||
				strings.HasPrefix(txt, "fatal error:") {
				fatalNodeLines = append(fatalNodeLines, fmt.Sprintf("[node.log] %s", txt))
				continue
			}
			low := strings.ToLower(txt)
			if strings.HasPrefix(txt, "[harness]") ||
				strings.Contains(low, "exit") ||
				strings.Contains(low, "closed") ||
				strings.Contains(low, "eof") ||
				strings.Contains(low, "retarget") ||
				strings.Contains(low, "session") {
				otherNodeLines = append(otherNodeLines, fmt.Sprintf("[node.log] %s", txt))
			}
		}
		_ = f.Close()
	}

	// Never drop [muxer-state] or fatal race/panic lines; cap only other notable node.log lines.
	const maxOtherNode = 2
	if len(otherNodeLines) > maxOtherNode {
		otherNodeLines = otherNodeLines[len(otherNodeLines)-maxOtherNode:]
	}
	nodeLines := make([]string, 0, len(muxerStateLines)+len(fatalNodeLines)+len(otherNodeLines))
	nodeLines = append(nodeLines, muxerStateLines...)
	nodeLines = append(nodeLines, fatalNodeLines...)
	nodeLines = append(nodeLines, otherNodeLines...)

	clientBudget := maxLines - len(nodeLines)
	if clientBudget < 0 {
		clientBudget = 0
	}
	if len(clientLines) > clientBudget {
		head := clientBudget / 2
		tail := clientBudget - head
		trimmed := make([]string, 0, clientBudget)
		trimmed = append(trimmed, clientLines[:head]...)
		trimmed = append(trimmed, clientLines[len(clientLines)-tail:]...)
		clientLines = trimmed
	}
	return append(clientLines, nodeLines...)
}
