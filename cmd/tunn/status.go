package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/usersvc"
)

// statusReport is the `tunn status --json` payload: the node daemon fields
// (embedded, so they keep their top-level names and existing consumers keep
// working) plus the caller-side web section.
type statusReport struct {
	node.DaemonStatus
	Web webStatus `json:"web"`
}

// webStatus is the caller-side `tunn web` state `tunn status` reports: whether
// the persistent service is installed/running, where it listens, and what
// system-PAC state sysproxy recorded.
type webStatus struct {
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	Mode      string `json:"mode"`
	UnitPath  string `json:"unit_path,omitempty"`
	Listen    string `json:"listen,omitempty"`
	PAC       string `json:"pac,omitempty"`
	PACState  string `json:"pac_state"`
}

// statusCmd implements `tunn status`: whether the local node daemon is running,
// its pid, how it was installed (systemd / launchd / detached / none), the
// paths to inspect, and the caller-side `tunn web` state. It returns the exit
// code (0 node running, 1 stopped or not installed), so a test can drive it
// without os.Exit, still printing the status either way.
func statusCmd(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("status", usageStatus, stderr)
	jsonOut := fs.Bool("json", false, "print the status as one JSON object")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageStatus)
		return exitUsage
	}
	st := node.Status(statusConfig())
	ws := webStatusReport()
	if *jsonOut {
		rep := statusReport{DaemonStatus: st, Web: ws}
		if err := json.NewEncoder(stdout).Encode(&rep); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: status:", err)
			return exitErr
		}
	} else {
		writeStatus(stdout, st)
		writeWebStatus(stdout, ws)
	}
	if !st.Running {
		return exitErr
	}
	return 0
}

// webStatusReport inspects the caller-side `tunn web` installation: whether the
// service artifact is on disk, whether its PAC endpoint answers, and what
// sysproxy recorded. It is read-only — it never writes state or applies PAC.
func webStatusReport() webStatus {
	ws := webStatus{Mode: "none", PACState: "not-installed"}
	if home, err := webUserHome(); err == nil && home != "" {
		switch {
		case usersvc.FileExists(usersvc.UnitPath(home, webUnitName)):
			ws.Installed, ws.Mode, ws.UnitPath = true, "systemd", usersvc.UnitPath(home, webUnitName)
		case usersvc.FileExists(usersvc.PlistPath(home, webLaunchLabel)):
			ws.Installed, ws.Mode, ws.UnitPath = true, "launchd", usersvc.PlistPath(home, webLaunchLabel)
		}
	}
	if st, ok, err := webLoadState(webPACStatePath()); err == nil && ok {
		ws.PACState = "active"
		ws.PAC = st.PACURL
		if a := webListenFromPAC(st.PACURL); a != "" {
			ws.Listen = a
		}
	}
	if ws.Listen == "" {
		ws.Listen = net.JoinHostPort("127.0.0.1", strconv.Itoa(webDefaultPort))
	}
	ws.Running = webProbe(ws.Listen)
	return ws
}

// writeWebStatus prints the caller-side `tunn web` summary line.
func writeWebStatus(w io.Writer, ws webStatus) {
	switch {
	case ws.Running:
		fmt.Fprintf(w, "web:     running (%s) · PAC %s\n", ws.Listen, ws.PACState)
	case ws.Installed:
		fmt.Fprintf(w, "web:     installed, stopped (%s) · PAC %s\n", ws.Listen, ws.PACState)
	default:
		fmt.Fprintln(w, "web:     not installed")
	}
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
		// Running, but no readable daemon.json (an older daemon or one that has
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

// statusConfig builds the minimal node.Config Status and Disconnect need — the
// cache and state dirs. The relay and ssh fields are unused by them.
func statusConfig() node.Config {
	return node.Config{
		CacheDir: env.CacheDir(),
		StateDir: env.StateDir(),
		DataDir:  env.DataDir(),
		Log:      os.Stderr,
	}
}
