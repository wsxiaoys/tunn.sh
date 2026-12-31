// Package exitdial shares the QUIC exit-node dialer, context-aware inner SSH
// dialer, and room-node SSH connection pool across the desktop CLI (cmd/tunn),
// the in-process SOCKS5 proxy (internal/tnet), and the mobile/desktop TUN
// engine (internal/tun).
package exitdial

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/x/link/dial"
)

// ConnSession wraps an authenticated *exit.Session and its owning
// *dial.ExitConn so Close tears down both the session and underlying UDP/QUIC
// transports cleanly (and invokes an optional onClose cleanup hook).
type ConnSession struct {
	sess    *exit.Session
	ec      *dial.ExitConn
	onClose func()
}

// NewConnSession constructs a ConnSession for an authenticated exit session
// and its owning QUIC ExitConn. onClose, if non-nil, is called during Close.
func NewConnSession(sess *exit.Session, ec *dial.ExitConn, onClose func()) *ConnSession {
	return &ConnSession{
		sess:    sess,
		ec:      ec,
		onClose: onClose,
	}
}

func (w *ConnSession) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return w.sess.DialTCP(ctx, host, port)
}

func (w *ConnSession) DialTCPEager(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return w.sess.DialTCPEager(ctx, host, port)
}

func (w *ConnSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return w.sess.OpenUDP()
}

func (w *ConnSession) RemoteIP() netip.Addr {
	if w == nil || w.ec == nil {
		return netip.Addr{}
	}
	if ip := w.ec.PeerIP(); ip.IsValid() {
		return ip
	}
	if w.ec.Conn == nil {
		return netip.Addr{}
	}
	return NetAddrIP(w.ec.Conn.RemoteAddr())
}

// Stats returns live QUIC connection statistics from the underlying exit session.
func (w *ConnSession) Stats() (exit.SessionStats, bool) {
	if w == nil || w.sess == nil {
		return exit.SessionStats{}, false
	}
	return w.sess.Stats()
}

// Closed returns a channel that is closed when the underlying QUIC connection
// closes (including proactive closes on port-hop exhaustion or roam failure).
func (w *ConnSession) Closed() <-chan struct{} {
	if w == nil || w.sess == nil {
		return nil
	}
	return w.sess.Closed()
}

// ClosedByRoam reports whether the underlying ExitConn was closed proactively
// due to a network roam event so exit.Client skips degraded-relay poisoning.
func (w *ConnSession) ClosedByRoam() bool {
	return w != nil && w.ec != nil && w.ec.ClosedByRoam()
}

func (w *ConnSession) Close() error {
	serr := w.sess.Close()
	cerr := w.ec.Close()
	if w.onClose != nil {
		w.onClose()
	}
	if serr != nil {
		return serr
	}
	return cerr
}

// NetAddrIP extracts an unmapped, zone-free IP address from a net.Addr.
func NetAddrIP(addr net.Addr) netip.Addr {
	if addr == nil {
		return netip.Addr{}
	}
	switch a := addr.(type) {
	case *net.UDPAddr:
		if a != nil && a.Zone == "" {
			if ip, ok := netip.AddrFromSlice(a.IP); ok {
				return ip.Unmap()
			}
		}
	case *net.TCPAddr:
		if a != nil && a.Zone == "" {
			if ip, ok := netip.AddrFromSlice(a.IP); ok {
				return ip.Unmap()
			}
		}
	default:
		if host, _, err := net.SplitHostPort(addr.String()); err == nil {
			if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
				return ip.Unmap()
			}
		}
	}
	return netip.Addr{}
}

// NormalizeTarget trims nodeName and ensures it carries the ".tunn" suffix.
// It returns "" when nodeName is empty/whitespace.
func NormalizeTarget(nodeName string) string {
	target := strings.TrimSpace(nodeName)
	if target == "" {
		return ""
	}
	if !strings.HasSuffix(strings.ToLower(target), naming.TargetSuffix) {
		target += naming.TargetSuffix
	}
	return target
}

// MapExitDialError classifies dial.ErrNoDirectPath as exit.ErrUDPBlocked so
// exit.Client surfaces StatusUDPBlocked when all direct / direct-wan UDP
// candidates fail.
func MapExitDialError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, dial.ErrNoDirectPath) {
		return fmt.Errorf("%w: %v", exit.ErrUDPBlocked, err)
	}
	return err
}

// ExitDialConfig configures a QUIC exit dial via DialExit.
type ExitDialConfig struct {
	// BuildDialConfig constructs the dial.Config for target (already normalized
	// with the ".tunn" suffix).
	BuildDialConfig func(ctx context.Context, target string) dial.Config

	// SignerSource supplies SSH signers for exit session authentication.
	SignerSource exit.SignerSource

	// OnConnected is an optional hook called after exit.DialSession succeeds
	// and PathKind is set. If it returns a non-nil cleanup function, that
	// function is invoked when the returned ConnSession is closed.
	OnConnected func(ec *dial.ExitConn, sess *exit.Session) func()

	// OnAuthSuccess is an optional hook invoked when exit.DialSession
	// authenticates with a non-empty signer SHA-256 fingerprint.
	OnAuthSuccess func(fp string)

	// OnAuthFailure is an optional hook invoked when exit.DialSession fails
	// with exit.ErrAuth (e.g. to clear a stale cached caller fingerprint).
	OnAuthFailure func(err error)

	// Degraded, when non-nil, is cleared for target if an auto-mode dial
	// (neither DirectOnly nor PeerRelayOnly) fails while skipping direct IPs
	// via SkipDirectIPs, and the dial is retried once without SkipDirectIPs.
	Degraded *DegradedIPTracker

	// Log receives optional diagnostic lines when LogPrefix is non-empty.
	Log       io.Writer
	LogPrefix string

	dialQUIC func(context.Context, dial.Config) (*dial.ExitConn, error)
}

