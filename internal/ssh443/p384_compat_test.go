package ssh443

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func newTestECDSAP384Signer(t *testing.T) (*ecdsa.PrivateKey, ssh.Signer) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.PublicKey().Type(); got != ssh.KeyAlgoECDSA384 {
		t.Fatalf("signer key type = %q, want %q", got, ssh.KeyAlgoECDSA384)
	}
	return priv, s
}

// TestECDSAP384DiscoveryAndDial443 verifies that OpenSSH 10.7's default
// ecdsa-sha2-nistp384 key at ~/.ssh/id_ecdsa is discovered by
// ResolveCallerSigners (both via `ssh -G` default IdentityFile and fallback),
// signs X-Tunn-Auth cleanly, and authenticates end-to-end over :443.
func TestECDSAP384DiscoveryAndDial443(t *testing.T) {
	t.Parallel()

	t.Run("default_id_ecdsa_unencrypted_discovery_and_dial", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		p384Priv, p384Signer := newTestECDSAP384Signer(t)
		idPath := filepath.Join(home, ".ssh", "id_ecdsa")
		writeTestOpenSSHKeyAt(t, idPath, p384Priv, nil)

		for _, mode := range []struct {
			name    string
			runSSHG SSHGRunner
		}{
			{
				name: "ssh_g_default_identityfile",
				runSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
					return []byte("identityfile ~/.ssh/id_ed25519\nidentityfile ~/.ssh/id_ecdsa\n"), nil
				},
			},
			{
				name: "fallback_without_ssh_g",
				runSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
					return nil, errors.New("ssh unavailable")
				},
			},
		} {
			t.Run(mode.name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				signerOpts := CallerSignerOptions{
					Relay:    "tunn.sh",
					UserHome: func() (string, error) { return home, nil },
					Getenv:   func(string) string { return "" },
					RunSSHG:  mode.runSSHG,
					DialAgent: func(context.Context, string) (io.ReadWriteCloser, error) {
						return nil, errors.New("no agent")
					},
				}
				signers, cleanup, err := ResolveCallerSigners(ctx, signerOpts)
				if err != nil {
					t.Fatalf("ResolveCallerSigners: %v", err)
				}
				defer cleanup()

				if len(signers) != 1 {
					t.Fatalf("len(signers) = %d, want 1", len(signers))
				}
				if got := signers[0].PublicKey().Type(); got != ssh.KeyAlgoECDSA384 {
					t.Fatalf("discovered key type = %q, want %q", got, ssh.KeyAlgoECDSA384)
				}
				if !bytes.Equal(signers[0].PublicKey().Marshal(), p384Signer.PublicKey().Marshal()) {
					t.Fatal("discovered signer public key mismatch")
				}

				// End-to-end :443 WebSocket upgrade + inner SSH session exec.
				addr, hostKey := startRelay(t, p384Signer)
				conn, err := DialWithOptions(ctx, "ws://"+addr, DialOptions{
					Relay:         "tunn.sh",
					SignerOptions: &signerOpts,
				})
				if err != nil {
					t.Fatalf("DialWithOptions(P-384): %v", err)
				}
				defer conn.Close()

				cc, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
					User:            "tunn",
					Auth:            []ssh.AuthMethod{ssh.PublicKeys(signers[0])},
					HostKeyCallback: ssh.FixedHostKey(hostKey),
				})
				if err != nil {
					t.Fatalf("ssh.NewClientConn over :443 (P-384): %v", err)
				}
				cl := ssh.NewClient(cc, chans, reqs)
				defer cl.Close()

				sess, err := cl.NewSession()
				if err != nil {
					t.Fatal(err)
				}
				out, err := sess.Output("echo p384-443-ok")
				if err != nil || string(out) != "p384-443-ok\n" {
					t.Fatalf("exec over :443 = (%q, %v), want p384-443-ok", out, err)
				}
			})
		}
	})

	t.Run("passphrase_protected_id_ecdsa_with_agent", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		p384Priv, p384Signer := newTestECDSAP384Signer(t)
		idPath := filepath.Join(home, ".ssh", "id_ecdsa")
		writeTestOpenSSHKeyAt(t, idPath, p384Priv, []byte("p384-passphrase"))

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Without agent, CheckIdentity reports PassphraseProtectedError.
		err := CheckIdentityWithOptions(ctx, idPath, CallerSignerOptions{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			DialAgent: func(context.Context, string) (io.ReadWriteCloser, error) {
				return nil, errors.New("no agent")
			},
		})
		var perr *PassphraseProtectedError
		if !errors.As(err, &perr) {
			t.Fatalf("CheckIdentity(encrypted P-384, no agent) = %v, want *PassphraseProtectedError", err)
		}

		// With matching P-384 signer loaded in ssh-agent, both CheckIdentity
		// and DialWithOptions succeed cleanly.
		sock := startMockSignerAgent(t, p384Signer)
		signerOpts := CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent " + sock + "\nidentityfile ~/.ssh/id_ecdsa\n"), nil
			},
		}
		if err := CheckIdentityWithOptions(ctx, idPath, signerOpts); err != nil {
			t.Fatalf("CheckIdentity(encrypted P-384 + agent) = %v, want nil", err)
		}

		addr, _ := startRelay(t, p384Signer)
		conn, err := DialWithOptions(ctx, "ws://"+addr, DialOptions{
			Relay:         "tunn.sh",
			Identities:    []string{idPath},
			SignerOptions: &signerOpts,
		})
		if err != nil {
			t.Fatalf("DialWithOptions(encrypted P-384 + agent): %v", err)
		}
		_ = conn.Close()
	})

	t.Run("unknown_p384_rejected", func(t *testing.T) {
		t.Parallel()
		_, enrolled := newTestECDSAP384Signer(t)
		_, stranger := newTestECDSAP384Signer(t)
		addr, _ := startRelay(t, enrolled)

		if _, err := DialWS(context.Background(), addr, stranger); !errors.Is(err, errUnauthorized) {
			t.Fatalf("DialWS(unknown P-384) = %v, want errUnauthorized", err)
		}
	})
}
