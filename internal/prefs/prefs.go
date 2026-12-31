// Package prefs stores the user's explicit opt-in/opt-out choices for what
// tunn.sh manages on this machine (<DataDir>/prefs.json): the managed
// ~/.ssh/config block, the coding agent skill, client auto-updates, and
// persistent subsystem settings (Node, Device, Web, Expose).
package prefs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

// FileName is the preferences file stored inside DataDir.
const FileName = "prefs.json"

// LockFileName is the advisory lock file used by Update to serialize
// read-modify-write operations on prefs.json across goroutines and processes.
const LockFileName = "prefs.lock"

// DefaultRelay is the default relay address when Prefs.Relay is empty.
const DefaultRelay = "tunn.sh"

// DefaultPanelPort is the default local web panel port when Prefs.PanelPort is
// unset or out of range.
const DefaultPanelPort = 22879

// RewriteWildcard is the map key in WebPrefs.Rewrite representing the global
// default for all HTTP <node>.tunn:<port> origins without an explicit override.
const RewriteWildcard = "*"

// MaxExposeNameLen is the maximum length of an expose route name so
// "<name>-<hmac8>" fits within RFC 1035/1123's 63-character DNS label limit
// (63 - 1 hyphen - 8 suffix chars = 54).
const MaxExposeNameLen = naming.MaxDNSLabelLen - 1 - 8

// NodePrefs stores persistent local node daemon settings.
type NodePrefs struct {
	Enabled    bool   `json:"enabled,omitempty"`
	Shell      string `json:"shell,omitempty"`
	PeerRelay  bool   `json:"peer_relay"`
	MDNS       bool   `json:"mdns"`
	DirectPort int    `json:"direct_port,omitempty"`
}

// DevicePrefs stores persistent local device (proxy/PAC) settings.
type DevicePrefs struct {
	Enabled bool `json:"enabled,omitempty"`
}

// ExposeRule configures one persistent public HTTP expose tunnel (`tunn expose`).
type ExposeRule struct {
	Name         string `json:"name"`   // required validated DNS label ("web", "api", ...; 1..54 chars)
	Target       string `json:"target"` // normalized host:port, e.g. "127.0.0.1:3000"
	PreserveHost bool   `json:"preserve_host,omitempty"`
	Auth         string `json:"auth,omitempty"` // optional "user:pass"
}

// NormalizeExposeName normalizes and validates an expose route name
// (lowercase, trimmed). Route names are required and must be a valid single
// DNS label of at most MaxExposeNameLen (54) characters.
func NormalizeExposeName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("expose: route name is required (--name <name>)")
	}
	norm := strings.ToLower(trimmed)
	if len(norm) > MaxExposeNameLen || !naming.ValidDNSLabel(norm) {
		return "", fmt.Errorf("expose: invalid bind name (must be 1..%d chars of lowercase a-z, 0-9, -, no leading/trailing -): %q", MaxExposeNameLen, trimmed)
	}
	return norm, nil
}

// NormalizeExposeTarget validates and normalizes an expose target:
// bare ports ("3000" or ":3000") expand to "127.0.0.1:3000"; host:port
// targets require a non-empty host and a port in 1..65535.
func NormalizeExposeTarget(target string) (string, error) {
	if strings.ContainsAny(target, "\r\n\x00") {
		return "", fmt.Errorf("expose: invalid target %q", target)
	}
	s := strings.TrimSpace(target)
	if s == "" {
		return "", errors.New("expose: target is required (e.g. 3000 or 127.0.0.1:3000)")
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return "", fmt.Errorf("expose: invalid target %q", target)
		}
	}

	var host, portStr string
	switch {
	case strings.HasPrefix(s, ":") && strings.Count(s, ":") == 1:
		host = "127.0.0.1"
		portStr = s[1:]
	case !strings.Contains(s, ":"):
		host = "127.0.0.1"
		portStr = s
	default:
		var err error
		host, portStr, err = net.SplitHostPort(s)
		if err != nil {
			return "", fmt.Errorf("expose: invalid target %q: %w", target, err)
		}
		if host == "" {
			host = "127.0.0.1"
		}
	}

	port, err := parseStrictPort(portStr)
	if err != nil {
		return "", fmt.Errorf("expose: invalid target port in %q: %w", target, err)
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func parseStrictPort(s string) (int, error) {
	if s == "" {
		return 0, errors.New("port is empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("port %q must be a number in 1..65535", s)
		}
	}
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("port %q out of range 1..65535", s)
	}
	return p, nil
}

