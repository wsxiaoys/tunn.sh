package ssh443

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// syntheticSKSigner implements ssh.Signer for FIDO2 sk-ssh-ed25519@openssh.com
// and sk-ecdsa-sha2-nistp256@openssh.com keys, producing real OpenSSH
// PROTOCOL.u2f signatures with configurable FIDO2 flags (0x01 = User Presence)
// and counter in ssh.Signature.Rest.
type syntheticSKSigner struct {
	pub     ssh.PublicKey
	edPriv  ed25519.PrivateKey
	ecPriv  *ecdsa.PrivateKey
	app     string
	flags   byte
	counter uint32
}

func newSyntheticSKEd25519Signer(t *testing.T, flags byte, counter uint32) *syntheticSKSigner {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const app = "ssh:"
	wire := ssh.Marshal(struct {
		Name        string
		KeyBytes    []byte
		Application string
	}{
		Name:        ssh.KeyAlgoSKED25519,
		KeyBytes:    []byte(pub),
		Application: app,
	})
	sshPub, err := ssh.ParsePublicKey(wire)
	if err != nil {
		t.Fatalf("ParsePublicKey(sk-ed25519): %v", err)
	}
	return &syntheticSKSigner{
		pub:     sshPub,
		edPriv:  priv,
		app:     app,
		flags:   flags,
		counter: counter,
	}
}

func newSyntheticSKECDSASigner(t *testing.T, flags byte, counter uint32) *syntheticSKSigner {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const app = "ssh:"
	wire := ssh.Marshal(struct {
		Name        string
		ID          string
		Key         []byte
		Application string
	}{
		Name:        ssh.KeyAlgoSKECDSA256,
		ID:          "nistp256",
		Key:         elliptic.Marshal(elliptic.P256(), priv.PublicKey.X, priv.PublicKey.Y),
		Application: app,
	})
	sshPub, err := ssh.ParsePublicKey(wire)
	if err != nil {
		t.Fatalf("ParsePublicKey(sk-ecdsa): %v", err)
	}
	return &syntheticSKSigner{
		pub:     sshPub,
		ecPriv:  priv,
		app:     app,
		flags:   flags,
		counter: counter,
	}
}

func (s *syntheticSKSigner) PublicKey() ssh.PublicKey { return s.pub }

func (s *syntheticSKSigner) Sign(r io.Reader, data []byte) (*ssh.Signature, error) {
	appDigest := sha256.Sum256([]byte(s.app))
	dataDigest := sha256.Sum256(data)
	original := ssh.Marshal(struct {
		AppDigest  []byte `ssh:"rest"`
		Flags      byte
		Counter    uint32
		DataDigest []byte `ssh:"rest"`
	}{
		AppDigest:  appDigest[:],
		Flags:      s.flags,
		Counter:    s.counter,
		DataDigest: dataDigest[:],
	})
	rest := ssh.Marshal(struct {
		Flags   byte
		Counter uint32
	}{
		Flags:   s.flags,
		Counter: s.counter,
	})
	if s.edPriv != nil {
		sigBytes := ed25519.Sign(s.edPriv, original)
		return &ssh.Signature{
			Format: ssh.KeyAlgoSKED25519,
			Blob:   sigBytes,
			Rest:   rest,
		}, nil
	}
	digest := sha256.Sum256(original)
	rv, sv, err := ecdsa.Sign(r, s.ecPriv, digest[:])
	if err != nil {
		return nil, err
	}
	blob := ssh.Marshal(struct {
		R *big.Int
		S *big.Int
	}{R: rv, S: sv})
	return &ssh.Signature{
		Format: ssh.KeyAlgoSKECDSA256,
		Blob:   blob,
		Rest:   rest,
	}, nil
}

func newTestECDSASigner(t *testing.T) (*ecdsa.PrivateKey, ssh.Signer) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return priv, s
}

// mockSignerAgent serves arbitrary ssh.Signers (including synthetic SK signers
// not supported by agent.NewKeyring) over the ssh-agent protocol.
type mockSignerAgent struct {
	signers []ssh.Signer
}

func (m *mockSignerAgent) List() ([]*agent.Key, error) {
	keys := make([]*agent.Key, 0, len(m.signers))
	for _, s := range m.signers {
		pub := s.PublicKey()
		keys = append(keys, &agent.Key{
			Format: pub.Type(),
			Blob:   pub.Marshal(),
		})
	}
	return keys, nil
}

func (m *mockSignerAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return m.SignWithFlags(key, data, 0)
}

