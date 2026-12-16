package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func generateTestEd25519Key(t *testing.T) (ed25519.PrivateKey, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("NewPublicKey: %v", err)
	}
	return priv, sshPub
}

func writeTestOpenSSHKey(t *testing.T, path string, priv ed25519.PrivateKey, passphrase []byte) {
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
		t.Fatalf("MarshalPrivateKey: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

type trackingConn struct {
	net.Conn
	closed atomic.Int32
}

func (c *trackingConn) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

func newFakeAgentPipe(t *testing.T, keys ...ed25519.PrivateKey) (*trackingConn, func()) {
	t.Helper()
	kr := agent.NewKeyring()
	for _, k := range keys {
		if err := kr.Add(agent.AddedKey{PrivateKey: k}); err != nil {
			t.Fatalf("keyring Add: %v", err)
		}
	}
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.ServeAgent(kr, serverConn)
		_ = serverConn.Close()
	}()
	tc := &trackingConn{Conn: clientConn}
	return tc, func() {
		_ = serverConn.Close()
		_ = clientConn.Close()
		<-done
	}
}

func saveExitSignerSeams(t *testing.T) {
	t.Helper()
	origRun := exitRunSSHG
	origDial := exitDialAgent
	origHome := exitUserHome
	origEnv := exitGetenv
	t.Cleanup(func() {
		exitRunSSHG = origRun
		exitDialAgent = origDial
		exitUserHome = origHome
		exitGetenv = origEnv
	})
}

func TestDesktopExitSignerSourceAgentFirstAndCleanup(t *testing.T) {
	saveExitSignerSeams(t)

	home := t.TempDir()
	agentPriv, agentPub := generateTestEd25519Key(t)
	filePriv, filePub := generateTestEd25519Key(t)
	encPriv, _ := generateTestEd25519Key(t)

	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), filePriv, nil)
	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_encrypted"), encPriv, []byte("secret-pass"))

	fakeConn, stopAgent := newFakeAgentPipe(t, agentPriv)
	defer stopAgent()

	var dialedAddr string
	exitUserHome = func() (string, error) { return home, nil }
	exitGetenv = func(k string) string {
		if k == "MY_AGENT_SOCK" {
			return "/tmp/fake-agent.sock"
		}
		return ""
	}
	exitRunSSHG = func(ctx context.Context, relay string) ([]byte, error) {
		if relay != "tunn.sh" {
			t.Errorf("relay = %q, want tunn.sh", relay)
		}
		return []byte("IdentityAgent ${MY_AGENT_SOCK}\n" +
			"identityfile ~/.ssh/id_encrypted\n" +
			"identityfile ~/.ssh/id_ed25519\n" +
			"identityfile ~/.ssh/id_missing\n"), nil
	}
	exitDialAgent = func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
		dialedAddr = addr
		return fakeConn, nil
	}

	src := newDesktopExitSignerSource("tunn.sh")
	signers, cleanup, err := src(context.Background())
	if err != nil {
		t.Fatalf("SignerSource: %v", err)
	}
	if dialedAddr != "/tmp/fake-agent.sock" {
		t.Fatalf("dialedAddr = %q, want /tmp/fake-agent.sock", dialedAddr)
	}
	if len(signers) != 2 {
		t.Fatalf("len(signers) = %d, want 2 (agent + unencrypted file)", len(signers))
	}
	if !bytes.Equal(signers[0].PublicKey().Marshal(), agentPub.Marshal()) {
		t.Fatalf("signers[0] is not the agent key (agent-first ordering violated)")
	}
	if !bytes.Equal(signers[1].PublicKey().Marshal(), filePub.Marshal()) {
		t.Fatalf("signers[1] is not the file key")
	}
	if fakeConn.closed.Load() != 0 {
		t.Fatalf("agent conn closed before cleanup")
	}

	// Cleanup closes the agent socket once and is safe to call repeatedly.
	cleanup()
	cleanup()
	if got := fakeConn.closed.Load(); got != 1 {
		t.Fatalf("agent conn close count = %d, want 1", got)
	}
}

func TestDesktopExitSignerSourceIdentityAgentNone(t *testing.T) {
	saveExitSignerSeams(t)

	home := t.TempDir()
	filePriv, filePub := generateTestEd25519Key(t)
	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), filePriv, nil)

	agentDialed := false
	exitUserHome = func() (string, error) { return home, nil }
	exitGetenv = func(k string) string {
		if k == "SSH_AUTH_SOCK" {
			return "/tmp/should-not-be-used.sock"
		}
		return ""
	}
	exitRunSSHG = func(ctx context.Context, relay string) ([]byte, error) {
		return []byte("identityagent none\nidentityfile ~/.ssh/id_ed25519\n"), nil
	}
	exitDialAgent = func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
		agentDialed = true
		return nil, errors.New("unexpected dial")
	}

	src := newDesktopExitSignerSource("tunn.sh")
	signers, cleanup, err := src(context.Background())
	if err != nil {
		t.Fatalf("SignerSource: %v", err)
	}
	defer cleanup()

	if agentDialed {
		t.Fatal("agent was dialed despite IdentityAgent none")
	}
	if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), filePub.Marshal()) {
		t.Fatalf("unexpected signers: len=%d", len(signers))
	}
}

