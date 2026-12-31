package ssh443

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

type trackingPipeConn struct {
	net.Conn
	closed atomic.Int32
}

func (c *trackingPipeConn) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

// stallingAgent stalls forever in List() and/or Sign() until the underlying
// connection is closed.
type stallingAgent struct {
	unsupportedAgentOps
	signers   []ssh.Signer
	stallList bool
	stallSign bool
	unblock   chan struct{}
}

func (a *stallingAgent) List() ([]*agent.Key, error) {
	if a.stallList {
		<-a.unblock
		return nil, errors.New("aborted")
	}
	return listAgentSigners(a.signers), nil
}

func (a *stallingAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return a.SignWithFlags(key, data, 0)
}

func (a *stallingAgent) SignWithFlags(key ssh.PublicKey, data []byte, _ agent.SignatureFlags) (*ssh.Signature, error) {
	if a.stallSign {
		<-a.unblock
		return nil, errors.New("aborted")
	}
	return signWithAgentSigners(a.signers, key, data)
}

func newStallingAgentConn(t *testing.T, ag *stallingAgent) *trackingPipeConn {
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
	return &trackingPipeConn{Conn: clientConn}
}

func TestResolveCallerSignersWedgedAgentListFallsBackToIdentityFile(t *testing.T) {
	home := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fileSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	writeTestOpenSSHKeyAt(t, filepath.Join(home, ".ssh", "id_ed25519"), priv, nil)

	ag := &stallingAgent{stallList: true, unblock: make(chan struct{})}
	tc := newStallingAgentConn(t, ag)

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()

	type res struct {
		signers []ssh.Signer
		cleanup func()
		err     error
	}
	ch := make(chan res, 1)
	go func() {
		s, c, e := ResolveCallerSigners(ctx, CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent /tmp/wedged.sock\nidentityfile ~/.ssh/id_ed25519\n"), nil
			},
			DialAgent: func(_ context.Context, _ string) (io.ReadWriteCloser, error) {
				return tc, nil
			},
		})
		ch <- res{s, c, e}
	}()

	select {
	case r := <-ch:
		if r.cleanup != nil {
			defer r.cleanup()
		}
		if r.err != nil {
			t.Fatalf("ResolveCallerSigners err = %v, want fallback to on-disk id_ed25519", r.err)
		}
		if ctx.Err() != nil {
			t.Fatalf("parent ctx expired (%v) before IdentityFile fallback could use it", ctx.Err())
		}
		if len(r.signers) != 1 || !bytes.Equal(r.signers[0].PublicKey().Marshal(), fileSigner.PublicKey().Marshal()) {
			t.Fatalf("signers len=%d, want on-disk id_ed25519", len(r.signers))
		}
		if tc.closed.Load() != 1 {
			t.Fatalf("wedged agent conn close count = %d, want 1", tc.closed.Load())
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("ResolveCallerSigners deadlocked on wedged ssh-agent List()")
	}
}

func TestResolveCallerSignersWedgedAgentSignRespectsCtxCancel(t *testing.T) {
	home := t.TempDir()
	agentSigner := testSigner(t)
	ag := &stallingAgent{signers: []ssh.Signer{agentSigner}, stallSign: true, unblock: make(chan struct{})}
	tc := newStallingAgentConn(t, ag)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	signers, cleanup, err := ResolveCallerSigners(ctx, CallerSignerOptions{
		Relay:    "tunn.sh",
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "" },
		RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte("identityagent /tmp/wedged-sign.sock\n"), nil
		},
		DialAgent: func(_ context.Context, _ string) (io.ReadWriteCloser, error) {
			return tc, nil
		},
	})
	if err != nil {
		t.Fatalf("ResolveCallerSigners: %v", err)
	}
	defer cleanup()
	if len(signers) != 1 {
		t.Fatalf("len(signers) = %d, want 1", len(signers))
	}

	signDone := make(chan error, 1)
	go func() {
		_, err := signers[0].Sign(rand.Reader, []byte("challenge-payload"))
		signDone <- err
	}()

	time.AfterFunc(80*time.Millisecond, cancel)

	select {
	case err := <-signDone:
		if err == nil {
			t.Fatal("Sign() unexpectedly succeeded after ctx cancel")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("signer.Sign() deadlocked on wedged ssh-agent despite ctx cancellation")
	}

	cleanup()
	if got := tc.closed.Load(); got != 1 {
		t.Fatalf("agent conn close count = %d, want 1", got)
	}
}

