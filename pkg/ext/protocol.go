// Package ext implements the public host-to-extension protocol SDK for tunn.sh.
//
// Extensions connect to the local daemon Unix socket ($TUNN_STATE/daemon.sock),
// register via POST /v1/ext (either upgrading to a yamux server for reverse-
// proxied /ext/<name>/* APIs, /_shell, and /_events, or holding a plain HTTP
// SSE connection for liveness and metadata), and call core uplink endpoints
// (/v1/presence/{key}, /v1/push).
//
// This package intentionally has zero tunn.sh/internal/* dependencies.
package ext

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// ProtocolVersion is the current POST /v1/ext registration protocol version.
	ProtocolVersion = 1

	// MaxRegisterBodyBytes bounds the POST /v1/ext JSON request body.
	MaxRegisterBodyBytes = 8 * 1024

	// MaxMetaBytes bounds the compacted JSON size of RegisterRequest.Meta.
	MaxMetaBytes = 4 * 1024

	// TransportYamux indicates an extension registered with Upgrade: yamux.
	TransportYamux = "yamux"

	// TransportHTTP indicates an extension registered via a held HTTP/SSE connection.
	TransportHTTP = "http"

	// CodeExtUnavailable is returned in 503 responses when /ext/<name>/* targets
	// an unregistered or non-yamux extension.
	CodeExtUnavailable = "ext_unavailable"
)

// RegisterRequest is the JSON body sent by an extension on POST /v1/ext.
type RegisterRequest struct {
	Name     string          `json:"name"`
	Protocol int             `json:"protocol"`
	Meta     json.RawMessage `json:"meta,omitempty"`
}

// StatusEntry describes one currently registered extension in GET /v1/status.
type StatusEntry struct {
	Transport string          `json:"transport,omitempty"`
	Meta      json.RawMessage `json:"meta,omitempty"`
}

// Clone returns a deep copy of StatusEntry.
func (e StatusEntry) Clone() StatusEntry {
	out := StatusEntry{Transport: e.Transport}
	if len(e.Meta) > 0 {
		out.Meta = append(json.RawMessage(nil), e.Meta...)
	}
	return out
}

// ValidName reports whether name matches ^[a-z0-9][a-z0-9-]{0,31}$.
func ValidName(name string) bool {
	if len(name) == 0 || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return false
			}
		} else {
			if !isLower && !isDigit && c != '-' {
				return false
			}
		}
	}
	return true
}

// ValidateMeta validates and compacts an optional extension metadata JSON object.
// Empty or JSON null input returns (nil, nil). Non-object JSON or compacted
// payloads exceeding MaxMetaBytes return an error.
func ValidateMeta(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("ext: meta must be a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("ext: invalid meta JSON: %w", err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, fmt.Errorf("ext: compact meta JSON: %w", err)
	}
	if compact.Len() > MaxMetaBytes {
		return nil, fmt.Errorf("ext: meta exceeds %d bytes", MaxMetaBytes)
	}
	return json.RawMessage(append([]byte(nil), compact.Bytes()...)), nil
}

// DefaultSocketPath resolves the local tunn daemon Unix socket path:
// TUNN_DAEMON_SOCK -> $TUNN_STATE/daemon.sock -> $XDG_STATE_HOME/tunn.sh/daemon.sock
// -> ~/.local/state/tunn.sh/daemon.sock.
func DefaultSocketPath() string {
	if s := strings.TrimSpace(os.Getenv("TUNN_DAEMON_SOCK")); s != "" {
		return s
	}
	if d := strings.TrimSpace(os.Getenv("TUNN_STATE")); d != "" {
		return filepath.Join(d, "daemon.sock")
	}
	if d := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); d != "" {
		return filepath.Join(d, "tunn.sh", "daemon.sock")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".tunn.sh-state", "daemon.sock")
	}
	return filepath.Join(home, ".local", "state", "tunn.sh", "daemon.sock")
}

// ConfigPath returns the extension-owned JSON config file path for name:
// $TUNN_CONFIG/ext/<name>.json -> $XDG_CONFIG_HOME/tunn.sh/ext/<name>.json
// -> ~/.config/tunn.sh/ext/<name>.json.
// Returns "" if name is invalid or no config directory can be resolved.
func ConfigPath(name string) string {
	if !ValidName(name) {
		return ""
	}
	if d := strings.TrimSpace(os.Getenv("TUNN_CONFIG")); d != "" {
		return filepath.Join(d, "ext", name+".json")
	}
	if d := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); d != "" {
		return filepath.Join(d, "tunn.sh", "ext", name+".json")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "tunn.sh", "ext", name+".json")
}
