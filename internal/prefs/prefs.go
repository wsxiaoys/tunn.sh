// Package prefs stores the user's explicit opt-in/opt-out choices for what
// tunn.sh manages on this machine (<DataDir>/prefs.json): the managed
// ~/.ssh/config block, the coding agent skill, and client auto-updates.
package prefs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// FileName is the preferences file stored inside DataDir.
const FileName = "prefs.json"

// Prefs records what tunn.sh is allowed to manage on this machine and
// persistent connection preferences.
type Prefs struct {
	SSHConfig  bool `json:"ssh_config"`
	Skill      bool `json:"skill"`
	AutoUpdate bool `json:"auto_update"`
	SSH443     bool `json:"ssh_443,omitempty"`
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
