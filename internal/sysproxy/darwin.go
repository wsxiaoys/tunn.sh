package sysproxy

import (
	"fmt"
	"strings"
)

// networksetupPath is the absolute path to the macOS network setup tool; it is
// not on PATH for non-interactive shells.
const networksetupPath = "/usr/sbin/networksetup"

// darwinManualSlots are the manual proxy slots inspected before touching a
// service. A service is modified only when every slot is free or already ours.
var darwinManualSlots = []struct {
	kind   string
	flag   string
	detail string
}{
	{"http", "-getwebproxy", "HTTP"},
	{"https", "-getsecurewebproxy", "HTTPS"},
	{"socks", "-getsocksfirewallproxy", "SOCKS"},
}

// applyPacDarwin installs pacURL into the AutoProxy slot of every enabled
// network service that is not already carrying someone else's proxy or PAC.
func applyPacDarwin(r Runner, pacURL, statePath string) (ApplyResult, error) {
	services, err := listServicesDarwin(r)
	if err != nil {
		return ApplyResult{}, err
	}
	prevPACURL := ""
	if prev, ok := loadPrevState(statePath); ok && (prev.Backend == "" || prev.Backend == "darwin") {
		prevPACURL = prev.PACURL
	}
	type darwinPrev struct {
		svc     string
		enabled bool
		url     string
	}
	var res ApplyResult
	var modified []string
	var applied []darwinPrev
	rollback := func() {
		for _, prev := range applied {
			if prev.enabled && prev.url != "" {
				_, _ = r.Run(networksetupPath, "-setautoproxyurl", prev.svc, prev.url)
				_, _ = r.Run(networksetupPath, "-setautoproxystate", prev.svc, "on")
			} else {
				_, _ = r.Run(networksetupPath, "-setautoproxystate", prev.svc, "off")
			}
		}
	}
	for _, svc := range services {
		confs, prevEnabled, prevURL, err := serviceConflictsDarwin(r, svc, pacURL, prevPACURL)
		if err != nil {
			return res, err
		}
		if len(confs) > 0 {
			res.Conflicts = append(res.Conflicts, confs...)
			continue
		}
		if _, err := r.Run(networksetupPath, "-setautoproxyurl", svc, pacURL); err != nil {
			return res, fmt.Errorf("networksetup -setautoproxyurl %q: %w", svc, err)
		}
		if _, err := r.Run(networksetupPath, "-setautoproxystate", svc, "on"); err != nil {
			return res, fmt.Errorf("networksetup -setautoproxystate %q: %w", svc, err)
		}
		applied = append(applied, darwinPrev{svc: svc, enabled: prevEnabled, url: prevURL})
		modified = append(modified, svc)
		res.Applied = append(res.Applied, svc)
	}
	if err := saveState(statePath, State{PACURL: pacURL, Modified: modified, Backend: "darwin"}); err != nil {
		rollback()
		res.Applied = nil
		return res, err
	}
	return res, nil
}

// restorePacDarwin disables AutoProxy on the services tunn recorded, but only
// where the URL is still ours — a slot another tool repointed or a service that
// no longer exists (e.g. an unplugged USB Ethernet adapter) is skipped.
func restorePacDarwin(r Runner, st State, statePath string) (restored, skipped []string, err error) {
	var known map[string]bool
	if allSvcs, lerr := listAllServicesDarwin(r); lerr == nil {
		known = make(map[string]bool, len(allSvcs))
		for _, s := range allSvcs {
			known[s] = true
		}
	}
	for _, svc := range st.Modified {
		if known != nil && !known[svc] {
			skipped = append(skipped, svc)
			continue
		}
		out, err := r.Run(networksetupPath, "-getautoproxyurl", svc)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "not a recognized network service") {
				skipped = append(skipped, svc)
				continue
			}
			return restored, skipped, fmt.Errorf("networksetup -getautoproxyurl %q: %w", svc, err)
		}
		if enabled, curURL := parseAutoProxy(out); !enabled || !isSameTunnPAC(curURL, st.PACURL) {
			skipped = append(skipped, svc)
			continue
		}
		// Only disable AutoProxy state; macOS networksetup rejects an empty URL
		// (`-setautoproxyurl <svc> ""`) with exit status 4.
		if _, err := r.Run(networksetupPath, "-setautoproxystate", svc, "off"); err != nil {
			return restored, skipped, fmt.Errorf("networksetup -setautoproxystate %q off: %w", svc, err)
		}
		restored = append(restored, svc)
	}
	if err := removeState(statePath); err != nil {
		return restored, skipped, err
	}
	return restored, skipped, nil
}

