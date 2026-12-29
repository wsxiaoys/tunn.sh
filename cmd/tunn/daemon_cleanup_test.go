package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/selfupdate"
)

func TestDaemonStartupCleansStaleSelfupdateBackups(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	stateDir := filepath.Join(dir, "state")
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TUNN_CACHE", cacheDir)
	t.Setenv("TUNN_STATE", stateDir)
	t.Setenv("TUNN_DATA", dataDir)

	staleBak := filepath.Join(env.CacheDir(), selfupdate.BinaryName()+".old.9999.deadbeefcafe")
	if err := os.WriteFile(staleBak, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := daemonSupervisorConfig{
		Mode:        daemonModeForegroundNode,
		NoPanel:     true,
		SkipLogFile: true,
		Deps: daemonDeps{
			RunNode: func(context.Context, node.Config) error {
				return nil
			},
			Executable: os.Executable,
		},
	}
	if code := runUnifiedDaemon(context.Background(), cfg, io.Discard); code != 0 {
		t.Fatalf("runUnifiedDaemon exit = %d, want 0", code)
	}
	if _, err := os.Stat(staleBak); !os.IsNotExist(err) {
		t.Fatalf("stale backup %s remained after daemon startup: %v", staleBak, err)
	}
}
