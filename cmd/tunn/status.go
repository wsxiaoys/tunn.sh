package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

// roomRoles reports which room roles this machine's SSH public key holds on
// the relay (from `ssh <relay> info --json`). Omitted when unavailable.
type roomRoles struct {
	Device bool `json:"device"`
	Node   bool `json:"node"`
}

// statusReport is the shared payload for `tunn status --json` and the unified
// daemon's `GET /v1/status`: the node daemon fields (embedded, so they keep
// their top-level names and existing consumers keep working) plus top-level
// unified daemon fields (`relay`, `panel_port`, `node_enabled`,
// `device_enabled`, `room_roles`) and the caller-side `device` section.
type statusReport struct {
	node.DaemonStatus
	PanelPort     int            `json:"panel_port,omitempty"`
	BinarySHA256  string         `json:"binary_sha256,omitempty"`
	NodeEnabled   bool           `json:"node_enabled"`
	DeviceEnabled bool           `json:"device_enabled"`
	RoomRoles     *roomRoles     `json:"room_roles,omitempty"`
	NotesPath     string         `json:"notes_path,omitempty"`
	Device        deviceStatus   `json:"device"`
	Expose        []exposeStatus `json:"expose,omitempty"`
}

func buildStatusReport(dev deviceStatus) statusReport {
	var notesPath string
	if cfgDir := env.ConfigDir(); cfgDir != "" {
		notesPath = filepath.Join(cfgDir, "NOTES.md")
	}
	st := node.Status(statusConfig())
	p, _ := prefs.Load(env.DataDir())
	if st.Relay == "" {
		st.Relay = p.EffectiveRelay()
	}
	var exp []exposeStatus
	if len(p.Expose) > 0 {
		exp = make([]exposeStatus, 0, len(p.Expose))
		for _, r := range p.Expose {
			exp = append(exp, exposeStatus{
				Name:         r.Name,
				Target:       r.Target,
				State:        exposeStateStopped,
				PreserveHost: r.PreserveHost,
				HasAuth:      r.Auth != "",
			})
		}
	}
	return statusReport{
		DaemonStatus:  st,
		PanelPort:     p.EffectivePanelPort(),
		NodeEnabled:   p.Node.Enabled || st.Running,
		DeviceEnabled: p.Device.Enabled || dev.Running,
		NotesPath:     notesPath,
		Device:        dev,
		Expose:        exp,
	}
}

func defaultLocalNodeName() string {
	return strings.ToLower(strings.TrimSpace(node.Status(statusConfig()).Node))
}

// statusCmd implements `tunn status`: whether the local node/device daemon is
// running, its pid, how it was installed (systemd / launchd / schtasks /
// detached / none), the paths to inspect, and the caller-side device state.
//
// It prefers `GET /v1/status` over `$TUNN_STATE/daemon.sock` (which works even
// under `--no-panel` or a custom `panel_port`), falls back to the loopback
// panel listener (for foreground `tunn up -f`), and finally builds a local
// read-only report from `daemon.json` + `prefs.json` when the daemon is stopped.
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

	raw, ok := newDaemonClient(daemonSockPath()).fetchStatus()
	if !ok {
		raw, ok = appDeps.FetchUpStatus(upListenAddr())
	}
	if ok {
		var rep statusReport
		if err := json.Unmarshal(raw, &rep); err == nil {
			if *jsonOut {
				if _, err := stdout.Write(raw); err != nil {
					fmt.Fprintln(stderr, "tunn.sh: status:", err)
					return exitErr
				}
			} else {
				writeStatus(stdout, rep.DaemonStatus)
				writeDeviceStatus(stdout, rep.Device)
				writeExposeStatus(stdout, rep.Expose)
			}
			if !rep.Running && !rep.Device.Running && !hasLiveExpose(rep.Expose) {
				return exitErr
			}
			return 0
		}
	}

	rep := buildStatusReport(localDeviceStatus())
	if *jsonOut {
		if err := json.NewEncoder(stdout).Encode(&rep); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: status:", err)
			return exitErr
		}
	} else {
		writeStatus(stdout, rep.DaemonStatus)
		writeDeviceStatus(stdout, rep.Device)
		writeExposeStatus(stdout, rep.Expose)
	}
	if !rep.Running && !rep.Device.Running && !hasLiveExpose(rep.Expose) {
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
			if err := node.CheckIdentity(node.Config{
				Server:  st.Relay,
				SSH:     strings.Fields(os.Getenv("TUNN_SSH")),
				DataDir: env.DataDir(),
			}); err != nil {
				fmt.Fprintf(w, "  hint:    %s\n", err)
			}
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
		parts := make([]string, 0, 2)
		if st.Node != "" {
			parts = append(parts, st.Node)
		}
		if st.Room != "" {
			parts = append(parts, "room "+st.Room)
		}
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

func hasLiveExpose(rules []exposeStatus) bool {
	for _, r := range rules {
		if r.State != "" && r.State != exposeStateStopped {
			return true
		}
	}
	return false
}

func writeExposeStatus(w io.Writer, rules []exposeStatus) {
	if len(rules) == 0 {
		return
	}
	fmt.Fprintf(w, "tunn expose: %d route(s)\n", len(rules))
	for _, r := range rules {
		name := r.Name
		detail := r.State
		if r.URL != "" {
			detail = r.URL + " (" + r.State + ")"
		}
		if r.LastError != "" {
			detail += " — " + r.LastError
		}
		fmt.Fprintf(w, "  %-10s %s -> %s\n", name+":", r.Target, detail)
	}
}
