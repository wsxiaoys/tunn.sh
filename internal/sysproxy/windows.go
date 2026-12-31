package sysproxy

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// winInternetSettingsKey is the per-user WinInet registry key that Windows
	// browsers (Edge, Chrome, etc.) and system HTTP stacks read for proxy
	// configuration.
	winInternetSettingsKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`

	// winProxyTarget is the human-readable target name recorded in ApplyResult,
	// Conflict, and State.
	winProxyTarget = "Internet Settings"
)

// winNotifyInternetSettings notifies WinInet that Internet Settings changed so
// running browsers pick up the new or cleared AutoConfigURL immediately. It is
// a var so tests can assert notification without calling into wininet.dll.
var winNotifyInternetSettings = notifyWinInet

// applyPacWindows installs pacURL into HKCU\...\Internet Settings\AutoConfigURL
// unless a manual proxy or a different PAC URL is already configured.
func applyPacWindows(r Runner, pacURL, statePath string) (ApplyResult, error) {
	out, err := r.Run("reg", "query", winInternetSettingsKey)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("reg query %q: %w", winInternetSettingsKey, err)
	}
	vals := parseRegQuery(out)

	prevPACURL := ""
	if prev, ok := loadPrevState(statePath); ok && (prev.Backend == "" || prev.Backend == "windows") {
		prevPACURL = prev.PACURL
	}

	var confs []Conflict
	if v, err := strconv.ParseUint(vals["proxyenable"], 0, 64); err == nil && v != 0 {
		detail := "manual proxy already enabled"
		if srv := vals["proxyserver"]; srv != "" {
			detail = fmt.Sprintf("manual proxy already enabled (%s)", srv)
		}
		confs = append(confs, Conflict{
			Target: winProxyTarget,
			Kind:   "manual",
			Detail: detail,
		})
	}
	cur := vals["autoconfigurl"]
	if cur != "" && !isOwnedTunnPAC(cur, pacURL, prevPACURL) {
		confs = append(confs, Conflict{
			Target: winProxyTarget,
			Kind:   "pac",
			Detail: fmt.Sprintf("auto proxy already enabled for %s", cur),
		})
	}
	if len(confs) > 0 {
		return ApplyResult{Conflicts: confs}, nil
	}

	if _, err := r.Run("reg", "add", winInternetSettingsKey, "/v", "AutoConfigURL", "/t", "REG_SZ", "/d", pacURL, "/f"); err != nil {
		return ApplyResult{}, fmt.Errorf("reg add AutoConfigURL: %w", err)
	}
	winNotifyInternetSettings()

	if err := saveState(statePath, State{
		PACURL:   pacURL,
		Modified: []string{winProxyTarget},
		Backend:  "windows",
	}); err != nil {
		// Roll back AutoConfigURL so a failed state write never strands the OS
		// proxy: restore the prior tunn-owned URL on port-change/re-apply, or
		// delete AutoConfigURL if tunn freshly created it.
		if cur != "" {
			_, _ = r.Run("reg", "add", winInternetSettingsKey, "/v", "AutoConfigURL", "/t", "REG_SZ", "/d", cur, "/f")
		} else {
			_, _ = r.Run("reg", "delete", winInternetSettingsKey, "/v", "AutoConfigURL", "/f")
		}
		winNotifyInternetSettings()
		return ApplyResult{}, err
	}
	return ApplyResult{Applied: []string{winProxyTarget}}, nil
}

// restorePacWindows deletes AutoConfigURL only if it still points at st.PACURL;
// if another tool changed or removed it, it is left untouched and reported in
// skipped.
func restorePacWindows(r Runner, st State, statePath string) (restored, skipped []string, err error) {
	out, err := r.Run("reg", "query", winInternetSettingsKey)
	if err != nil {
		return nil, nil, fmt.Errorf("reg query %q: %w", winInternetSettingsKey, err)
	}
	vals := parseRegQuery(out)

	if st.PACURL != "" && isSameTunnPAC(vals["autoconfigurl"], st.PACURL) {
		if _, err := r.Run("reg", "delete", winInternetSettingsKey, "/v", "AutoConfigURL", "/f"); err != nil {
			return nil, nil, fmt.Errorf("reg delete AutoConfigURL: %w", err)
		}
		winNotifyInternetSettings()
		restored = append(restored, winProxyTarget)
	} else {
		skipped = append(skipped, winProxyTarget)
	}

	if err := removeState(statePath); err != nil {
		return restored, skipped, err
	}
	return restored, skipped, nil
}

// parseRegQuery parses `reg query <key>` output into a map of lowercased value
// name -> string data. It handles both CRLF and LF line endings, value names
// containing spaces, and value data containing spaces.
func parseRegQuery(out []byte) map[string]string {
	vals := make(map[string]string)
	for _, raw := range strings.Split(string(out), "\n") {
		line := strings.TrimRight(raw, "\r")
		if name, data, ok := parseRegLine(line); ok {
			vals[strings.ToLower(name)] = data
		}
	}
	return vals
}

// parseRegLine extracts (name, data) from a single `reg query` value line of
// the form `    <Name>    REG_<TYPE>    <Data>`.
func parseRegLine(line string) (name, data string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "HKEY_") || strings.HasPrefix(trimmed, "HKCU\\") {
		return "", "", false
	}
	i := 0
	for i < len(trimmed) {
		start := i
		for i < len(trimmed) && trimmed[i] != ' ' && trimmed[i] != '\t' {
			i++
		}
		tok := trimmed[start:i]
		if start > 0 && isRegType(tok) {
			name = strings.TrimSpace(trimmed[:start])
			data = strings.TrimSpace(trimmed[i:])
			if name != "" {
				return name, data, true
			}
		}
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
			i++
		}
	}
	return "", "", false
}

func isRegType(tok string) bool {
	if !strings.HasPrefix(tok, "REG_") || len(tok) <= 4 {
		return false
	}
	for i := 4; i < len(tok); i++ {
		c := tok[i]
		if !((c >= 'A' && c <= 'Z') || c == '_') {
			return false
		}
	}
	return true
}