// serviceConflictsDarwin returns the occupied slots of one service and its
// prior AutoProxy state, without changing anything. An empty conflict slice
// means the service is safe to modify.
func serviceConflictsDarwin(r Runner, svc, pacURL, prevPACURL string) ([]Conflict, bool, string, error) {
	var confs []Conflict
	for _, slot := range darwinManualSlots {
		out, err := r.Run(networksetupPath, slot.flag, svc)
		if err != nil {
			return nil, false, "", fmt.Errorf("networksetup %s %q: %w", slot.flag, svc, err)
		}
		if !parseEnabled(out) {
			continue
		}
		host, port := parseHostPort(out)
		confs = append(confs, Conflict{
			Target: svc,
			Kind:   slot.kind,
			Detail: fmt.Sprintf("%s proxy already enabled (%s:%s)", slot.detail, host, port),
		})
	}
	out, err := r.Run(networksetupPath, "-getautoproxyurl", svc)
	if err != nil {
		return nil, false, "", fmt.Errorf("networksetup -getautoproxyurl %q: %w", svc, err)
	}
	enabled, curURL := parseAutoProxy(out)
	if enabled && !isOwnedTunnPAC(curURL, pacURL, prevPACURL) {
		confs = append(confs, Conflict{
			Target: svc,
			Kind:   "pac",
			Detail: fmt.Sprintf("auto proxy already enabled for %s", orNone(curURL)),
		})
	}
	return confs, enabled, curURL, nil
}

// listServicesDarwin returns the enabled network services. The first line of
// `-listallnetworkservices` is a note, and a leading `*` marks a disabled
// service; both are skipped.
func listServicesDarwin(r Runner) ([]string, error) {
	out, err := r.Run(networksetupPath, "-listallnetworkservices")
	if err != nil {
		return nil, fmt.Errorf("networksetup -listallnetworkservices: %w", err)
	}
	var svcs []string
	for i, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		line = strings.TrimSpace(line)
		if i == 0 || line == "" || strings.HasPrefix(line, "*") {
			continue
		}
		svcs = append(svcs, line)
	}
	return svcs, nil
}

// listAllServicesDarwin returns every network service known to macOS
// (including disabled `*`-prefixed services, with the `*` stripped).
func listAllServicesDarwin(r Runner) ([]string, error) {
	out, err := r.Run(networksetupPath, "-listallnetworkservices")
	if err != nil {
		return nil, fmt.Errorf("networksetup -listallnetworkservices: %w", err)
	}
	var svcs []string
	for i, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		line = strings.TrimSpace(line)
		if i == 0 || line == "" {
			continue
		}
		svcs = append(svcs, strings.TrimPrefix(line, "*"))
	}
	return svcs, nil
}

// parseEnabled reads the "Enabled:" line of a networksetup proxy dump.
func parseEnabled(out []byte) bool {
	v, _ := fieldValue(out, "Enabled:")
	return strings.EqualFold(v, "Yes")
}

// parseHostPort reads the "Server:" and "Port:" lines used in conflict details.
func parseHostPort(out []byte) (host, port string) {
	host, _ = fieldValue(out, "Server:")
	port, _ = fieldValue(out, "Port:")
	return host, port
}

// parseAutoProxy reads `-getautoproxyurl` output. An unset URL is reported by
// networksetup as "(null)" and normalised to "".
func parseAutoProxy(out []byte) (enabled bool, url string) {
	if v, ok := fieldValue(out, "URL:"); ok && v != "(null)" {
		url = v
	}
	en, _ := fieldValue(out, "Enabled:")
	enabled = strings.EqualFold(en, "Yes")
	return enabled, url
}

// fieldValue returns the value of the first "Prefix: value" line.
func fieldValue(out []byte, prefix string) (string, bool) {
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}
