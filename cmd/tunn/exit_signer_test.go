package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"tunn.sh/internal/ssh443/sshresolve"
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

type mockExitAgent struct {
	signers []ssh.Signer
}

func (m *mockExitAgent) List() ([]*agent.Key, error) {
	out := make([]*agent.Key, 0, len(m.signers))
	for _, s := range m.signers {
		pub := s.PublicKey()
		out = append(out, &agent.Key{Format: pub.Type(), Blob: pub.Marshal()})
	}
	return out, nil
}
func (m *mockExitAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return m.SignWithFlags(key, data, 0)
}
func (m *mockExitAgent) SignWithFlags(key ssh.PublicKey, data []byte, _ agent.SignatureFlags) (*ssh.Signature, error) {
	want := key.Marshal()
	for _, s := range m.signers {
		if bytes.Equal(s.PublicKey().Marshal(), want) {
			return s.Sign(rand.Reader, data)
		}
	}
	return nil, errors.New("key not found")
}
func (m *mockExitAgent) Add(agent.AddedKey) error       { return errors.New("unsupported") }
func (m *mockExitAgent) Remove(ssh.PublicKey) error     { return errors.New("unsupported") }
func (m *mockExitAgent) RemoveAll() error               { return errors.New("unsupported") }
func (m *mockExitAgent) Lock([]byte) error              { return errors.New("unsupported") }
func (m *mockExitAgent) Unlock([]byte) error            { return errors.New("unsupported") }
func (m *mockExitAgent) Signers() ([]ssh.Signer, error) { return m.signers, nil }

type fakeSKEdSigner struct {
	pub  ssh.PublicKey
	priv ed25519.PrivateKey
}

func newFakeSKEdSigner(t *testing.T) ssh.Signer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wire := ssh.Marshal(struct {
		Name        string
		KeyBytes    []byte
		Application string
	}{ssh.KeyAlgoSKED25519, []byte(pub), "ssh:"})
	sshPub, err := ssh.ParsePublicKey(wire)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeSKEdSigner{pub: sshPub, priv: priv}
}

func (s *fakeSKEdSigner) PublicKey() ssh.PublicKey { return s.pub }
func (s *fakeSKEdSigner) Sign(_ io.Reader, data []byte) (*ssh.Signature, error) {
	appDigest := sha256.Sum256([]byte("ssh:"))
	dataDigest := sha256.Sum256(data)
	orig := ssh.Marshal(struct {
		AppDigest  []byte `ssh:"rest"`
		Flags      byte
		Counter    uint32
		DataDigest []byte `ssh:"rest"`
	}{appDigest[:], 0x01, 1, dataDigest[:]})
	return &ssh.Signature{
		Format: ssh.KeyAlgoSKED25519,
		Blob:   ed25519.Sign(s.priv, orig),
		Rest: ssh.Marshal(struct {
			Flags   byte
			Counter uint32
		}{0x01, 1}),
	}, nil
}

func newFakeSignerAgentPipe(t *testing.T, signers ...ssh.Signer) (*trackingConn, func()) {
	t.Helper()
	ag := &mockExitAgent{signers: signers}
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.ServeAgent(ag, serverConn)
		_ = serverConn.Close()
	}()
	tc := &trackingConn{Conn: clientConn}
	return tc, func() {
		_ = serverConn.Close()
		_ = clientConn.Close()
		<-done
	}
}

