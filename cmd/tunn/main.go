// Command tunn is the static client run on nodes and, as `tunn dial`, the
// caller-side ProxyCommand agent for direct (LAN) links. The node is fetched
// and started by the bootstrapper printed by `ssh tunn.sh connect`:
//
//	ssh tunn.sh connect [--shell '<cmd>'] | sh
//
// `connect` installs the autostart unit, asking, with an arrow picker, what a
// plain login should run; a non-interactive install keeps the login shell.
// Where no user service manager is reachable (an unprivileged container or
// sandbox), it falls back to a self-managed detached `tunn daemon` instead of
// failing. The unit runs `tunn daemon` in the foreground, which is also how
// debug and CI run the node loop directly (no daemon install, no prompt).
// `tunn status` reports whether that daemon is running and how it was installed;
// `tunn logs` tails its recent output wherever `status` says it is logged;
// `tunn disconnect` stops and removes the installation (the host key and the
// managed ssh block are kept, so a later `connect` preserves the identity).
//
//	ssh tunn.sh ssh-config | sh      # writes the ProxyCommand (dial) block
//	<tunn> dial --relay tunn.sh <target> [port]
//	<tunn> daemon --relay tunn.sh [--shell '<cmd>']
//	<tunn> status [--json]           # is the node daemon running?
//	<tunn> logs [-f] [-n N]          # show / follow the node daemon's log
//	<tunn> disconnect                # stop and remove the node install
//
// `tunn dial` is exec'd by OpenSSH as the `ProxyCommand`; it is a byte pipe and
// must print nothing on stdout of its own. In the background it runs `tunn
// sync`, which refreshes the client binary, the managed ssh config block and
// the agent skill from the relay.
//
// Environment: TUNN_SSH (ssh command, default "ssh"), TUNN_CACHE (cache dir,
// default ~/.cache/tunn.sh), TUNN_STATE (state dir, default
// ~/.local/state/tunn.sh), TUNN_DATA (data dir, default
// ~/.local/share/tunn.sh), TUNN_SHELL (default for --shell).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/env"
	"tunn.sh/internal/netcheck"
	"tunn.sh/internal/node"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/sshconfig"
)

// Exit codes.
const (
	exitErr   = 1
	exitUsage = 2
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "connect":
		runConnect(os.Args[2:])
	case "daemon":
		runDaemon(os.Args[2:])
	case "dial":
		runDial(os.Args[2:])
	case "status":
		runStatus(os.Args[2:])
	case "logs":
		runLogs(os.Args[2:])
	case "disconnect":
		runDisconnect(os.Args[2:])
	case "_sync":
		runSync(os.Args[2:])
	case "_refresh-ssh-config":
		runRefreshSSHConfig(os.Args[2:])
	case "netcheck":
		runNetcheck(os.Args[2:])
	case "ping":
		runPing(os.Args[2:])
	case "_ssh443":
		runSSH443Bridge(os.Args[2:])
	case "_signal":
		runSignal(os.Args[2:])
	case "version":
		runVersion()
	default:
		usage()
	}
}

// runVersion prints a stable identification line and exits 0. It is the
// pre-flight smoke check the updater runs against a freshly downloaded binary
// (`tmp version`) before replacing $cache/tunn, so it must stay side-effect
// free and always succeed on a healthy build.
func runVersion() {
	fmt.Printf("tunn %s/%s\n", runtime.GOOS, runtime.GOARCH)
}

func usage() {
	usageTo(os.Stderr)
	os.Exit(exitUsage)
}

