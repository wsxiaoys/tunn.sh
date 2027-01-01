package sysproxy

import (
	"fmt"
	"path/filepath"
	"strings"
)

// gnomeProxySchema is the GSettings schema GNOME-family desktops (and GTK and
// Chromium apps) read for the system proxy.
const gnomeProxySchema = "org.gnome.system.proxy"

// kdeProxyGroup is the kioslaverc group KDE stores proxy settings in.
const kdeProxyGroup = "Proxy Settings"

// gnomeDesktops are the XDG_CURRENT_DESKTOP values that read the GNOME proxy
// settings. The value may be a colon-separated list (e.g. "ubuntu:GNOME"), so
// each component is compared.
var gnomeDesktops = map[string]bool{
	"gnome": true, "ubuntu": true, "cinnamon": true, "mate": true,
	"xfce": true, "pantheon": true, "budgie": true, "unity": true,
}

// applyPacLinux dispatches on XDG_CURRENT_DESKTOP. getenv and lookPath are
// injected so the whole backend is testable without a real desktop session.
func applyPacLinux(r Runner, pacURL, statePath string, getenv func(string) string, lookPath func(string) (string, error)) (ApplyResult, error) {
	desktop := getenv("XDG_CURRENT_DESKTOP")
	switch {
	case strings.Contains(strings.ToLower(desktop), "kde"):
		return applyPacKDE(r, pacURL, statePath, getenv, lookPath)
	case desktopIsGNOME(desktop):
		return applyPacGNOME(r, pacURL, statePath)
	default:
		return ApplyResult{
			Unsupported:       true,
			UnsupportedReason: fmt.Sprintf("no system PAC backend for XDG_CURRENT_DESKTOP=%q", desktop),
		}, nil
	}
}

// applyPacGNOME sets the GNOME proxy mode to auto with pacURL, unless another
// mode or a different URL is already configured.
func applyPacGNOME(r Runner, pacURL, statePath string) (ApplyResult, error) {
	mode, err := gsettingsGet(r, "mode")
	if err != nil {
		return ApplyResult{}, err
	}
	url, err := gsettingsGet(r, "autoconfig-url")
	if err != nil {
		return ApplyResult{}, err
	}
	prevPACURL := ""
	if prev, ok := loadPrevState(statePath); ok && (prev.Backend == "" || prev.Backend == "gnome") {
		prevPACURL = prev.PACURL
	}
	if mode != "none" && !(mode == "auto" && isOwnedTunnPAC(url, pacURL, prevPACURL)) {
		return ApplyResult{Conflicts: []Conflict{{
			Target: gnomeProxySchema,
			Kind:   modeKind(mode),
			Detail: fmt.Sprintf("system proxy mode is %q (autoconfig-url %q)", mode, url),
		}}}, nil
	}
	if err := gsettingsSet(r, "mode", "auto"); err != nil {
		return ApplyResult{}, err
	}
	if err := gsettingsSet(r, "autoconfig-url", pacURL); err != nil {
		return ApplyResult{}, err
	}
	if err := saveState(statePath, State{PACURL: pacURL, Modified: []string{gnomeProxySchema}, Backend: "gnome"}); err != nil {
		if mode == "auto" {
			_ = gsettingsSet(r, "mode", "auto")
			_ = gsettingsSet(r, "autoconfig-url", url)
		} else {
			_ = gsettingsSet(r, "mode", "none")
			_ = gsettingsSet(r, "autoconfig-url", url)
		}
		return ApplyResult{}, err
	}
	return ApplyResult{Applied: []string{gnomeProxySchema}}, nil
}

// restorePacGNOME resets mode to none only while the URL is still ours.
func restorePacGNOME(r Runner, st State, statePath string) (restored, skipped []string, err error) {
	mode, err := gsettingsGet(r, "mode")
	if err != nil {
		return nil, nil, err
	}
	url, err := gsettingsGet(r, "autoconfig-url")
	if err != nil {
		return nil, nil, err
	}
	if mode == "auto" && isSameTunnPAC(url, st.PACURL) {
		if err := gsettingsSet(r, "mode", "none"); err != nil {
			return nil, nil, err
		}
		if err := gsettingsSet(r, "autoconfig-url", ""); err != nil {
			return nil, nil, err
		}
		restored = append(restored, gnomeProxySchema)
	} else {
		skipped = append(skipped, gnomeProxySchema)
	}
	if err := removeState(statePath); err != nil {
		return restored, skipped, err
	}
	return restored, skipped, nil
}