func TestDesktopExitSignerSourceSSHAuthSockAndTildeExpansion(t *testing.T) {
	saveExitSignerSeams(t)

	home := t.TempDir()
	agentPriv, _ := generateTestEd25519Key(t)

	t.Run("SSH_AUTH_SOCK keyword", func(t *testing.T) {
		fakeConn, stopAgent := newFakeAgentPipe(t, agentPriv)
		defer stopAgent()

		var dialed string
		exitUserHome = func() (string, error) { return home, nil }
		exitGetenv = func(k string) string {
			if k == "SSH_AUTH_SOCK" {
				return "/run/user/1000/ssh-agent.sock"
			}
			return ""
		}
		exitRunSSHG = func(ctx context.Context, relay string) ([]byte, error) {
			return []byte("identityagent SSH_AUTH_SOCK\n"), nil
		}
		exitDialAgent = func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
			dialed = addr
			return fakeConn, nil
		}

		signers, cleanup, err := newDesktopExitSignerSource("tunn.sh")(context.Background())
		if err != nil {
			t.Fatalf("SignerSource: %v", err)
		}
		cleanup()
		if dialed != "/run/user/1000/ssh-agent.sock" || len(signers) != 1 {
			t.Fatalf("dialed=%q len=%d", dialed, len(signers))
		}
	})

	t.Run("tilde agent path", func(t *testing.T) {
		fakeConn, stopAgent := newFakeAgentPipe(t, agentPriv)
		defer stopAgent()

		var dialed string
		exitUserHome = func() (string, error) { return home, nil }
		exitGetenv = func(string) string { return "" }
		exitRunSSHG = func(ctx context.Context, relay string) ([]byte, error) {
			return []byte("identityagent ~/.1password/agent.sock\n"), nil
		}
		exitDialAgent = func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
			dialed = addr
			return fakeConn, nil
		}

		signers, cleanup, err := newDesktopExitSignerSource("tunn.sh")(context.Background())
		if err != nil {
			t.Fatalf("SignerSource: %v", err)
		}
		cleanup()
		want := filepath.Join(home, ".1password", "agent.sock")
		if dialed != want || len(signers) != 1 {
			t.Fatalf("dialed=%q want=%q len=%d", dialed, want, len(signers))
		}
	})
}

func TestDesktopExitSignerSourceEmptyAgentClosesImmediately(t *testing.T) {
	saveExitSignerSeams(t)

	home := t.TempDir()
	filePriv, _ := generateTestEd25519Key(t)
	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), filePriv, nil)

	// Agent has 0 keys.
	fakeConn, stopAgent := newFakeAgentPipe(t)
	defer stopAgent()

	exitUserHome = func() (string, error) { return home, nil }
	exitGetenv = func(k string) string {
		if k == "SSH_AUTH_SOCK" {
			return "/tmp/empty-agent.sock"
		}
		return ""
	}
	exitRunSSHG = func(ctx context.Context, relay string) ([]byte, error) {
		return []byte("identityfile ~/.ssh/id_ed25519\n"), nil
	}
	exitDialAgent = func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
		return fakeConn, nil
	}

	signers, cleanup, err := newDesktopExitSignerSource("tunn.sh")(context.Background())
	if err != nil {
		t.Fatalf("SignerSource: %v", err)
	}
	if len(signers) != 1 {
		t.Fatalf("len(signers) = %d, want 1", len(signers))
	}
	// Empty agent connection must already be closed before cleanup is called.
	if fakeConn.closed.Load() != 1 {
		t.Fatalf("empty agent conn close count = %d, want 1", fakeConn.closed.Load())
	}
	cleanup()
}

func TestDesktopExitSignerSourceNoSignersError(t *testing.T) {
	saveExitSignerSeams(t)

	home := t.TempDir()
	encPriv, _ := generateTestEd25519Key(t)
	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), encPriv, []byte("locked"))

	exitUserHome = func() (string, error) { return home, nil }
	exitGetenv = func(string) string { return "" }
	exitRunSSHG = func(ctx context.Context, relay string) ([]byte, error) {
		return []byte("identityagent none\nidentityfile ~/.ssh/id_ed25519\n"), nil
	}
	exitDialAgent = func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
		return nil, errors.New("no agent")
	}

	signers, cleanup, err := newDesktopExitSignerSource("tunn.sh")(context.Background())
	if err == nil {
		t.Fatalf("expected error when no usable signers exist, got signers=%d", len(signers))
	}
	if cleanup != nil {
		cleanup()
	}
}

func TestBuildSSHGArgsMultiTokenAndRelayPort(t *testing.T) {
	saveExitSignerSeams(t)

	cases := []struct {
		name     string
		tunnSSH  string
		relay    string
		wantBin  string
		wantArgs []string
	}{
		{
			name:     "default ssh bare host",
			tunnSSH:  "",
			relay:    "tunn.sh",
			wantBin:  "ssh",
			wantArgs: []string{"-G", "tunn.sh"},
		},
		{
			name:     "host with default port 22 omits -p",
			tunnSSH:  "",
			relay:    "tunn.sh:22",
			wantBin:  "ssh",
			wantArgs: []string{"-G", "tunn.sh"},
		},
		{
			name:     "host with custom port passes -p",
			tunnSSH:  "",
			relay:    "relay.example.com:2222",
			wantBin:  "ssh",
			wantArgs: []string{"-G", "-p", "2222", "relay.example.com"},
		},
		{
			name:     "multi-token TUNN_SSH with host:port",
			tunnSSH:  "/usr/bin/ssh -F /tmp/custom_config -o LogLevel=ERROR",
			relay:    "127.0.0.1:2202",
			wantBin:  "/usr/bin/ssh",
			wantArgs: []string{"-F", "/tmp/custom_config", "-o", "LogLevel=ERROR", "-G", "-p", "2202", "127.0.0.1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exitGetenv = func(k string) string {
				if k == "TUNN_SSH" {
					return tc.tunnSSH
				}
				return ""
			}
			gotBin, gotArgs := buildSSHGArgs(tc.relay)
			if gotBin != tc.wantBin || !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("buildSSHGArgs(%q) = (%q, %v), want (%q, %v)", tc.relay, gotBin, gotArgs, tc.wantBin, tc.wantArgs)
			}
		})
	}
}
