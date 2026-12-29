package ssh443

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
)

// TransportReportEnv names an optional file path where ProxyAutoWithOptions records which
// transport won ("443" or "22") before splicing, so a parent process (such as
// the node daemon) can preserve the working transport across reconnects and
// report accurate transport status.
const TransportReportEnv = "TUNN_SSH443_TRANSPORT_FILE"

// dialTCPAuto is the direct TCP dialer used by DialAutoWithOptions. Exposed
// as a package var so tests can simulate a silently blackholed :22.
var dialTCPAuto = func(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// DialOptions configures caller signer resolution for DialWithOptions.
type DialOptions struct {
	Relay          string
	ConfigHost     string
	SSH            []string
	Identities     []string
	HintIdentities []string
	// TouchHint, when non-nil (interactive TTY stderr only — never stdout or
	// daemon log files), receives a concise prompt when waiting on hardware
	// key / Touch ID confirmation.
	TouchHint io.Writer
	// SignerOptions, when non-nil, overrides the base CallerSignerOptions
	// (useful for injecting test seams such as RunSSHG or DialAgent).
	SignerOptions *CallerSignerOptions
}

func relayHostPortFromWSURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "tunn.sh"
	}
	host, port := SplitRelay(u.Host)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return "tunn.sh"
	}
	defaultPort := "80"
	if strings.EqualFold(u.Scheme, "wss") {
		defaultPort = "443"
	}
	if port == "" || port == defaultPort {
		return host
	}
	return net.JoinHostPort(host, port)
}

// DialWithOptions dials the ws:// or wss:// URL and authenticates using the
// unified caller signer resolver (ResolveCallerSigners). The first identity
// the relay accepts wins and its live net.Conn is returned.
func DialWithOptions(ctx context.Context, raw string, opts DialOptions) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := withHandshakeTimeout(ctx)
	defer cancel()
	var resolverOpts CallerSignerOptions
	if opts.SignerOptions != nil {
		resolverOpts = *opts.SignerOptions
	}
	relay := strings.TrimSpace(opts.Relay)
	if relay == "" {
		relay = strings.TrimSpace(resolverOpts.Relay)
	}
	if relay == "" {
		relay = relayHostPortFromWSURL(raw)
	}
	resolverOpts.Relay = relay
	if strings.TrimSpace(opts.ConfigHost) != "" {
		resolverOpts.ConfigHost = strings.TrimSpace(opts.ConfigHost)
	}
	if len(opts.SSH) > 0 {
		resolverOpts.SSH = opts.SSH
	}
	if len(opts.Identities) > 0 {
		resolverOpts.Identities = opts.Identities
	}
	if len(opts.HintIdentities) > 0 {
		resolverOpts.HintIdentities = opts.HintIdentities
	}

	items, cleanup, err := resolveCallerSigners(ctx, resolverOpts)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	var lastErr error
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sg := WrapSignerWithTouchHint(item.signer, opts.TouchHint, item.fromAgent)
		conn, err := DialURL(ctx, raw, sg)
		if err != nil {
			if errors.Is(err, errUnauthorized) {
				lastErr = err
				continue
			}
			return nil, err
		}
		return conn, nil
	}
	if lastErr == nil {
		lastErr = errUnauthorized
	}
	return nil, lastErr
}

// DialAutoWithOptions runs a Happy Eyeballs staggered race (DialSSH443AutoResult)
// between direct TCP (tcpAddr) and the :443 WebSocket endpoint (wsURL) with
// explicit DialOptions, returning the winning connection and whether :443
// WebSocket won.
func DialAutoWithOptions(ctx context.Context, tcpAddr, wsURL string, opts DialOptions) (net.Conn, bool, error) {
	ctx, cancel := withHandshakeTimeout(ctx)
	defer cancel()
	return DialSSH443AutoResult(ctx,
		func(dctx context.Context) (net.Conn, error) {
			return dialTCPAuto(dctx, tcpAddr)
		},
		func(dctx context.Context) (net.Conn, error) {
			return DialWithOptions(dctx, wsURL, opts)
		},
	)
}

// Proxy dials the ws:// or wss:// URL and splices the SSH byte stream between
// the WebSocket and stdin/stdout, so it can serve as an SSH ProxyCommand. It
// authenticates with identities (each a `-i` private-key path); when none is
// given it uses the unified caller signer resolver. The first identity the
// relay accepts wins, so a machine with several keys can upgrade with the one
// that belongs to a room.
//
// Nothing is written to stdout except the SSH byte stream: diagnostics belong
// on stderr, or they would corrupt the proxy's output.
func Proxy(ctx context.Context, raw string, identities []string, stdin io.Reader, stdout io.Writer) error {
	return ProxyWithOptions(ctx, raw, DialOptions{Identities: identities}, stdin, stdout)
}

// ProxyWithOptions is Proxy with explicit DialOptions (such as Relay and SSH).
func ProxyWithOptions(ctx context.Context, raw string, opts DialOptions, stdin io.Reader, stdout io.Writer) error {
	conn, err := DialWithOptions(ctx, raw, opts)
	if err != nil {
		return err
	}
	return splice(ctx, conn, stdin, stdout)
}

// ProxyAutoWithOptions runs a Happy Eyeballs race between direct TCP (tcpAddr)
// and the :443 WebSocket endpoint (wsURL) via DialAutoWithOptions, then splices
// the winning socket between stdin and stdout for use as an SSH ProxyCommand.
func ProxyAutoWithOptions(ctx context.Context, tcpAddr, wsURL string, opts DialOptions, stdin io.Reader, stdout io.Writer) error {
	conn, usedWS, err := DialAutoWithOptions(ctx, tcpAddr, wsURL, opts)
	if err != nil {
		return err
	}
	if path := os.Getenv(TransportReportEnv); path != "" {
		label := "22"
		if usedWS {
			label = "443"
		}
		_ = os.WriteFile(path, []byte(label), 0o600)
	}
	return splice(ctx, conn, stdin, stdout)
}

// splice bidirectional-copies until either side ends, then closes the transport.
func splice(ctx context.Context, conn net.Conn, stdin io.Reader, stdout io.Writer) error {
	var localClose atomic.Bool
	if ctx != nil {
		stop := context.AfterFunc(ctx, func() {
			localClose.Store(true)
			_ = conn.Close()
		})
		defer stop()
	}
	go func() {
		_, copyErr := io.Copy(conn, stdin)
		// ssh closed our stdin (the session is over): end the transport so the
		// stdout copy unblocks and the proxy exits.
		if copyErr == nil {
			localClose.Store(true)
		}
		_ = conn.Close()
	}()
	_, err := io.Copy(stdout, conn)
	localClosed := localClose.Load()
	_ = conn.Close()
	if err != nil && (localClosed || errors.Is(err, net.ErrClosed)) {
		err = nil // a normal teardown, not a failure
	}
	return err
}