// applyPacKDE writes the Plasma 5/6 `kioslaverc` PAC settings (ProxyType=2 +
// the config script) and, when present, mirrors them into gsettings so GTK and
// Chromium apps pick up the same proxy.
func applyPacKDE(r Runner, pacURL, statePath string, getenv func(string) string, lookPath func(string) (string, error)) (ApplyResult, error) {
	version := kdeVersion(getenv)
	cfg := kioslavercPath(getenv)
	ptype, err := kdeGet(r, "kreadconfig"+version, cfg, "ProxyType")
	if err != nil {
		return ApplyResult{}, err
	}
	script, err := kdeGet(r, "kreadconfig"+version, cfg, "Proxy Config Script")
	if err != nil {
		return ApplyResult{}, err
	}
	prevPACURL := ""
	if prev, ok := loadPrevState(statePath); ok && (prev.Backend == "" || prev.Backend == "kde5" || prev.Backend == "kde6") {
		prevPACURL = prev.PACURL
	}
	switch {
	case ptype == "1":
		return ApplyResult{Conflicts: []Conflict{{
			Target: cfg,
			Kind:   "manual",
			Detail: "KDE system proxy is set to manual configuration",
		}}}, nil
	case ptype == "2" && !isOwnedTunnPAC(script, pacURL, prevPACURL):
		return ApplyResult{Conflicts: []Conflict{{
			Target: cfg,
			Kind:   "pac",
			Detail: fmt.Sprintf("KDE auto proxy already uses %s", orNone(script)),
		}}}, nil
	}
	if err := kdeSet(r, "kwriteconfig"+version, cfg, "ProxyType", "2"); err != nil {
		return ApplyResult{}, err
	}
	if err := kdeSet(r, "kwriteconfig"+version, cfg, "Proxy Config Script", pacURL); err != nil {
		return ApplyResult{}, err
	}
	hasGSettings := false
	if _, err := lookPath("gsettings"); err == nil {
		hasGSettings = true
		if err := gsettingsSet(r, "mode", "auto"); err != nil {
			return ApplyResult{}, err
		}
		if err := gsettingsSet(r, "autoconfig-url", pacURL); err != nil {
			return ApplyResult{}, err
		}
	}
	if err := saveState(statePath, State{PACURL: pacURL, Modified: []string{cfg}, Backend: "kde" + version}); err != nil {
		if ptype == "2" {
			_ = kdeSet(r, "kwriteconfig"+version, cfg, "ProxyType", "2")
			_ = kdeSet(r, "kwriteconfig"+version, cfg, "Proxy Config Script", script)
			if hasGSettings {
				_ = gsettingsSet(r, "mode", "auto")
				_ = gsettingsSet(r, "autoconfig-url", script)
			}
		} else {
			origType := ptype
			if origType == "" {
				origType = "0"
			}
			_ = kdeSet(r, "kwriteconfig"+version, cfg, "ProxyType", origType)
			_ = kdeSet(r, "kwriteconfig"+version, cfg, "Proxy Config Script", script)
			if hasGSettings {
				_ = gsettingsSet(r, "mode", "none")
				_ = gsettingsSet(r, "autoconfig-url", "")
			}
		}
		return ApplyResult{}, err
	}
	return ApplyResult{Applied: []string{cfg}}, nil
}

