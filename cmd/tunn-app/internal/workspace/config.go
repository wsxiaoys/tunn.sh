package workspace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"tunn.sh/cmd/tunn-app/internal/muxer"
	"tunn.sh/pkg/ext"
)

// AppConfig is the JSON configuration owned by tunn-app at
// $TUNN_CONFIG/ext/app.json.
type AppConfig struct {
	Shell string `json:"shell,omitempty"`
}

// DefaultConfigPath returns the extension-owned config file path for "app".
func DefaultConfigPath() string {
	return ext.ConfigPath("app")
}

// LoadConfig reads AppConfig from path. Missing files return an empty AppConfig
// with nil error.
func LoadConfig(path string) (AppConfig, error) {
	if strings.TrimSpace(path) == "" {
		return AppConfig{}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return AppConfig{}, nil
		}
		return AppConfig{}, err
	}
	var cfg AppConfig
	if len(strings.TrimSpace(string(raw))) == 0 {
		return AppConfig{}, nil
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return AppConfig{}, err
	}
	cfg.Shell = strings.TrimSpace(cfg.Shell)
	return cfg, nil
}

// SaveConfig atomically writes AppConfig to path with 0600 permissions.
func SaveConfig(path string, cfg AppConfig) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("workspace: empty config path")
	}
	cfg.Shell = strings.TrimSpace(cfg.Shell)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".app.json.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// EffectiveShell resolves the configured muxer shell: TUNN_APP_SHELL takes
// precedence over $TUNN_CONFIG/ext/app.json so tests and explicit overrides
// work without mutating user config.
func EffectiveShell(cfgPath string) string {
	if v := strings.TrimSpace(os.Getenv("TUNN_APP_SHELL")); v != "" {
		return v
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(cfg.Shell)
}

// IsKnownMuxerShell reports whether shell invokes one of the registered
// terminal multiplexers, returning the canonical muxer name and the first
// command token (executable name) for PATH validation.
func IsKnownMuxerShell(shell string) (prog, firstWord string, known bool) {
	trimmed := strings.TrimSpace(shell)
	if trimmed == "" {
		return "", "", false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", "", false
	}
	firstWord = fields[0]
	prog = muxer.ProgramName(trimmed)
	for _, m := range muxer.All() {
		if m.Name() == prog {
			return prog, firstWord, true
		}
	}
	return "", firstWord, false
}