// ValidateExposeAuth checks that auth is either empty or in non-empty
// "user:pass" format with no control characters.
func ValidateExposeAuth(auth string) error {
	if auth == "" {
		return nil
	}
	for i := 0; i < len(auth); i++ {
		if auth[i] < 0x20 || auth[i] == 0x7f {
			return errors.New("expose: --auth must not contain control characters")
		}
	}
	user, pass, ok := strings.Cut(auth, ":")
	if !ok || user == "" || pass == "" {
		return errors.New("expose: --auth must be in non-empty user:pass format")
	}
	return nil
}

// NormalizeExposeRule validates and normalizes a single ExposeRule.
func NormalizeExposeRule(r ExposeRule) (ExposeRule, error) {
	name, err := NormalizeExposeName(r.Name)
	if err != nil {
		return ExposeRule{}, err
	}
	target, err := NormalizeExposeTarget(r.Target)
	if err != nil {
		return ExposeRule{}, err
	}
	if err := ValidateExposeAuth(r.Auth); err != nil {
		return ExposeRule{}, err
	}
	return ExposeRule{
		Name:         name,
		Target:       target,
		PreserveHost: r.PreserveHost,
		Auth:         r.Auth,
	}, nil
}

// NormalizeExposeRules validates, normalizes, and checks for duplicate route
// names across rules. Returns nil when rules is empty.
func NormalizeExposeRules(rules []ExposeRule) ([]ExposeRule, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(rules))
	out := make([]ExposeRule, 0, len(rules))
	for _, r := range rules {
		norm, err := NormalizeExposeRule(r)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm.Name]; dup {
			return nil, fmt.Errorf("expose: duplicate route name %q", norm.Name)
		}
		seen[norm.Name] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}

