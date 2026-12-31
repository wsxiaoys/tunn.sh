package ssh443

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/x/link"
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
	// :22 fails immediately (e.g. RST / connection refused / non-SSH banner),
	// :443 starts at once; if :22 is silently blackholed, :443 still connects
	// promptly.
	SSH443AutoHeadStart = 250 * time.Millisecond

	// sshBannerPrefix is the mandatory RFC 4253 §4.2 SSH server identification
	// prefix. Because SSH servers speak first immediately upon accept, reading
	// and validating these 4 bytes rejects firewalls, DPI boxes, and captive
	// portals that complete TCP :22 SYN-ACK and then blackhole, emit HTTP, or
	// RST.
	sshBannerPrefix = "SSH-"

	// sshBannerGrace is the total window from DialSSH443AutoResult start during
	// which a :22 leg that has already completed TCP connect and is awaiting
	// its "SSH-" banner will not be preempted by a faster :443 connection.
	// This preserves healthy high-RTT :22 servers (250-400ms) while still
	// failing over L7-blackholed :22 to :443 promptly (~600ms).
	sshBannerGrace = 600 * time.Millisecond
)

// prependConn replays bytes already read during SSH banner verification before
// delegating subsequent reads directly to the underlying net.Conn.
type prependConn struct {
	net.Conn
	buf    []byte
	eofErr error
}

func (c *prependConn) Read(p []byte) (int, error) {
	if len(c.buf) > 0 {
		n := copy(p, c.buf)
		c.buf = c.buf[n:]
		return n, nil
	}
	if c.eofErr != nil {
		err := c.eofErr
		c.eofErr = nil
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *prependConn) SetKeepAlive(keepalive bool) error {
	if tc, ok := c.Conn.(interface{ SetKeepAlive(bool) error }); ok {
		return tc.SetKeepAlive(keepalive)
	}
	return nil
}

func (c *prependConn) SetKeepAlivePeriod(d time.Duration) error {
	if tc, ok := c.Conn.(interface{ SetKeepAlivePeriod(time.Duration) error }); ok {
		return tc.SetKeepAlivePeriod(d)
	}
	return nil
}

// verifySSHBanner reads at least the first 4 bytes from conn under ctx
// cancellation, checks for the RFC 4253 §4.2 "SSH-" server banner prefix, and
// returns a prependConn that replays the read bytes seamlessly to the caller.
// On any error or mismatch it closes conn before returning.
func verifySSHBanner(ctx context.Context, conn net.Conn) (net.Conn, error) {
	var closeOnce sync.Once
	closeConn := func() {
		closeOnce.Do(func() {
			_ = conn.Close()
		})
	}
	if err := ctx.Err(); err != nil {
		closeConn()
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetReadDeadline(time.Unix(1, 0))
		closeConn()
	})

	var (
		buf     [64]byte
		n       int
		readErr error
	)
	for n < len(sshBannerPrefix) {
		k, err := conn.Read(buf[n:])
		n += k
		if err != nil {
			readErr = err
			break
		}
	}

	if !stop() {
		closeConn()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if readErr != nil {
			return nil, readErr
		}
		return nil, context.Canceled
	}
	_ = conn.SetReadDeadline(time.Time{})

	if n < len(sshBannerPrefix) {
		closeConn()
		if readErr != nil {
			return nil, fmt.Errorf("ssh443: tcp ssh banner read: %w", readErr)
		}
		return nil, fmt.Errorf("ssh443: short tcp ssh banner (%d bytes)", n)
	}
	if string(buf[:len(sshBannerPrefix)]) != sshBannerPrefix {
		closeConn()
		return nil, fmt.Errorf("ssh443: non-SSH banner %q on tcp", buf[:len(sshBannerPrefix)])
	}
	return &prependConn{
		Conn:   conn,
		buf:    append([]byte(nil), buf[:n]...),
		eofErr: readErr,
	}, nil
}

// SplitRelay splits an ssh host ("tunn.sh") from an optional port, also
// unwrapping bare bracketed IPv6 literals (e.g. "[::1]" -> "::1", "").
func SplitRelay(s string) (host, port string) {
	return link.SplitRelayHostPort(s)
}