func TestExpandSSHPathLiteralDollarAndOpenSSHTokens(t *testing.T) {
	home := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wantSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	dollarKey := filepath.Join(home, "corp$1", "id_$ed25519")
	writeTestOpenSSHKeyAt(t, dollarKey, priv, nil)

	pctKey := filepath.Join(home, ".ssh", "key%1")
	writeTestOpenSSHKeyAt(t, pctKey, priv, nil)

	t.Run("IdentityFile_preserves_literal_dollar", func(t *testing.T) {
		signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv: func(k string) string {
				if k == "1" || k == "ed25519" {
					return "WRONG"
				}
				return ""
			},
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent none\nidentitiesonly yes\nidentityfile " + dollarKey + "\n"), nil
			},
		})
		if err != nil {
			t.Fatalf("ResolveCallerSigners(literal $ path %q): %v", dollarKey, err)
		}
		defer cleanup()
		if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), wantSigner.PublicKey().Marshal()) {
			t.Fatalf("unexpected signers for literal $ path")
		}
	})

	t.Run("IdentityFile_expands_percent_d_and_double_percent", func(t *testing.T) {
		signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent none\nidentitiesonly yes\nidentityfile %d/.ssh/key%%1\n"), nil
			},
		})
		if err != nil {
			t.Fatalf("ResolveCallerSigners(%%d/.ssh/key%%%%1): %v", err)
		}
		defer cleanup()
		if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), wantSigner.PublicKey().Marshal()) {
			t.Fatalf("unexpected signers for %%d/%%%% path")
		}
	})

	t.Run("IdentityAgent_expands_braced_env_only_not_bare_dollar", func(t *testing.T) {
		getenv := func(k string) string {
			if k == "AGENT_DIR" {
				return "/run/user/1000"
			}
			if k == "BARE" {
				return "WRONG"
			}
			return ""
		}
		gotBraced := resolveIdentityAgentPath(SSHGConfig{
			IdentityAgentSet: true,
			IdentityAgent:    "${AGENT_DIR}/agent$BARE.sock",
		}, home, getenv)
		wantBraced := "/run/user/1000/agent$BARE.sock"
		if gotBraced != wantBraced {
			t.Fatalf("resolveIdentityAgentPath = %q, want %q", gotBraced, wantBraced)
		}

		gotPctD := resolveIdentityAgentPath(SSHGConfig{
			IdentityAgentSet: true,
			IdentityAgent:    "%d/.1password/agent%%1.sock",
		}, home, getenv)
		wantPctD := filepath.Join(home, ".1password", "agent%1.sock")
		if gotPctD != wantPctD {
			t.Fatalf("resolveIdentityAgentPath(%%d) = %q, want %q", gotPctD, wantPctD)
		}
	})
}

func TestResolveCallerSignersWedgedAgentListRespectsCtxCancel(t *testing.T) {
	home := t.TempDir()
	ag := &stallingAgent{stallList: true, unblock: make(chan struct{})}
	tc := newStallingAgentConn(t, ag)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(80*time.Millisecond, cancel)

	start := time.Now()
	_, cleanup, err := ResolveCallerSigners(ctx, CallerSignerOptions{
		Relay:    "tunn.sh",
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "" },
		RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte("identityagent /tmp/wedged-cancel.sock\n"), nil
		},
		DialAgent: func(_ context.Context, _ string) (io.ReadWriteCloser, error) {
			return tc, nil
		},
	})
	elapsed := time.Since(start)
	if cleanup != nil {
		cleanup()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveCallerSigners err = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("cancel took %v, want < 1s", elapsed)
	}
	if got := tc.closed.Load(); got != 1 {
		t.Fatalf("wedged agent conn close count = %d, want 1", got)
	}
}

func TestDialWithOptionsWedgedAgentSignRespectsCtxCancel(t *testing.T) {
	home := t.TempDir()
	agentSigner := testSigner(t)
	wsURL := startEdgeHTTPAuthServer(t, agentSigner.PublicKey())

	ag := &stallingAgent{signers: []ssh.Signer{agentSigner}, stallSign: true, unblock: make(chan struct{})}
	tc := newStallingAgentConn(t, ag)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	conn, err := DialWithOptions(ctx, wsURL, DialOptions{
		Relay: "tunn.sh",
		SignerOptions: &CallerSignerOptions{
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent /tmp/wedged-dial.sock\n"), nil
			},
			DialAgent: func(_ context.Context, _ string) (io.ReadWriteCloser, error) {
				return tc, nil
			},
		},
	})
	elapsed := time.Since(start)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("DialWithOptions unexpectedly succeeded with wedged agent Sign()")
	}
	if err == nil {
		t.Fatal("DialWithOptions returned nil error")
	}
	if elapsed > time.Second {
		t.Fatalf("DialWithOptions wedged Sign() took %v, want < 1s", elapsed)
	}
	if got := tc.closed.Load(); got != 1 {
		t.Fatalf("wedged agent conn close count = %d, want 1", got)
	}
}

