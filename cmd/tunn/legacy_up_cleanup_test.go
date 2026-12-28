// Temporary migration tests (remove after 2027-01-26): covers cmd/tunn/legacy_up_cleanup.go.

package main

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/usersvc"
)

func saveLegacyUpSeams(t *testing.T) {
	t.Helper()
	withAppDeps(t)
	origHome := upUserHome
	origRun := upRunService
	origInstall := appDeps.InstallDaemon
	origConnectGOOS := appDeps.GOOS
	t.Cleanup(func() {
		upUserHome = origHome
		upRunService = origRun
		appDeps.InstallDaemon = origInstall
		appDeps.GOOS = origConnectGOOS
	})
}

func TestCleanupLegacyUpServiceNoOp(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			home, _ := statusEnv(t)
			saveLegacyUpSeams(t)
			appDeps.GOOS = goos
			upUserHome = func() (string, error) { return home, nil }

			runCalls := 0
			upRunService = func(name string, args ...string) ([]byte, error) {
				runCalls++
				return nil, nil
			}

			var log bytes.Buffer
			if migrated := cleanupLegacyUpService(&log); migrated {
				t.Fatalf("cleanupLegacyUpService() = true, want false")
			}
			if runCalls != 0 {
				t.Errorf("upRunService called %d times, want 0", runCalls)
			}
			if _, err := os.Stat(prefs.Path(env.DataDir())); !os.IsNotExist(err) {
				t.Errorf("prefs.json should not be created on no-op, stat err = %v", err)
			}
			if log.Len() != 0 {
				t.Errorf("unexpected log output on no-op: %q", log.String())
			}
		})
	}
}

