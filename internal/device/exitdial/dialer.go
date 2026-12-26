package exitdial

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

// DefaultNodeDialTimeout bounds a single .tunn node dial (transport setup +
// inner SSH handshake) and SSH channel open when no shorter deadline is set.
const DefaultNodeDialTimeout = 15 * time.Second

// DialerConfig configures an in-process Dialer that reaches room nodes over
// internal/x/link/dial and internal/device/relayssh (no os/exec).
type DialerConfig struct {
	Relay                string
	User                 string
	Signer               ssh.Signer
	RelayHostKey         ssh.HostKeyCallback
	RelayHostKeyPin      string
	Cache                link.CacheStore
	Pool                 *relayssh.RelayPool
	SocketControl        func(network, address string, c syscall.RawConn) error
	ListenUDP            func(network, address string) (net.PacketConn, error)
	ConfigureDial        func(*dial.Config)
	ConfigureExitMigrate func(*dial.ExitMigrateConfig)
	Resolver             func() *net.Resolver
	ResolveDirect        func(ctx context.Context, host string) (netip.Addr, error)
	OnBypassIP           func(ip netip.Addr)
	NewTransport         func(cfg relayssh.RelayClientConfig) link.RelayTransport
	NodeDialTimeout      func() time.Duration
	// DegradedRelays optionally supplies a shared degraded-relay tracker so
	// Dialer, exit.Client, and AutoMigrateOnConnected operate on one ledger.
	// When nil, NewDialer constructs its own tracker.
	DegradedRelays *DegradedRelayTracker
	Log            io.Writer
	LogPrefix      string
}

// Dialer implements NodeDialer, RawNodeDialer (for direct port-22 sshd
// connections), and exit.DialFunc (for DirectALPNExit QUIC sessions).
type Dialer struct {
	cfg            DialerConfig
	degraded       *DegradedIPTracker
	degradedRelays *DegradedRelayTracker
}

var _ RawNodeDialer = (*Dialer)(nil)

// NewDialer constructs a Dialer with the given configuration.
func NewDialer(cfg DialerConfig) *Dialer {
	if cfg.User == "" {
		cfg.User = "tunn"
	}
	degradedRelays := cfg.DegradedRelays
	if degradedRelays == nil {
		degradedRelays = NewDegradedRelayTracker(0)
	}
	return &Dialer{
		cfg:            cfg,
		degraded:       NewDegradedIPTracker(0),
		degradedRelays: degradedRelays,
	}
}

// ClearDegraded clears all tracked degraded direct IPs and peer relays (for
// example on network roam or transport reset).
func (d *Dialer) ClearDegraded() {
	if d == nil {
		return
	}
	d.degraded.Clear()
	d.degradedRelays.Clear()
}

// MarkPeerRelayDegraded marks relayName as degraded for node so subsequent
// exit dials and lateral probes exclude it until TTL elapses or ClearDegraded.
func (d *Dialer) MarkPeerRelayDegraded(node exit.ExitNode, relayName string) {
	if d == nil {
		return
	}
	d.degradedRelays.Mark(node.Name, relayName)
}

// DegradedRelays returns the degraded-relay tracker used by this dialer so
// callers (such as exit.ClientConfig.DegradedRelays) can share the same ledger.
func (d *Dialer) DegradedRelays() *DegradedRelayTracker {
	if d == nil {
		return nil
	}
	return d.degradedRelays
}

// ExcludedPeerRelays returns the peer relay names currently marked degraded for
// target.
func (d *Dialer) ExcludedPeerRelays(target string) []string {
	if d == nil {
		return nil
	}
	return d.degradedRelays.Excluded(target)
}

func mergeRelayExcludes(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	merged := make([]string, 0, len(a)+len(b))
	merged = append(merged, a...)
	merged = append(merged, b...)
	return exit.CleanRelayNames(merged)
}

func (d *Dialer) nodeDialTimeout() time.Duration {
	if d.cfg.NodeDialTimeout != nil {
		if t := d.cfg.NodeDialTimeout(); t > 0 {
			return t
		}
	}
	return DefaultNodeDialTimeout
}

func (d *Dialer) directResolver() *net.Resolver {
	if d.cfg.Resolver != nil {
		return d.cfg.Resolver()
	}
	return nil
}