func TestExpandSSHPathMatrix(t *testing.T) {
	t.Parallel()
	home := filepath.Join(string(filepath.Separator), "home", "alice")
	getenv := func(k string) string {
		switch k {
		case "HOME":
			return "/wrong/env/home"
		case "SOCK":
			return "/run/user/1000/agent.sock"
		case "DIR":
			return "/run/user/1000"
		case "KEYS":
			return "SHOULD_NOT_EXPAND"
		default:
			return ""
		}
	}

	idCases := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"~", home},
		{"~/.ssh/id_ed25519", filepath.Join(home, ".ssh", "id_ed25519")},
		{`~\.ssh\id_ed25519`, filepath.Join(home, ".ssh", "id_ed25519")},
		{"%d", home},
		{"%d/.ssh/id_ed25519", filepath.Join(home, ".ssh", "id_ed25519")},
		{`%d\.ssh\id_ed25519`, filepath.Join(home, ".ssh", "id_ed25519")},
		{"%d/.ssh/key%%1", filepath.Join(home, ".ssh", "key%1")},
		{"%%d/.ssh/id_ed25519", "%d/.ssh/id_ed25519"},
		{`C:\Users\dev\$KEYS\id_ed25519`, `C:\Users\dev\$KEYS\id_ed25519`},
		{`C:\Users\dev\${KEYS}\id_ed25519`, `C:\Users\dev\${KEYS}\id_ed25519`},
		{"~/keys/my$KEYS/id_${HOME}", filepath.Join(home, "keys", "my$KEYS", "id_${HOME}")},
	}
	for _, tc := range idCases {
		if got := ExpandSSHPath(tc.raw, home); got != tc.want {
			t.Errorf("ExpandSSHPath(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	agentCases := []struct {
		raw  string
		want string
	}{
		{"${SOCK}", "/run/user/1000/agent.sock"},
		{"${DIR}/agent$KEYS.sock", "/run/user/1000/agent$KEYS.sock"},
		{`\\.\pipe\agent$KEYS`, `\\.\pipe\agent$KEYS`},
		{"%d/.1password/agent%%1.sock", filepath.Join(home, ".1password", "agent%1.sock")},
		{"~/.1password/agent.sock", filepath.Join(home, ".1password", "agent.sock")},
		{"${UNSET_VAR}", ""},
		{"${}", "${}"},
		{"${UNCLOSED", "${UNCLOSED"},
	}
	for _, tc := range agentCases {
		if got := expandIdentityAgentPath(tc.raw, home, getenv); got != tc.want {
			t.Errorf("expandIdentityAgentPath(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
func TestResolveIdentityAgentPathSSHAuthSockFallback(t *testing.T) {
	t.Parallel()
	const winPipe = `\\.\pipe\openssh-ssh-agent`
	home := filepath.Join(string(filepath.Separator), "home", "alice")
	defaultWin := func() string { return winPipe }
	emptyEnv := func(string) string { return "" }
	customEnv := func(k string) string {
		switch k {
		case "SSH_AUTH_SOCK":
			return "/tmp/env-agent.sock"
		case "CUSTOM_DIR":
			return "/run/user/1000"
		default:
			return ""
		}
	}

	cases := []struct {
		name   string
		cfg    SSHGConfig
		getenv func(string) string
		want   string
	}{
		{
			name:   "SSH_AUTH_SOCK_empty_falls_back_to_default_agent",
			cfg:    SSHGConfig{IdentityAgentSet: true, IdentityAgent: "SSH_AUTH_SOCK"},
			getenv: emptyEnv,
			want:   winPipe,
		},
		{
			name:   "SSH_AUTH_SOCK_set_uses_env",
			cfg:    SSHGConfig{IdentityAgentSet: true, IdentityAgent: "SSH_AUTH_SOCK"},
			getenv: customEnv,
			want:   "/tmp/env-agent.sock",
		},
		{
			name:   "none_disables_agent_even_with_default_and_env",
			cfg:    SSHGConfig{IdentityAgentSet: true, IdentityAgent: "none"},
			getenv: customEnv,
			want:   "",
		},
		{
			name:   "NONE_uppercase_disables_agent",
			cfg:    SSHGConfig{IdentityAgentSet: true, IdentityAgent: "NONE"},
			getenv: emptyEnv,
			want:   "",
		},
		{
			name:   "explicit_braced_env_custom_path",
			cfg:    SSHGConfig{IdentityAgentSet: true, IdentityAgent: "${CUSTOM_DIR}/1p.sock"},
			getenv: customEnv,
			want:   "/run/user/1000/1p.sock",
		},
		{
			name:   "explicit_windows_named_pipe",
			cfg:    SSHGConfig{IdentityAgentSet: true, IdentityAgent: `\\.\pipe\custom-agent`},
			getenv: emptyEnv,
			want:   `\\.\pipe\custom-agent`,
		},
		{
			name:   "unset_identityagent_uses_default_when_env_empty",
			cfg:    SSHGConfig{},
			getenv: emptyEnv,
			want:   winPipe,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveIdentityAgentPathWithDefault(tc.cfg, home, tc.getenv, defaultWin)
			if got != tc.want {
				t.Errorf("resolveIdentityAgentPathWithDefault(%+v) = %q, want %q", tc.cfg, got, tc.want)
			}
		})
	}
}

func TestExpandSSHPathInExplicitIdentityAndCheckIdentity(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wantSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(home, ".ssh", "key%1")
	writeTestOpenSSHKeyAt(t, keyPath, priv, nil)

	signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
		Identities: []string{"%d/.ssh/key%%1"},
		UserHome:   func() (string, error) { return home, nil },
		Getenv:     func(string) string { return "" },
		RunSSHG:    func(context.Context, []string, string) ([]byte, error) { return nil, errors.New("unused") },
	})
	if err != nil {
		t.Fatalf("ResolveCallerSigners(%%d/.ssh/key%%%%1): %v", err)
	}
	defer cleanup()
	if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), wantSigner.PublicKey().Marshal()) {
		t.Fatalf("signers len=%d, want matching key", len(signers))
	}

	encPath := filepath.Join(home, ".ssh", "enc%1")
	writeTestOpenSSHKeyAt(t, encPath, priv, []byte("passphrase"))
	err = CheckIdentityWithOptions(context.Background(), "%d/.ssh/enc%%1", CallerSignerOptions{
		UserHome: func() (string, error) { return home, nil },
		Getenv:   func(string) string { return "" },
		RunSSHG:  func(context.Context, []string, string) ([]byte, error) { return nil, errors.New("unused") },
	})
	var perr *PassphraseProtectedError
	if !errors.As(err, &perr) {
		t.Fatalf("CheckIdentityWithOptions(%%d/.ssh/enc%%%%1) = %v, want *PassphraseProtectedError", err)
	}
}