func TestCleanupLegacyUpServiceLinux(t *testing.T) {
	home, state := statusEnv(t)
	saveLegacyUpSeams(t)
	appDeps.GOOS = "linux"
	upUserHome = func() (string, error) { return home, nil }

	unitPath := usersvc.UnitPath(home, legacyUpUnitName)
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("[Unit]\nDescription=legacy\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed legacy state files plus web-pac.json (which must never be touched).
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	upJSON := filepath.Join(state, "up.json")
	upLog := filepath.Join(state, "up.log")
	pacJSON := filepath.Join(state, "web-pac.json")
	if err := os.WriteFile(upJSON, []byte(`{"port":23456}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upLog, []byte("old up log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pacContent := `{"applied":["Wi-Fi"]}`
	if err := os.WriteFile(pacJSON, []byte(pacContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed existing prefs.json to verify unrelated fields are preserved.
	initPrefs := prefs.Default()
	initPrefs.Relay = "relay.example.test"
	initPrefs.Node.Enabled = true
	initPrefs.Node.Shell = "tmux"
	initPrefs.Web.Enabled = true
	if err := prefs.Save(env.DataDir(), initPrefs); err != nil {
		t.Fatal(err)
	}

	var cmds []string
	upRunService = func(name string, args ...string) ([]byte, error) {
		cmds = append(cmds, strings.Join(append([]string{name}, args...), " "))
		return nil, nil
	}

	var log bytes.Buffer
	if migrated := cleanupLegacyUpService(&log); !migrated {
		t.Fatalf("cleanupLegacyUpService() = false, want true")
	}

	if usersvc.FileExists(unitPath) {
		t.Errorf("legacy systemd unit %s still exists", unitPath)
	}
	wantDisable := "systemctl --user disable --now tunn-up"
	foundDisable := false
	for _, c := range cmds {
		if c == wantDisable {
			foundDisable = true
			break
		}
	}
	if !foundDisable {
		t.Errorf("expected %q in service commands, got %v", wantDisable, cmds)
	}

	if usersvc.FileExists(upJSON) {
		t.Errorf("stale %s was not removed", upJSON)
	}
	if usersvc.FileExists(upLog) {
		t.Errorf("stale %s was not removed", upLog)
	}
	gotPAC, err := os.ReadFile(pacJSON)
	if err != nil || string(gotPAC) != pacContent {
		t.Errorf("web-pac.json modified or removed: content=%q err=%v", string(gotPAC), err)
	}

	gotPrefs, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatalf("prefs.Load: %v", err)
	}
	if !gotPrefs.Device.Enabled {
		t.Errorf("prefs.Device.Enabled = false, want true")
	}
	if gotPrefs.PanelPort != 23456 {
		t.Errorf("prefs.PanelPort = %d, want 23456", gotPrefs.PanelPort)
	}
	if gotPrefs.Relay != "relay.example.test" || !gotPrefs.Node.Enabled || gotPrefs.Node.Shell != "tmux" || !gotPrefs.Web.Enabled {
		t.Errorf("unrelated prefs clobbered: %+v", gotPrefs)
	}
	if !strings.Contains(log.String(), "migrated legacy tunn-up") {
		t.Errorf("expected migration log line, got %q", log.String())
	}
}

func TestCleanupLegacyUpServicePreservesExistingPanelPort(t *testing.T) {
	home, state := statusEnv(t)
	saveLegacyUpSeams(t)
	appDeps.GOOS = "linux"
	upUserHome = func() (string, error) { return home, nil }
	upRunService = func(string, ...string) ([]byte, error) { return nil, nil }

	unitPath := usersvc.UnitPath(home, legacyUpUnitName)
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "up.json"), []byte(`{"port":23456}`), 0o644); err != nil {
		t.Fatal(err)
	}

	initPrefs := prefs.Default()
	initPrefs.PanelPort = 24000
	if err := prefs.Save(env.DataDir(), initPrefs); err != nil {
		t.Fatal(err)
	}

	if migrated := cleanupLegacyUpService(nil); !migrated {
		t.Fatalf("cleanupLegacyUpService() = false, want true")
	}
	gotPrefs, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatalf("prefs.Load: %v", err)
	}
	if gotPrefs.PanelPort != 24000 {
		t.Errorf("prefs.PanelPort = %d, want existing 24000 preserved", gotPrefs.PanelPort)
	}
	if !gotPrefs.Device.Enabled {
		t.Errorf("prefs.Device.Enabled = false, want true")
	}
}

func TestCleanupLegacyUpServiceDarwin(t *testing.T) {
	home, _ := statusEnv(t)
	saveLegacyUpSeams(t)
	appDeps.GOOS = "darwin"
	upUserHome = func() (string, error) { return home, nil }

	plistPath := usersvc.PlistPath(home, legacyUpLaunchLabel)
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var cmds []string
	upRunService = func(name string, args ...string) ([]byte, error) {
		cmds = append(cmds, strings.Join(append([]string{name}, args...), " "))
		return nil, nil
	}

	var log bytes.Buffer
	if migrated := cleanupLegacyUpService(&log); !migrated {
		t.Fatalf("cleanupLegacyUpService() = false, want true")
	}
	if usersvc.FileExists(plistPath) {
		t.Errorf("legacy launchd plist %s still exists", plistPath)
	}
	foundBootout := false
	for _, c := range cmds {
		if strings.HasPrefix(c, "launchctl bootout ") && strings.HasSuffix(c, "/"+legacyUpLaunchLabel) {
			foundBootout = true
			break
		}
	}
	if !foundBootout {
		t.Errorf("expected launchctl bootout for %s, got %v", legacyUpLaunchLabel, cmds)
	}

	gotPrefs, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatalf("prefs.Load: %v", err)
	}
	if !gotPrefs.Device.Enabled {
		t.Errorf("prefs.Device.Enabled = false, want true")
	}
}

func TestCleanupLegacyUpServiceUninstallErrorStillOneShot(t *testing.T) {
	home, _ := statusEnv(t)
	saveLegacyUpSeams(t)
	appDeps.GOOS = "darwin"
	upUserHome = func() (string, error) { return home, nil }

	plistPath := usersvc.PlistPath(home, legacyUpLaunchLabel)
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate launchd reachable (`launchctl print` succeeds) but `bootout`
	// failing with exit 3 because the plist is already unloaded.
	upRunService = func(name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "bootout" {
			return []byte("Boot-out failed: 3: No such process"), errors.New("exit status 3")
		}
		return nil, nil
	}

	var log bytes.Buffer
	if migrated := cleanupLegacyUpService(&log); !migrated {
		t.Fatalf("first cleanupLegacyUpService() = false, want true")
	}
	if usersvc.FileExists(plistPath) {
		t.Fatalf("stale plist %s still exists after bootout error", plistPath)
	}

	// User later runs `tunn down` (Device.Enabled=false); a subsequent startup
	// must be a no-op and must not re-enable Device.
	p, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatalf("prefs.Load: %v", err)
	}
	p.Device.Enabled = false
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

	if migrated := cleanupLegacyUpService(&log); migrated {
		t.Fatalf("second cleanupLegacyUpService() = true, want false (one-shot)")
	}
	gotPrefs, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatalf("prefs.Load: %v", err)
	}
	if gotPrefs.Device.Enabled {
		t.Errorf("prefs.Device.Enabled = true, want false after one-shot cleanup")
	}
}

func TestCleanupLegacyUpServiceWindows(t *testing.T) {
	t.Run("session task enables device", func(t *testing.T) {
		_, state := statusEnv(t)
		saveLegacyUpSeams(t)
		appDeps.GOOS = "windows"

		if err := os.MkdirAll(state, 0o755); err != nil {
			t.Fatal(err)
		}
		legacyXML := usersvc.TaskXMLPath(state, legacyUpUnitName)
		if err := os.WriteFile(legacyXML, []byte("<Task/>"), 0o644); err != nil {
			t.Fatal(err)
		}

		var cmds []string
		upRunService = func(name string, args ...string) ([]byte, error) {
			cmds = append(cmds, strings.Join(append([]string{name}, args...), " "))
			return nil, nil
		}

		if migrated := cleanupLegacyUpService(nil); !migrated {
			t.Fatalf("cleanupLegacyUpService() = false, want true")
		}
		if usersvc.FileExists(legacyXML) {
			t.Errorf("legacy task XML %s still exists", legacyXML)
		}
		foundDelete := false
		for _, c := range cmds {
			if c == "schtasks /Delete /TN tunn-up /F" {
				foundDelete = true
				break
			}
		}
		if !foundDelete {
			t.Errorf("expected schtasks /Delete for tunn-up, got %v", cmds)
		}
		gotPrefs, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatalf("prefs.Load: %v", err)
		}
		if !gotPrefs.Device.Enabled {
			t.Errorf("prefs.Device.Enabled = false, want true for normal session task")
		}
	})

	t.Run("system S4U task does not enable device", func(t *testing.T) {
		_, state := statusEnv(t)
		saveLegacyUpSeams(t)
		appDeps.GOOS = "windows"

		// Mark the unified node task as a Windows --system (BootTrigger/S4U) task.
		if err := os.MkdirAll(state, 0o755); err != nil {
			t.Fatal(err)
		}
		nodeXML := usersvc.TaskXMLPath(state, "tunn-node")
		if err := os.WriteFile(nodeXML, []byte("<Task><Triggers><BootTrigger></BootTrigger></Triggers></Task>"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !node.IsSystemTask(state) {
			t.Fatalf("expected node.IsSystemTask(%s) = true", state)
		}

		if err := os.MkdirAll(state, 0o755); err != nil {
			t.Fatal(err)
		}
		legacyXML := usersvc.TaskXMLPath(state, legacyUpUnitName)
		if err := os.WriteFile(legacyXML, []byte("<Task/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		upRunService = func(string, ...string) ([]byte, error) { return nil, nil }

		if migrated := cleanupLegacyUpService(nil); !migrated {
			t.Fatalf("cleanupLegacyUpService() = false, want true")
		}
		if usersvc.FileExists(legacyXML) {
			t.Errorf("legacy task XML %s still exists", legacyXML)
		}
		gotPrefs, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatalf("prefs.Load: %v", err)
		}
		if gotPrefs.Device.Enabled {
			t.Errorf("prefs.Device.Enabled = true, want false under Windows --system task")
		}
	})
}

func TestMigrateLegacyUpOnSync(t *testing.T) {
	t.Run("pure device machine installs unified daemon", func(t *testing.T) {
		home, _ := statusEnv(t)
		saveLegacyUpSeams(t)
		appDeps.GOOS = "linux"
		upUserHome = func() (string, error) { return home, nil }
		upRunService = func(string, ...string) ([]byte, error) { return nil, nil }
		appDeps.Executable = func() (string, error) { return "/opt/tunn", nil }

		unitPath := usersvc.UnitPath(home, legacyUpUnitName)
		if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var installed []node.Config
		appDeps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
			installed = append(installed, cfg)
			return node.InstallResult{Path: "/tmp/tunn.service"}, nil
		}

		var stderr bytes.Buffer
		migrateLegacyUpOnSync("custom-relay.example", env.CacheDir(), env.StateDir(), &stderr)

		if len(installed) != 1 {
			t.Fatalf("installDaemon calls = %d, want 1", len(installed))
		}
		if installed[0].Server != "custom-relay.example" {
			t.Errorf("installDaemon relay = %q, want %q", installed[0].Server, "custom-relay.example")
		}
		gotPrefs, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatalf("prefs.Load: %v", err)
		}
		if !gotPrefs.Device.Enabled {
			t.Errorf("prefs.Device.Enabled = false, want true")
		}
	})

	t.Run("already running unified daemon is not reinstalled", func(t *testing.T) {
		home, _ := statusEnv(t)
		saveLegacyUpSeams(t)
		appDeps.GOOS = "linux"
		upUserHome = func() (string, error) { return home, nil }
		upRunService = func(string, ...string) ([]byte, error) { return nil, nil }

		unitPath := usersvc.UnitPath(home, legacyUpUnitName)
		if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Start a minimal Unix socket server answering GET /v1/status with 200.
		sockPath := daemonSockPath()
		if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen %s: %v", sockPath, err)
		}
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/status" {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"running":true}`))
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() {
			_ = srv.Close()
			_ = os.Remove(sockPath)
		})

		installCalls := 0
		appDeps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
			installCalls++
			return node.InstallResult{}, nil
		}

		var stderr bytes.Buffer
		migrateLegacyUpOnSync("tunn.sh", env.CacheDir(), env.StateDir(), &stderr)

		if installCalls != 0 {
			t.Errorf("installDaemon calls = %d, want 0 when unified daemon is already running", installCalls)
		}
		if usersvc.FileExists(unitPath) {
			t.Errorf("legacy unit %s was not removed", unitPath)
		}
	})

	t.Run("custom cache or state dir is a no-op", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			customCache bool
			customState bool
		}{
			{name: "custom cache", customCache: true},
			{name: "custom state", customState: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home, _ := statusEnv(t)
				saveLegacyUpSeams(t)
				appDeps.GOOS = "linux"
				upUserHome = func() (string, error) { return home, nil }

				unitPath := usersvc.UnitPath(home, legacyUpUnitName)
				if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				runCalls := 0
				upRunService = func(string, ...string) ([]byte, error) {
					runCalls++
					return nil, nil
				}
				installCalls := 0
				appDeps.InstallDaemon = func(node.Config, string) (node.InstallResult, error) {
					installCalls++
					return node.InstallResult{}, nil
				}

				cacheDir := env.CacheDir()
				stateDir := env.StateDir()
				if tc.customCache {
					cacheDir = t.TempDir()
				}
				if tc.customState {
					stateDir = t.TempDir()
				}

				var stderr bytes.Buffer
				migrateLegacyUpOnSync("tunn.sh", cacheDir, stateDir, &stderr)

				if runCalls != 0 {
					t.Errorf("upRunService calls = %d, want 0", runCalls)
				}
				if installCalls != 0 {
					t.Errorf("installDaemon calls = %d, want 0", installCalls)
				}
				if !usersvc.FileExists(unitPath) {
					t.Errorf("legacy unit %s should not be touched for custom dir _sync", unitPath)
				}
			})
		}
	})
}
