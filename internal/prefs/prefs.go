// Package prefs stores the user's explicit opt-in/opt-out choices for what
// tunn.sh manages on this machine (<DataDir>/prefs.json): the managed
// ~/.ssh/config block, the coding agent skill, and client auto-updates.
package prefs

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/httprewrite"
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
	Relay      string      `json:"relay,omitempty"`
	PanelPort  int         `json:"panel_port,omitempty"`
	SSHConfig  bool        `json:"ssh_config"`
	Skill      bool        `json:"skill"`
	AutoUpdate bool        `json:"auto_update"`
	SSH443     bool        `json:"ssh_443,omitempty"`
	Web        WebPrefs    `json:"web,omitzero"`
	Node       NodePrefs   `json:"node"`
	Device     DevicePrefs `json:"device,omitzero"`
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

// Clone returns a deep copy of p so mutating nested maps does not alias the
// source.
func (p Prefs) Clone() Prefs {
	p.Web = p.Web.Clone()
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

// Load reads <dataDir>/prefs.json. When the file does not exist (or dataDir is
// empty), it returns Default(), nil. When the file exists, it unmarshals onto
// Default() so omitted fields default to true while explicit false values are
// preserved.
func Load(dataDir string) (Prefs, error) {
	p := Default()
	if dataDir == "" {
		return p, nil
	}
	b, err := os.ReadFile(Path(dataDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return Default(), err
	}
	p.Web.Rewrite = NormalizeRewrite(p.Web.Rewrite)
	return p, nil
}

// Save writes p atomically to <dataDir>/prefs.json (mode 0644), creating
// dataDir if needed.
func Save(dataDir string, p Prefs) error {
	if dataDir == "" {
		return errors.New("prefs: empty data dir")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	p.Web.Rewrite = NormalizeRewrite(p.Web.Rewrite)
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := atomicfile.Write(Path(dataDir), FileName+".*.tmp", b, 0o644); err != nil {
		return fmt.Errorf("prefs: write: %w", err)
	}
	return nil
}

// Update acquires an exclusive cross-process advisory lock (<dataDir>/prefs.lock),
// loads fresh prefs.json, invokes fn to mutate only the caller's owned fields,
// and atomically saves the result back to prefs.json. If fn returns a non-nil
// error, prefs.json is not written and that error is returned unchanged.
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
	guard, err := flock.Lock(filepath.Join(dataDir, LockFileName), 0o644)
	if err != nil {
		return Prefs{}, fmt.Errorf("prefs: lock: %w", err)
	}
	defer func() { _ = guard.Release() }()

	p, err := Load(dataDir)
	if err != nil {
		return Prefs{}, err
	}
	if err := fn(&p); err != nil {
		return Prefs{}, err
	}
	p.Web.Rewrite = NormalizeRewrite(p.Web.Rewrite)
	if err := Save(dataDir, p); err != nil {
		return Prefs{}, err
	}
	return p, nil
}