// usageTo writes the usage block, so a test can assert it without exiting.
func usageTo(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  tunn connect --relay <host[:port]> [--peer-relay=false] [--shell '<cmd>']")
	fmt.Fprintln(w, "  tunn daemon --relay <host[:port]> [--peer-relay=false] [--shell '<cmd>']")
	fmt.Fprintln(w, "  tunn dial --relay <host[:port]> <target> [port]")
	fmt.Fprintln(w, "  tunn status [--json]")
	fmt.Fprintln(w, "  tunn logs [-f] [-n N]")
	fmt.Fprintln(w, "  tunn disconnect")
	fmt.Fprintln(w, "  tunn netcheck [--relay <host[:port]>] [--json]")
	fmt.Fprintln(w, "  tunn ping [--relay <host[:port]>] [--count N] [--bw] [--json] <node>")
	fmt.Fprintln(w, "  tunn version")
	fmt.Fprintln(w, "normally started via: ssh tunn.sh connect | sh")
}

// runConnect onboards this machine as a node: it pins the identity and writes
// the managed ssh block, asks which command a plain login should run, installs
// the autostart daemon, and exits. The unit itself runs `tunn daemon`.
func runConnect(args []string) {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	shell := fs.String("shell", os.Getenv("TUNN_SHELL"), "command for plain interactive logins (asked for when installing)")
	peerRelay := fs.Bool("peer-relay", env.Bool("TUNN_PEER_RELAY", true), "serve as an in-room peer relay when reachable")
	_ = fs.Parse(args)
	shellSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "shell" {
			shellSet = true
		}
	})

	cfg := nodeConfig(*relay, *shell, !*peerRelay)

	// Pin the identity and define `Host tunn.sh+*` in ~/.ssh/config so the
	// skill's short `ssh tunn.sh+<name>` form works for a tool (M8).
	if _, err := node.InstallSSHConfig(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: ssh config:", err)
	}

	if !shellSet && cfg.Shell == "" {
		chosen, interactive, err := node.ChooseShell("")
		switch {
		case err != nil:
			fmt.Fprintln(os.Stderr, "tunn.sh:", err)
			os.Exit(exitErr)
		case interactive:
			cfg.Shell = chosen
		default:
			fmt.Fprintf(os.Stderr, "tunn.sh: no terminal to ask which shell; using the login shell (%s).\n", node.LoginShellName())
			fmt.Fprintln(os.Stderr, "tunn.sh: pass --shell '<cmd>' to choose, e.g. --shell herdr")
		}
	}
	bin := filepath.Join(cfg.CacheDir, "tunn")
	if _, err := os.Stat(bin); err != nil {
		if exe, err := os.Executable(); err == nil {
			bin = exe
		}
	}
	res, err := node.InstallDaemon(cfg, bin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: daemon:", err)
		os.Exit(exitErr)
	}
	what := "the login shell (" + node.LoginShellName() + ")"
	reinstall := "ssh tunn.sh connect | sh"
	if cfg.Shell != "" {
		what = cfg.Shell
		reinstall = "ssh tunn.sh connect --shell '" + cfg.Shell + "' | sh"
	}
	if res.Fallback {
		fmt.Fprintf(os.Stderr, "✔ installed (background mode)\n"+
			"  no systemd --user / launchd here, so `tunn daemon` runs detached (log: %s)\n"+
			"  survives this shell/logout · does NOT survive a container restart\n"+
			"  to also survive a restart, start it from your entrypoint / startup hook:\n"+
			"    %s\n"+
			"  `ssh %s+<node>` runs: %s\n"+
			"  re-install without prompts: %s\n",
			filepath.Join(cfg.StateDir, "daemon.log"), res.Command, node.RelayHost(cfg.Server), what, reinstall)
		return
	}
	fmt.Fprintf(os.Stderr, "✔ installed %s\n  starts at login · reconnects automatically\n  `ssh %s+<node>` runs: %s\n  re-install without prompts: %s\n", res.Path, node.RelayHost(cfg.Server), what, reinstall)
}

