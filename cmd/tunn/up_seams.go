package main

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"

	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/webproxy"
)

// upDefaultPort is the loopback port the device runtime listens on by default.
var upDefaultPort = webproxy.DefaultPort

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
	upRunSignal = dialcli.RunSignalProxyPersistent

	// upOpenBrowser opens the local panel URL in the user's default browser.
	upOpenBrowser = openBrowser

	// upIsHeadless reports whether the current environment has no desktop GUI.
	upIsHeadless = isHeadlessEnv
)

// upSeams holds optional test seams for the `tunn up` device runtime. A zero
// value for any field falls back to the real production default.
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
	RunSignal         func(ctx context.Context, cfg dialcli.SignalProxyConfig) error
	OpenBrowser       func(rawURL string) error
	IsHeadless        func() bool
	DefaultPort       int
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
	}
}

// applyUpSeams writes every field of s back to the package's `tunn up` test
// seams. Together with currentUpSeams, it is the single place tests set and
// restore seams.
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
}
