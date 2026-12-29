package ssh443

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// shrinkHandshakeTimeout lowers the package handshakeTimeout for one test, so a
// regression fails in milliseconds instead of the production 15s.
func shrinkHandshakeTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := handshakeTimeout
	handshakeTimeout = d
	t.Cleanup(func() { handshakeTimeout = old })
}

// stalledListener accepts TCP connections and then never writes a byte, holding
// each one open until the test ends. It models a blackholed :443 (a firewall
// that drops the SYN after the kernel accepts) or a captive portal that
// completes the TCP handshake and then goes silent.
func stalledListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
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
				_, _ = io.Copy(io.Discard, c) // drain and hold open; never reply
			}(c)
		}
	}()
	return ln.Addr().String()
}

type dialOutcome struct {
	conn net.Conn
	err  error
	took time.Duration
}

// dialWithin runs fn in the background and fails the test if it has not
// returned within limit. A regression that drops the handshake deadline then
// fails in seconds instead of hanging the whole suite until the go-test
// timeout.
func dialWithin(t *testing.T, limit time.Duration, fn func() (net.Conn, error)) dialOutcome {
	t.Helper()
	ch := make(chan dialOutcome, 1)
	go func() {
		start := time.Now()
		c, err := fn()
		ch <- dialOutcome{c, err, time.Since(start)}
	}()
	select {
	case r := <-ch:
		return r
	case <-time.After(limit):
		t.Fatalf("dial did not return within %v; handshakeTimeout is not bounding the sequence", limit)
		return dialOutcome{}
	}
}

// assertBounded fails unless the dial returned a deadline error in well under
// the production timeout.
func assertBounded(t *testing.T, r dialOutcome, what string) {
	t.Helper()
	if r.conn != nil {
		_ = r.conn.Close()
		t.Fatalf("%s: dial completed against a stalled peer", what)
	}
	if r.err == nil {
		t.Fatalf("%s: dial returned no error", what)
	}
	if !errors.Is(r.err, context.DeadlineExceeded) && !errors.Is(r.err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s: error = %v, want a deadline error", what, r.err)
	}
	if r.took >= time.Second {
		t.Fatalf("%s: dial took %v, want < 1s", what, r.took)
	}
}

// A stalled TLS server (TCP accept, no ServerHello) must fail in
// handshakeTimeout when the caller passes context.Background() — not hang for
// the OS TCP SYN timeout.
func TestDialStalledTLSIsBounded(t *testing.T) {
	shrinkHandshakeTimeout(t, 150*time.Millisecond)
	addr := stalledListener(t)

	r := dialWithin(t, 5*time.Second, func() (net.Conn, error) {
		return DialTLS(context.Background(), addr, testSigner(t),
			&tls.Config{ServerName: "127.0.0.1", InsecureSkipVerify: true})
	})
	assertBounded(t, r, "stalled TLS")
}

// A stalled HTTP upgrade (TCP accepted, no 101 response ever written) must
// fail within handshakeTimeout too.
func TestDialStalledUpgradeIsBounded(t *testing.T) {
	shrinkHandshakeTimeout(t, 150*time.Millisecond)
	addr := stalledListener(t)

	r := dialWithin(t, 5*time.Second, func() (net.Conn, error) {
		return DialWS(context.Background(), addr, testSigner(t))
	})
	assertBounded(t, r, "stalled upgrade")
}

// withHandshakeTimeout must bound a deadline-less context by handshakeTimeout
// and leave a tighter caller deadline untouched.
func TestWithHandshakeTimeout(t *testing.T) {
	shrinkHandshakeTimeout(t, 150*time.Millisecond)

	ctx, cancel := withHandshakeTimeout(context.Background())
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok {
		t.Fatal("deadline-less context was not bounded")
	}
	if remaining := time.Until(dl); remaining > handshakeTimeout {
		t.Fatalf("bound = %v, want <= %v", remaining, handshakeTimeout)
	}

	tighter, tcancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer tcancel()
	got, gcancel := withHandshakeTimeout(tighter)
	defer gcancel()
	gotDeadline, ok := got.Deadline()
	if !ok {
		t.Fatal("tighter context lost its deadline")
	}
	if want, _ := tighter.Deadline(); !gotDeadline.Equal(want) {
		t.Fatalf("deadline = %v, want the caller's %v", gotDeadline, want)
	}
}