// runDaemon runs the node loop in the foreground: it is what the installed
// autostart unit runs (`tunn daemon --relay …`) and how debug/CI drive a node
// without installing anything. It refreshes the managed ssh block on every
// start, then blocks until interrupted. A second daemon on the same state dir
// prints the "already running" message and exits 0 (see the refusal branch
// below).
func runDaemon(args []string) {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	shell := fs.String("shell", os.Getenv("TUNN_SHELL"), "command for plain interactive logins")
	peerRelay := fs.Bool("peer-relay", env.Bool("TUNN_PEER_RELAY", true), "serve as an in-room peer relay when reachable")
	_ = fs.Parse(args)

	cfg := nodeConfig(*relay, *shell, !*peerRelay)

	// Refresh the managed ssh block on every service start, exactly as the
	// old foreground `connect` did.
	if _, err := node.InstallSSHConfig(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: ssh config:", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := node.Run(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var fatal *node.FatalError
		var running *node.DaemonRunningError
		if errors.As(err, &fatal) || errors.As(err, &running) {
			// Refused, not failed: another daemon already holds this cache
			// dir's lock, or tunn.sh will not have us (revoked, replaced, room
			// closed). Retrying is pointless, so exit 0 and let each
			// supervisor's restart-on-failure rule (systemd Restart=on-failure,
			// launchd KeepAlive{SuccessfulExit:false}) leave the node down.
			// That is the one rule both platforms share — neither an exit code
			// nor an exit-code allowlist is needed, and launchd has no
			// equivalent of RestartPreventExitStatus anyway. The stderr line
			// above is the signal; the exit code means "nothing left to do".
			return
		}
		os.Exit(exitErr)
	}
}

// nodeConfig builds the node.Config shared by `connect` (install) and `daemon`
// (foreground loop): the server, the ssh command and the cache/state/data dirs
// from the environment, and the login-shell command.
func nodeConfig(relay, shell string, noRelay bool) node.Config {
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	return node.Config{
		Server:   relay,
		SSH:      sshCmd,
		CacheDir: cacheDir(),
		StateDir: stateDir(),
		DataDir:  dataDir(),
		Shell:    strings.TrimSpace(shell),
		NoRelay:  noRelay,
		Log:      os.Stderr,
	}
}

// runDial is the ProxyCommand agent (`tunn dial`): it resolves the target's
// host candidates via the relay, connects directly when it can (LAN first,
// Happy Eyeballs), and falls back to the relay otherwise. Its stdout is
// OpenSSH's byte stream, so every diagnostic goes to stderr.
func runDial(args []string) {
	fs := flag.NewFlagSet("dial", flag.ExitOnError)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	_ = fs.Parse(args)
	rest := fs.Args()
	if len(rest) < 1 || len(rest) > 2 {
		fmt.Fprintln(os.Stderr, "usage: tunn dial --relay <host[:port]> <target> [port]")
		os.Exit(exitUsage)
	}
	target, port := rest[0], "22"
	if len(rest) == 2 {
		port = rest[1]
	}
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	err := dial.Run(context.Background(), dial.Config{
		Relay:    *relay,
		Target:   target,
		Port:     port,
		SSH:      sshCmd,
		CacheDir: cacheDir(),
		StateDir: stateDir(),
		Log:      os.Stderr,
		Stdin:    os.Stdin,
		Stdout:   os.Stdout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: dial:", err)
		os.Exit(exitErr)
	}
}

// runStatus is `tunn status`: whether the local node daemon is running, its
// pid, how it was installed (systemd / launchd / detached / none), and the
// paths to inspect. It exits 0 when running and 1 when stopped or not
// installed, still printing the status either way.
func runStatus(args []string) {
	os.Exit(statusCmd(args, os.Stdout, os.Stderr))
}

// statusCmd implements `tunn status` and returns the exit code (0 running, 1
// stopped), so a test can drive it without os.Exit.
func statusCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print the status as one JSON object")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: tunn status [--json]")
		return exitUsage
	}
	st := node.Status(statusConfig())
	if *jsonOut {
		if err := json.NewEncoder(stdout).Encode(&st); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: status:", err)
			return exitErr
		}
	} else {
		writeStatus(stdout, st)
	}
	if !st.Running {
		return exitErr
	}
	return 0
}

