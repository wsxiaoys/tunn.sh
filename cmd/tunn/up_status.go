package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/webproxy"
)

// ── browser opener ──────────────────────────────────────────────────────────

func isHeadlessEnv() bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return true
	}
	if appDeps.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return true
	}
	return false
}

func openBrowser(rawURL string) error {
	build := func() *exec.Cmd {
		switch appDeps.GOOS {
		case "darwin":
			return exec.Command("open", rawURL)
		case "windows":
			return exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
		default:
			return exec.Command("xdg-open", rawURL)
		}
	}
	return startDetachedBrowser(build)
}

// ── probing & status ────────────────────────────────────────────────────────

func waitUpReady(addr string, timeout time.Duration) error {
	dc := newDaemonClient(daemonSockPath())
	deadline := time.Now().Add(timeout)
	for {
		if dc.probe() || appDeps.ProbeUp(addr) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("device LocalAPI at %s did not come up", addr)
		}
		time.Sleep(upReadyPoll)
	}
}

func probeUp(addr string) bool {
	_, ok := fetchUpStatus(addr)
	return ok
}

func fetchUpStatus(addr string) ([]byte, bool) {
	client := http.Client{Timeout: upProbeTimeout}
	resp, err := client.Get("http://" + addr + "/v1/status")
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || len(body) == 0 {
		return nil, false
	}
	return body, true
}

func listenHostFromPAC(pacURL string) string {
	u, err := url.Parse(pacURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

// upListenAddr determines the loopback address where the local panel is
// expected to listen, strictly read-only.
func upListenAddr() string {
	if p, err := prefs.Load(env.DataDir()); err == nil && p.PanelPort >= 1 && p.PanelPort <= 65534 {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(p.PanelPort))
	}
	if pst, ok, err := appDeps.Daemon.LoadPACState(upPACStatePath()); err == nil && ok {
		if a := listenHostFromPAC(pst.PACURL); a != "" {
			return a
		}
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(appDeps.DefaultPort))
}

type recentOriginStatus struct {
	Origin         string `json:"origin"`
	LastStatus     int    `json:"last_status"`
	RewriteEnabled bool   `json:"rewrite_enabled"`
}

// deviceStatus is the caller-side device section of statusReport, shared
// between `GET /v1/status` and `tunn status --json`.
type deviceStatus struct {
	Installed         bool                 `json:"installed"`
	Running           bool                 `json:"running"`
	Mode              string               `json:"mode"`
	UnitPath          string               `json:"unit_path,omitempty"`
	Listen            string               `json:"listen,omitempty"`
	PanelURL          string               `json:"panel_url,omitempty"`
	Relay             string               `json:"relay,omitempty"`
	LogPath           string               `json:"log_path"`
	WebEnabled        bool                 `json:"web_enabled"`
	Rewrite           map[string]bool      `json:"rewrite,omitempty"`
	RecentOrigins     []recentOriginStatus `json:"recent_origins,omitempty"`
	PAC               string               `json:"pac,omitempty"`
	PACState          string               `json:"pac_state"`
	Applied           []string             `json:"applied,omitempty"`
	Conflicts         []sysproxy.Conflict  `json:"conflicts,omitempty"`
	Unsupported       bool                 `json:"unsupported,omitempty"`
	UnsupportedReason string               `json:"unsupported_reason,omitempty"`
	Exit              *exitStatus          `json:"exit,omitempty"`
	Sessions          []dialSessionRecord  `json:"sessions,omitempty"`
}

// stoppedDeviceStatus builds the deviceStatus section when the unified daemon
// is running with the Device subsystem stopped.
func stoppedDeviceStatus(panelAddr string, panelPort int, relay, logPath string, st node.DaemonStatus) deviceStatus {
	if panelAddr == "" {
		if panelPort >= 1 && panelPort <= 65534 {
			panelAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(panelPort))
		} else {
			panelAddr = upListenAddr()
		}
	}
	if logPath == "" {
		logPath = daemonLogFilePath()
	}
	installed := st.Mode != "none" && st.Mode != "detached"
	ds := deviceStatus{
		Installed: installed,
		Running:   false,
		Mode:      st.Mode,
		UnitPath:  st.UnitPath,
		Listen:    panelAddr,
		PanelURL:  "http://" + panelAddr + "/",
		Relay:     relay,
		LogPath:   logPath,
		PAC:       "http://" + panelAddr + webproxy.PACPath,
		PACState:  "off",
	}
	if p, err := prefs.Load(env.DataDir()); err == nil {
		ds.WebEnabled = p.Web.Enabled
		ds.Rewrite = p.Web.Rewrite
	}
	exitPort := upExitPort(appDeps.DefaultPort)
	if panelPort >= 1 && panelPort <= 65534 {
		exitPort = upExitPort(panelPort)
	} else if _, portStr, err := net.SplitHostPort(panelAddr); err == nil {
		if p, perr := strconv.Atoi(portStr); perr == nil && p > 0 {
			exitPort = upExitPort(p)
		}
	}
	exitAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(exitPort))
	ds.Exit = &exitStatus{
		Status:    string(exit.StatusIdle),
		Listen:    exitAddr,
		SOCKS5URL: exit.SOCKS5ProxyURL(exitAddr),
		HTTPURL:   exit.HTTPProxyURL(exitAddr),
	}
	if pst, ok, err := appDeps.Daemon.LoadPACState(upPACStatePath()); err == nil && ok {
		ds.PACState = "active"
		ds.PAC = pst.PACURL
	}
	ds.Sessions = readLiveDialSessions(env.StateDir())
	return ds
}

// localDeviceStatus builds the read-only deviceStatus when the daemon is not
// answering.
func localDeviceStatus() deviceStatus {
	st := node.Status(statusConfig())
	p, _ := prefs.Load(env.DataDir())
	return stoppedDeviceStatus(upListenAddr(), p.EffectivePanelPort(), p.EffectiveRelay(), daemonLogFilePath(), st)
}

// writeDeviceStatus prints the human-readable device summary in `tunn status`.
func writeDeviceStatus(w io.Writer, ds deviceStatus) {
	webWord := "off"
	if ds.WebEnabled {
		webWord = "on"
	}
	switch {
	case ds.Running:
		fmt.Fprintf(w, "device:  running (%s) · web %s · PAC %s\n", ds.Listen, webWord, ds.PACState)
		if ds.PanelURL != "" {
			fmt.Fprintf(w, "  panel: %s\n", ds.PanelURL)
		}
	case ds.Installed:
		fmt.Fprintf(w, "device:  installed, stopped (%s) · PAC %s\n", ds.Listen, ds.PACState)
	default:
		fmt.Fprintln(w, "device:  not installed")
	}
	if ds.LogPath != "" {
		fmt.Fprintf(w, "  log:   %s\n", ds.LogPath)
	}
}