func (d *Dialer) buildRelayTransport(target string) link.RelayTransport {
	rcfg := relayssh.RelayClientConfig{
		Relay:         d.cfg.Relay,
		User:          d.cfg.User,
		Target:        target,
		Port:          "22",
		Signer:        d.cfg.Signer,
		HostKey:       d.cfg.RelayHostKey,
		HostKeyPin:    d.cfg.RelayHostKeyPin,
		Pool:          d.cfg.Pool,
		SocketControl: d.cfg.SocketControl,
		Resolver:      d.directResolver(),
	}
	if d.cfg.NewTransport != nil {
		return d.cfg.NewTransport(rcfg)
	}
	return relayssh.NewRelayClient(rcfg)
}

func (d *Dialer) reportBypassIP(ip netip.Addr) {
	if d.cfg.OnBypassIP != nil && ip.IsValid() {
		d.cfg.OnBypassIP(ip.Unmap())
	}
}

// resolveDirectStunPrimary resolves the relay host's primary STUN address
// (<relayHost>:3478) over the protected direct resolver so dial never looks up
// tunn.sh through a TUN engine's own Fake-IP DNS, and reports the resolved
// relay host IP to OnBypassIP.
func (d *Dialer) resolveDirectStunPrimary(ctx context.Context, dcfg *dial.Config) {
	relayHost := strings.TrimSpace(dcfg.Relay)
	if h, _, err := net.SplitHostPort(relayHost); err == nil {
		relayHost = h
	}
	relayHost = strings.Trim(strings.TrimSpace(relayHost), "[]")
	if relayHost == "" || strings.EqualFold(relayHost, "localhost") {
		return
	}
	if ip, err := netip.ParseAddr(relayHost); err == nil {
		d.reportBypassIP(ip)
		if !ip.IsLoopback() && dcfg.StunPrimary == "" {
			dcfg.StunPrimary = net.JoinHostPort(ip.Unmap().String(), "3478")
		}
		return
	}
	if d.cfg.ResolveDirect == nil {
		return
	}
	if ip, err := d.cfg.ResolveDirect(ctx, relayHost); err == nil && ip.IsValid() {
		d.reportBypassIP(ip)
		if dcfg.StunPrimary == "" {
			dcfg.StunPrimary = net.JoinHostPort(ip.Unmap().String(), "3478")
		}
	}
}

func (d *Dialer) buildDialConfig(ctx context.Context, target string) dial.Config {
	dcfg := dial.Config{
		Relay:          d.cfg.Relay,
		Target:         target,
		Port:           "22",
		Log:            d.cfg.Log,
		Cache:          d.cfg.Cache,
		ListenUDP:      d.cfg.ListenUDP,
		SocketControl:  d.cfg.SocketControl,
		RelayTransport: d.buildRelayTransport(target),
		OnPeerEndpoint: d.reportBypassIP,
	}
	device.ApplyDialEnv(&dcfg, "", "")
	d.resolveDirectStunPrimary(ctx, &dcfg)
	if d.cfg.ConfigureDial != nil {
		d.cfg.ConfigureDial(&dcfg)
	}
	return dcfg
}

// DialRaw implements RawNodeDialer: it establishes a raw P2P/relay transport
// connection directly to node's inner sshd (port 22) without performing the
// VPN's own inner SSH handshake.
func (d *Dialer) DialRaw(ctx context.Context, node string) (net.Conn, error) {
	target := NormalizeTarget(node)
	timeout := d.nodeDialTimeout()
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()

	dcfg := d.buildDialConfig(dialCtx, target)
	conn, err := dial.Dial(dialCtx, dcfg)
	if err != nil {
		return nil, fmt.Errorf("dial(relay=%s target=%s): %w", d.cfg.Relay, target, err)
	}
	return conn, nil
}

// Dial implements NodeDialer: it establishes a transport connection to node's
// inner sshd (port 22) and completes an SSH handshake pinning hostKey.
func (d *Dialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	target := NormalizeTarget(node)
	timeout := d.nodeDialTimeout()
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()

	dcfg := d.buildDialConfig(dialCtx, target)
	conn, err := dial.Dial(dialCtx, dcfg)
	if err != nil {
		return nil, nil, fmt.Errorf("dial(relay=%s target=%s): %w", d.cfg.Relay, target, err)
	}
	release := func() {
		_ = conn.Close()
	}

	auth := &ssh.ClientConfig{
		User:            d.cfg.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(d.cfg.Signer)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	}
	cl, err := DialSSHConn(dialCtx, conn, target, auth, timeout)
	if err != nil {
		release()
		return nil, nil, err
	}
	return cl, release, nil
}