// sanitizeExposeRulesForLoad keeps valid, non-duplicate rules normalized and
// drops malformed hand-edited entries so Load never breaks unrelated subsystems.
func sanitizeExposeRulesForLoad(rules []ExposeRule) []ExposeRule {
	if len(rules) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rules))
	out := make([]ExposeRule, 0, len(rules))
	for _, r := range rules {
		norm, err := NormalizeExposeRule(r)
		if err != nil {
			continue
		}
		if _, dup := seen[norm.Name]; dup {
			continue
		}
		seen[norm.Name] = struct{}{}
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// UpsertExposeRule validates and normalizes rule, then replaces any existing
// entry with the same normalized Name or appends it.
func UpsertExposeRule(rules []ExposeRule, rule ExposeRule) ([]ExposeRule, ExposeRule, error) {
	norm, err := NormalizeExposeRule(rule)
	if err != nil {
		return nil, ExposeRule{}, err
	}
	out := make([]ExposeRule, 0, len(rules)+1)
	replaced := false
	for _, cur := range rules {
		curNorm, curErr := NormalizeExposeRule(cur)
		if curErr != nil {
			continue
		}
		if curNorm.Name == norm.Name {
			if !replaced {
				out = append(out, norm)
				replaced = true
			}
			continue
		}
		out = append(out, curNorm)
	}
	if !replaced {
		out = append(out, norm)
	}
	return out, norm, nil
}

// RemoveExposeRule removes any rule matching name (trimmed, lowercased) and
// reports whether a rule was removed.
func RemoveExposeRule(rules []ExposeRule, name string) ([]ExposeRule, bool) {
	target := strings.ToLower(strings.TrimSpace(name))
	if len(rules) == 0 {
		return nil, false
	}
	if target == "" {
		return rules, false
	}
	out := make([]ExposeRule, 0, len(rules))
	removed := false
	for _, r := range rules {
		if strings.ToLower(strings.TrimSpace(r.Name)) == target {
			removed = true
			continue
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, removed
	}
	return out, removed
}

// WebPrefs stores persistent browser-proxy preferences.
type WebPrefs struct {
	Enabled bool            `json:"enabled,omitempty"`
	Rewrite map[string]bool `json:"rewrite,omitempty"`
}

// Clone returns a deep copy of w so mutating Rewrite does not alias the source.
func (w WebPrefs) Clone() WebPrefs {
	out := WebPrefs{Enabled: w.Enabled}
	if len(w.Rewrite) > 0 {
		out.Rewrite = maps.Clone(w.Rewrite)
	}
	return out
}

// RewriteFor reports whether Host-header rewriting is enabled for origin and
// whether an explicit per-origin rule matched (as opposed to the "*" wildcard
// or implicit false default). Only valid <node>.tunn[:port] origins can match.
func (w WebPrefs) RewriteFor(origin string) (enabled bool, explicit bool) {
	norm := httprewrite.NormalizeOrigin(origin)
	if norm == "" {
		return false, false
	}
	if v, ok := w.Rewrite[norm]; ok {
		return v, true
	}
	if v, ok := w.Rewrite[RewriteWildcard]; ok {
		return v, false
	}
	return false, false
}

// NormalizeRewrite keeps "*" and valid normalized <node>.tunn:<port> keys,
// dropping invalid entries. Returns nil when empty.
func NormalizeRewrite(rules map[string]bool) map[string]bool {
	if len(rules) == 0 {
		return nil
	}
	out := make(map[string]bool, len(rules))
	for k, v := range rules {
		if strings.TrimSpace(k) == RewriteWildcard {
			out[RewriteWildcard] = v
			continue
		}
		if norm := httprewrite.NormalizeOrigin(k); norm != "" {
			out[norm] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Prefs records what tunn.sh is allowed to manage on this machine and
// persistent connection preferences.
type Prefs struct {
	Relay         string `json:"relay,omitempty"`
	PanelPort     int    `json:"panel_port,omitempty"`
	SSHConfig     bool   `json:"ssh_config"`
	Skill         bool   `json:"skill"`
	AutoUpdate    bool   `json:"auto_update"`
	SSH443        bool   `json:"ssh_443,omitempty"`
	GitHubStarred bool   `json:"github_starred,omitempty"`
	// DaemonManaged records that the unified daemon or its lifecycle verbs
	// (connect/disconnect/up/down/expose) have explicitly managed subsystem
	// state in this file. It lets `tunn _daemon` distinguish an explicitly
	// emptied unified config (all subsystems disabled/removed -> uninstall OS
	// service and exit 0) from legacy pre-unified installs or setup-only
	// `tunn install` writes (which keep the legacy Node backfill).
	DaemonManaged bool         `json:"daemon_managed,omitempty"`
	Web           WebPrefs     `json:"web,omitzero"`
	Node          NodePrefs    `json:"node"`
	Device        DevicePrefs  `json:"device,omitzero"`
	Expose        []ExposeRule `json:"expose,omitempty"`
}

// HasActiveSubsystems reports whether any unified-daemon subsystem (Node,
// Device, or Expose) is enabled in p.
func (p Prefs) HasActiveSubsystems() bool {
	return p.Node.Enabled || p.Device.Enabled || len(p.Expose) > 0
}

// Default returns the default preferences (setup items enabled, SSH443 false,
// node peer-relay and mDNS enabled).
func Default() Prefs {
	return Prefs{
		SSHConfig:  true,
		Skill:      true,
		AutoUpdate: true,
		Node: NodePrefs{
			PeerRelay: true,
			MDNS:      true,
		},
	}
}

// Clone returns a deep copy of p so mutating nested maps or slices does not
// alias the source.
func (p Prefs) Clone() Prefs {
	p.Web = p.Web.Clone()
	if len(p.Expose) > 0 {
		p.Expose = append([]ExposeRule(nil), p.Expose...)
	} else {
		p.Expose = nil
	}
	return p
}

// EffectiveRelay returns the trimmed Relay or DefaultRelay when unset.
func (p Prefs) EffectiveRelay() string {
	if r := strings.TrimSpace(p.Relay); r != "" {
		return r
	}
	return DefaultRelay
}

// EffectivePanelPort returns PanelPort when in 1..65534, or DefaultPanelPort
// otherwise.
func (p Prefs) EffectivePanelPort() int {
	if p.PanelPort >= 1 && p.PanelPort <= 65534 {
		return p.PanelPort
	}
	return DefaultPanelPort
}

// Path returns the path to prefs.json inside dataDir.
func Path(dataDir string) string {
	return filepath.Join(dataDir, FileName)
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// Test seams for quarantine timestamp and warning output.
var (
	warnWriter io.Writer = os.Stderr
	nowFunc              = time.Now
)

// corruptPrefsError distinguishes genuine json.Unmarshal syntax/EOF/type
// corruption from os.ReadFile I/O or Windows sharing errors so Update only
// quarantines genuinely corrupt files.
type corruptPrefsError struct {
	err error
}

func (e *corruptPrefsError) Error() string { return e.err.Error() }
func (e *corruptPrefsError) Unwrap() error { return e.err }

// Load reads <dataDir>/prefs.json (retrying transient Windows sharing locks
// and stripping any leading UTF-8 BOM). When the file does not exist (or
// dataDir is empty), it returns Default(), nil. When the file exists, it
// unmarshals onto Default() so omitted fields default to true while explicit
// false values are preserved.
func Load(dataDir string) (Prefs, error) {
	p := Default()
	if dataDir == "" {
		return p, nil
	}
	b, err := atomicfile.ReadFile(Path(dataDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
		return p, err
	}
	b = bytes.TrimPrefix(b, utf8BOM)
	if err := json.Unmarshal(b, &p); err != nil {
		return Default(), &corruptPrefsError{err: err}
	}
	p.Web.Rewrite = NormalizeRewrite(p.Web.Rewrite)
	p.Expose = sanitizeExposeRulesForLoad(p.Expose)
	return p, nil
}

// Save writes p atomically to <dataDir>/prefs.json (mode 0600 so any saved
// credentials such as expose basic-auth are never world-readable), creating
// dataDir if needed.
func Save(dataDir string, p Prefs) error {
	if dataDir == "" {
		return errors.New("prefs: empty data dir")
	}
	normExpose, err := NormalizeExposeRules(p.Expose)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	p.Web.Rewrite = NormalizeRewrite(p.Web.Rewrite)
	p.Expose = normExpose
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := atomicfile.WriteManaged(Path(dataDir), FileName+".*.tmp", b, 0o600); err != nil {
		return fmt.Errorf("prefs: write: %w", err)
	}
	return nil
}

func quarantineCorruptPrefs(dataDir string, parseErr error) {
	src := Path(dataDir)
	base := filepath.Join(dataDir, fmt.Sprintf("%s.corrupt.%d", FileName, nowFunc().Unix()))
	dst := base
	if _, err := os.Lstat(dst); err == nil {
		for i := 1; i < 100; i++ {
			cand := fmt.Sprintf("%s.%d", base, i)
			if _, err := os.Lstat(cand); os.IsNotExist(err) {
				dst = cand
				break
			}
		}
	}
	w := warnWriter
	if w == nil {
		w = io.Discard
	}
	if err := atomicfile.Rename(src, dst); err != nil {
		fmt.Fprintf(w, "tunn.sh: WARNING: %s was corrupt (%v); failed to quarantine to %s (%v) and resetting to defaults (ssh_config/skill/auto_update enabled — re-apply any opt-outs)\n",
			src, parseErr, filepath.Base(dst), err)
		return
	}
	fmt.Fprintf(w, "tunn.sh: WARNING: %s was corrupt (%v); quarantined to %s and reset to defaults (ssh_config/skill/auto_update enabled — re-apply any opt-outs)\n",
		src, parseErr, filepath.Base(dst))
}

// Update acquires an exclusive cross-process advisory lock (<dataDir>/prefs.lock),
// loads fresh prefs.json, invokes fn to mutate only the caller's owned fields,
// and atomically saves the result back to prefs.json.
//
// If prefs.json contains genuinely corrupt JSON (syntax/EOF/type error), Update
// quarantines the broken file to prefs.json.corrupt.<unix> with a warning and
// resets to Default() before applying fn so writes are never permanently
// bricked. Read/IO or Windows sharing errors are propagated without
// quarantining or overwriting prefs.json. If fn returns a non-nil error,
// prefs.json is not written and that error is returned unchanged.
func Update(dataDir string, fn func(*Prefs) error) (Prefs, error) {
	if dataDir == "" {
		return Prefs{}, errors.New("prefs: empty data dir")
	}
	if fn == nil {
		return Prefs{}, errors.New("prefs: nil update func")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return Prefs{}, err
	}
	guard, err := flock.Lock(filepath.Join(dataDir, LockFileName), 0o600)
	if err != nil {
		return Prefs{}, fmt.Errorf("prefs: lock: %w", err)
	}
	defer func() { _ = guard.Release() }()

	p, err := Load(dataDir)
	if err != nil {
		var corrupt *corruptPrefsError
		if !errors.As(err, &corrupt) {
			return Prefs{}, err
		}
		quarantineCorruptPrefs(dataDir, corrupt.err)
		p = Default()
	}
	if err := fn(&p); err != nil {
		return Prefs{}, err
	}
	normExpose, err := NormalizeExposeRules(p.Expose)
	if err != nil {
		return Prefs{}, err
	}
	p.Web.Rewrite = NormalizeRewrite(p.Web.Rewrite)
	p.Expose = normExpose
	if err := Save(dataDir, p); err != nil {
		return Prefs{}, err
	}
	return p, nil
}
