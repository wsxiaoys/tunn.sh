package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/webproxy"
)

// upDefaultPort is the loopback port the device runtime listens on by default.
var upDefaultPort = webproxy.DefaultPort

// upExitPort returns the loopback port for the local mixed exit proxy, which
// is always panel port + 1.
func upExitPort(port int) int { return port + 1 }

// Test seams. Real installs use the defaults.
var (
	upGOOS       = runtime.GOOS
	upUserHome   = os.UserHomeDir
	upExecutable = os.Executable

	// upRunService runs a service-manager verb to completion and returns its
	// combined output.
	upRunService = func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}

	upSystemdReachable  = func() bool { return usersvc.SystemdReachable(upRunService) }
	upLaunchdReachable  = func() bool { return usersvc.LaunchdReachable(upRunService) }
	upSchtasksReachable = func() bool { return usersvc.SchtasksReachable(upRunService) }
	upCurrentUserID     = currentUserID
	upDetachConsole     = detachUpConsole

	// upApplyPAC / upRestorePAC / upLoadPACState wrap internal/sysproxy so a
	// test never touches the host's network configuration.
	upApplyPAC     = sysproxy.ApplyPAC
	upRestorePAC   = sysproxy.RestorePAC
	upLoadPACState = sysproxy.LoadState

	// upProbe reports whether addr answers GET /v1/status with 200.
	upProbe = probeUp

	// upWaitReady polls addr until upProbe succeeds or timeout elapses.
	upWaitReady = waitUpReady

	// upFetchStatus fetches the raw GET /v1/status JSON body from addr.
	upFetchStatus = fetchUpStatus

	// upNewProxyHandler wraps webproxy.NewHandler so tests can substitute a
	// custom handler if needed.
	upNewProxyHandler = webproxy.NewHandler

	// upRunSignal is the `_signal` supervisor the device runtime hosts.
	upRunSignal = cli.RunSignalProxyPersistent

	// upOpenBrowser opens the local panel URL in the user's default browser.
	upOpenBrowser = openBrowser

	// upIsHeadless reports whether the current environment has no desktop GUI.
	upIsHeadless = isHeadlessEnv

	// upExitListenAddr formats the loopback bind address for the local Mixed
	// exit proxy. Tests can return "127.0.0.1:0" to avoid colliding on 22880.
	upExitListenAddr = defaultExitListenAddr

	// upExitDial builds the exit.DialFunc used by the device runtime's exit.Client.
	upExitDial = defaultUpExitDial

	// upFetchExitNodes fetches the room node list via `ssh <relay> info --json`.
	upFetchExitNodes = fetchRoomNodes

	// upNewExitServer constructs the loopback MixedServer (HTTP + SOCKS5 TCP).
	upNewExitServer = exit.NewMixedServer

	// upLocalNodeName returns the local machine's own node name (lowercased),
	// or "" when this machine is not running a node daemon.
	upLocalNodeName = defaultLocalNodeName

	// upPingRun executes an in-process four-route diagnostic ping for POST /v1/ping.
	upPingRun = runInProcessPing
)