func (m *mockSignerAgent) SignWithFlags(key ssh.PublicKey, data []byte, _ agent.SignatureFlags) (*ssh.Signature, error) {
	want := key.Marshal()
	for _, s := range m.signers {
		if bytes.Equal(s.PublicKey().Marshal(), want) {
			return s.Sign(rand.Reader, data)
		}
	}
	return nil, errors.New("key not found in mock agent")
}

func (m *mockSignerAgent) Add(agent.AddedKey) error       { return errors.New("unsupported") }
func (m *mockSignerAgent) Remove(ssh.PublicKey) error     { return errors.New("unsupported") }
func (m *mockSignerAgent) RemoveAll() error               { return errors.New("unsupported") }
func (m *mockSignerAgent) Lock([]byte) error              { return errors.New("unsupported") }
func (m *mockSignerAgent) Unlock([]byte) error            { return errors.New("unsupported") }
func (m *mockSignerAgent) Signers() ([]ssh.Signer, error) { return m.signers, nil }

func startMockSignerAgent(t *testing.T, signers ...ssh.Signer) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "tsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ag := &mockSignerAgent{signers: signers}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = agent.ServeAgent(ag, c)
			}(c)
		}
	}()
	return sock
}

func writeTestOpenSSHKeyAt(t *testing.T, path string, priv any, passphrase []byte) {
	t.Helper()
	var (
		block *pem.Block
		err   error
	)
	if len(passphrase) > 0 {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", passphrase)
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "")
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeSKStubPair(t *testing.T, basePath string, pub ssh.PublicKey) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(basePath), 0o700); err != nil {
		t.Fatal(err)
	}
	// Synthetic OpenSSH SK key-handle stub: valid PEM wrapper, unsupported key
	// type for ssh.ParsePrivateKey (not *ssh.PassphraseMissingError).
	stub := pem.EncodeToMemory(&pem.Block{
		Type:  "OPENSSH PRIVATE KEY",
		Bytes: []byte("openssh-key-v1\x00sk-hardware-handle-stub"),
	})
	if err := os.WriteFile(basePath, stub, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(basePath+".pub", ssh.MarshalAuthorizedKey(pub), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDialWireHardwareKeys verifies authToken + DialWS + edgehttp.verifyUpgradeAuth
// for ECDSA P-256 (Secretive/TPM) and synthetic FIDO2 SK keys
// (sk-ssh-ed25519@openssh.com and sk-ecdsa-sha2-nistp256@openssh.com),
// asserting that flags=0x01 (User Presence) is accepted and flags=0x00 is rejected.
func TestDialWireHardwareKeys(t *testing.T) {
	t.Parallel()

	t.Run("ecdsa-sha2-nistp256", func(t *testing.T) {
		t.Parallel()
		_, ecdsaSigner := newTestECDSASigner(t)
		addr, _ := startRelay(t, ecdsaSigner)
		conn, err := DialWS(context.Background(), addr, ecdsaSigner)
		if err != nil {
			t.Fatalf("DialWS(ecdsa-sha2-nistp256): %v", err)
		}
		_ = conn.Close()
	})

	t.Run("sk-ssh-ed25519 UP accepted and no-UP rejected", func(t *testing.T) {
		t.Parallel()
		skUP := newSyntheticSKEd25519Signer(t, 0x01, 42)
		addr, _ := startRelay(t, skUP)

		conn, err := DialWS(context.Background(), addr, skUP)
		if err != nil {
			t.Fatalf("DialWS(sk-ssh-ed25519 flags=0x01): %v", err)
		}
		_ = conn.Close()

		skNoUP := *skUP
		skNoUP.flags = 0x00
		if _, err := DialWS(context.Background(), addr, &skNoUP); !errors.Is(err, errUnauthorized) {
			t.Fatalf("DialWS(sk-ssh-ed25519 flags=0x00) err = %v, want errUnauthorized", err)
		}
	})

	t.Run("sk-ecdsa-sha2-nistp256 UP accepted and no-UP rejected", func(t *testing.T) {
		t.Parallel()
		skUP := newSyntheticSKECDSASigner(t, 0x01, 7)
		addr, _ := startRelay(t, skUP)

		conn, err := DialWS(context.Background(), addr, skUP)
		if err != nil {
			t.Fatalf("DialWS(sk-ecdsa-sha2-nistp256 flags=0x01): %v", err)
		}
		_ = conn.Close()

		skNoUP := *skUP
		skNoUP.flags = 0x00
		if _, err := DialWS(context.Background(), addr, &skNoUP); !errors.Is(err, errUnauthorized) {
			t.Fatalf("DialWS(sk-ecdsa-sha2-nistp256 flags=0x00) err = %v, want errUnauthorized", err)
		}
	})
}

// TestResolveCallerSignersIdentityAgentFromSSHG verifies that with
// SSH_AUTH_SOCK unset, IdentityAgent from `ssh -G` resolves the configured
// agent socket (including quoted paths, spaces, ~, and ${VAR}).
func TestResolveCallerSignersIdentityAgentFromSSHG(t *testing.T) {
	home := t.TempDir()
	_, ecdsaSigner := newTestECDSASigner(t)
	sock := startMockSignerAgent(t, ecdsaSigner)

	t.Setenv("SSH_AUTH_SOCK", "")

	signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
		Relay:    "tunn.sh",
		StateDir: t.TempDir(),
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "" },
		RunSSHG: func(_ context.Context, _ []string, relay string) ([]byte, error) {
			if relay != "tunn.sh" {
				t.Errorf("relay = %q, want tunn.sh", relay)
			}
			return []byte("identityagent \"" + sock + "\"\nidentitiesonly no\n"), nil
		},
	})
	if err != nil {
		t.Fatalf("ResolveCallerSigners: %v", err)
	}
	defer cleanup()

	if len(signers) != 1 {
		t.Fatalf("len(signers) = %d, want 1", len(signers))
	}
	if !bytes.Equal(signers[0].PublicKey().Marshal(), ecdsaSigner.PublicKey().Marshal()) {
		t.Fatal("resolved signer does not match IdentityAgent key")
	}
}