func TestProxyCommandForOS(t *testing.T) {
	t.Parallel()
	unixGot := proxyCommandFor("linux", "/opt/my dir/tunn", "wss://tunn.sh", []string{"/home/u/my key/id_ed25519"})
	unixWant := `'/opt/my dir/tunn' _ssh443 -i '/home/u/my key/id_ed25519' wss://tunn.sh`
	if unixGot != unixWant {
		t.Errorf("linux proxyCommandFor =\n%s\nwant\n%s", unixGot, unixWant)
	}

	winGot := proxyCommandFor("windows", `C:\Users\dev user\.cache\tunn.sh\tunn.exe`, "wss://tunn.sh", []string{`C:\Users\dev user\.ssh\id_ed25519`})
	winWant := `"C:/Users/dev user/.cache/tunn.sh/tunn.exe" _ssh443 -i "C:/Users/dev user/.ssh/id_ed25519" wss://tunn.sh`
	if winGot != winWant {
		t.Errorf("windows proxyCommandFor =\n%s\nwant\n%s", winGot, winWant)
	}
	if strings.Contains(winGot, "'") {
		t.Errorf("windows proxyCommandFor must not use single quotes: %s", winGot)
	}

	// Even without spaces, the executable path must be double-quoted on Windows
	// so cmd.exe /c does not treat forward slashes as switch delimiters.
	winSimple := proxyCommandFor("windows", `C:\Users\dev\.cache\tunn.sh\tunn.exe`, "wss://tunn.sh", []string{`C:\Users\dev\.ssh\id_ed25519`})
	winSimpleWant := `"C:/Users/dev/.cache/tunn.sh/tunn.exe" _ssh443 -i C:/Users/dev/.ssh/id_ed25519 wss://tunn.sh`
	if winSimple != winSimpleWant {
		t.Errorf("windows simple proxyCommandFor =\n%s\nwant\n%s", winSimple, winSimpleWant)
	}
}

func TestAutoProxyCommandForOS(t *testing.T) {
	t.Parallel()
	unixGot := autoProxyCommandFor("linux", "/opt/my dir/tunn", "tunn.sh", "", "wss://tunn.sh:443", []string{"/home/u/my key/id_ed25519"})
	unixWant := `'/opt/my dir/tunn' _ssh443 --tcp-host %h --tcp-port %p --relay tunn.sh -i '/home/u/my key/id_ed25519' wss://tunn.sh:443`
	if unixGot != unixWant {
		t.Errorf("linux autoProxyCommandFor =\n%s\nwant\n%s", unixGot, unixWant)
	}

	unixHostGot := autoProxyCommandFor("linux", "/opt/my dir/tunn", "tunn.sh", "gpu.tunn", "wss://tunn.sh:443", []string{"/home/u/host_ed25519"})
	unixHostWant := `'/opt/my dir/tunn' _ssh443 --tcp-host %h --tcp-port %p --relay tunn.sh --ssh-host gpu.tunn -i /home/u/host_ed25519 wss://tunn.sh:443`
	if unixHostGot != unixHostWant {
		t.Errorf("linux autoProxyCommandFor(configHost) =\n%s\nwant\n%s", unixHostGot, unixHostWant)
	}

	winGot := autoProxyCommandFor("windows", `C:\Users\dev user\.cache\tunn.sh\tunn.exe`, "tunn.sh", "", "wss://tunn.sh:443", []string{`C:\Users\dev user\.ssh\id_ed25519`})
	winWant := `"C:/Users/dev user/.cache/tunn.sh/tunn.exe" _ssh443 --tcp-host "%h" --tcp-port "%p" --relay tunn.sh -i "C:/Users/dev user/.ssh/id_ed25519" wss://tunn.sh:443`
	if winGot != winWant {
		t.Errorf("windows autoProxyCommandFor =\n%s\nwant\n%s", winGot, winWant)
	}
	if strings.Contains(winGot, "'") {
		t.Errorf("windows autoProxyCommandFor must not use single quotes: %s", winGot)
	}

	relayUnix := proxyCommandWithRelayFor("linux", "/opt/my dir/tunn", "", "", "tunn.sh", "", "wss://tunn.sh:443", nil)
	relayUnixWant := `'/opt/my dir/tunn' _ssh443 --relay tunn.sh wss://tunn.sh:443`
	if relayUnix != relayUnixWant {
		t.Errorf("linux proxyCommandWithRelayFor =\n%s\nwant\n%s", relayUnix, relayUnixWant)
	}
	relayHostUnix := proxyCommandWithRelayFor("linux", "/opt/my dir/tunn", "", "", "tunn.sh", "probe.tunn", "wss://tunn.sh:443", nil)
	relayHostUnixWant := `'/opt/my dir/tunn' _ssh443 --relay tunn.sh --ssh-host probe.tunn wss://tunn.sh:443`
	if relayHostUnix != relayHostUnixWant {
		t.Errorf("linux proxyCommandWithRelayFor(configHost) =\n%s\nwant\n%s", relayHostUnix, relayHostUnixWant)
	}
	relayWin := proxyCommandWithRelayFor("windows", `C:\Users\dev user\.cache\tunn.sh\tunn.exe`, "", "", "tunn.sh", "", "wss://tunn.sh:443", nil)
	relayWinWant := `"C:/Users/dev user/.cache/tunn.sh/tunn.exe" _ssh443 --relay tunn.sh wss://tunn.sh:443`
	if relayWin != relayWinWant {
		t.Errorf("windows proxyCommandWithRelayFor =\n%s\nwant\n%s", relayWin, relayWinWant)
	}
	relayHostWin := proxyCommandWithRelayFor("windows", `C:\Users\dev user\.cache\tunn.sh\tunn.exe`, "", "", "tunn.sh", "probe.tunn", "wss://tunn.sh:443", nil)
	relayHostWinWant := `"C:/Users/dev user/.cache/tunn.sh/tunn.exe" _ssh443 --relay tunn.sh --ssh-host probe.tunn wss://tunn.sh:443`
	if relayHostWin != relayHostWinWant {
		t.Errorf("windows proxyCommandWithRelayFor(configHost) =\n%s\nwant\n%s", relayHostWin, relayHostWinWant)
	}
}