// writeStatus prints the human-readable status summary. When the daemon has
// published live state, it shows the real connection (connected with uptime and
// identity, or reconnecting with the last error); otherwise it falls back to the
// plain running/stopped summary.
func writeStatus(w io.Writer, st node.DaemonStatus) {
	switch {
	case !st.Running:
		fmt.Fprintln(w, "tunn node: stopped")
	case st.State == "connected":
		fmt.Fprintf(w, "tunn node: connected (pid %d%s)\n", st.PID, uptimeSuffix(st.Since))
		writeConnected(w, st)
	case st.State == "reconnecting":
		fmt.Fprintf(w, "tunn node: reconnecting (pid %d%s)\n", st.PID, retrySuffix(st.RetryIn))
		if st.LastError != "" {
			fmt.Fprintf(w, "  error:   %s\n", st.LastError)
		}
		if st.Relay != "" || st.Transport != "" {
			fmt.Fprintf(w, "  relay:   %s\n", relayLine(st))
		}
	default:
		// Running, but no readable status.json (an older daemon or one that has
		// not finished connecting): the plain running summary.
		fmt.Fprintf(w, "tunn node: running (pid %d)\n", st.PID)
	}
	fmt.Fprintf(w, "  mode:    %s\n", modeLine(st))
	fmt.Fprintf(w, "  log:     %s\n", st.LogPath)
	fmt.Fprintf(w, "  binary:  %s\n", st.Binary)
}

// writeConnected prints the connected node's identity, relay, direct path and
// shell, in that order.
func writeConnected(w io.Writer, st node.DaemonStatus) {
	if st.Node != "" || st.Room != "" {
		parts := make([]string, 0, 3)
		if st.Node != "" {
			parts = append(parts, st.Node)
		}
		if st.Room != "" {
			parts = append(parts, "room "+st.Room)
		}
		visibility := "isolated"
		if st.Reachable != nil && *st.Reachable {
			visibility = "shared"
		}
		parts = append(parts, visibility)
		fmt.Fprintf(w, "  node:    %s\n", strings.Join(parts, " · "))
	}
	if st.Relay != "" || st.Transport != "" {
		fmt.Fprintf(w, "  relay:   %s\n", relayLine(st))
	}
	if st.NAT != "" || st.DirectPort != 0 {
		fmt.Fprintf(w, "  direct:  %s\n", directLine(st))
	}
	if st.Shell != "" {
		fmt.Fprintf(w, "  shell:   %s\n", st.Shell)
	}
}

// relayLine renders "<host> (<transport>)", e.g. "tunn.sh (:22)".
func relayLine(st node.DaemonStatus) string {
	host := node.RelayHost(st.Relay)
	switch {
	case host != "" && st.Transport != "":
		return host + " (" + st.Transport + ")"
	case host != "":
		return host
	default:
		return st.Transport
	}
}

// directLine renders "<NAT> · udp :<port> (<n> candidates)", dropping the NAT
// class when it is not yet known.
func directLine(st node.DaemonStatus) string {
	parts := make([]string, 0, 2)
	if st.NAT != "" {
		parts = append(parts, st.NAT)
	}
	if st.DirectPort != 0 {
		parts = append(parts, fmt.Sprintf("udp :%d", st.DirectPort))
	}
	line := strings.Join(parts, " · ")
	if st.Candidates > 0 {
		line += fmt.Sprintf(" (%d candidates)", st.Candidates)
	}
	return line
}

// modeLine renders the supervisor mode, with its unit path in parentheses when
// one is installed.
func modeLine(st node.DaemonStatus) string {
	if st.UnitPath != "" {
		return st.Mode + " (" + st.UnitPath + ")"
	}
	return st.Mode
}

// uptimeSuffix renders " · up 3d 4h" for the connection's start time.
func uptimeSuffix(since *time.Time) string {
	if since == nil || since.IsZero() {
		return ""
	}
	return " · up " + humanDuration(time.Since(*since))
}