// TestResolveCallerSignersExplicitSKIdentity verifies that passing -i <sk-key>
// pointing to an unparseable FIDO2 SK key-handle stub with a sibling <path>.pub
// resolves the exact matching SK agent signer (for both sk-ed25519 and sk-ecdsa),
// never leaks unrelated agent keys, and authenticates end-to-end over :443.
func TestResolveCallerSignersExplicitSKIdentity(t *testing.T) {
	home := t.TempDir()
	unrelated := testSigner(t)
	skEd := newSyntheticSKEd25519Signer(t, 0x01, 11)
	skEC := newSyntheticSKECDSASigner(t, 0x01, 12)
	sock := startMockSignerAgent(t, unrelated, skEd, skEC)

	skEdPath := filepath.Join(home, ".ssh", "id_ed25519_sk")
	skECPath := filepath.Join(home, ".ssh", "id_ecdsa_sk")
	writeSKStubPair(t, skEdPath, skEd.PublicKey())
	writeSKStubPair(t, skECPath, skEC.PublicKey())

	// Ensure CheckIdentity does not treat an SK stub as passphrase-protected.
	if err := CheckIdentityWithOptions(context.Background(), skEdPath, CallerSignerOptions{
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "" },
		DialAgent: func(context.Context, string) (io.ReadWriteCloser, error) {
			return nil, errors.New("no agent")
		},
	}); err != nil {
		t.Fatalf("CheckIdentity(sk stub) = %v, want nil", err)
	}

	for _, tc := range []struct {
		name string
		path string
		want ssh.Signer
	}{
		{"sk-ssh-ed25519 stub", skEdPath, skEd},
		{"sk-ecdsa-sha2-nistp256 stub", skECPath, skEC},
		{"direct .pub file (Secretive/1Password style)", skEdPath + ".pub", skEd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
				Relay:      "tunn.sh",
				Identities: []string{tc.path},
				StateDir:   t.TempDir(),
				UserHome:   func() (string, error) { return home, nil },
				Getenv:     func(string) string { return "" },
				RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
					return []byte("identityagent " + sock + "\n"), nil
				},
			})
			if err != nil {
				t.Fatalf("ResolveCallerSigners(-i %s): %v", tc.path, err)
			}
			defer cleanup()
			if len(signers) != 1 {
				t.Fatalf("len(signers) = %d, want 1 (must not leak unrelated agent keys)", len(signers))
			}
			if !bytes.Equal(signers[0].PublicKey().Marshal(), tc.want.PublicKey().Marshal()) {
				t.Fatalf("resolved pubkey type=%s, want %s", signers[0].PublicKey().Type(), tc.want.PublicKey().Type())
			}

			// End-to-end :443 dial using the resolved agent SK signer.
			addr, _ := startRelay(t, tc.want)
			conn, err := DialWithOptions(context.Background(), "ws://"+addr, DialOptions{
				Identities: []string{tc.path},
				StateDir:   t.TempDir(),
				SignerOptions: &CallerSignerOptions{
					UserHome: func() (string, error) { return home, nil },
					Getenv:   func(string) string { return "" },
					RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
						return []byte("identityagent " + sock + "\n"), nil
					},
				},
			})
			if err != nil {
				t.Fatalf("DialWithOptions(-i %s): %v", tc.path, err)
			}
			_ = conn.Close()
		})
	}
}