func startTestAgent(t *testing.T, keys ...any) string {
	t.Helper()
	kr := agent.NewKeyring()
	for _, k := range keys {
		if err := kr.Add(agent.AddedKey{PrivateKey: k}); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the socket path short: t.TempDir() embeds the test name, and a unix
	// socket path is capped at 104 bytes on macOS / 108 on Windows, so the
	// expanded path makes net.Listen fail with EINVAL on those runners.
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
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = agent.ServeAgent(kr, c)
			}(c)
		}
	}()
	return sock
}

func writeTestKey(t *testing.T, priv ed25519.PrivateKey, passphrase []byte) string {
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
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckIdentity(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	encPath := writeTestKey(t, priv, []byte("secret"))
	plainPath := writeTestKey(t, priv, nil)

	t.Run("encrypted without agent", func(t *testing.T) {
		t.Setenv("SSH_AUTH_SOCK", "")
		err := CheckIdentity(encPath)
		var perr *PassphraseProtectedError
		if !errors.As(err, &perr) {
			t.Fatalf("CheckIdentity(encrypted) = %v, want *PassphraseProtectedError", err)
		}
		if perr.Path != encPath {
			t.Errorf("Path = %q, want %q", perr.Path, encPath)
		}
		if !strings.Contains(err.Error(), "passphrase-protected; tunn cannot unlock it unattended") {
			t.Errorf("error = %q, missing actionable phrase", err.Error())
		}
		// Explicit-identity ResolveCallerSigners routes through the same typed error.
		if _, cleanup, serr := ResolveCallerSigners(context.Background(), CallerSignerOptions{Identities: []string{encPath}}); !errors.As(serr, &perr) {
			cleanup()
			t.Fatalf("ResolveCallerSigners(encrypted) = %v, want *PassphraseProtectedError", serr)
		}
	})

	t.Run("unencrypted", func(t *testing.T) {
		t.Setenv("SSH_AUTH_SOCK", "")
		if err := CheckIdentity(plainPath); err != nil {
			t.Fatalf("CheckIdentity(unencrypted) = %v, want nil", err)
		}
	})

	t.Run("encrypted with matching key in agent", func(t *testing.T) {
		sock := startTestAgent(t, priv)
		t.Setenv("SSH_AUTH_SOCK", sock)
		if err := CheckIdentity(encPath); err != nil {
			t.Fatalf("CheckIdentity(encrypted + agent) = %v, want nil", err)
		}
		signers, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{Identities: []string{encPath}})
		if err != nil || len(signers) != 1 {
			cleanup()
			t.Fatalf("ResolveCallerSigners(encrypted + agent) = (%d signers, %v), want (1, nil)", len(signers), err)
		}
		cleanup()
	})

	t.Run("encrypted with different key in agent", func(t *testing.T) {
		sock := startTestAgent(t, otherPriv)
		t.Setenv("SSH_AUTH_SOCK", sock)
		err := CheckIdentity(encPath)
		var perr *PassphraseProtectedError
		if !errors.As(err, &perr) {
			t.Fatalf("CheckIdentity(encrypted + wrong agent key) = %v, want *PassphraseProtectedError", err)
		}
	})

	t.Run("missing path returns nil", func(t *testing.T) {
		t.Setenv("SSH_AUTH_SOCK", "")
		if err := CheckIdentity(filepath.Join(t.TempDir(), "does-not-exist")); err != nil {
			t.Fatalf("CheckIdentity(missing) = %v, want nil", err)
		}
	})
}