// retrySuffix renders " · retrying in 8s" for a reconnect delay.
func retrySuffix(retryIn string) string {
	if retryIn == "" {
		return ""
	}
	return " · retrying in " + retryIn
}

// humanDuration renders a duration as two units at most ("3d 4h", "5h 12m",
// "4m 3s", "9s").
func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d >= 24*time.Hour:
		days := int(d / (24 * time.Hour))
		hours := int((d % (24 * time.Hour)) / time.Hour)
		return fmt.Sprintf("%dd %dh", days, hours)
	case d >= time.Hour:
		hours := int(d / time.Hour)
		mins := int((d % time.Hour) / time.Minute)
		return fmt.Sprintf("%dh %dm", hours, mins)
	case d >= time.Minute:
		mins := int(d / time.Minute)
		secs := int((d % time.Minute) / time.Second)
		return fmt.Sprintf("%dm %ds", mins, secs)
	default:
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
}

// runDisconnect is `tunn disconnect`: it stops and removes the local node
// installation (systemd unit / launchd plist / detached daemon) and prints what
// it did to stderr. It is idempotent.
func runDisconnect(args []string) {
	os.Exit(disconnectCmd(args, os.Stderr))
}

// disconnectCmd implements `tunn disconnect` and returns the exit code, so a
// test can drive it without os.Exit.
func disconnectCmd(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("disconnect", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: tunn disconnect")
		return exitUsage
	}
	actions, err := node.Disconnect(statusConfig())
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: disconnect:", err)
		return exitErr
	}
	if len(actions) == 0 {
		fmt.Fprintln(stderr, "tunn.sh: nothing installed or running; already disconnected")
		return 0
	}
	for _, a := range actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	fmt.Fprintln(stderr, "tunn.sh: disconnected")
	return 0
}

// statusConfig builds the minimal node.Config Status and Disconnect need — the
// cache and state dirs. The relay and ssh fields are unused by them.
func statusConfig() node.Config {
	return node.Config{
		CacheDir: cacheDir(),
		StateDir: stateDir(),
		DataDir:  dataDir(),
		Log:      os.Stderr,
	}
}

// runLogs is `tunn logs`: the local node daemon's recent log output, routed to
// `journalctl --user -u tunn` on a systemd install and to $state/daemon.log on
// launchd / detached installs, so an operator does not need to know which
// supervisor started the node.
func runLogs(args []string) {
	os.Exit(logsCmd(context.Background(), args, os.Stdout, os.Stderr))
}

// logsCmd implements `tunn logs [-f] [-n N]` and returns the exit code, so a
// test can drive it without os.Exit. ctx is the base context; with -f it is
// wrapped so SIGINT/SIGTERM (or a test's cancellation) ends the follow cleanly.
func logsCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	follow := fs.Bool("f", false, "follow the log output until interrupted")
	n := fs.Int("n", 50, "number of trailing lines to print")
	_ = fs.Parse(args)
	if fs.NArg() > 0 || *n <= 0 {
		fmt.Fprintln(stderr, "usage: tunn logs [-f] [-n N]")
		return exitUsage
	}

	st := node.Status(statusConfig())
	if st.Mode == "systemd" {
		if *follow {
			var stop context.CancelFunc
			ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stop()
		}
		if err := logsJournal(ctx, *n, *follow, stdout, stderr); err != nil {
			// A Ctrl-C that lands mid-follow is a clean exit, not a failure.
			if *follow && ctx.Err() != nil {
				return 0
			}
			fmt.Fprintln(stderr, "tunn.sh: logs:", err)
			return exitErr
		}
		return 0
	}

	if _, err := os.Stat(st.LogPath); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: no daemon log at %s (is the node installed?)\n", st.LogPath)
		return exitErr
	}
	if *follow {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	if err := tailLog(ctx, st.LogPath, *n, *follow, stdout); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: logs:", err)
		return exitErr
	}
	return 0
}