// TestResolveCallerSignersIdentitiesOnly verifies that IdentitiesOnly yes
// strictly limits returned signers to configured IdentityFiles (from disk or
// .pub-matched in agent) and never leaks unrelated agent keys.
func TestResolveCallerSignersIdentitiesOnly(t *testing.T) {
	home := t.TempDir()
	unrelatedAgent := testSigner(t)
	_, secretiveSigner := newTestECDSASigner(t)
	skSigner := newSyntheticSKEd25519Signer(t, 0x01, 3)

	sock := startMockSignerAgent(t, unrelatedAgent, secretiveSigner, skSigner)

	pubOnlyPath := filepath.Join(home, ".ssh", "secretive.pub")
	if err := os.MkdirAll(filepath.Dir(pubOnlyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pubOnlyPath, ssh.MarshalAuthorizedKey(secretiveSigner.PublicKey()), 0o644); err != nil {
		t.Fatal(err)
	}
	skPath := filepath.Join(home, ".ssh", "id_ed25519_sk")
	writeSKStubPair(t, skPath, skSigner.PublicKey())

	signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
		Relay:    "tunn.sh",
		StateDir: t.TempDir(),
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "" },
		RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte(
				"identitiesonly yes\n" +
					"identityagent " + sock + "\n" +
					"identityfile ~/.ssh/id_ed25519_sk\n" +
					"identityfile ~/.ssh/secretive.pub\n",
			), nil
		},
	})
	if err != nil {
		t.Fatalf("ResolveCallerSigners(IdentitiesOnly): %v", err)
	}
	defer cleanup()

	if len(signers) != 2 {
		t.Fatalf("len(signers) = %d, want 2 (must exclude unrelated agent key)", len(signers))
	}
	// Non-sk-* before sk-*
	if !bytes.Equal(signers[0].PublicKey().Marshal(), secretiveSigner.PublicKey().Marshal()) {
		t.Fatalf("signers[0] = %s, want secretive ecdsa key first", signers[0].PublicKey().Type())
	}
	if !bytes.Equal(signers[1].PublicKey().Marshal(), skSigner.PublicKey().Marshal()) {
		t.Fatalf("signers[1] = %s, want sk-ed25519 key second", signers[1].PublicKey().Type())
	}
}

// TestResolveCallerSignersOrderingAndCache verifies all 4 ordering tiers:
//  1. Cached caller fingerprint for relay (first, even if sk-*)
//  2. ssh -G IdentityFile .pub matches (non-sk-* before sk-*)
//  3. Remaining non-sk-* signers (agent before unencrypted files)
//  4. Remaining sk-* agent signers last
func TestResolveCallerSignersOrderingAndCache(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()

	idNonSK := testSigner(t)
	idSK := newSyntheticSKEd25519Signer(t, 0x01, 1)
	remAgentNonSK := testSigner(t)
	remAgentSK := newSyntheticSKECDSASigner(t, 0x01, 2)

	_, filePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fileSigner, err := ssh.NewSignerFromKey(filePriv)
	if err != nil {
		t.Fatal(err)
	}

	// Put remaining SK FIRST in the agent to prove ordering moves it last.
	sock := startMockSignerAgent(t, remAgentSK, remAgentNonSK, idSK, idNonSK)

	// Write IdentityFile stubs: idSK (.pub), idNonSK (.pub), and unencrypted disk file.
	writeSKStubPair(t, filepath.Join(home, ".ssh", "id_ed25519_sk"), idSK.PublicKey())
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_work.pub"), ssh.MarshalAuthorizedKey(idNonSK.PublicKey()), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestOpenSSHKeyAt(t, filepath.Join(home, ".ssh", "id_disk"), filePriv, nil)

	opts := CallerSignerOptions{
		Relay:    "tunn.sh",
		StateDir: stateDir,
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "" },
		RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte(
				"identityagent " + sock + "\n" +
					"identityfile ~/.ssh/id_ed25519_sk\n" +
					"identityfile ~/.ssh/id_work.pub\n" +
					"identityfile ~/.ssh/id_disk\n",
			), nil
		},
	}

	// Without cache: [idNonSK, idSK, remAgentNonSK, fileSigner, remAgentSK]
	signers, cleanup, err := ResolveCallerSigners(context.Background(), opts)
	if err != nil {
		t.Fatalf("ResolveCallerSigners(uncached): %v", err)
	}
	wantUncached := []ssh.Signer{idNonSK, idSK, remAgentNonSK, fileSigner, remAgentSK}
	if len(signers) != len(wantUncached) {
		cleanup()
		t.Fatalf("len(signers) = %d, want %d", len(signers), len(wantUncached))
	}
	for i, w := range wantUncached {
		if !bytes.Equal(signers[i].PublicKey().Marshal(), w.PublicKey().Marshal()) {
			cleanup()
			t.Fatalf("uncached signers[%d] mismatch (got %s, want %s)", i, signers[i].PublicKey().Type(), w.PublicKey().Type())
		}
	}
	cleanup()

	// Save remAgentSK as cached caller fingerprint for tunn.sh: it must hoist to index 0!
	if err := SaveCachedCallerFP(stateDir, "tunn.sh", ssh.FingerprintSHA256(remAgentSK.PublicKey())); err != nil {
		t.Fatalf("SaveCachedCallerFP: %v", err)
	}
	signers, cleanup, err = ResolveCallerSigners(context.Background(), opts)
	if err != nil {
		t.Fatalf("ResolveCallerSigners(cached): %v", err)
	}
	defer cleanup()

	wantCached := []ssh.Signer{remAgentSK, idNonSK, idSK, remAgentNonSK, fileSigner}
	if len(signers) != len(wantCached) {
		t.Fatalf("len(signers) = %d, want %d", len(signers), len(wantCached))
	}
	for i, w := range wantCached {
		if !bytes.Equal(signers[i].PublicKey().Marshal(), w.PublicKey().Marshal()) {
			t.Fatalf("cached signers[%d] mismatch (got %s, want %s)", i, signers[i].PublicKey().Type(), w.PublicKey().Type())
		}
	}
}