func TestUpgradeHost(t *testing.T) {
	t.Parallel()
	cases := []struct {
		scheme, host, port string
		want               string
	}{
		{"wss", "tunn.sh", "443", "tunn.sh"},
		{"wss", "tunn.sh", "8443", "tunn.sh:8443"},
		{"ws", "tunn.sh", "80", "tunn.sh"},
		{"ws", "tunn.sh", "8080", "tunn.sh:8080"},
		{"wss", "::1", "443", "[::1]"},
		{"wss", "::1", "8443", "[::1]:8443"},
		{"ws", "127.0.0.1", "80", "127.0.0.1"},
		{"ws", "127.0.0.1", "18080", "127.0.0.1:18080"},
	}
	for _, tc := range cases {
		if got := upgradeHost(tc.scheme, tc.host, tc.port); got != tc.want {
			t.Errorf("upgradeHost(%q, %q, %q) = %q, want %q", tc.scheme, tc.host, tc.port, got, tc.want)
		}
	}
}

func TestAgentSocketClosedAfterCheckIdentityAndDial(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encPath := writeTestKey(t, priv, []byte("secret"))

	startTrackedAgent := func(t *testing.T, keys ...any) (string, <-chan struct{}) {
		t.Helper()
		kr := agent.NewKeyring()
		for _, k := range keys {
			if err := kr.Add(agent.AddedKey{PrivateKey: k}); err != nil {
				t.Fatal(err)
			}
		}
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
		closedCh := make(chan struct{}, 8)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer func() {
						_ = c.Close()
						closedCh <- struct{}{}
					}()
					_ = agent.ServeAgent(kr, c)
				}(c)
			}
		}()
		return sock, closedCh
	}

	waitClosed := func(t *testing.T, ch <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: agent Unix socket did not receive EOF", label)
		}
	}

	t.Run("CheckIdentity matching key", func(t *testing.T) {
		sock, closedCh := startTrackedAgent(t, priv)
		t.Setenv("SSH_AUTH_SOCK", sock)
		if err := CheckIdentity(encPath); err != nil {
			t.Fatalf("CheckIdentity: %v", err)
		}
		waitClosed(t, closedCh, "CheckIdentity(match)")
	})

	t.Run("CheckIdentity non-matching key", func(t *testing.T) {
		sock, closedCh := startTrackedAgent(t, otherPriv)
		t.Setenv("SSH_AUTH_SOCK", sock)
		if err := CheckIdentity(encPath); err == nil {
			t.Fatal("CheckIdentity(mismatch) = nil, want error")
		}
		waitClosed(t, closedCh, "CheckIdentity(mismatch)")
	})

	t.Run("DialWithOptions closes agent socket", func(t *testing.T) {
		sock, closedCh := startTrackedAgent(t, priv)
		t.Setenv("SSH_AUTH_SOCK", sock)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := DialWithOptions(ctx, wsURL, DialOptions{Identities: []string{encPath}}); err == nil {
			t.Fatal("DialWithOptions(401) = nil, want error")
		}
		waitClosed(t, closedCh, "DialWithOptions(explicit)")

		if _, err := DialWithOptions(ctx, wsURL, DialOptions{}); err == nil {
			t.Fatal("DialWithOptions(default env, 401) = nil, want error")
		}
		waitClosed(t, closedCh, "DialWithOptions(env)")
	})
}

