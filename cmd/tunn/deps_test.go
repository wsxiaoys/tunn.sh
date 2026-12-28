package main

import (
	"context"
	"io"
	"os"
	"testing"

	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/usersvc"
)

// withAppDeps snapshots appDeps, restores it via t.Cleanup, and returns a
// pointer to the active bundle so a test can override fields without
// per-seam save/restore boilerplate.
func withAppDeps(t *testing.T) *cliDeps {
	t.Helper()
	orig := appDeps
	t.Cleanup(func() { appDeps = orig })
	return &appDeps
}

func TestDaemonDepsResolveAndSingleGOOS(t *testing.T) {
	deps := withAppDeps(t)
	deps.GOOS = "windows"
	deps.DefaultPort = 23456
	deps.Daemon.LocalNodeName = func() string { return "  Self-Box  " }

	resolved := (daemonDeps{}).resolve()
	if resolved.GOOS != "windows" {
		t.Fatalf("resolved.GOOS = %q, want windows", resolved.GOOS)
	}
	if resolved.DefaultPort != 23456 {
		t.Fatalf("resolved.DefaultPort = %d, want 23456", resolved.DefaultPort)
	}
	if got := resolved.LocalNodeName(); got != "  Self-Box  " {
		t.Fatalf("resolved.LocalNodeName() = %q", got)
	}
	if resolved.ApplyPAC == nil || resolved.RestorePAC == nil || resolved.LoadPACState == nil || resolved.PingRun == nil {
		t.Fatal("resolved daemonDeps left production defaults nil")
	}

	// Explicit daemonDeps overrides beat appDeps.
	custom := (daemonDeps{
		GOOS:        "linux",
		DefaultPort: 24567,
		LocalNodeName: func() string {
			return "override-box"
		},
		PingRun: func(context.Context, string, string, io.Writer) (ping.PingResult, error) {
			return ping.PingResult{Target: "custom"}, nil
		},
	}).resolve()
	if custom.GOOS != "linux" || custom.DefaultPort != 24567 || custom.LocalNodeName() != "override-box" {
		t.Fatalf("explicit daemonDeps override lost: %+v", custom)
	}
	if res, _ := custom.PingRun(context.Background(), "", "", nil); res.Target != "custom" {
		t.Fatalf("custom.PingRun = %+v, want Target=custom", res)
	}

	// Single canonical GOOS drives isWindowsSystemDaemon for both CLI and daemonDeps.
	stateDir := t.TempDir()
	t.Setenv("TUNN_STATE", stateDir)
	if err := os.WriteFile(usersvc.TaskXMLPath(stateDir, "tunn-node"), []byte("<Task><Triggers><BootTrigger></BootTrigger></Triggers></Task>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !appDeps.isWindowsSystemDaemon() || !resolved.isWindowsSystemDaemon() {
		t.Fatal("expected isWindowsSystemDaemon=true for windows + S4U task")
	}
	if custom.isWindowsSystemDaemon() {
		t.Fatal("expected isWindowsSystemDaemon=false when daemonDeps.GOOS=linux")
	}
}

// Not parallel: mutates package-global appDeps via withAppDeps.
func TestDefaultExitNodeUsesInjectedLocalName(t *testing.T) {
	nodes := []exitNodeInfo{
		{Name: "alpha", Status: "online", Relay: true, NAT: "cone"},
		{Name: "beta", Status: "online", Relay: true, NAT: "cone"},
	}
	// Injected local node name is skipped regardless of any global state.
	got, ok := defaultExitNode(nodes, " ALPHA ")
	if !ok || got.Name != "beta" {
		t.Fatalf("defaultExitNode(nodes, ALPHA) = (%+v, %v), want beta", got, ok)
	}
	got, ok = defaultExitNode(nodes, "")
	if !ok || got.Name != "alpha" {
		t.Fatalf("defaultExitNode(nodes, %q) = (%+v, %v), want alpha", "", got, ok)
	}
}