// upSeams is a full snapshot of the `tunn up` device runtime's 24 package-level
// test seams, in declaration order. It has no zero-value fallback: applyUpSeams
// writes every field verbatim, so a zero field clears the corresponding seam
// (a nil func pointer, "", or 0) rather than restoring the production default.
// A partial literal such as upSeams{GOOS: "darwin"} therefore nils the other 23
// seams; a test that mutates one seam must start from currentUpSeams().
type upSeams struct {
	GOOS              string
	UserHome          func() (string, error)
	Executable        func() (string, error)
	RunService        func(name string, args ...string) ([]byte, error)
	SystemdReachable  func() bool
	LaunchdReachable  func() bool
	SchtasksReachable func() bool
	CurrentUserID     func() (string, error)
	DetachConsole     func()
	ApplyPAC          func(pacURL, statePath string) (sysproxy.ApplyResult, error)
	RestorePAC        func(statePath string) ([]string, []string, error)
	LoadPACState      func(statePath string) (sysproxy.State, bool, error)
	Probe             func(addr string) bool
	WaitReady         func(addr string, timeout time.Duration) error
	FetchStatus       func(addr string) ([]byte, bool)
	NewProxyHandler   func(cfg webproxy.Config, next http.Handler) (*webproxy.Handler, error)
	RunSignal         func(ctx context.Context, cfg cli.SignalProxyConfig) error
	OpenBrowser       func(rawURL string) error
	IsHeadless        func() bool
	DefaultPort       int
	ExitListenAddr    func(port int) string
	ExitDial          func(relay string, logw io.Writer) exit.DialFunc
	FetchExitNodes    func(ctx context.Context, relay string) ([]exitNodeInfo, error)
	NewExitServer     func(cfg exit.MixedConfig) (*exit.MixedServer, error)
	LocalNodeName     func() string
	PingRun           func(ctx context.Context, relay, target string, logw io.Writer) (ping.PingResult, error)
}

// currentUpSeams and applyUpSeams are the single place the package's tests
// snapshot, set, and restore the `tunn up` test seams.
func currentUpSeams() upSeams {
	return upSeams{
		GOOS:              upGOOS,
		UserHome:          upUserHome,
		Executable:        upExecutable,
		RunService:        upRunService,
		SystemdReachable:  upSystemdReachable,
		LaunchdReachable:  upLaunchdReachable,
		SchtasksReachable: upSchtasksReachable,
		CurrentUserID:     upCurrentUserID,
		DetachConsole:     upDetachConsole,
		ApplyPAC:          upApplyPAC,
		RestorePAC:        upRestorePAC,
		LoadPACState:      upLoadPACState,
		Probe:             upProbe,
		WaitReady:         upWaitReady,
		FetchStatus:       upFetchStatus,
		NewProxyHandler:   upNewProxyHandler,
		RunSignal:         upRunSignal,
		OpenBrowser:       upOpenBrowser,
		IsHeadless:        upIsHeadless,
		DefaultPort:       upDefaultPort,
		ExitListenAddr:    upExitListenAddr,
		ExitDial:          upExitDial,
		FetchExitNodes:    upFetchExitNodes,
		NewExitServer:     upNewExitServer,
		LocalNodeName:     upLocalNodeName,
		PingRun:           upPingRun,
	}
}

// applyUpSeams writes every field of s verbatim back to the package's 24
// `tunn up` test seams, unconditionally and without a zero-value fallback. It is
// the counterpart to currentUpSeams: snapshot with currentUpSeams(), restore
// with applyUpSeams(snapshot). Because all 24 fields are written, a
// partially-populated upSeams clears the seams it leaves zero, so callers that
// mutate a single seam must build on currentUpSeams() rather than a bare
// literal.
func applyUpSeams(s upSeams) {
	upGOOS = s.GOOS
	upUserHome = s.UserHome
	upExecutable = s.Executable
	upRunService = s.RunService
	upSystemdReachable = s.SystemdReachable
	upLaunchdReachable = s.LaunchdReachable
	upSchtasksReachable = s.SchtasksReachable
	upCurrentUserID = s.CurrentUserID
	upDetachConsole = s.DetachConsole
	upApplyPAC = s.ApplyPAC
	upRestorePAC = s.RestorePAC
	upLoadPACState = s.LoadPACState
	upProbe = s.Probe
	upWaitReady = s.WaitReady
	upFetchStatus = s.FetchStatus
	upNewProxyHandler = s.NewProxyHandler
	upRunSignal = s.RunSignal
	upOpenBrowser = s.OpenBrowser
	upIsHeadless = s.IsHeadless
	upDefaultPort = s.DefaultPort
	upExitListenAddr = s.ExitListenAddr
	upExitDial = s.ExitDial
	upFetchExitNodes = s.FetchExitNodes
	upNewExitServer = s.NewExitServer
	upLocalNodeName = s.LocalNodeName
	upPingRun = s.PingRun
}