// runJournalctl is the seam `tunn logs` uses on a systemd-managed node: it runs
// journalctl and streams it to the caller's writers. A test overrides it to
// assert the exact arguments without a systemd host.
var runJournalctl = func(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// logsJournal shows the systemd user unit's journal: the last n lines, plus a
// live follow when follow is set.
func logsJournal(ctx context.Context, n int, follow bool, stdout, stderr io.Writer) error {
	args := []string{"--user", "-u", "tunn", "-n", strconv.Itoa(n), "--no-pager"}
	if follow {
		args = append(args, "-f")
	}
	return runJournalctl(ctx, args, stdout, stderr)
}

// tailLog writes the last n lines of path to w. When follow is set it then
// streams bytes appended to the file on a short ticker until ctx is cancelled,
// tolerating truncation and rotation (a shrunk file is re-read from its start;
// a momentarily absent file is simply waited for).
func tailLog(ctx context.Context, path string, n int, follow bool, w io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if err := writeTail(f, fi.Size(), n, w); err != nil {
		f.Close()
		return err
	}
	f.Close()
	if !follow {
		return nil
	}
	return followLog(ctx, path, fi.Size(), w)
}

// writeTail writes the last n lines of the size-byte file f to w, each line
// terminated by a newline.
func writeTail(f *os.File, size int64, n int, w io.Writer) error {
	data, err := readTail(f, size, n)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	_, err = w.Write(data)
	return err
}

// readTail reads backwards from the end of f (size bytes) in chunks until it
// holds at least n newlines or reaches the start, then returns the last n lines
// with a single trailing newline. It never reads more than the file itself.
func readTail(f *os.File, size int64, n int) ([]byte, error) {
	const chunk = 32 * 1024
	var buf []byte
	off := size
	for off > 0 && newlineCount(buf) <= n {
		start := off - chunk
		if start < 0 {
			start = 0
		}
		part := make([]byte, off-start)
		if _, err := f.ReadAt(part, start); err != nil && err != io.EOF {
			return nil, err
		}
		buf = append(part, buf...)
		off = start
	}
	// Drop the file's trailing newline so the last complete line counts as one.
	end := len(buf)
	if end > 0 && buf[end-1] == '\n' {
		end--
	}
	// Walk back n line starts.
	start := end
	lines := 0
	for start > 0 {
		if buf[start-1] == '\n' {
			lines++
			if lines == n {
				break
			}
		}
		start--
	}
	out := make([]byte, 0, end-start+1)
	out = append(out, buf[start:end]...)
	if len(out) > 0 {
		out = append(out, '\n')
	}
	return out, nil
}

// newlineCount returns the number of '\n' bytes in b.
func newlineCount(b []byte) int {
	c := 0
	for _, x := range b {
		if x == '\n' {
			c++
		}
	}
	return c
}

// followLog streams bytes appended to path after offset off on a short ticker
// until ctx is cancelled. A file that shrank below off (truncation or rotation)
// is re-read from the start; a file that has gone away is waited for.
func followLog(ctx context.Context, path string, off int64, w io.Writer) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			f, err := os.Open(path)
			if err != nil {
				continue
			}
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				continue
			}
			if fi.Size() < off {
				off = 0
			}
			if fi.Size() > off {
				if _, err := f.Seek(off, io.SeekStart); err == nil {
					n, _ := io.Copy(w, f)
					off += n
				}
			}
			f.Close()
		}
	}
}

