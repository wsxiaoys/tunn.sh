package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/webproxy"
)

func TestUpSeamsRoundTrip(t *testing.T) {
	saveUpSeams(t)

	errA := errors.New("sentinel-A")
	errB := errors.New("sentinel-B")
	var detachMarker string
	// The four func() bool seams share the same {true,false} domain, so give
	// each a distinct side-effecting marker to catch a cross-wired assignment.
	var sysdMarker, launchdMarker, schtasksMarker, headlessMarker string

	// Set every one of the 20 seams to a distinct value A.
	upGOOS = "goos-A"
	upUserHome = func() (string, error) { return "home-A", nil }
	upExecutable = func() (string, error) { return "exe-A", nil }
	upRunService = func(string, ...string) ([]byte, error) { return []byte("run-A"), nil }
	upSystemdReachable = func() bool { sysdMarker = "A"; return true }
	upLaunchdReachable = func() bool { launchdMarker = "A"; return true }
	upSchtasksReachable = func() bool { schtasksMarker = "A"; return true }
	upCurrentUserID = func() (string, error) { return "uid-A", nil }
	upDetachConsole = func() { detachMarker = "detach-A" }
	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{Applied: []string{"apply-A"}}, nil
	}
	upRestorePAC = func(string) ([]string, []string, error) {
		return []string{"restore-A"}, nil, nil
	}
	upLoadPACState = func(string) (sysproxy.State, bool, error) {
		return sysproxy.State{PACURL: "pac-A"}, true, nil
	}
	upProbe = func(string) bool { return true }
	upWaitReady = func(string, time.Duration) error { return errA }
	upFetchStatus = func(string) ([]byte, bool) { return []byte("status-A"), true }
	upNewProxyHandler = func(webproxy.Config, http.Handler) (*webproxy.Handler, error) {
		return nil, errA
	}
	upRunSignal = func(context.Context, cli.SignalProxyConfig) error { return errA }
	upOpenBrowser = func(string) error { return errA }
	upIsHeadless = func() bool { headlessMarker = "A"; return true }
	upDefaultPort = 11111
	upExitListenAddr = func(int) string { return "127.0.0.1:11112" }
	upExitDial = func(string, io.Writer) exit.DialFunc {
		return func(context.Context, exit.ExitNode) (exit.DialResult, error) { return exit.DialResult{}, errA }
	}
	upFetchExitNodes = func(context.Context, string) ([]exitNodeInfo, error) {
		return []exitNodeInfo{{Name: "node-A"}}, nil
	}
	upNewExitServer = func(exit.MixedConfig) (*exit.MixedServer, error) { return nil, errA }
	upLocalNodeName = func() string { return "local-A" }
	upPingRun = func(context.Context, string, string, io.Writer) (ping.PingResult, error) {
		return ping.PingResult{Target: "ping-A"}, nil
	}

	snap := currentUpSeams()

	// Overwrite every one of the 24 seams with a distinct value B.
	upGOOS = "goos-B"
	upUserHome = func() (string, error) { return "home-B", nil }
	upExecutable = func() (string, error) { return "exe-B", nil }
	upRunService = func(string, ...string) ([]byte, error) { return []byte("run-B"), nil }
	upSystemdReachable = func() bool { sysdMarker = "B"; return false }
	upLaunchdReachable = func() bool { launchdMarker = "B"; return false }
	upSchtasksReachable = func() bool { schtasksMarker = "B"; return false }
	upCurrentUserID = func() (string, error) { return "uid-B", nil }
	upDetachConsole = func() { detachMarker = "detach-B" }
	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{Applied: []string{"apply-B"}}, nil
	}
	upRestorePAC = func(string) ([]string, []string, error) {
		return []string{"restore-B"}, nil, nil
	}
	upLoadPACState = func(string) (sysproxy.State, bool, error) {
		return sysproxy.State{PACURL: "pac-B"}, false, nil
	}
	upProbe = func(string) bool { return false }
	upWaitReady = func(string, time.Duration) error { return errB }
	upFetchStatus = func(string) ([]byte, bool) { return []byte("status-B"), false }
	upNewProxyHandler = func(webproxy.Config, http.Handler) (*webproxy.Handler, error) {
		return nil, errB
	}
	upRunSignal = func(context.Context, cli.SignalProxyConfig) error { return errB }
	upOpenBrowser = func(string) error { return errB }
	upIsHeadless = func() bool { headlessMarker = "B"; return false }
	upDefaultPort = 22222
	upExitListenAddr = func(int) string { return "127.0.0.1:22223" }
	upExitDial = func(string, io.Writer) exit.DialFunc {
		return func(context.Context, exit.ExitNode) (exit.DialResult, error) { return exit.DialResult{}, errB }
	}
	upFetchExitNodes = func(context.Context, string) ([]exitNodeInfo, error) {
		return []exitNodeInfo{{Name: "node-B"}}, nil
	}
	upNewExitServer = func(exit.MixedConfig) (*exit.MixedServer, error) { return nil, errB }
	upLocalNodeName = func() string { return "local-B" }
	upPingRun = func(context.Context, string, string, io.Writer) (ping.PingResult, error) {
		return ping.PingResult{Target: "ping-B"}, nil
	}

	applyUpSeams(snap)

	if upGOOS != "goos-A" {
		t.Errorf("upGOOS = %q, want goos-A", upGOOS)
	}
	if v, _ := upUserHome(); v != "home-A" {
		t.Errorf("upUserHome() = %q, want home-A", v)
	}
	if v, _ := upExecutable(); v != "exe-A" {
		t.Errorf("upExecutable() = %q, want exe-A", v)
	}
	if b, _ := upRunService("cmd"); string(b) != "run-A" {
		t.Errorf("upRunService() = %q, want run-A", string(b))
	}
	if ok := upSystemdReachable(); !ok || sysdMarker != "A" {
		t.Errorf("upSystemdReachable() = %v, marker = %q; want true, A", ok, sysdMarker)
	}
	if ok := upLaunchdReachable(); !ok || launchdMarker != "A" {
		t.Errorf("upLaunchdReachable() = %v, marker = %q; want true, A", ok, launchdMarker)
	}
	if ok := upSchtasksReachable(); !ok || schtasksMarker != "A" {
		t.Errorf("upSchtasksReachable() = %v, marker = %q; want true, A", ok, schtasksMarker)
	}
	if v, _ := upCurrentUserID(); v != "uid-A" {
		t.Errorf("upCurrentUserID() = %q, want uid-A", v)
	}
	upDetachConsole()
	if detachMarker != "detach-A" {
		t.Errorf("upDetachConsole marker = %q, want detach-A", detachMarker)
	}
	if res, _ := upApplyPAC("", ""); len(res.Applied) != 1 || res.Applied[0] != "apply-A" {
		t.Errorf("upApplyPAC() = %+v, want [apply-A]", res.Applied)
	}
	if res, _, _ := upRestorePAC(""); len(res) != 1 || res[0] != "restore-A" {
		t.Errorf("upRestorePAC() = %+v, want [restore-A]", res)
	}
	if st, ok, _ := upLoadPACState(""); !ok || st.PACURL != "pac-A" {
		t.Errorf("upLoadPACState() = (%+v, %v), want (pac-A, true)", st, ok)
	}
	if !upProbe("") {
		t.Errorf("upProbe() = false, want true")
	}
	if err := upWaitReady("", 0); err != errA {
		t.Errorf("upWaitReady() = %v, want %v", err, errA)
	}
	if b, ok := upFetchStatus(""); !ok || string(b) != "status-A" {
		t.Errorf("upFetchStatus() = (%q, %v), want (status-A, true)", string(b), ok)
	}
	if _, err := upNewProxyHandler(webproxy.Config{}, nil); err != errA {
		t.Errorf("upNewProxyHandler() = %v, want %v", err, errA)
	}
	if err := upRunSignal(context.Background(), cli.SignalProxyConfig{}); err != errA {
		t.Errorf("upRunSignal() = %v, want %v", err, errA)
	}
	if err := upOpenBrowser(""); err != errA {
		t.Errorf("upOpenBrowser() = %v, want %v", err, errA)
	}
	if ok := upIsHeadless(); !ok || headlessMarker != "A" {
		t.Errorf("upIsHeadless() = %v, marker = %q; want true, A", ok, headlessMarker)
	}
	if upDefaultPort != 11111 {
		t.Errorf("upDefaultPort = %d, want 11111", upDefaultPort)
	}
	if v := upExitListenAddr(0); v != "127.0.0.1:11112" {
		t.Errorf("upExitListenAddr() = %q, want 127.0.0.1:11112", v)
	}
	if _, err := upExitDial("", nil)(context.Background(), exit.ExitNode{}); err != errA {
		t.Errorf("upExitDial()() = %v, want %v", err, errA)
	}
	if nodes, _ := upFetchExitNodes(context.Background(), ""); len(nodes) != 1 || nodes[0].Name != "node-A" {
		t.Errorf("upFetchExitNodes() = %+v, want [node-A]", nodes)
	}
	if _, err := upNewExitServer(exit.MixedConfig{}); err != errA {
		t.Errorf("upNewExitServer() = %v, want %v", err, errA)
	}
	if v := upLocalNodeName(); v != "local-A" {
		t.Errorf("upLocalNodeName() = %q, want local-A", v)
	}
	if res, _ := upPingRun(context.Background(), "", "", nil); res.Target != "ping-A" {
		t.Errorf("upPingRun() = %+v, want ping-A", res)
	}
}
