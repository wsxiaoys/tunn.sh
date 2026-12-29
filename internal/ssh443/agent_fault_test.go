package ssh443

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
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
	out := make([]*agent.Key, 0, len(a.signers))
	for _, s := range a.signers {
		pub := s.PublicKey()
		out = append(out, &agent.Key{Format: pub.Type(), Blob: pub.Marshal()})
	}
	return out, nil
}
func (a *stallingAgent) Sign(key ssh.PublicKey, data []byte) (*ssh.Signature, error) {
	return a.SignWithFlags(key, data, 0)
}
func (a *stallingAgent) SignWithFlags(key ssh.PublicKey, data []byte, _ agent.SignatureFlags) (*ssh.Signature, error) {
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
func (a *stallingAgent) Add(agent.AddedKey) error       { return errors.New("unsupported") }
func (a *stallingAgent) Remove(ssh.PublicKey) error     { return errors.New("unsupported") }
func (a *stallingAgent) RemoveAll() error               { return errors.New("unsupported") }
func (a *stallingAgent) Lock([]byte) error              { return errors.New("unsupported") }
func (a *stallingAgent) Unlock([]byte) error            { return errors.New("unsupported") }
func (a *stallingAgent) Signers() ([]ssh.Signer, error) { return a.signers, nil }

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
		if got := expandSSHPath(tc.raw, home); got != tc.want {
			t.Errorf("expandSSHPath(%q) = %q, want %q", tc.raw, got, tc.want)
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
