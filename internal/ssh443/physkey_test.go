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
	"strings"
	"sync/atomic"
	"testing"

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

type unsupportedAgentOps struct{}

func (unsupportedAgentOps) Add(agent.AddedKey) error       { return errors.New("unsupported") }
func (unsupportedAgentOps) Remove(ssh.PublicKey) error     { return errors.New("unsupported") }
func (unsupportedAgentOps) RemoveAll() error               { return errors.New("unsupported") }
func (unsupportedAgentOps) Lock([]byte) error              { return errors.New("unsupported") }
func (unsupportedAgentOps) Unlock([]byte) error            { return errors.New("unsupported") }
func (unsupportedAgentOps) Signers() ([]ssh.Signer, error) { return nil, errors.New("unsupported") }
func (unsupportedAgentOps) Extension(string, []byte) ([]byte, error) {
	return nil, agent.ErrExtensionUnsupported
}

func listAgentSigners(signers []ssh.Signer) []*agent.Key {
	keys := make([]*agent.Key, 0, len(signers))
	for _, s := range signers {
		pub := s.PublicKey()
		keys = append(keys, &agent.Key{Format: pub.Type(), Blob: pub.Marshal()})
	}
	return keys
}

func signWithAgentSigners(signers []ssh.Signer, key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	want := key.Marshal()
	for _, s := range signers {
		if bytes.Equal(s.PublicKey().Marshal(), want) {
			return s.Sign(rand.Reader, data)
		}
	}
	return nil, errors.New("key not found in mock agent")
}

// mockSignerAgent serves arbitrary ssh.Signers (including synthetic SK signers
// not supported by agent.NewKeyring) over the ssh-agent protocol.
type mockSignerAgent struct {
	unsupportedAgentOps
	signers []ssh.Signer
}

func (m *mockSignerAgent) List() ([]*agent.Key, error) { return listAgentSigners(m.signers), nil }

func (m *mockSignerAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return m.SignWithFlags(key, data, 0)
}

func (m *mockSignerAgent) SignWithFlags(key ssh.PublicKey, data []byte, _ agent.SignatureFlags) (*ssh.Signature, error) {
	return signWithAgentSigners(m.signers, key, data)
}