// TestResolveCallerSignersDefaultFallback verifies that when `ssh -G` fails,
// fallback probes id_ed25519, id_ecdsa, id_rsa files and matches .pub for
// id_ed25519_sk / id_ecdsa_sk in agent, plus remaining agent signers.
func TestResolveCallerSignersDefaultFallback(t *testing.T) {
	home := t.TempDir()
	ecPriv, ecSigner := newTestECDSASigner(t)
	writeTestOpenSSHKeyAt(t, filepath.Join(home, ".ssh", "id_ecdsa"), ecPriv, nil)

	skEd := newSyntheticSKEd25519Signer(t, 0x01, 9)
	otherAgent := testSigner(t)
	writeSKStubPair(t, filepath.Join(home, ".ssh", "id_ed25519_sk"), skEd.PublicKey())

	sock := startMockSignerAgent(t, otherAgent, skEd)

	signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
		Relay:    "tunn.sh",
		StateDir: t.TempDir(),
		UserHome: func() (string, error) { return home, nil },
		Getenv: func(k string) string {
			if k == "SSH_AUTH_SOCK" {
				return sock
			}
			return ""
		},
		RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return nil, errors.New("ssh not installed")
		},
	})
	if err != nil {
		t.Fatalf("ResolveCallerSigners(fallback): %v", err)
	}
	defer cleanup()

	// Expected order: id_ed25519_sk (.pub match in Tier 2), otherAgent (Tier 3 agent), id_ecdsa (Tier 3 file).
	want := []ssh.Signer{skEd, otherAgent, ecSigner}
	if len(signers) != len(want) {
		t.Fatalf("len(signers) = %d, want %d", len(signers), len(want))
	}
	for i, w := range want {
		if !bytes.Equal(signers[i].PublicKey().Marshal(), w.PublicKey().Marshal()) {
			t.Fatalf("fallback signers[%d] mismatch", i)
		}
	}
}