// DialExit establishes an authenticated QUIC exit session to node using the
// in-process relay transport pool and the configured SSH signer.
func (d *Dialer) DialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return d.dialExit(ctx, node, false, false)
}

// DialExitDirect establishes an authenticated QUIC exit session to node over
// direct candidates only (no external peer-relay), still honoring any active
// DegradedIPTracker skip entry.
func (d *Dialer) DialExitDirect(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return d.dialExit(ctx, node, true, false)
}

// DialExitPeerRelay establishes an authenticated QUIC exit session to node
// exclusively via external peer-relay (skipping direct candidates and WAN
// windows).
func (d *Dialer) DialExitPeerRelay(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	return d.dialExit(ctx, node, false, true)
}

func (d *Dialer) dialExit(ctx context.Context, node exit.ExitNode, directOnly, peerRelayOnly bool) (exit.DialResult, error) {
	signerSource := func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{d.cfg.Signer}, nil, nil
	}
	var onConnected func(ec *dial.ExitConn, sess *exit.Session) func()
	if !peerRelayOnly {
		onConnected = AutoMigrateOnConnected(AutoMigrateOptions{
			Target:         node.Name,
			Degraded:       d.degraded,
			DegradedRelays: d.degradedRelays,
			Configure:      d.cfg.ConfigureExitMigrate,
			Log:            d.cfg.Log,
			LogPrefix:      d.cfg.LogPrefix,
		})
	}
	return DialExit(ctx, ExitDialConfig{
		BuildDialConfig: func(ctx context.Context, target string) dial.Config {
			dcfg := d.buildDialConfig(ctx, target)
			if peerRelayOnly {
				dcfg.PeerRelayOnly = true
				dcfg.ExcludePeerRelays = mergeRelayExcludes(d.degradedRelays.Excluded(target), exit.ExcludePeerRelaysFromContext(ctx))
			} else {
				dcfg.DirectOnly = directOnly
				if d.degraded != nil {
					dcfg.SkipDirectIPs = d.degraded.SkippedIPs(target)
				}
				if !directOnly {
					dcfg.ExcludePeerRelays = mergeRelayExcludes(d.degradedRelays.Excluded(target), exit.ExcludePeerRelaysFromContext(ctx))
				}
			}
			return dcfg
		},
		SignerSource: signerSource,
		OnConnected:  onConnected,
		Degraded:     d.degraded,
		Log:          d.cfg.Log,
		LogPrefix:    d.cfg.LogPrefix,
	}, node)
}

// DialSSHConn runs ssh.NewClientConn over conn with a real handshake deadline
// and context cancellation. ssh.ClientConfig.Timeout is only honoured by
// ssh.Dial (for the TCP dial) and ignored by ssh.NewClientConn, so the deadline
// must be enforced directly on conn and cleared once the handshake succeeds.
// On any error (including deadline or cancellation), conn is closed so any
// blocked handshake Read/Write unblocks immediately.
func DialSSHConn(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig, defaultTimeout time.Duration) (*ssh.Client, error) {
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if defaultTimeout <= 0 {
		defaultTimeout = DefaultNodeDialTimeout
	}
	deadline := time.Now().Add(defaultTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	type result struct {
		client *ssh.Client
		err    error
	}
	resCh := make(chan result)
	abandoned := make(chan struct{})
	go func() {
		sc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
		if err != nil {
			select {
			case resCh <- result{err: err}:
			case <-abandoned:
			}
			return
		}
		cl := ssh.NewClient(sc, chans, reqs)
		select {
		case resCh <- result{client: cl}:
		case <-abandoned:
			_ = cl.Close()
		}
	}()

	select {
	case res := <-resCh:
		if res.err != nil {
			_ = conn.Close()
			return nil, res.err
		}
		_ = conn.SetDeadline(time.Time{})
		return res.client, nil
	case <-ctx.Done():
		close(abandoned)
		_ = conn.SetDeadline(time.Now())
		_ = conn.Close()
		return nil, ctx.Err()
	}
}