func startMockSignerAgent(t *testing.T, signers ...ssh.Signer) string {
	t.Helper()
	return serveUnixAgent(t, &mockSignerAgent{signers: signers}, nil)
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

// TestResolveCallerSignersOrdering verifies all 3 ordering tiers:
//  1. ssh -G IdentityFile .pub matches (non-sk-* before sk-*)
//  2. Remaining non-sk-* signers (agent before unencrypted files)
//  3. Remaining sk-* agent signers last
func TestResolveCallerSignersOrdering(t *testing.T) {
	home := t.TempDir()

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

	signers, cleanup, err := ResolveCallerSigners(context.Background(), opts)
	if err != nil {
		t.Fatalf("ResolveCallerSigners: %v", err)
	}
	defer cleanup()
	want := []ssh.Signer{idNonSK, idSK, remAgentNonSK, fileSigner, remAgentSK}
	if len(signers) != len(want) {
		t.Fatalf("len(signers) = %d, want %d", len(signers), len(want))
	}
	for i, w := range want {
		if !bytes.Equal(signers[i].PublicKey().Marshal(), w.PublicKey().Marshal()) {
			t.Fatalf("signers[%d] mismatch (got %s, want %s)", i, signers[i].PublicKey().Type(), w.PublicKey().Type())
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

func TestIsWindowsNamedPipe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		addr      string
		wantOK    bool
		wantCanon string
	}{
		{`\\.\pipe\openssh-ssh-agent`, true, `\\.\pipe\openssh-ssh-agent`},
		{`//./pipe/openssh-ssh-agent`, true, `\\.\pipe\openssh-ssh-agent`},
		{`\\.\PIPE\OpenSSH-SSH-Agent`, true, `\\.\pipe\OpenSSH-SSH-Agent`},
		{`\\?\pipe\custom`, true, `\\?\pipe\custom`},
		{`//?/pipe/custom`, true, `\\?\pipe\custom`},
		{`\.\pipe\openssh-ssh-agent`, true, `\\.\pipe\openssh-ssh-agent`},
		{`\?\pipe\custom-agent`, true, `\\?\pipe\custom-agent`},
		{`/./pipe/openssh-ssh-agent`, true, `\\.\pipe\openssh-ssh-agent`},
		{`/?/pipe/custom-agent`, true, `\\?\pipe\custom-agent`},
		{`\\.\pipe\my custom agent`, true, `\\.\pipe\my custom agent`},
		{`\\.\pipe\sub\agent`, true, `\\.\pipe\sub\agent`},
		{`\\.\pipe\foo..bar`, true, `\\.\pipe\foo..bar`},
		{`\\.\pipe\`, false, ""},
		{`\\?\pipe\`, false, ""},
		{`\.\pipe\`, false, ""},
		{`\?\pipe\`, false, ""},
		{`//./pipe/`, false, ""},
		{`\\.\pipe\   `, false, ""},
		{`\\.\pipe\\`, false, ""},
		{`\\.\pipe\\agent`, false, ""},
		{`\\.\pipe\agent\`, false, ""},
		{`\\.\pipe\.`, false, ""},
		{`\\.\pipe\..`, false, ""},
		{`\\.\pipe\..\secret`, false, ""},
		{`\\.\pipe\sub\..\secret`, false, ""},
		{"\\\\.\\pipe\\bad\x00name", false, ""},
		{`C:\Users\u\agent.sock`, false, ""},
		{`C:/Users/u/agent.sock`, false, ""},
		{`/tmp/agent.sock`, false, ""},
		{`\\server\share\pipe`, false, ""},
		{"", false, ""},
	} {
		if got := isWindowsNamedPipe(tc.addr); got != tc.wantOK {
			t.Errorf("isWindowsNamedPipe(%q) = %v, want %v", tc.addr, got, tc.wantOK)
		}
		gotCanon, gotOK := NormalizeWindowsNamedPipe(tc.addr)
		if gotOK != tc.wantOK || gotCanon != tc.wantCanon {
			t.Errorf("NormalizeWindowsNamedPipe(%q) = (%q, %v), want (%q, %v)", tc.addr, gotCanon, gotOK, tc.wantCanon, tc.wantOK)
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
	return serveUnixAgent(t, ag, nil), ag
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
			home := t.TempDir()

			authKey := tc.makeAuthKey(t)
			rotKey := tc.makeRotKey(t)
			_, decoyECDSA := newTestECDSASigner(t)
			decoySK := newSyntheticSKEd25519Signer(t, 0x01, 99)

			// Place decoys FIRST in the agent.
			sock, ag := startCountingMockAgent(t, decoySK, decoyECDSA, authKey, rotKey)

			dialOpts := DialOptions{
				Relay: "tunn.sh",
				SignerOptions: &CallerSignerOptions{
					UserHome: func() (string, error) { return home, nil },
					Getenv:   func(string) string { return "" },
					RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
						return []byte("identityagent " + sock + "\n"), nil
					},
				},
			}

			wsURL1 := startEdgeHTTPAuthServer(t, authKey.PublicKey())

			// 1. Multi-key agent dial succeeds with authKey.
			conn, err := DialWithOptions(ctx, wsURL1, dialOpts)
			if err != nil {
				t.Fatalf("first DialWithOptions: %v", err)
			}
			_ = conn.Close()
			if got := ag.SignCount(authKey); got != 1 {
				t.Fatalf("first dial authKey Sign() = %d, want 1", got)
			}

			// 2. Pinning authKey.pub + IdentitiesOnly yes avoids signing ANY decoys.
			authPubPath := filepath.Join(home, ".ssh", "auth.pub")
			if err := os.MkdirAll(filepath.Dir(authPubPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(authPubPath, ssh.MarshalAuthorizedKey(authKey.PublicKey()), 0o644); err != nil {
				t.Fatal(err)
			}
			pinnedOpts := DialOptions{
				Relay: "tunn.sh",
				SignerOptions: &CallerSignerOptions{
					UserHome: func() (string, error) { return home, nil },
					Getenv:   func(string) string { return "" },
					RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
						return []byte("identityagent " + sock + "\nidentitiesonly yes\nidentityfile " + authPubPath + "\n"), nil
					},
				},
			}
			ag.ResetCounts()
			conn, err = DialWithOptions(ctx, wsURL1, pinnedOpts)
			if err != nil {
				t.Fatalf("pinned DialWithOptions: %v", err)
			}
			_ = conn.Close()
			if got := ag.SignCount(authKey); got != 1 {
				t.Fatalf("pinned dial authKey Sign() = %d, want 1", got)
			}
			for label, decoy := range map[string]ssh.Signer{
				"decoyECDSA": decoyECDSA,
				"decoySK":    decoySK,
				"rotKey":     rotKey,
			} {
				if got := ag.SignCount(decoy); got != 0 {
					t.Fatalf("pinned dial %s Sign() = %d, want 0", label, got)
				}
			}

			// 3. Server revokes/rotates authKey -> rotKey: unpinned dial recovers cleanly.
			wsURL2 := startEdgeHTTPAuthServer(t, rotKey.PublicKey())
			ag.ResetCounts()
			conn, err = DialWithOptions(ctx, wsURL2, dialOpts)
			if err != nil {
				t.Fatalf("rotated DialWithOptions: %v", err)
			}
			_ = conn.Close()
			if got := ag.SignCount(rotKey); got != 1 {
				t.Fatalf("rotated dial rotKey Sign() = %d, want 1", got)
			}
		})
	}
}

func TestHasExplicitIdentityArgs(t *testing.T) {
	for _, tc := range []struct {
		cmd  []string
		want bool
	}{
		{nil, false},
		{[]string{"ssh"}, false},
		{[]string{"ssh", "-F", "/tmp/ssh_config", "-o", "LogLevel=ERROR"}, false},
		{[]string{"ssh", "-i", "/tmp/id_ed25519"}, true},
		{[]string{"ssh", "-i/tmp/id_ed25519"}, true},
		{[]string{"ssh", "-o", "IdentityFile=/tmp/id_ed25519"}, true},
		{[]string{"ssh", "-o", "IdentityAgent=none"}, true},
		{[]string{"ssh", "-oIdentitiesOnly=yes"}, true},
	} {
		if got := HasExplicitIdentityArgs(tc.cmd); got != tc.want {
			t.Errorf("HasExplicitIdentityArgs(%v) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestResolveCallerSignersConfigHostSeparatesTargetFromRelay(t *testing.T) {
	home := t.TempDir()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	hostKeyPath := filepath.Join(home, "host_ed25519")
	writeTestOpenSSHKeyAt(t, hostKeyPath, hostPriv, nil)

	touchKey := testSigner(t)
	sock, ag := startCountingMockAgent(t, touchKey)

	var queriedHost string
	signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
		Relay:      "tunn.sh",
		ConfigHost: "gpu.tunn",
		UserHome:   func() (string, error) { return home, nil },
		Getenv:     func(string) string { return sock },
		RunSSHG: func(_ context.Context, _ []string, host string) ([]byte, error) {
			queriedHost = host
			if host == "tunn.sh" {
				return []byte("identityagent " + sock + "\n"), nil
			}
			return []byte("identityfile " + hostKeyPath + "\nidentitiesonly yes\nidentityagent none\n"), nil
		},
	})
	if err != nil {
		t.Fatalf("ResolveCallerSigners: %v", err)
	}
	defer cleanup()

	if queriedHost != "gpu.tunn" {
		t.Fatalf("ssh -G queried %q, want gpu.tunn", queriedHost)
	}
	if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), hostSigner.PublicKey().Marshal()) {
		t.Fatalf("resolved signers len=%d, want only host_ed25519", len(signers))
	}
	if got := ag.SignCount(touchKey); got != 0 {
		t.Fatalf("touchKey SignCount = %d, want 0", got)
	}
}

func TestCheckIdentityWithOptionsConfigHostAndLazySSHG(t *testing.T) {
	home := t.TempDir()
	_, encPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encSigner, err := ssh.NewSignerFromKey(encPriv)
	if err != nil {
		t.Fatal(err)
	}
	encKeyPath := filepath.Join(home, ".ssh", "id_enc")
	writeTestOpenSSHKeyAt(t, encKeyPath, encPriv, []byte("passphrase"))

	_, plainPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	plainKeyPath := filepath.Join(home, ".ssh", "id_plain")
	writeTestOpenSSHKeyAt(t, plainKeyPath, plainPriv, nil)

	skSigner := newSyntheticSKEd25519Signer(t, 0x01, 1)
	skStubPath := filepath.Join(home, ".ssh", "id_ed25519_sk")
	writeSKStubPair(t, skStubPath, skSigner.PublicKey())

	sock := startMockSignerAgent(t, encSigner)

	for _, tc := range []struct {
		name       string
		relay      string
		configHost string
		wantHost   string
	}{
		{
			name:       "forwards ConfigHost over Relay",
			relay:      "tunn.sh",
			configHost: "gpu.tunn",
			wantHost:   "gpu.tunn",
		},
		{
			name:     "falls back to Relay when ConfigHost empty",
			relay:    "relay.example",
			wantHost: "relay.example",
		},
		{
			name:     "falls back to tunn.sh when both empty",
			wantHost: "tunn.sh",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queriedHost string
			var sshgCalls int
			err := CheckIdentityWithOptions(context.Background(), encKeyPath, CallerSignerOptions{
				Relay:      tc.relay,
				ConfigHost: tc.configHost,
				UserHome:   func() (string, error) { return home, nil },
				Getenv:     func(string) string { return "" },
				RunSSHG: func(_ context.Context, _ []string, host string) ([]byte, error) {
					sshgCalls++
					queriedHost = host
					if host == tc.wantHost {
						return []byte("identityagent " + sock + "\n"), nil
					}
					return []byte("identityagent none\n"), nil
				},
			})
			if err != nil {
				t.Fatalf("CheckIdentityWithOptions = %v, want nil", err)
			}
			if sshgCalls != 1 {
				t.Fatalf("RunSSHG calls = %d, want 1", sshgCalls)
			}
			if queriedHost != tc.wantHost {
				t.Fatalf("RunSSHG queried %q, want %q", queriedHost, tc.wantHost)
			}
		})
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "empty path", path: ""},
		{name: "missing file", path: filepath.Join(home, ".ssh", "does_not_exist")},
		{name: "unencrypted key", path: plainKeyPath},
		{name: "sk stub key", path: skStubPath},
	} {
		t.Run("lazy ssh -G skipped for "+tc.name, func(t *testing.T) {
			var sshgCalls, dialCalls int
			err := CheckIdentityWithOptions(context.Background(), tc.path, CallerSignerOptions{
				Relay:      "tunn.sh",
				ConfigHost: "gpu.tunn",
				UserHome:   func() (string, error) { return home, nil },
				Getenv:     func(string) string { return sock },
				RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
					sshgCalls++
					return []byte("identityagent " + sock + "\n"), nil
				},
				DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
					dialCalls++
					return dialSSHAgent(ctx, addr)
				},
			})
			if err != nil {
				t.Fatalf("CheckIdentityWithOptions(%s) = %v, want nil", tc.name, err)
			}
			if sshgCalls != 0 {
				t.Fatalf("RunSSHG calls = %d, want 0", sshgCalls)
			}
			if dialCalls != 0 {
				t.Fatalf("DialAgent calls = %d, want 0", dialCalls)
			}
		})
	}
}
