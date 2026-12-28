package ssh443

import (
	"context"
	"net"
	"os"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
)

// The caller reaches the relay's SSH service over TCP :22 for the punch
// signaling, the relay fallback and the metadata lookups. When a network blocks
// outbound :22 but the relay's SSH-over-HTTPS :443 endpoint (M-ssh-443) is
// reachable, the relay ssh is tunnelled through it. TUNN_SSH_443 selects the
// policy: off, always, or auto (probe :22 once and fall back only when it is
// unreachable; default).
const (
	SSH443Env    = "TUNN_SSH_443"
	SSH443URLEnv = "TUNN_SSH_443_URL"
	// SSH443AutoHeadStart is how long auto mode gives direct TCP :22 before
	// starting the :443 WebSocket fallback concurrently (Happy Eyeballs). If
	// :22 fails immediately (e.g. RST / connection refused), :443 starts at
	// once; if :22 is silently blackholed, :443 still connects promptly.
	SSH443AutoHeadStart = 250 * time.Millisecond
)

// SplitRelay splits an ssh host ("tunn.sh") from an optional port, also
// unwrapping bare bracketed IPv6 literals (e.g. "[::1]" -> "::1", "").
func SplitRelay(s string) (host, port string) {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return h, p
	}
	if len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		return s[1 : len(s)-1], ""
	}
	return s, ""
}

// SSH443Mode returns the fallback policy: explicit TUNN_SSH_443 wins,
// otherwise <DataDir>/prefs.json's ssh_443 (when true -> "always"), else
// "auto".
func SSH443Mode() string {
	return SSH443ModeForDir(env.DataDir())
}

// SSH443ModeForDir returns the fallback policy using dataDir for prefs.json:
// explicit TUNN_SSH_443 wins, otherwise <dataDir>/prefs.json's ssh_443 (when
// true -> "always"), else "auto".
func SSH443ModeForDir(dataDir string) string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv(SSH443Env))); v != "" {
		switch v {
		case "off", "0", "false", "no", "never":
			return "off"
		case "always", "on", "1", "true", "yes", "force":
			return "always"
		default:
			return "auto"
		}
	}
	if p, _ := prefs.Load(dataDir); p.SSH443 {
		return "always"
	}
	return "auto"
}

// SSH443URL returns the :443 endpoint for a relay and whether one applies:
// TUNN_SSH_443_URL when set, else wss://<relay host>:443 for a default-port
// relay. A relay addressed at a custom non-22 port with no explicit endpoint is
// a local/dev relay, not tunn.sh over :443.
func SSH443URL(relay string) (string, bool) {
	if u := strings.TrimSpace(os.Getenv(SSH443URLEnv)); u != "" {
		return u, true
	}
	host, port := SplitRelay(relay)
	if port != "" && port != "22" {
		return "", false
	}
	return "wss://" + host + ":443", true
}

// DialSSH443Auto runs a Happy Eyeballs staggered race between direct TCP :22
// and :443 WebSocket: dialTCP starts immediately; if it fails fast (RST /
// refused), dialWS starts at once; if dialTCP is still pending after
// SSH443AutoHeadStart, dialWS starts concurrently. First to succeed wins; the
// loser's context is cancelled and any late-arriving loser connection is
// closed.
func DialSSH443Auto(ctx context.Context, dialTCP, dialWS func(context.Context) (net.Conn, error)) (net.Conn, error) {
	conn, _, err := DialSSH443AutoResult(ctx, dialTCP, dialWS)
	return conn, err
}

// DialSSH443AutoResult is DialSSH443Auto, also reporting whether the winning
// connection came from dialWS (true) or dialTCP (false).
func DialSSH443AutoResult(ctx context.Context, dialTCP, dialWS func(context.Context) (net.Conn, error)) (net.Conn, bool, error) {
	type result struct {
		conn net.Conn
		err  error
		isWS bool
	}
	tcpCtx, tcpCancel := context.WithCancel(ctx)
	wsCtx, wsCancel := context.WithCancel(ctx)
	defer tcpCancel()
	defer wsCancel()

	resCh := make(chan result, 2)
	go func() {
		conn, err := dialTCP(tcpCtx)
		resCh <- result{conn: conn, err: err, isWS: false}
	}()

	var wsStarted bool
	startWS := func() {
		if wsStarted {
			return
		}
		wsStarted = true
		go func() {
			conn, err := dialWS(wsCtx)
			resCh <- result{conn: conn, err: err, isWS: true}
		}()
	}

	drainLater := func(n int) {
		if n <= 0 {
			return
		}
		go func() {
			for range n {
				if late := <-resCh; late.conn != nil {
					_ = late.conn.Close()
				}
			}
		}()
	}

	timer := time.NewTimer(SSH443AutoHeadStart)
	defer timer.Stop()

	var tcpErr, wsErr error
	remaining := 1

	select {
	case r := <-resCh:
		remaining--
		if r.err == nil {
			return r.conn, r.isWS, nil
		}
		tcpErr = r.err
		if ctx.Err() != nil {
			return nil, false, tcpErr
		}
		startWS()
		remaining++
	case <-timer.C:
		startWS()
		remaining++
	case <-ctx.Done():
		tcpCancel()
		drainLater(remaining)
		return nil, false, ctx.Err()
	}

	for remaining > 0 {
		select {
		case r := <-resCh:
			remaining--
			if r.err == nil {
				if r.isWS {
					tcpCancel()
				} else {
					wsCancel()
				}
				drainLater(remaining)
				return r.conn, r.isWS, nil
			}
			if r.isWS {
				wsErr = r.err
			} else {
				tcpErr = r.err
			}
		case <-ctx.Done():
			tcpCancel()
			wsCancel()
			drainLater(remaining)
			return nil, false, ctx.Err()
		}
	}
	if wsErr != nil {
		return nil, false, wsErr
	}
	return nil, false, tcpErr
}