func TestDesktopExitSignerSourceAgentFirstAndCleanup(t *testing.T) {
	home := t.TempDir()
	agentPriv, agentPub := generateTestEd25519Key(t)
	filePriv, filePub := generateTestEd25519Key(t)
	encPriv, _ := generateTestEd25519Key(t)

	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), filePriv, nil)
	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_encrypted"), encPriv, []byte("secret-pass"))

	fakeConn, stopAgent := newFakeAgentPipe(t, agentPriv)
	defer stopAgent()

	var dialedAddr string
	src := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
		UserHome: func() (string, error) { return home, nil },
		Getenv: func(k string) string {
			if k == "MY_AGENT_SOCK" {
				return "/tmp/fake-agent.sock"
			}
			return ""
		},
		RunSSHG: func(ctx context.Context, host string) ([]byte, error) {
			if host != sshresolve.DefaultTargetProbeHost {
				t.Errorf("host = %q, want %q", host, sshresolve.DefaultTargetProbeHost)
			}
			return []byte("IdentityAgent ${MY_AGENT_SOCK}\n" +
				"identityfile ~/.ssh/id_encrypted\n" +
				"identityfile ~/.ssh/id_ed25519\n" +
				"identityfile ~/.ssh/id_missing\n"), nil
		},
		DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
			dialedAddr = addr
			return fakeConn, nil
		},
	})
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
	home := t.TempDir()
	filePriv, filePub := generateTestEd25519Key(t)
	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), filePriv, nil)

	agentDialed := false
	src := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
		UserHome: func() (string, error) { return home, nil },
		Getenv: func(k string) string {
			if k == "SSH_AUTH_SOCK" {
				return "/tmp/should-not-be-used.sock"
			}
			return ""
		},
		RunSSHG: func(ctx context.Context, relay string) ([]byte, error) {
			return []byte("identityagent none\nidentityfile ~/.ssh/id_ed25519\n"), nil
		},
		DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
			agentDialed = true
			return nil, errors.New("unexpected dial")
		},
	})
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
	home := t.TempDir()
	agentPriv, _ := generateTestEd25519Key(t)

	t.Run("SSH_AUTH_SOCK keyword", func(t *testing.T) {
		fakeConn, stopAgent := newFakeAgentPipe(t, agentPriv)
		defer stopAgent()

		var dialed string
		signers, cleanup, err := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
			UserHome: func() (string, error) { return home, nil },
			Getenv: func(k string) string {
				if k == "SSH_AUTH_SOCK" {
					return "/run/user/1000/ssh-agent.sock"
				}
				return ""
			},
			RunSSHG: func(ctx context.Context, relay string) ([]byte, error) {
				return []byte("identityagent SSH_AUTH_SOCK\n"), nil
			},
			DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
				dialed = addr
				return fakeConn, nil
			},
		})(context.Background())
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
		signers, cleanup, err := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(ctx context.Context, relay string) ([]byte, error) {
				return []byte("identityagent ~/.1password/agent.sock\n"), nil
			},
			DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
				dialed = addr
				return fakeConn, nil
			},
		})(context.Background())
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
	home := t.TempDir()
	filePriv, _ := generateTestEd25519Key(t)
	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), filePriv, nil)

	// Agent has 0 keys.
	fakeConn, stopAgent := newFakeAgentPipe(t)
	defer stopAgent()

	signers, cleanup, err := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
		UserHome: func() (string, error) { return home, nil },
		Getenv: func(k string) string {
			if k == "SSH_AUTH_SOCK" {
				return "/tmp/empty-agent.sock"
			}
			return ""
		},
		RunSSHG: func(ctx context.Context, relay string) ([]byte, error) {
			return []byte("identityfile ~/.ssh/id_ed25519\n"), nil
		},
		DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
			return fakeConn, nil
		},
	})(context.Background())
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
	home := t.TempDir()
	encPriv, _ := generateTestEd25519Key(t)
	writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), encPriv, []byte("locked"))

	signers, cleanup, err := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "" },
		RunSSHG: func(ctx context.Context, relay string) ([]byte, error) {
			return []byte("identityagent none\nidentityfile ~/.ssh/id_ed25519\n"), nil
		},
		DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
			return nil, errors.New("no agent")
		},
	})(context.Background())
	if err == nil {
		t.Fatalf("expected error when no usable signers exist, got signers=%d", len(signers))
	}
	if cleanup != nil {
		cleanup()
	}
}