// restorePacKDE resets ProxyType to 0 only while the config script is still ours.
func restorePacKDE(r Runner, st State, statePath string, getenv func(string) string, lookPath func(string) (string, error)) (restored, skipped []string, err error) {
	version := strings.TrimPrefix(st.Backend, "kde")
	if version != "6" {
		version = "5"
	}
	cfg := kioslavercPath(getenv)
	ptype, err := kdeGet(r, "kreadconfig"+version, cfg, "ProxyType")
	if err != nil {
		return nil, nil, err
	}
	script, err := kdeGet(r, "kreadconfig"+version, cfg, "Proxy Config Script")
	if err != nil {
		return nil, nil, err
	}
	if ptype == "2" && isSameTunnPAC(script, st.PACURL) {
		if err := kdeSet(r, "kwriteconfig"+version, cfg, "ProxyType", "0"); err != nil {
			return nil, nil, err
		}
		if err := kdeSet(r, "kwriteconfig"+version, cfg, "Proxy Config Script", ""); err != nil {
			return nil, nil, err
		}
		if _, err := lookPath("gsettings"); err == nil {
			if err := gsettingsSet(r, "mode", "none"); err != nil {
				return nil, nil, err
			}
		}
		restored = append(restored, cfg)
	} else {
		skipped = append(skipped, cfg)
	}
	if err := removeState(statePath); err != nil {
		return restored, skipped, err
	}
	return restored, skipped, nil
}

// kdeVersion is the Plasma major version that selects the kreadconfig/kwriteconfig
// binary name.
func kdeVersion(getenv func(string) string) string {
	if getenv("KDE_SESSION_VERSION") == "6" {
		return "6"
	}
	return "5"
}

// kioslavercPath resolves the KDE proxy config file from XDG_CONFIG_HOME or
// $HOME/.config, matching KDE's own lookup.
func kioslavercPath(getenv func(string) string) string {
	dir := getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home := getenv("HOME")
		if home == "" {
			return "kioslaverc"
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "kioslaverc")
}

// kdeGet reads one kioslaverc key. kreadconfig exits non-zero for a missing
// key, which means "unset" for a fresh profile, so the error is not surfaced.
func kdeGet(r Runner, tool, cfg, key string) (string, error) {
	out, err := r.Run(tool, "--file", cfg, "--group", kdeProxyGroup, "--key", key)
	if err != nil {
		return "", nil
	}
	return strings.TrimSpace(string(out)), nil
}

// kdeSet writes one kioslaverc key.
func kdeSet(r Runner, tool, cfg, key, value string) error {
	if _, err := r.Run(tool, "--file", cfg, "--group", kdeProxyGroup, "--key", key, value); err != nil {
		return fmt.Errorf("%s --key %s: %w", tool, key, err)
	}
	return nil
}

// gsettingsGet reads a schema key and normalises the GVariant string quoting.
func gsettingsGet(r Runner, key string) (string, error) {
	out, err := r.Run("gsettings", "get", gnomeProxySchema, key)
	if err != nil {
		return "", fmt.Errorf("gsettings get %s %s: %w", gnomeProxySchema, key, err)
	}
	return unquoteGVariant(string(out)), nil
}

// gsettingsSet writes a schema key, quoting the value as a GVariant string.
func gsettingsSet(r Runner, key, value string) error {
	if _, err := r.Run("gsettings", "set", gnomeProxySchema, key, quoteGVariant(value)); err != nil {
		return fmt.Errorf("gsettings set %s %s: %w", gnomeProxySchema, key, err)
	}
	return nil
}

// quoteGVariant renders a string as the GVariant literal `gsettings` expects.
func quoteGVariant(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `\'`) + "'"
}

// unquoteGVariant strips the surrounding quotes `gsettings get` prints.
func unquoteGVariant(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], `\'`, "'")
	}
	return s
}

// desktopIsGNOME reports whether any component of XDG_CURRENT_DESKTOP is a
// GNOME-family desktop.
func desktopIsGNOME(desktop string) bool {
	for _, part := range strings.Split(strings.ToLower(desktop), ":") {
		if gnomeDesktops[strings.TrimSpace(part)] {
			return true
		}
	}
	return false
}

// modeKind maps a GNOME proxy mode to the Conflict kind shown to the user.
func modeKind(mode string) string {
	switch mode {
	case "manual":
		return "manual"
	case "auto":
		return "pac"
	default:
		return "other"
	}
}

// orNone makes an empty value visible in a conflict detail.
func orNone(s string) string {
	if s == "" {
		return "(empty)"
	}
	return s
}