// ParseSSH443Mode parses a TUNN_SSH_443 policy value into its canonical mode
// ("off", "auto", or "always"). It returns ("", false) when raw is empty or
// unrecognized.
func ParseSSH443Mode(raw string) (mode string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "0", "false", "no", "never":
		return "off", true
	case "always", "on", "1", "true", "yes", "force":
		return "always", true
	case "auto":
		return "auto", true
	default:
		return "", false
	}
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
	if raw := strings.TrimSpace(os.Getenv(SSH443Env)); raw != "" {
		if mode, ok := ParseSSH443Mode(raw); ok {
			return mode
		}
		return "auto"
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
// (verified with an RFC 4253 §4.2 "SSH-" server banner check) and :443
// WebSocket: dialTCP starts immediately; if it fails fast (RST / refused /
// non-SSH banner), dialWS starts at once; if dialTCP is still pending after
// SSH443AutoHeadStart, dialWS starts concurrently. First verified transport to
// succeed wins (with a brief banner grace window for already-connected high-RTT
// :22 servers); the loser's context is cancelled and any late-arriving loser
// connection is closed.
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
	start := time.Now()
	tcpCtx, tcpCancel := context.WithCancel(ctx)
	wsCtx, wsCancel := context.WithCancel(ctx)
	defer tcpCancel()
	defer wsCancel()

	var tcpConnected atomic.Bool
	resCh := make(chan result, 2)
	go func() {
		conn, err := dialTCP(tcpCtx)
		if err != nil {
			resCh <- result{err: err, isWS: false}
			return
		}
		if conn == nil {
			resCh <- result{err: errors.New("ssh443: tcp dial returned nil conn"), isWS: false}
			return
		}
		tcpConnected.Store(true)
		verified, err := verifySSHBanner(tcpCtx, conn)
		resCh <- result{conn: verified, err: err, isWS: false}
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

	var (
		pendingWS  net.Conn
		graceTimer *time.Timer
		graceCh    <-chan time.Time
	)
	stopGrace := func() {
		if graceTimer != nil {
			graceTimer.Stop()
			graceTimer = nil
			graceCh = nil
		}
	}
	defer stopGrace()

	for remaining > 0 {
		select {
		case r := <-resCh:
			remaining--
			if r.err == nil {
				if r.isWS {
					if remaining > 0 && tcpConnected.Load() {
						graceDeadline := start.Add(sshBannerGrace)
						if dl, ok := ctx.Deadline(); ok {
							if limit := dl.Add(-50 * time.Millisecond); limit.Before(graceDeadline) {
								graceDeadline = limit
							}
						}
						if wait := time.Until(graceDeadline); wait > 0 {
							pendingWS = r.conn
							graceTimer = time.NewTimer(wait)
							graceCh = graceTimer.C
							continue
						}
					}
					tcpCancel()
					drainLater(remaining)
					return r.conn, true, nil
				}
				stopGrace()
				if pendingWS != nil {
					_ = pendingWS.Close()
					pendingWS = nil
				}
				wsCancel()
				drainLater(remaining)
				return r.conn, false, nil
			}
			if r.isWS {
				wsErr = r.err
			} else {
				tcpErr = r.err
				if pendingWS != nil {
					stopGrace()
					conn := pendingWS
					pendingWS = nil
					return conn, true, nil
				}
			}
		case <-graceCh:
			stopGrace()
			conn := pendingWS
			pendingWS = nil
			tcpCancel()
			drainLater(remaining)
			return conn, true, nil
		case <-ctx.Done():
			stopGrace()
			if pendingWS != nil {
				_ = pendingWS.Close()
				pendingWS = nil
			}
			tcpCancel()
			wsCancel()
			drainLater(remaining)
			return nil, false, ctx.Err()
		}
	}
	if pendingWS != nil {
		return pendingWS, true, nil
	}
	if wsErr != nil {
		return nil, false, wsErr
	}
	return nil, false, tcpErr
}
