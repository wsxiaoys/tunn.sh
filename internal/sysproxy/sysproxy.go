// Package sysproxy points the desktop system proxy at tunn's local PAC file and
// can safely undo exactly what it changed.
//
// It covers macOS (/usr/sbin/networksetup, per network service), Linux
// GNOME/KDE, and Windows (WinInet Internet Settings registry + refresh), with
// one hard rule from #290: never overwrite a proxy or PAC that another tool
// configured. An occupied slot in any service is reported as a Conflict and
// left untouched; the caller falls back to the printed Clash/Surge rules from
// FormatRules.
//
// The package takes its process boundary as an interface (Runner), so every
// backend is unit-testable on any host — including the macOS and Windows paths,
// which run on Linux too.
package sysproxy

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

// Runner is the process boundary. The real implementation shells out; tests
// substitute a fake to assert the exact command sequence without touching the
// host's network configuration.
type Runner interface {
	Run(name string, args ...string) ([]byte, error)
}

// Conflict reports a system proxy slot that was already in use, so tunn refused
// to overwrite it. Target is the network service (macOS) or the settings
// location (Linux); Kind is the occupied slot ("http", "https", "socks",
// "pac", "manual", "other"); Detail is human-readable evidence.
type Conflict struct {
	Target string `json:"target"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// ApplyResult is the outcome of ApplyPAC. Applied lists the slots tunn now
// owns; Conflicts lists the slots it refused to touch; Unsupported marks a
// platform or desktop with no PAC backend.
type ApplyResult struct {
	Applied           []string   `json:"applied,omitempty"`
	Conflicts         []Conflict `json:"conflicts,omitempty"`
	Unsupported       bool       `json:"unsupported,omitempty"`
	UnsupportedReason string     `json:"unsupported_reason,omitempty"`
}

// State records what ApplyPAC changed so RestorePAC can undo exactly that.
// Modified holds the backend-specific slots (macOS service names, a Linux
// schema or config-file path), and Backend selects the restore path so a
// teardown does not depend on the ambient desktop environment.
type State struct {
	PACURL   string   `json:"pac_url"`
	Modified []string `json:"modified,omitempty"`
	Backend  string   `json:"backend,omitempty"`
}

// ApplyPAC points the system proxy at pacURL and records the change in
// statePath. Slots already carrying another tool's proxy or a different PAC are
// reported as conflicts instead of being overwritten.
func ApplyPAC(pacURL, statePath string) (ApplyResult, error) {
	return applyPAC(execRunner{}, pacURL, statePath, os.Getenv, exec.LookPath)
}

// RestorePAC undoes a previous ApplyPAC. Only slots that still point at tunn's
// PAC URL are reset; slots changed by another tool since are left alone and
// reported in skipped. The state file is removed once teardown has run.
func RestorePAC(statePath string) (restored, skipped []string, err error) {
	return restorePAC(execRunner{}, statePath, os.Getenv, exec.LookPath)
}

// LoadState reads the persisted State. The bool is false when no state file
// exists — the "tunn web has not configured anything" case.
func LoadState(statePath string) (State, bool, error) {
	return loadState(statePath)
}

// FormatRules returns ready-to-paste Clash/Mihomo and Surge snippets that route
// *.tunn at host:port (with anti-loopback DIRECT rules for the tunn binary and
// tunn.sh relay), for when a conflict left the system PAC slot alone.
func FormatRules(host string, port int) string {
	return fmt.Sprintf(`Clash / Mihomo:
proxies:
  - {name: tunn-local, type: http, server: %[1]s, port: %[2]d}
rules:
  - PROCESS-NAME,tunn,DIRECT
  - DOMAIN,tunn.sh,DIRECT
  - DOMAIN-SUFFIX,tunn,tunn-local

Surge:
[Proxy]
tunn-local = http, %[1]s, %[2]d
[Rule]
PROCESS-NAME,tunn,DIRECT
DOMAIN,tunn.sh,DIRECT
DOMAIN-SUFFIX,tunn,tunn-local
`, host, port)
}

// applyPAC is the testable core: the platform is selected at runtime, so the
// darwin backend compiles and runs (against a fake Runner) on Linux as well.
func applyPAC(r Runner, pacURL, statePath string, getenv func(string) string, lookPath func(string) (string, error)) (ApplyResult, error) {
	switch runtime.GOOS {
	case "darwin":
		return applyPacDarwin(r, pacURL, statePath)
	case "linux":
		return applyPacLinux(r, pacURL, statePath, getenv, lookPath)
	case "windows":
		return applyPacWindows(r, pacURL, statePath)
	default:
		return applyPacOther(runtime.GOOS)
	}
}

// restorePAC dispatches on the recorded backend, not the current runtime, so a
// teardown undoes what the matching apply did even if the environment changed.
func restorePAC(r Runner, statePath string, getenv func(string) string, lookPath func(string) (string, error)) (restored, skipped []string, err error) {
	st, ok, err := loadState(statePath)
	if err != nil || !ok {
		return nil, nil, err
	}
	switch st.Backend {
	case "darwin":
		return restorePacDarwin(r, st, statePath)
	case "gnome":
		return restorePacGNOME(r, st, statePath)
	case "kde5", "kde6":
		return restorePacKDE(r, st, statePath, getenv, lookPath)
	case "windows":
		return restorePacWindows(r, st, statePath)
	default:
		// An unknown backend owns nothing we know how to reset; drop the stale
		// state so it does not linger.
		return nil, st.Modified, removeState(statePath)
	}
}

// execRunner is the production Runner. It pins LC_ALL=C so networksetup's
// output is parseable regardless of the user's locale; a later duplicate value
// wins in the child environment, so this overrides any inherited LC_ALL.
type execRunner struct{}

func (execRunner) Run(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.Output()
}