// TestUpgradeAbortsPromptlyOnCtxCancel verifies that upgrade() attaches
// context.AfterFunc to abort an in-flight WebSocket upgrade immediately (<100ms)
// on ctx cancellation instead of hanging until handshakeTimeout (15s).
func TestUpgradeAbortsPromptlyOnCtxCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	reqReceived := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		// Read at least the start of the HTTP GET upgrade request, then stall.
		buf := make([]byte, 64)
		_, _ = c.Read(buf)
		close(reqReceived)
		_, _ = io.Copy(io.Discard, c)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := DialWS(ctx, ln.Addr().String(), testSigner(t))
		errCh <- err
	}()

	select {
	case <-reqReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive upgrade request")
	}

	start := time.Now()
	cancel()
	select {
	case err := <-errCh:
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DialWS err = %v, want context.Canceled", err)
		}
		if elapsed >= 100*time.Millisecond {
			t.Fatalf("upgrade cancel took %v, want <100ms", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upgrade() ignored ctx cancellation")
	}
}

// TestUpgradeNonAuthStatusNotUnauthorized verifies that only HTTP 401 and 403
// are classified as errUnauthorized; server/proxy/captive-portal statuses
// (503, 502, 504, 429, 200, 302) stop DialWithOptions after attempt 1
// instead of looping through every key in ssh-agent.
func TestUpgradeNonAuthStatusNotUnauthorized(t *testing.T) {
	var keys []any
	for range 3 {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, priv)
	}
	sock := startTestAgent(t, keys...)
	t.Setenv("SSH_AUTH_SOCK", sock)
	t.Setenv("HOME", t.TempDir())

	for _, code := range []int{
		http.StatusServiceUnavailable, // 503
		http.StatusBadGateway,         // 502
		http.StatusGatewayTimeout,     // 504
		http.StatusTooManyRequests,    // 429
		http.StatusOK,                 // 200 (captive portal)
		http.StatusFound,              // 302 (captive portal redirect)
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if code == http.StatusFound {
					w.Header().Set("Location", "https://portal.example.invalid/")
				}
				w.WriteHeader(code)
				if code == http.StatusOK {
					_, _ = w.Write([]byte("<html><title>Captive Portal Login</title></html>"))
				}
			}))
			defer srv.Close()
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := DialWithOptions(ctx, wsURL, DialOptions{})
			if err == nil {
				t.Fatalf("status %d: DialWithOptions succeeded, want error", code)
			}
			if errors.Is(err, errUnauthorized) {
				t.Fatalf("status %d: err = %v must NOT wrap errUnauthorized", code, err)
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("status %d: server received %d attempts, want 1 (must stop after first key)", code, got)
			}
		})
	}

	// Confirm 401 and 403 still classify as errUnauthorized and try all 3 keys.
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(code)
			}))
			defer srv.Close()
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := DialWithOptions(ctx, wsURL, DialOptions{})
			if !errors.Is(err, errUnauthorized) {
				t.Fatalf("status %d: err = %v, want errUnauthorized", code, err)
			}
			if got := hits.Load(); got != 3 {
				t.Fatalf("status %d: server received %d attempts, want 3 (all agent keys tried)", code, got)
			}
		})
	}
}

