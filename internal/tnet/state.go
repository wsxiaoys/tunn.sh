package tnet

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

// StateStore persists a Client's paired identity and room metadata across
// restarts.
//
// Implementations must return an error matching os.ErrNotExist from Load when
// no state has been saved yet, and Delete must treat a missing state as a
// no-op (returning nil).
type StateStore interface {
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, data []byte) error
	Delete(ctx context.Context) error
}

const stateFileName = "state.json"

type persistedState struct {
	PrivateKeyPEM string `json:"private_key_pem,omitempty"`
	Relay         string `json:"relay,omitempty"`
	Room          string `json:"room,omitempty"`
	DeviceName    string `json:"device_name,omitempty"`
	HostKeyPin    string `json:"host_key_pin,omitempty"`
}

// dirStore is the default file-backed StateStore used when Config.Dir is set
// and Config.Store is nil.
type dirStore struct {
	dir string
}

func (s *dirStore) path() string {
	return filepath.Join(s.dir, stateFileName)
}

func (s *dirStore) Load(ctx context.Context) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return os.ReadFile(s.path())
}

func (s *dirStore) Save(ctx context.Context, data []byte) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	f, err := os.CreateTemp(s.dir, "state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpName := f.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if err := os.Rename(tmpName, s.path()); err != nil {
		return fmt.Errorf("rename state file: %w", err)
	}
	removeTmp = false
	return nil
}

func (s *dirStore) Delete(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	err := os.Remove(s.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func marshalPersistedState(st persistedState) ([]byte, error) {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("tnet: marshal state: %w", err)
	}
	return append(data, '\n'), nil
}

func unmarshalPersistedState(data []byte) (persistedState, error) {
	var st persistedState
	if err := json.Unmarshal(data, &st); err != nil {
		return persistedState{}, fmt.Errorf("tnet: parse state: %w", err)
	}
	return st, nil
}

func encodeEd25519PrivateKeyPEM(priv ed25519.PrivateKey) (string, error) {
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return "", fmt.Errorf("tnet: marshal private key: %w", err)
	}
	return string(pem.EncodeToMemory(block)), nil
}

func parsePrivateKeyPEM(raw string) (ssh.Signer, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("tnet: state missing private_key_pem")
	}
	signer, err := ssh.ParsePrivateKey([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("tnet: parse private key: %w", err)
	}
	if err := validateSigner(signer); err != nil {
		return nil, err
	}
	return signer, nil
}

func validateSigner(signer ssh.Signer) error {
	pub := signer.PublicKey()
	if pub == nil {
		return fmt.Errorf("tnet: signer public key must be %s or %s, got <nil>", ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256)
	}
	switch pub.Type() {
	case ssh.KeyAlgoED25519:
		if cpk, ok := pub.(ssh.CryptoPublicKey); ok {
			if edPub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey); !ok || len(edPub) != ed25519.PublicKeySize {
				return fmt.Errorf("tnet: invalid %s signer public key", ssh.KeyAlgoED25519)
			}
		}
		return nil
	case ssh.KeyAlgoECDSA256:
		if cpk, ok := pub.(ssh.CryptoPublicKey); ok {
			ecPub, ok := cpk.CryptoPublicKey().(*ecdsa.PublicKey)
			if !ok || ecPub == nil || ecPub.Curve != elliptic.P256() {
				return fmt.Errorf("tnet: signer public key %s must use P-256 curve", ssh.KeyAlgoECDSA256)
			}
			if _, err := ecPub.ECDH(); err != nil {
				return fmt.Errorf("tnet: invalid P-256 signer public key: %w", err)
			}
		}
		return nil
	default:
		return fmt.Errorf("tnet: signer public key must be %s or %s, got %s", ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, pub.Type())
	}
}

func parseHostKeyPin(raw string) (cb ssh.HostKeyCallback, fp string, line string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", "", nil
	}
	pinPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(trimmed))
	if err != nil {
		return nil, "", "", fmt.Errorf("tnet: invalid host key pin: %w", err)
	}
	return ssh.FixedHostKey(pinPub),
		ssh.FingerprintSHA256(pinPub),
		strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pinPub))),
		nil
}