// runSync is the internal `tunn _sync` subcommand: the background refresh
// spawned by `tunn dial`. It is best-effort; its output goes to the log (the
// caller discards stdout/stderr), never to a dial pipe.
func runSync(args []string) {
	fs := flag.NewFlagSet("_sync", flag.ExitOnError)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	cache := fs.String("cache", cacheDir(), "cache directory")
	state := fs.String("state", stateDir(), "state directory")
	_ = fs.Parse(args)
	if err := dial.RunSync(context.Background(), dial.SyncConfig{
		Relay:    *relay,
		CacheDir: *cache,
		StateDir: *state,
		SSH:      strings.Fields(os.Getenv("TUNN_SSH")),
		Log:      os.Stderr,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: _sync:", err)
		os.Exit(exitErr)
	}
}

// runRefreshSSHConfig is the internal `tunn _refresh-ssh-config` subcommand: it
// rewrites the managed ssh config block in place from the current binary. It
// is silent on success and is invoked by the detached sync worker; it is a
// no-op when no managed block is present.
func runRefreshSSHConfig(args []string) {
	fs := flag.NewFlagSet("_refresh-ssh-config", flag.ExitOnError)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	_ = fs.Parse(args)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		os.Exit(exitErr)
	}
	if _, err := sshconfig.Refresh(filepath.Join(home, ".ssh", "config"), *relay); err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: _refresh-ssh-config:", err)
		os.Exit(exitErr)
	}
}

// runNetcheck is `tunn netcheck`: a standalone local network check (NAT class,
// mapped endpoint, local host candidates, relay RTT/region). It writes to
// stdout (not a dial pipe), so it may print freely.
func runNetcheck(args []string) {
	fs := flag.NewFlagSet("netcheck", flag.ExitOnError)
	relay := fs.String("relay", netcheck.DefaultRelay, "tunn.sh relay address (host or host:port)")
	jsonOut := fs.Bool("json", false, "print the result as one JSON object")
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: tunn netcheck [--relay <host[:port]>] [--json]")
		os.Exit(exitUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res := netcheck.Run(ctx, netcheck.Config{Relay: *relay})
	if *jsonOut {
		if err := res.WriteJSON(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "tunn.sh: netcheck:", err)
			os.Exit(exitErr)
		}
		return
	}
	res.WriteHuman(os.Stdout)
}

// runPing is `tunn ping`: an active diagnostic that measures every route to a
// node — LAN direct (host), WAN hole punch (srflx), in-room Peer Relay (via
// <R>) and the Central Relay — independently, then prints a side-by-side
// comparison and a verdict. It writes to stdout (not a dial pipe), so it may
// print freely.
func runPing(args []string) {
	fs := flag.NewFlagSet("ping", flag.ExitOnError)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	count := fs.Int("count", 5, "echo probes per route")
	bw := fs.Bool("bw", false, "also measure bounded upload/download throughput per route")
	jsonOut := fs.Bool("json", false, "print the result as one JSON object")
	_ = fs.Parse(args)
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "usage: tunn ping [--relay <host[:port]>] [--count N] [--bw] [--json] <node>")
		os.Exit(exitUsage)
	}
	sshCmd := strings.Fields(os.Getenv("TUNN_SSH"))
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := dial.Ping(ctx, dial.PingConfig{
		Relay:    *relay,
		Target:   rest[0],
		SSH:      sshCmd,
		CacheDir: cacheDir(),
		Count:    *count,
		Bw:       *bw,
		Log:      os.Stderr,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: ping:", err)
		os.Exit(exitErr)
	}
	if *jsonOut {
		if err := res.WriteJSON(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "tunn.sh: ping:", err)
			os.Exit(exitErr)
		}
		return
	}
	res.WriteHuman(os.Stdout)
}

// runSSH443Bridge is the hidden `tunn _ssh443` stdio proxy: it dials the
// relay's SSH-over-HTTPS endpoint and splices the byte stream between stdio and
// the WebSocket, so stock ssh can use it as a ProxyCommand. Like a
// ProxyCommand it writes nothing to stdout beyond the SSH stream (diagnostics
// go to stderr) and exits when either side ends.
func runSSH443Bridge(args []string) {
	fs := flag.NewFlagSet("_ssh443", flag.ExitOnError)
	var ids repeatedFlag
	fs.Var(&ids, "i", "SSH identity file (repeatable; default: ssh-agent or ~/.ssh/id_ed25519)")
	_ = fs.Parse(args)
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "usage: tunn _ssh443 [-i identity]... <ws|wss>://host[:port]")
		os.Exit(exitUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := ssh443.Proxy(ctx, rest[0], ids, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "tunn.sh: ssh443:", err)
		os.Exit(exitErr)
	}
}