func TestProxyCommandPercentEscaping(t *testing.T) {
	t.Parallel()
	winExe := `C:\Users\100%dev\.cache\tunn.sh\tunn.exe`
	winID := `C:\Users\100%dev\.ssh\id_ed25519`
	winURL := "wss://tunn.sh:443/ws%20path"

	gotWin := proxyCommandFor("windows", winExe, winURL, []string{winID})
	wantWin := `"C:/Users/100%%dev/.cache/tunn.sh/tunn.exe" _ssh443 -i "C:/Users/100%%dev/.ssh/id_ed25519" "wss://tunn.sh:443/ws%%20path"`
	if gotWin != wantWin {
		t.Errorf("windows proxyCommandFor(%%) =\n%s\nwant\n%s", gotWin, wantWin)
	}

	gotWinAuto := autoProxyCommandFor("windows", winExe, "tunn.sh", "", winURL, []string{winID})
	wantWinAuto := `"C:/Users/100%%dev/.cache/tunn.sh/tunn.exe" _ssh443 --tcp-host "%h" --tcp-port "%p" --relay tunn.sh -i "C:/Users/100%%dev/.ssh/id_ed25519" "wss://tunn.sh:443/ws%%20path"`
	if gotWinAuto != wantWinAuto {
		t.Errorf("windows autoProxyCommandFor(%%) =\n%s\nwant\n%s", gotWinAuto, wantWinAuto)
	}

	unixExe := "/opt/100%dev/tunn"
	unixID := "/home/100%dev/.ssh/id_ed25519"
	gotUnixAuto := autoProxyCommandFor("linux", unixExe, "tunn.sh", "", winURL, []string{unixID})
	wantUnixAuto := `/opt/100%%dev/tunn _ssh443 --tcp-host %h --tcp-port %p --relay tunn.sh -i /home/100%%dev/.ssh/id_ed25519 wss://tunn.sh:443/ws%%20path`
	if gotUnixAuto != wantUnixAuto {
		t.Errorf("linux autoProxyCommandFor(%%) =\n%s\nwant\n%s", gotUnixAuto, wantUnixAuto)
	}
}

func TestResolveProxyCommand(t *testing.T) {
	t.Setenv(SSH443URLEnv, "")

	exeLinux := func() (string, error) { return "/opt/my dir/tunn", nil }
	exeWin := func() (string, error) { return `C:\Users\dev user\tunn.exe`, nil }

	t.Run("off_returns_false", func(t *testing.T) {
		if pc, ok := ResolveProxyCommand(ProxyCommandOptions{
			Mode:  "off",
			Relay: "tunn.sh",
			ExeFn: exeLinux,
			GOOS:  "linux",
		}); ok || pc != "" {
			t.Fatalf("ResolveProxyCommand(off) = (%q, %v), want (\"\", false)", pc, ok)
		}
	})

	t.Run("custom_port_without_url_returns_false_unless_force", func(t *testing.T) {
		if pc, ok := ResolveProxyCommand(ProxyCommandOptions{
			Mode:  "auto",
			Relay: "127.0.0.1:2222",
			ExeFn: exeLinux,
			GOOS:  "linux",
		}); ok || pc != "" {
			t.Fatalf("ResolveProxyCommand(custom port) = (%q, %v), want (\"\", false)", pc, ok)
		}
		pc, ok := ResolveProxyCommand(ProxyCommandOptions{
			Mode:     "always",
			Relay:    "relay.example:2222",
			ForceURL: true,
			ExeFn:    exeLinux,
			GOOS:     "linux",
		})
		want := `'/opt/my dir/tunn' _ssh443 --relay relay.example:2222 wss://relay.example:443`
		if !ok || pc != want {
			t.Fatalf("ResolveProxyCommand(ForceURL) = (%q, %v), want (%q, true)", pc, ok, want)
		}
	})

	t.Run("auto_and_always_with_config_host_and_windows_quoting", func(t *testing.T) {
		autoWin, ok := ResolveProxyCommand(ProxyCommandOptions{
			Mode:       "auto",
			Relay:      "tunn.sh",
			ConfigHost: "probe.tunn",
			SSH:        []string{"ssh", "-i", `C:\Users\dev user\.ssh\id_ed25519`},
			ExeFn:      exeWin,
			GOOS:       "windows",
		})
		wantAutoWin := `"C:/Users/dev user/tunn.exe" _ssh443 --tcp-host "%h" --tcp-port "%p" --relay tunn.sh --ssh-host probe.tunn -i "C:/Users/dev user/.ssh/id_ed25519" wss://tunn.sh:443`
		if !ok || autoWin != wantAutoWin {
			t.Fatalf("ResolveProxyCommand(win auto) =\n%s\nwant\n%s", autoWin, wantAutoWin)
		}

		alwaysOmitRelay, ok := ResolveProxyCommand(ProxyCommandOptions{
			Mode:       "always",
			Relay:      "tunn.sh",
			Identities: []string{"/data/host_ed25519"},
			OmitRelay:  true,
			ExeFn:      exeLinux,
			GOOS:       "linux",
		})
		wantOmit := `'/opt/my dir/tunn' _ssh443 -i /data/host_ed25519 wss://tunn.sh:443`
		if !ok || alwaysOmitRelay != wantOmit {
			t.Fatalf("ResolveProxyCommand(OmitRelay) =\n%s\nwant\n%s", alwaysOmitRelay, wantOmit)
		}
	})
}

