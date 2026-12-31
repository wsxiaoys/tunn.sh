// Temporary migration (remove after 2027-01-26): cleans up legacy pre-unified tunn-up / sh.tunn.up services on upgrade.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/winconsole"
)

const (
	legacyUpUnitName    = "tunn-up"
	legacyUpLaunchLabel = "sh.tunn.up"
)

func legacyUpServiceCmd(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	winconsole.HideWindow(cmd)
	return cmd
}

// Test seams for legacy tunn-up cleanup (isolated from host home/service manager).
var (
	upUserHome   = os.UserHomeDir
	upRunService = func(name string, args ...string) ([]byte, error) {
		return legacyUpServiceCmd(name, args...).CombinedOutput()
	}
)

// cleanupLegacyUpService detects and removes a pre-unified `tunn-up` /
// `sh.tunn.up` user service, preserves any custom panel port from
// `$TUNN_STATE/up.json`, deletes stale `up.json` / `up.log` (never touching
// `web-pac.json`), and enables `prefs.Device.Enabled` (except under Windows
// `--system` S4U tasks). Returns false immediately when no legacy service file
// exists.
func cleanupLegacyUpService(log io.Writer) (migrated bool) {
	if log == nil {
		log = io.Discard
	}
	stateDir := env.StateDir()

	var legacyPath string
	switch appDeps.GOOS {
	case "linux":
		home, err := upUserHome()
		if err != nil || home == "" {
			return false
		}
		legacyPath = usersvc.UnitPath(home, legacyUpUnitName)
		if !usersvc.FileExists(legacyPath) {
			return false
		}
		if _, err := usersvc.UninstallSystemd(home, legacyUpUnitName, upRunService); err != nil {
			fmt.Fprintf(log, "tunn.sh: legacy tunn-up cleanup: uninstall systemd unit: %v\n", err)
		}
	case "darwin":
		home, err := upUserHome()
		if err != nil || home == "" {
			return false
		}
		legacyPath = usersvc.PlistPath(home, legacyUpLaunchLabel)
		if !usersvc.FileExists(legacyPath) {
			return false
		}
		if _, err := usersvc.UninstallLaunchd(home, legacyUpLaunchLabel, upRunService); err != nil {
			fmt.Fprintf(log, "tunn.sh: legacy tunn-up cleanup: uninstall launchd agent: %v\n", err)
		}
	case "windows":
		if stateDir == "" {
			return false
		}
		legacyPath = usersvc.TaskXMLPath(stateDir, legacyUpUnitName)
		if !usersvc.FileExists(legacyPath) {
			return false
		}
		if _, err := usersvc.UninstallSchtasks(stateDir, legacyUpUnitName, upRunService); err != nil {
			fmt.Fprintf(log, "tunn.sh: legacy tunn-up cleanup: uninstall scheduled task: %v\n", err)
		}
	default:
		return false
	}
	// Guarantee one-shot migration even if the service manager returned an
	// error (e.g. launchctl bootout exit 3 when the plist is already unloaded).
	if usersvc.FileExists(legacyPath) {
		_ = os.Remove(legacyPath)
	}

	var customPort int
	if stateDir != "" {
		upJSONPath := filepath.Join(stateDir, "up.json")
		if raw, err := os.ReadFile(upJSONPath); err == nil {
			var st struct {
				Port int `json:"port"`
			}
			if json.Unmarshal(raw, &st) == nil && st.Port >= 1 && st.Port <= 65534 {
				customPort = st.Port
			}
		}
		// Best-effort removal of stale legacy files; NEVER touch web-pac.json.
		_ = os.Remove(upJSONPath)
		_ = os.Remove(filepath.Join(stateDir, "up.log"))
	}

	if dataDir := env.DataDir(); dataDir != "" {
		errNoChange := errors.New("no change")
		if _, err := prefs.Update(dataDir, func(p *prefs.Prefs) error {
			changed := false
			if customPort >= 1 && customPort <= 65534 && p.PanelPort == 0 {
				p.PanelPort = customPort
				changed = true
			}
			if !(appDeps.GOOS == "windows" && node.IsSystemTask(stateDir)) && !p.Device.Enabled {
				p.DaemonManaged = true
				p.Device.Enabled = true
				changed = true
			}
			if !changed {
				return errNoChange
			}
			return nil
		}); err != nil && !errors.Is(err, errNoChange) {
			fmt.Fprintf(log, "tunn.sh: legacy tunn-up cleanup: save prefs: %v\n", err)
		}
	}

	fmt.Fprintln(log, "tunn.sh: migrated legacy tunn-up service to unified daemon")
	return true
}

// migrateLegacyUpOnSync runs during `tunn _sync` after binary refresh: if a
// legacy `tunn-up` service was migrated and no unified daemon is currently
// running (pure-`tunn up` host without `tunn connect`), it installs and starts
// the unified daemon so the panel and local proxy come back up seamlessly.
func migrateLegacyUpOnSync(relay, cacheDir, stateDir string, stderr io.Writer) {
	if stderr == nil {
		stderr = io.Discard
	}
	if filepath.Clean(cacheDir) != filepath.Clean(env.CacheDir()) ||
		filepath.Clean(stateDir) != filepath.Clean(env.StateDir()) {
		return
	}
	if !cleanupLegacyUpService(stderr) {
		return
	}
	if newDaemonClient(daemonSockPath()).probe() {
		return
	}
	p, _ := prefs.Load(env.DataDir())
	effRelay := strings.TrimSpace(p.Relay)
	if effRelay == "" {
		effRelay = strings.TrimSpace(relay)
	}
	if effRelay == "" {
		effRelay = p.EffectiveRelay()
	}
	cfg := nodeConfig(effRelay, p.Node.Shell, !p.Node.PeerRelay, !p.Node.MDNS, p.Node.DirectPort)
	cfg.Log = stderr
	bin := resolveDaemonBinary(cfg.CacheDir, appDeps.GOOS)
	if _, _, err := ensureDaemon(cfg, bin); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: legacy tunn-up migration: start unified daemon: %v\n", err)
	}
}