// runSignal is the hidden `tunn _signal` subcommand: the local proxy that keeps
// one persistent `ssh -T <relay> signal` stream open and multiplexes the caller's
// resolve/punch/relay requests onto it (see internal/dial/signalproxy.go). With
// --warm it only ensures the detached proxy is running and returns, which the
// installers call after setup so the very first `tunn ping` is warm.
func runSignal(args []string) {
	fs := flag.NewFlagSet("_signal", flag.ExitOnError)
	relay := fs.String("relay", "tunn.sh", "tunn.sh relay address (host or host:port)")
	sock := fs.String("sock", "", "Unix socket path (default: the relay's runtime socket)")
	idle := fs.Duration("idle", 0, "idle timeout before the proxy exits (default 4h; TUNN_SIGNAL_IDLE overrides)")
	warm := fs.Bool("warm", false, "only ensure the detached proxy is running, then return")
	_ = fs.Parse(args)

	if *warm {
		if err := dial.WarmSignal(*relay); err != nil {
			fmt.Fprintln(os.Stderr, "tunn.sh: _signal --warm:", err)
			os.Exit(exitErr)
		}
		return
	}

	idleDur := *idle
	if idleDur == 0 {
		idleDur = signalIdleDefault()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dial.RunSignalProxy(ctx, dial.SignalProxyConfig{
		Relay: *relay,
		Sock:  *sock,
		Idle:  idleDur,
		SSH:   strings.Fields(os.Getenv("TUNN_SSH")),
	}); err != nil {
		// An idle exit and a signal-driven shutdown are clean, not errors.
		if errors.Is(err, dial.ErrSignalIdle) || errors.Is(err, context.Canceled) {
			return
		}
		fmt.Fprintln(os.Stderr, "tunn.sh: _signal:", err)
		os.Exit(exitErr)
	}
}

// signalIdleDefault resolves the signal proxy's idle timeout: TUNN_SIGNAL_IDLE
// when it parses as a duration, else the built-in default.
func signalIdleDefault() time.Duration {
	if v := strings.TrimSpace(os.Getenv("TUNN_SIGNAL_IDLE")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return dial.SignalIdleDefault
}

// repeatedFlag collects a repeatable string flag.
type repeatedFlag []string

func (r *repeatedFlag) String() string { return strings.Join(*r, ",") }
func (r *repeatedFlag) Set(v string) error {
	*r = append(*r, v)
	return nil
}

func cacheDir() string {
	if d := os.Getenv("TUNN_CACHE"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_CACHE_HOME"); d != "" {
		return filepath.Join(d, "tunn.sh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".tunn.sh-cache"
	}
	return filepath.Join(home, ".cache", "tunn.sh")
}

// stateDir resolves the durable state directory — the node's SSH host key, its
// daemon pid/lock/log and the sync lock/stamp — which must not be deleted with
// the regenerable cache. TUNN_STATE, then $XDG_STATE_HOME/tunn.sh, then
// ~/.local/state/tunn.sh (one XDG-shaped tree on Linux and macOS).
func stateDir() string {
	if d := os.Getenv("TUNN_STATE"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "tunn.sh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".tunn.sh-state"
	}
	return filepath.Join(home, ".local", "state", "tunn.sh")
}

// dataDir resolves the user-data directory, which holds uploads (under
// <dataDir>/uploads). TUNN_DATA, then $XDG_DATA_HOME/tunn.sh, then
// ~/.local/share/tunn.sh. It returns "" when the home directory cannot be
// resolved, so a node advertises no uploads root rather than a relative one.
func dataDir() string {
	if d := os.Getenv("TUNN_DATA"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "tunn.sh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "tunn.sh")
}