// DialExit establishes an authenticated QUIC exit session to node over direct
// or direct-wan paths only.
func DialExit(ctx context.Context, cfg ExitDialConfig, node exit.ExitNode) (exit.DialResult, error) {
	target := NormalizeTarget(node.Name)
	if target == "" {
		return exit.DialResult{}, exit.ErrNoExitNode
	}
	dcfg := cfg.BuildDialConfig(ctx, target)
	mode := "auto"
	switch {
	case dcfg.PeerRelayOnly:
		mode = "peer-relay"
	case dcfg.DirectOnly:
		mode = "direct"
	}
	logf(cfg.Log, cfg.LogPrefix, "dial exit target=%s mode=%s", target, mode)
	dialQUIC := cfg.dialQUIC
	if dialQUIC == nil {
		dialQUIC = dial.DialExitQUIC
	}
	ec, err := dialQUIC(ctx, dcfg)
	if err != nil && !dcfg.DirectOnly && !dcfg.PeerRelayOnly && len(dcfg.SkipDirectIPs) > 0 && cfg.Degraded != nil {
		if ctx.Err() == nil {
			logf(cfg.Log, cfg.LogPrefix, "dial exit retrying target=%s without degraded direct IP skip (err=%v)", target, err)
			cfg.Degraded.ClearTarget(target)
			dcfg.SkipDirectIPs = nil
			ec, err = dialQUIC(ctx, dcfg)
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			logf(cfg.Log, cfg.LogPrefix, "dial exit clearing degraded direct IP skip for target=%s after deadline exceeded", target)
			cfg.Degraded.ClearTarget(target)
		}
	}
	if err != nil {
		if !(errors.Is(err, context.Canceled) && ctx.Err() != nil) {
			logf(cfg.Log, cfg.LogPrefix, "dial exit quic failed target=%s mode=%s err=%v", target, mode, err)
		}
		return exit.DialResult{}, MapExitDialError(err)
	}
	authStart := time.Now()
	sess, err := exit.DialSession(ctx, ec.Conn, nil, cfg.SignerSource)
	if err != nil {
		if errors.Is(err, exit.ErrAuth) && cfg.OnAuthFailure != nil {
			cfg.OnAuthFailure(err)
		}
		if !(errors.Is(err, context.Canceled) && ctx.Err() != nil) {
			logf(cfg.Log, cfg.LogPrefix, "dial exit auth failed target=%s err=%v", target, err)
		}
		_ = ec.Close()
		return exit.DialResult{}, err
	}
	authElapsed := time.Since(authStart)
	authFP := sess.AuthFingerprint()
	if authFP != "" && cfg.OnAuthSuccess != nil {
		cfg.OnAuthSuccess(authFP)
	}
	sess.SetPathKind(ec.PathKind)
	var (
		rtt           time.Duration
		handshakeLost uint64
	)
	if st, ok := sess.Stats(); ok {
		handshakeLost = st.PacketsLost
		rtt = exitSessionRTT(st, authElapsed)
	} else {
		rtt = max(authElapsed, time.Nanosecond)
	}
	var onClose func()
	if cfg.OnConnected != nil {
		onClose = cfg.OnConnected(ec, sess)
	}
	remoteIP := ec.PeerIP()
	if !remoteIP.IsValid() && ec.Conn != nil {
		remoteIP = NetAddrIP(ec.Conn.RemoteAddr())
	}
	if cfg.LogPrefix != "" {
		remoteStr := "none"
		if remoteIP.IsValid() {
			remoteStr = remoteIP.String()
		}
		logf(cfg.Log, cfg.LogPrefix, "dial exit connected target=%s path=%s remote=%s", target, ec.PathKind, remoteStr)
	}
	return exit.DialResult{
		Session:       NewConnSession(sess, ec, onClose),
		PathKind:      ec.PathKind,
		RelayName:     ec.RelayName,
		RemoteIP:      remoteIP,
		RTT:           rtt,
		HandshakeLost: handshakeLost,
		AuthFP:        authFP,
	}, nil
}

// exitSessionRTT selects the best positive QUIC RTT estimate from st, falling
// back to authElapsed (clamped to >= 1ns) when coarse clocks or fast loopback
// handshakes leave all QUIC RTT stats at zero.
func exitSessionRTT(st exit.SessionStats, authElapsed time.Duration) time.Duration {
	switch {
	case st.MinRTT > 0:
		return st.MinRTT
	case st.SmoothedRTT > 0:
		return st.SmoothedRTT
	case st.LatestRTT > 0:
		return st.LatestRTT
	default:
		return max(authElapsed, time.Nanosecond)
	}
}

func logf(w io.Writer, prefix, format string, args ...any) {
	if w == nil || w == io.Discard || prefix == "" {
		return
	}
	_, _ = fmt.Fprintf(w, prefix+": "+format+"\n", args...)
}