// TestDialWithOptionsCallerKeyCacheLifecycle verifies that DialWithOptions:
//  1. Records the winning signer's SHA-256 fingerprint (mode 0600) on success;
//  2. Tries the cached signer first on subsequent dials (1 attempt instead of 2);
//  3. Advances the cache when the cached key is rejected and another key succeeds;
//  4. Clears the cache when the cached key and all other keys are rejected.
func TestDialWithOptionsCallerKeyCacheLifecycle(t *testing.T) {
	home := t.TempDir()
	stateDir := t.TempDir()
	key1 := testSigner(t)
	key2 := newSyntheticSKEd25519Signer(t, 0x01, 5)
	sock := startMockSignerAgent(t, key1, key2)

	// Start a server backed by a mutable store so we can rotate the enrolled key.
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	room, err := st.CreateRoom(store.KeyString(key2.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	eh := edgehttp.New(edgehttp.Config{
		Mesh:      mesh.New(st),
		HandleSSH: func(c net.Conn) { _ = c.Close() },
	}).Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		eh.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	dialOpts := DialOptions{
		Relay:    "tunn.sh",
		StateDir: stateDir,
		SignerOptions: &CallerSignerOptions{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent " + sock + "\n"), nil
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. First dial: key1 (non-sk) tried first and rejected, key2 (sk) wins (2 attempts).
	conn, err := DialWithOptions(ctx, wsURL, dialOpts)
	if err != nil {
		t.Fatalf("first DialWithOptions: %v", err)
	}
	_ = conn.Close()
	if got := attempts.Load(); got != 2 {
		t.Fatalf("first dial attempts = %d, want 2", got)
	}
	fp2 := ssh.FingerprintSHA256(key2.PublicKey())
	if got := LoadCachedCallerFP(stateDir, "tunn.sh"); got != fp2 {
		t.Fatalf("cached FP = %q, want %q", got, fp2)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(stateDir, callerKeyCacheFile))
		if err != nil {
			t.Fatalf("stat cache file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("cache file perm = %#o, want 0600", perm)
		}
	}

	// 2. Second dial: key2 is cached -> succeeds on attempt 1!
	attempts.Store(0)
	conn, err = DialWithOptions(ctx, wsURL, dialOpts)
	if err != nil {
		t.Fatalf("second DialWithOptions: %v", err)
	}
	_ = conn.Close()
	if got := attempts.Load(); got != 1 {
		t.Fatalf("second dial attempts = %d, want 1 (cached key first)", got)
	}

	// 3. Rotate room key: replace key2 with key1 -> key2 fails, key1 wins, cache advances.
	st2, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.CreateRoom(store.KeyString(key1.PublicKey())); err != nil {
		t.Fatal(err)
	}
	_ = room
	eh2 := edgehttp.New(edgehttp.Config{
		Mesh:      mesh.New(st2),
		HandleSSH: func(c net.Conn) { _ = c.Close() },
	}).Handler()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		eh2.ServeHTTP(w, r)
	}))
	t.Cleanup(srv2.Close)
	wsURL2 := "ws" + strings.TrimPrefix(srv2.URL, "http")

	attempts.Store(0)
	conn, err = DialWithOptions(ctx, wsURL2, dialOpts)
	if err != nil {
		t.Fatalf("rotated DialWithOptions: %v", err)
	}
	_ = conn.Close()
	if got := attempts.Load(); got != 2 {
		t.Fatalf("rotated dial attempts = %d, want 2 (cached key2 rejected, key1 accepted)", got)
	}
	fp1 := ssh.FingerprintSHA256(key1.PublicKey())
	if got := LoadCachedCallerFP(stateDir, "tunn.sh"); got != fp1 {
		t.Fatalf("advanced cached FP = %q, want %q", got, fp1)
	}

	// 4. All keys rejected: clears stale cached FP.
	srvReject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	t.Cleanup(srvReject.Close)
	wsURLReject := "ws" + strings.TrimPrefix(srvReject.URL, "http")

	if _, err := DialWithOptions(ctx, wsURLReject, dialOpts); !errors.Is(err, errUnauthorized) {
		t.Fatalf("reject DialWithOptions err = %v, want errUnauthorized", err)
	}
	if got := LoadCachedCallerFP(stateDir, "tunn.sh"); got != "" {
		t.Fatalf("cached FP after full rejection = %q, want empty", got)
	}

	// 5. Cached key rejected (401) followed by non-auth transport error (503) on
	//    next key still clears the stale cached fingerprint immediately.
	if err := SaveCachedCallerFP(stateDir, "tunn.sh", fp1); err != nil {
		t.Fatalf("SaveCachedCallerFP: %v", err)
	}
	var seq atomic.Int32
	srvMixed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if seq.Add(1) == 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srvMixed.Close)
	wsURLMixed := "ws" + strings.TrimPrefix(srvMixed.URL, "http")
	if _, err := DialWithOptions(ctx, wsURLMixed, dialOpts); err == nil || errors.Is(err, errUnauthorized) {
		t.Fatalf("mixed DialWithOptions err = %v, want non-auth 503 error", err)
	}
	if got := LoadCachedCallerFP(stateDir, "tunn.sh"); got != "" {
		t.Fatalf("cached FP after cached-401 + next-503 = %q, want empty", got)
	}
}