func TestDiscoverCallerPublicKeys(t *testing.T) {
	t.Parallel()
	home := t.TempDir()

	// 1. Key referenced via %d and %% in ssh -G IdentityFile (encrypted, with .pub).
	_, filePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	filePub, err := ssh.NewPublicKey(filePriv.Public())
	if err != nil {
		t.Fatal(err)
	}
	fileKeyPath := filepath.Join(home, ".ssh", "work%1")
	writeTestOpenSSHKeyAt(t, fileKeyPath, filePriv, []byte("secret"))
	if err := os.WriteFile(fileKeyPath+".pub", ssh.MarshalAuthorizedKey(filePub), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Key served only by a custom agent (e.g. Windows named pipe path via DialAgent).
	agentSigner := testSigner(t)
	var dialedAddrs []string
	var closedCount atomic.Int32
	customPipe := `\\.\pipe\custom-agent$LITERAL`

	keys, err := DiscoverCallerPublicKeys(context.Background(), CallerSignerOptions{
		Relay:    "tunn.sh",
		UserHome: func() (string, error) { return home, nil },
		Getenv: func(k string) string {
			if k == "PIPE_DIR" {
				return `\\.\pipe`
			}
			if k == "LITERAL" {
				return "MUST_NOT_EXPAND"
			}
			return ""
		},
		RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte("identityfile %d/.ssh/work%%1\nidentityagent ${PIPE_DIR}\\custom-agent$LITERAL\n"), nil
		},
		DialAgent: func(_ context.Context, addr string) (io.ReadWriteCloser, error) {
			dialedAddrs = append(dialedAddrs, addr)
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				_ = agent.ServeAgent(&stallingAgent{signers: []ssh.Signer{agentSigner}}, c2)
			}()
			return &trackingCloser{Conn: c1, closed: &closedCount}, nil
		},
	})
	if err != nil {
		t.Fatalf("DiscoverCallerPublicKeys: %v", err)
	}
	if len(dialedAddrs) == 0 || dialedAddrs[0] != customPipe {
		t.Fatalf("dialedAddrs = %v, want first %q", dialedAddrs, customPipe)
	}
	if closedCount.Load() == 0 {
		t.Fatal("DiscoverCallerPublicKeys leaked agent connection")
	}

	have := make(map[string]bool, len(keys))
	for _, k := range keys {
		have[string(k.Marshal())] = true
	}
	if !have[string(filePub.Marshal())] {
		t.Fatalf("missing IdentityFile key discovered via %%d/%%%% expansion")
	}
	if !have[string(agentSigner.PublicKey().Marshal())] {
		t.Fatal("missing agent key discovered via braced ${ENV} + literal $ path")
	}
}