func TestDesktopExitSignerSourceIdentitiesOnlyAndSKOrder(t *testing.T) {
	home := t.TempDir()

	softPriv, softPub := generateTestEd25519Key(t)
	softSigner, err := ssh.NewSignerFromKey(softPriv)
	if err != nil {
		t.Fatal(err)
	}
	skSigner := newFakeSKEdSigner(t)

	// 1. Normal mode: non-matched sk-* key in agent is placed LAST even though
	//    it appears first in the agent list.
	{
		fakeConn, stopAgent := newFakeSignerAgentPipe(t, skSigner, softSigner)
		defer stopAgent()

		signers, cleanup, err := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(ctx context.Context, relay string) ([]byte, error) {
				return []byte("identityagent /tmp/agent.sock\n"), nil
			},
			DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
				return fakeConn, nil
			},
		})(context.Background())
		if err != nil {
			t.Fatalf("SignerSource: %v", err)
		}
		defer cleanup()
		if len(signers) != 2 {
			t.Fatalf("len(signers) = %d, want 2", len(signers))
		}
		if !bytes.Equal(signers[0].PublicKey().Marshal(), softPub.Marshal()) {
			t.Fatal("expected non-sk key first")
		}
		if !bytes.Equal(signers[1].PublicKey().Marshal(), skSigner.PublicKey().Marshal()) {
			t.Fatal("expected non-matched sk-* key last")
		}
	}

	// 2. IdentitiesOnly yes excludes unrelated agent keys and matches SK .pub.
	skStub := filepath.Join(home, ".ssh", "id_ed25519_sk")
	if err := os.MkdirAll(filepath.Dir(skStub), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skStub, []byte("not-parseable-sk-stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skStub+".pub", ssh.MarshalAuthorizedKey(skSigner.PublicKey()), 0o644); err != nil {
		t.Fatal(err)
	}
	{
		fakeConn, stopAgent := newFakeSignerAgentPipe(t, softSigner, skSigner)
		defer stopAgent()

		signers, cleanup, err := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(ctx context.Context, relay string) ([]byte, error) {
				return []byte("identityagent /tmp/agent.sock\nidentitiesonly yes\nidentityfile ~/.ssh/id_ed25519_sk\n"), nil
			},
			DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
				return fakeConn, nil
			},
		})(context.Background())
		if err != nil {
			t.Fatalf("SignerSource(IdentitiesOnly): %v", err)
		}
		defer cleanup()
		if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), skSigner.PublicKey().Marshal()) {
			t.Fatalf("IdentitiesOnly returned len=%d, want only skSigner", len(signers))
		}
	}
}

func TestBuildSSHGArgsMultiTokenAndRelayPort(t *testing.T) {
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
			gotBin, gotArgs := sshresolve.BuildSSHGArgs(strings.Fields(tc.tunnSSH), tc.relay)
			if gotBin != tc.wantBin || !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("BuildSSHGArgs(%q, %q) = (%q, %v), want (%q, %v)", tc.tunnSSH, tc.relay, gotBin, gotArgs, tc.wantBin, tc.wantArgs)
			}
		})
	}
}

func TestDesktopExitSignerSourceUsesHostTunnNotRelay(t *testing.T) {
	home := t.TempDir()
	hostPriv, hostPub := generateTestEd25519Key(t)
	hostKeyPath := filepath.Join(home, "host_ed25519")
	writeTestOpenSSHKey(t, hostKeyPath, hostPriv, nil)

	touchPriv, _ := generateTestEd25519Key(t)
	fakeConn, stopAgent := newFakeAgentPipe(t, touchPriv)
	defer stopAgent()

	var queriedHost string
	agentDialed := false
	src := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "/tmp/touchid.sock" },
		RunSSHG: func(_ context.Context, host string) ([]byte, error) {
			queriedHost = host
			if host == "tunn.sh" {
				return []byte("identityagent /tmp/touchid.sock\n"), nil
			}
			return []byte("identityfile " + hostKeyPath + "\nidentitiesonly yes\nidentityagent none\n"), nil
		},
		DialAgent: func(context.Context, string) (io.ReadWriteCloser, error) {
			agentDialed = true
			return fakeConn, nil
		},
	})
	signers, cleanup, err := src(context.Background())
	if err != nil {
		t.Fatalf("SignerSource: %v", err)
	}
	defer cleanup()

	if queriedHost != sshresolve.DefaultTargetProbeHost {
		t.Fatalf("queriedHost = %q, want %q", queriedHost, sshresolve.DefaultTargetProbeHost)
	}
	if agentDialed {
		t.Fatal("unexpectedly dialed Touch ID agent despite Host *.tunn IdentityAgent none")
	}
	if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), hostPub.Marshal()) {
		t.Fatalf("signers len=%d, want only host_ed25519", len(signers))
	}
}

type wedgedExitAgent struct {
	signers   []ssh.Signer
	stallList bool
	stallSign bool
	unblock   chan struct{}
}