func TestReadResponseHeadBoundedAndPreservesRemainder(t *testing.T) {
	t.Parallel()

	t.Run("oversized_status_line_fails_closed", func(t *testing.T) {
		t.Parallel()
		raw := "HTTP/1.1 101 " + strings.Repeat("A", maxResponseHeadBytes) + "\r\n\r\n"
		if _, _, err := readResponseHead(bufio.NewReader(strings.NewReader(raw))); err == nil {
			t.Fatal("expected error for oversized status line, got nil")
		}
	})

	t.Run("oversized_unterminated_status_line_fails_closed", func(t *testing.T) {
		t.Parallel()
		raw := "HTTP/1.1 101 " + strings.Repeat("B", maxResponseHeadBytes+8192)
		_, _, err := readResponseHead(bufio.NewReader(strings.NewReader(raw)))
		if err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("err = %v, want non-EOF header limit error", err)
		}
	})

	t.Run("oversized_headers_fail_closed", func(t *testing.T) {
		t.Parallel()
		var sb strings.Builder
		sb.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
		for sb.Len() <= maxResponseHeadBytes {
			sb.WriteString("X-Pad: " + strings.Repeat("v", 200) + "\r\n")
		}
		sb.WriteString("\r\n")
		if _, _, err := readResponseHead(bufio.NewReader(strings.NewReader(sb.String()))); err == nil {
			t.Fatal("expected error for oversized headers, got nil")
		}
	})

	t.Run("exact_limit_succeeds_and_leaves_remainder", func(t *testing.T) {
		t.Parallel()
		prefix := "HTTP/1.1 101 Switching Protocols\r\nX-Pad: "
		suffix := "\r\n\r\n"
		padLen := maxResponseHeadBytes - len(prefix) - len(suffix)
		tail := []byte{0x82, 0x02, 'O', 'K'}
		raw := append([]byte(prefix+strings.Repeat("p", padLen)+suffix), tail...)
		br := bufio.NewReader(bytes.NewReader(raw))
		status, _, err := readResponseHead(br)
		if err != nil {
			t.Fatalf("exact limit failed: %v", err)
		}
		if status != "101" {
			t.Fatalf("status = %q, want 101", status)
		}
		rem, err := io.ReadAll(br)
		if err != nil || !bytes.Equal(rem, tail) {
			t.Fatalf("remainder = (%x, %v), want %x", rem, err, tail)
		}
	})

	t.Run("valid_101_preserves_following_websocket_frame", func(t *testing.T) {
		t.Parallel()
		wsPayload := []byte("SSH-2.0-OpenSSH_9.9\r\n")
		wsFrame := append([]byte{0x80 | opBinary, byte(len(wsPayload))}, wsPayload...)
		head := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Large: " +
			strings.Repeat("k", 5000) + "\r\n\r\n"
		stream := append([]byte(head), wsFrame...)

		br := bufio.NewReader(bytes.NewReader(stream))
		status, headers, err := readResponseHead(br)
		if err != nil {
			t.Fatalf("readResponseHead: %v", err)
		}
		if status != "101" || !headerHasToken(headers, "Upgrade", "websocket") {
			t.Fatalf("unexpected status=%q headers=%v", status, headers)
		}
		// Read the WebSocket frame directly from the same br via Conn.
		c := &Conn{Conn: stubNetConn{}, br: br}
		got := make([]byte, len(wsPayload))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("Conn.Read after readResponseHead: %v", err)
		}
		if !bytes.Equal(got, wsPayload) {
			t.Fatalf("ws payload = %q, want %q", got, wsPayload)
		}
	})
}
