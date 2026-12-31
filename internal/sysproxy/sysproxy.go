// Package sysproxy points the desktop system proxy at tunn's local PAC file and
// can safely undo exactly what it changed.
//
// It covers macOS (/usr/sbin/networksetup, per network service), Linux
// GNOME/KDE, and Windows (WinInet Internet Settings registry + refresh), with
// one hard rule from #290: never overwrite a proxy or PAC that another tool
// configured. An occupied slot in any service is reported as a Conflict and
// left untouched.
//
// The package takes its process boundary as an interface (Runner), so every
// backend is unit-testable on any host — including the macOS and Windows paths,
// which run on Linux too.
package sysproxy

import (
	"errors"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"tunn.sh/internal/winconsole"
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
	if err != nil {
		if errors.Is(err, ErrCorruptState) {
			// The state file is 0-byte, truncated, or syntactically corrupt, so
			// we cannot prove any OS proxy slot belongs to tunn. Respecting
			// #290, leave OS proxy settings untouched and remove the unreadable
			// state file so RestorePAC / POST /v1/web is not permanently bricked.
			if rerr := removeState(statePath); rerr != nil {
				return nil, nil, rerr
			}
			return nil, []string{statePath}, nil
		}
		return nil, nil, err
	}
	if !ok {
		return nil, nil, nil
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

func buildExecCmd(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	winconsole.HideWindow(cmd)
	return cmd
}

func (execRunner) Run(name string, args ...string) ([]byte, error) {
	return buildExecCmd(name, args...).Output()
}

// isOwnedTunnPAC reports whether cur is already owned by tunn — either
// matching the target pacURL or matching a previously persisted state's PACURL
// (crash recovery when tunn restarts on a different port). Foreign PAC URLs
// never match, preserving #290.
func isOwnedTunnPAC(cur, pacURL, prevPACURL string) bool {
	if isSameTunnPAC(cur, pacURL) {
		return true
	}
	return prevPACURL != "" && isSameTunnPAC(cur, prevPACURL)
}

// isSameTunnPAC reports whether a and b point to the same PAC endpoint
// (scheme, host:port, and path), ignoring query parameters such as ?v=N.
func isSameTunnPAC(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	if ua.Scheme == "" || ua.Host == "" || ub.Scheme == "" || ub.Host == "" {
		return false
	}
	if ua.User != nil || ub.User != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Host, ub.Host) &&
		ua.Path == ub.Path
}