type trackingCloser struct {
	net.Conn
	closed *atomic.Int32
}

func (c *trackingCloser) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

// TestDiscoverCallerPublicKeysTimeoutDedupAndIdentityAgentNone covers CAND-307
// and CAND-119 invariants:
//   - Capped `ssh -G` sub-budget keeps on-disk ~/.ssh/id_* (and .pub-only
//     hardware stubs) + agent discovery working when `ssh -G` stalls.
//   - Windows named pipe deduplication collapses `//./pipe/...`, `\\.\pipe\...`,
//     `\.\pipe\...`, and case variants into a single agent dial.
//   - Explicit `IdentityAgent none` skips agent dials unless IncludeAllAgents
//     is set or SelfHealIdentityPath matches `ssh -G` IdentityFile.
//   - Partial discovered keys are preserved when ctx expires during agent probing.
func TestDiscoverCallerPublicKeysTimeoutDedupAndIdentityAgentNone(t *testing.T) {
	t.Parallel()

	serveMockAgent := func(t *testing.T, signers ...ssh.Signer) func(context.Context, string) (io.ReadWriteCloser, error) {
		return func(_ context.Context, _ string) (io.ReadWriteCloser, error) {
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				_ = agent.ServeAgent(&stallingAgent{signers: signers}, c2)
			}()
			return c1, nil
		}
	}

	t.Run("sshg_timeout_still_discovers_disk_pub_stub_and_agent_keys", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		_, diskPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		diskPub, err := ssh.NewPublicKey(diskPriv.Public())
		if err != nil {
			t.Fatal(err)
		}
		writeTestOpenSSHKeyAt(t, filepath.Join(home, ".ssh", "id_ed25519"), diskPriv, nil)

		// .pub-only hardware key stub (no private key file on disk).
		_, stubPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		stubPub, err := ssh.NewPublicKey(stubPriv.Public())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519_sk.pub"), ssh.MarshalAuthorizedKey(stubPub), 0o644); err != nil {
			t.Fatal(err)
		}

		agentSigner := testSigner(t)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()

		keys, err := DiscoverCallerPublicKeys(ctx, CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv: func(k string) string {
				if k == "SSH_AUTH_SOCK" {
					return "/tmp/live-agent.sock"
				}
				return ""
			},
			RunSSHG: func(sctx context.Context, _ []string, _ string) ([]byte, error) {
				<-sctx.Done()
				return nil, sctx.Err()
			},
			DialAgent: serveMockAgent(t, agentSigner),
		})
		if err != nil {
			t.Fatalf("DiscoverCallerPublicKeys(slow ssh -G): %v", err)
		}
		have := make(map[string]bool, len(keys))
		for _, k := range keys {
			have[string(k.Marshal())] = true
		}
		if !have[string(diskPub.Marshal())] {
			t.Fatal("missing on-disk id_ed25519 after ssh -G timeout")
		}
		if !have[string(stubPub.Marshal())] {
			t.Fatal("missing .pub-only id_ed25519_sk.pub stub after ssh -G timeout")
		}
		if !have[string(agentSigner.PublicKey().Marshal())] {
			t.Fatal("missing agent key after ssh -G timeout")
		}
	})

	t.Run("windows_named_pipe_dedup_slashes_and_case", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		agentSigner := testSigner(t)
		var dialCount atomic.Int32
		keys, err := DiscoverCallerPublicKeys(context.Background(), CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv: func(k string) string {
				if k == "SSH_AUTH_SOCK" {
					return `\\.\PIPE\OPENSSH-SSH-AGENT`
				}
				return ""
			},
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent //./pipe/openssh-ssh-agent\n"), nil
			},
			DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
				dialCount.Add(1)
				return serveMockAgent(t, agentSigner)(ctx, addr)
			},
		})
		if err != nil {
			t.Fatalf("DiscoverCallerPublicKeys: %v", err)
		}
		if got := dialCount.Load(); got != 1 {
			t.Fatalf("DialAgent called %d times for identical Windows named pipe spellings, want 1", got)
		}
		if len(keys) != 1 || !bytes.Equal(keys[0].Marshal(), agentSigner.PublicKey().Marshal()) {
			t.Fatalf("got %d keys, want 1 agent key", len(keys))
		}
	})

	t.Run("respects_identity_agent_none_and_supports_hostkey_self_heal", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		hostKeyPath := filepath.Join(home, ".local", "share", "tunn.sh", "host_ed25519")
		agentSigner := testSigner(t)

		runCase := func(cfgText, selfHeal string, includeAll bool) (int, int) {
			var dials atomic.Int32
			keys, err := DiscoverCallerPublicKeys(context.Background(), CallerSignerOptions{
				Relay:                "tunn.sh",
				UserHome:             func() (string, error) { return home, nil },
				IncludeAllAgents:     includeAll,
				SelfHealIdentityPath: selfHeal,
				Getenv: func(k string) string {
					if k == "SSH_AUTH_SOCK" {
						return "/tmp/good-agent.sock"
					}
					return ""
				},
				RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
					return []byte(cfgText), nil
				},
				DialAgent: func(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
					dials.Add(1)
					return serveMockAgent(t, agentSigner)(ctx, addr)
				},
			})
			if err != nil {
				t.Fatalf("DiscoverCallerPublicKeys: %v", err)
			}
			return int(dials.Load()), len(keys)
		}

		// User-authored IdentityAgent none: zero agent dials.
		if dials, nkeys := runCase("identityagent none\nidentityfile ~/.ssh/id_ed25519\n", "", false); dials != 0 || nkeys != 0 {
			t.Fatalf("user IdentityAgent none: dials=%d keys=%d, want 0/0", dials, nkeys)
		}
		// User-authored IdentityAgent none even when SelfHealIdentityPath is set (different IdentityFile): zero dials.
		if dials, nkeys := runCase("identityagent none\nidentityfile ~/.ssh/id_ed25519\n", hostKeyPath, false); dials != 0 || nkeys != 0 {
			t.Fatalf("user IdentityAgent none with non-hostkey IdentityFile: dials=%d keys=%d, want 0/0", dials, nkeys)
		}
		// tunn.conf-pinned host_ed25519 with IdentityAgent none: self-heals by probing agent.
		if dials, nkeys := runCase("identityagent none\nidentityfile "+filepath.ToSlash(hostKeyPath)+"\n", hostKeyPath, false); dials == 0 || nkeys != 1 {
			t.Fatalf("host_ed25519 self-heal: dials=%d keys=%d, want >=1 / 1", dials, nkeys)
		}
		// Explicit IncludeAllAgents probes agent regardless.
		if dials, nkeys := runCase("identityagent none\n", "", true); dials == 0 || nkeys != 1 {
			t.Fatalf("IncludeAllAgents: dials=%d keys=%d, want >=1 / 1", dials, nkeys)
		}
	})

	t.Run("returns_partial_keys_when_agent_probe_expires_ctx", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		_, diskPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		diskPub, err := ssh.NewPublicKey(diskPriv.Public())
		if err != nil {
			t.Fatal(err)
		}
		writeTestOpenSSHKeyAt(t, filepath.Join(home, ".ssh", "id_ed25519"), diskPriv, nil)

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		keys, err := DiscoverCallerPublicKeys(ctx, CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv: func(k string) string {
				if k == "SSH_AUTH_SOCK" {
					return "/tmp/hung-agent.sock"
				}
				return ""
			},
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent /tmp/hung-1.sock\n"), nil
			},
			DialAgent: func(dctx context.Context, _ string) (io.ReadWriteCloser, error) {
				<-dctx.Done()
				return nil, dctx.Err()
			},
		})
		if len(keys) == 0 || !bytes.Equal(keys[0].Marshal(), diskPub.Marshal()) {
			t.Fatalf("DiscoverCallerPublicKeys on agent timeout returned (%d keys, err=%v), want disk key retained", len(keys), err)
		}
	})
}
