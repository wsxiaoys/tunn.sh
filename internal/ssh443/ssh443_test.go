package ssh443

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

	winSimple := proxyCommandFor("windows", `C:\Users\dev\.cache\tunn.sh\tunn.exe`, "wss://tunn.sh", []string{`C:\Users\dev\.ssh\id_ed25519`})
	winSimpleWant := `C:/Users/dev/.cache/tunn.sh/tunn.exe _ssh443 -i C:/Users/dev/.ssh/id_ed25519 wss://tunn.sh`
	if winSimple != winSimpleWant {
		t.Errorf("windows simple proxyCommandFor =\n%s\nwant\n%s", winSimple, winSimpleWant)
	}
}

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	if got, want := expandHome("~"), home; got != want {
		t.Errorf("expandHome(~) = %q, want %q", got, want)
	}
	if got, want := expandHome("~/.ssh/id_ed25519"), filepath.Join(home, ".ssh", "id_ed25519"); got != want {
		t.Errorf("expandHome(~/.ssh/id_ed25519) = %q, want %q", got, want)
	}
	if got, want := expandHome(`~\.ssh\id_ed25519`), filepath.Join(home, ".ssh", "id_ed25519"); got != want {
		t.Errorf(`expandHome(~\.ssh\id_ed25519) = %q, want %q`, got, want)
	}
	if got, want := expandHome("/abs/key"), "/abs/key"; got != want {
		t.Errorf("expandHome(/abs/key) = %q, want %q", got, want)
	}
}