func TestCanonicalRelayKeyAndWSURL(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", "tunn.sh:22"},
		{"tunn.sh", "tunn.sh:22"},
		{"TUNN.SH.", "tunn.sh:22"},
		{"tunn.sh:22", "tunn.sh:22"},
		{"relay.example.com:2222", "relay.example.com:2222"},
		{"[::1]", "[::1]:22"},
		{"[::1]:2202", "[::1]:2202"},
	} {
		if got := CanonicalRelayKey(tc.in); got != tc.want {
			t.Errorf("CanonicalRelayKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, tc := range []struct {
		url  string
		want string
	}{
		{"wss://tunn.sh:443", "tunn.sh:22"},
		{"wss://tunn.sh", "tunn.sh:22"},
		{"ws://tunn.sh:80", "tunn.sh:22"},
		{"ws://127.0.0.1:18080", "127.0.0.1:18080"},
		{"wss://relay.example.com:8443", "relay.example.com:8443"},
	} {
		if got := RelayKeyFromWSURL(tc.url); got != tc.want {
			t.Errorf("RelayKeyFromWSURL(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}

func TestIsWindowsNamedPipe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{`\\.\pipe\openssh-ssh-agent`, true},
		{`//./pipe/openssh-ssh-agent`, true},
		{`\\.\PIPE\OpenSSH-SSH-Agent`, true},
		{`\\?\pipe\custom`, true},
		{`//?/pipe/custom`, true},
		{`C:\Users\u\agent.sock`, false},
		{`C:/Users/u/agent.sock`, false},
		{`/tmp/agent.sock`, false},
		{`\\server\share\pipe`, false},
		{"", false},
	} {
		if got := isWindowsNamedPipe(tc.addr); got != tc.want {
			t.Errorf("isWindowsNamedPipe(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

// countingMockAgent wraps a list of ssh.Signers in an ssh-agent server and
// counts Sign() invocations per public key (by SHA-256 fingerprint).
type countingMockAgent struct {
	mockSignerAgent
	counts map[string]*atomic.Int64
}

func startCountingMockAgent(t *testing.T, signers ...ssh.Signer) (string, *countingMockAgent) {
	t.Helper()
	counts := make(map[string]*atomic.Int64, len(signers))
	for _, s := range signers {
		counts[ssh.FingerprintSHA256(s.PublicKey())] = &atomic.Int64{}
	}
	ag := &countingMockAgent{
		mockSignerAgent: mockSignerAgent{signers: signers},
		counts:          counts,
	}
	dir, err := os.MkdirTemp("", "tunn-cag-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = agent.ServeAgent(ag, c)
			}(c)
		}
	}()
	return sock, ag
}

func (a *countingMockAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return a.SignWithFlags(key, data, 0)
}

func (a *countingMockAgent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	if c, ok := a.counts[ssh.FingerprintSHA256(key)]; ok {
		c.Add(1)
	}
	return a.mockSignerAgent.SignWithFlags(key, data, flags)
}

func (a *countingMockAgent) SignCount(s ssh.Signer) int64 {
	if c, ok := a.counts[ssh.FingerprintSHA256(s.PublicKey())]; ok {
		return c.Load()
	}
	return 0
}

func (a *countingMockAgent) ResetCounts() {
	for _, c := range a.counts {
		c.Store(0)
	}
}

func startEdgeHTTPAuthServer(t *testing.T, authorized ...ssh.PublicKey) string {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	room, err := st.CreateRoom(store.KeyString(authorized[0]))
	if err != nil {
		t.Fatal(err)
	}
	for i, pk := range authorized[1:] {
		if _, err := st.EnrollDevice(room.ID, store.KeyString(pk), "dev-"+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	eh := edgehttp.New(edgehttp.Config{
		Mesh:      mesh.New(st),
		HandleSSH: func(c net.Conn) { _ = c.Close() },
	}).Handler()
	srv := httptest.NewServer(http.HandlerFunc(eh.ServeHTTP))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// TestSSH443HardwareKeyE2EAndDecoyAssertions verifies end-to-end :443 WS auth
// with a counting mock ssh-agent hosting an authorized hardware key
// (ecdsa-sha2-nistp256 or synthetic sk-ssh-ed25519@openssh.com with flags=0x01)
// alongside 2+ unauthorized decoy keys (including a decoy sk-* key):
//   - Initial dial authenticates and caches the matched fingerprint.
//   - Subsequent dials call Sign() 0 times on ALL decoy keys.
//   - Rotating/revoking the cached key on the server falls back cleanly,
//     authenticates with the new key, updates the cache, and subsequent dials
//     call Sign() 0 times on old/decoy keys.
func TestSSH443HardwareKeyE2EAndDecoyAssertions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		makeAuthKey func(t *testing.T) ssh.Signer
		makeRotKey  func(t *testing.T) ssh.Signer
	}{
		{
			name: "ecdsa_nistp256_authorized_then_rotate_to_sk",
			makeAuthKey: func(t *testing.T) ssh.Signer {
				_, s := newTestECDSASigner(t)
				return s
			},
			makeRotKey: func(t *testing.T) ssh.Signer {
				return newSyntheticSKEd25519Signer(t, 0x01, 42)
			},
		},
		{
			name: "sk_ed25519_authorized_then_rotate_to_ecdsa",
			makeAuthKey: func(t *testing.T) ssh.Signer {
				return newSyntheticSKEd25519Signer(t, 0x01, 7)
			},
			makeRotKey: func(t *testing.T) ssh.Signer {
				_, s := newTestECDSASigner(t)
				return s
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			stateDir := t.TempDir()
			home := t.TempDir()

			authKey := tc.makeAuthKey(t)
			rotKey := tc.makeRotKey(t)
			_, decoyECDSA := newTestECDSASigner(t)
			decoySK := newSyntheticSKEd25519Signer(t, 0x01, 99)

			// Place decoys FIRST in the agent to ensure ordering + cache do real work.
			sock, ag := startCountingMockAgent(t, decoySK, decoyECDSA, authKey, rotKey)

			dialOpts := DialOptions{
				Relay:    "tunn.sh",
				StateDir: stateDir,
				SignerOptions: &CallerSignerOptions{
					UserHome: func() (string, error) { return home, nil },
					Getenv:   func(string) string { return "" },
					RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
						return []byte("identityagent " + sock + "\n"), nil
					},
				},
			}

			wsURL1 := startEdgeHTTPAuthServer(t, authKey.PublicKey())

			// 1. First dial succeeds and caches authKey fingerprint.
			conn, err := DialWithOptions(ctx, wsURL1, dialOpts)
			if err != nil {
				t.Fatalf("first DialWithOptions: %v", err)
			}
			_ = conn.Close()
			authFP := ssh.FingerprintSHA256(authKey.PublicKey())
			if got := LoadCachedCallerFP(stateDir, "tunn.sh"); got != authFP {
				t.Fatalf("cached FP after dial 1 = %q, want %q", got, authFP)
			}

			// 2. Subsequent dial hits cached authKey directly: 0 Sign() calls on ALL decoys!
			ag.ResetCounts()
			conn, err = DialWithOptions(ctx, wsURL1, dialOpts)
			if err != nil {
				t.Fatalf("cached DialWithOptions: %v", err)
			}
			_ = conn.Close()
			if got := ag.SignCount(authKey); got != 1 {
				t.Fatalf("cached dial authKey Sign() = %d, want 1", got)
			}
			for label, decoy := range map[string]ssh.Signer{
				"decoyECDSA": decoyECDSA,
				"decoySK":    decoySK,
				"rotKey":     rotKey,
			} {
				if got := ag.SignCount(decoy); got != 0 {
					t.Fatalf("cached dial %s Sign() = %d, want 0", label, got)
				}
			}

			// 3. Server revokes/rotates authKey -> rotKey: dial recovers cleanly and updates cache.
			wsURL2 := startEdgeHTTPAuthServer(t, rotKey.PublicKey())
			ag.ResetCounts()
			conn, err = DialWithOptions(ctx, wsURL2, dialOpts)
			if err != nil {
				t.Fatalf("rotated DialWithOptions: %v", err)
			}
			_ = conn.Close()
			rotFP := ssh.FingerprintSHA256(rotKey.PublicKey())
			if got := LoadCachedCallerFP(stateDir, "tunn.sh"); got != rotFP {
				t.Fatalf("cached FP after rotation = %q, want %q", got, rotFP)
			}

			// 4. Subsequent dial after rotation calls Sign() 0 times on revoked authKey and all decoys.
			ag.ResetCounts()
			conn, err = DialWithOptions(ctx, wsURL2, dialOpts)
			if err != nil {
				t.Fatalf("post-rotation cached DialWithOptions: %v", err)
			}
			_ = conn.Close()
			if got := ag.SignCount(rotKey); got != 1 {
				t.Fatalf("post-rotation cached dial rotKey Sign() = %d, want 1", got)
			}
			for label, decoy := range map[string]ssh.Signer{
				"revokedAuthKey": authKey,
				"decoyECDSA":     decoyECDSA,
				"decoySK":        decoySK,
			} {
				if got := ag.SignCount(decoy); got != 0 {
					t.Fatalf("post-rotation cached dial %s Sign() = %d, want 0", label, got)
				}
			}
		})
	}
}