func (a *wedgedExitAgent) List() ([]*agent.Key, error) {
	if a.stallList {
		<-a.unblock
		return nil, errors.New("aborted")
	}
	out := make([]*agent.Key, 0, len(a.signers))
	for _, s := range a.signers {
		pub := s.PublicKey()
		out = append(out, &agent.Key{Format: pub.Type(), Blob: pub.Marshal()})
	}
	return out, nil
}
func (a *wedgedExitAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return a.SignWithFlags(key, data, 0)
}
func (a *wedgedExitAgent) SignWithFlags(key ssh.PublicKey, data []byte, _ agent.SignatureFlags) (*ssh.Signature, error) {
	if a.stallSign {
		<-a.unblock
		return nil, errors.New("aborted")
	}
	for _, s := range a.signers {
		if bytes.Equal(s.PublicKey().Marshal(), key.Marshal()) {
			return s.Sign(rand.Reader, data)
		}
	}
	return nil, errors.New("not found")
}
func (a *wedgedExitAgent) Add(agent.AddedKey) error       { return errors.New("unsupported") }
func (a *wedgedExitAgent) Remove(ssh.PublicKey) error     { return errors.New("unsupported") }
func (a *wedgedExitAgent) RemoveAll() error               { return errors.New("unsupported") }
func (a *wedgedExitAgent) Lock([]byte) error              { return errors.New("unsupported") }
func (a *wedgedExitAgent) Unlock([]byte) error            { return errors.New("unsupported") }
func (a *wedgedExitAgent) Signers() ([]ssh.Signer, error) { return a.signers, nil }

func newWedgedExitAgentPipe(t *testing.T, ag *wedgedExitAgent) *trackingConn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.ServeAgent(ag, serverConn)
		_ = serverConn.Close()
	}()
	t.Cleanup(func() {
		select {
		case <-ag.unblock:
		default:
			close(ag.unblock)
		}
		_ = serverConn.Close()
		_ = clientConn.Close()
		<-done
	})
	return &trackingConn{Conn: clientConn}
}

func TestDesktopExitSignerSourceWedgedAgentListAndSign(t *testing.T) {
	t.Run("wedged_list_falls_back_to_identityfile_within_budget", func(t *testing.T) {
		home := t.TempDir()
		filePriv, filePub := generateTestEd25519Key(t)
		writeTestOpenSSHKey(t, filepath.Join(home, ".ssh", "id_ed25519"), filePriv, nil)

		ag := &wedgedExitAgent{stallList: true, unblock: make(chan struct{})}
		fakeConn := newWedgedExitAgentPipe(t, ag)

		src := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ string) ([]byte, error) {
				return []byte("identityagent /tmp/wedged.sock\nidentityfile ~/.ssh/id_ed25519\n"), nil
			},
			DialAgent: func(_ context.Context, _ string) (io.ReadWriteCloser, error) {
				return fakeConn, nil
			},
		})

		ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		defer cancel()
		signers, cleanup, err := src(ctx)
		if err != nil {
			t.Fatalf("SignerSource: %v", err)
		}
		defer cleanup()
		if ctx.Err() != nil {
			t.Fatalf("ctx expired (%v) before fallback signer could authenticate", ctx.Err())
		}
		if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), filePub.Marshal()) {
			t.Fatalf("signers len=%d, want on-disk id_ed25519", len(signers))
		}
		if fakeConn.closed.Load() != 1 {
			t.Fatalf("wedged agent conn close count = %d, want 1", fakeConn.closed.Load())
		}
	})

	t.Run("wedged_sign_unblocks_on_ctx_cancel", func(t *testing.T) {
		home := t.TempDir()
		priv, _ := generateTestEd25519Key(t)
		signer, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		ag := &wedgedExitAgent{signers: []ssh.Signer{signer}, stallSign: true, unblock: make(chan struct{})}
		fakeConn := newWedgedExitAgentPipe(t, ag)

		src := newDesktopExitSignerSourceWithDeps("tunn.sh", exitSignerDeps{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ string) ([]byte, error) {
				return []byte("identityagent /tmp/wedged-sign.sock\n"), nil
			},
			DialAgent: func(_ context.Context, _ string) (io.ReadWriteCloser, error) {
				return fakeConn, nil
			},
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		signers, cleanup, err := src(ctx)
		if err != nil {
			t.Fatalf("SignerSource: %v", err)
		}
		defer cleanup()
		if len(signers) != 1 {
			t.Fatalf("len(signers) = %d, want 1", len(signers))
		}

		done := make(chan error, 1)
		go func() {
			_, err := signers[0].Sign(rand.Reader, []byte("exit-auth-payload"))
			done <- err
		}()

		time.AfterFunc(80*time.Millisecond, cancel)
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("Sign() unexpectedly succeeded after ctx cancel")
			}
		case <-time.After(time.Second):
			t.Fatal("Sign() deadlocked despite ctx cancellation")
		}
		cleanup()
		if got := fakeConn.closed.Load(); got != 1 {
			t.Fatalf("agent conn close count = %d, want 1", got)
		}
	})
}
