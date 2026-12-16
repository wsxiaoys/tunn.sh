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

	"tunn.sh/internal/httprewrite"
)

// FileName is the preferences file stored inside DataDir.
const FileName = "prefs.json"

// RewriteWildcard is the map key in WebPrefs.Rewrite representing the global
// default for all HTTP <node>.tunn:<port> origins without an explicit override.
const RewriteWildcard = "*"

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

// DefaultExitPort is the default loopback port for the local Mixed exit proxy.
const DefaultExitPort = 22880

// Prefs records what tunn.sh is allowed to manage on this machine and
// persistent connection preferences.
type Prefs struct {
	SSHConfig  bool     `json:"ssh_config"`
	Skill      bool     `json:"skill"`
	AutoUpdate bool     `json:"auto_update"`
	SSH443     bool     `json:"ssh_443,omitempty"`
	ExitPort   int      `json:"exit_port,omitempty"`
	Web        WebPrefs `json:"web,omitzero"`
}

// EffectiveExitPort returns p.ExitPort when configured (> 0), or DefaultExitPort (22880).
func (p Prefs) EffectiveExitPort() int {
	if p.ExitPort <= 0 {
		return DefaultExitPort
	}
	return p.ExitPort
}

// Default returns the default preferences (setup items enabled, SSH443 false).
func Default() Prefs {
	return Prefs{
		SSHConfig:  true,
		Skill:      true,
		AutoUpdate: true,
	}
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
	f, err := os.CreateTemp(dataDir, FileName+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, Path(dataDir)); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("prefs: rename: %w", err)
	}
	return nil
}
