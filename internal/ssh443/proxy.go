package ssh443

import (
	"context"
	"errors"
	"io"
	"net"
	"os"

	"golang.org/x/crypto/ssh"
)

// TransportReportEnv names an optional file path where ProxyAuto records which
// transport won ("443" or "22") before splicing, so a parent process (such as
// the node daemon) can preserve the working transport across reconnects and
// report accurate transport status.
const TransportReportEnv = "TUNN_SSH443_TRANSPORT_FILE"

// dialTCPAuto is the direct TCP dialer used by DialAutoWithIdentities. Exposed
// as a package var so tests can simulate a silently blackholed :22.
var dialTCPAuto = func(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// DialWithIdentities dials the ws:// or wss:// URL and authenticates with
// identities (each a `-i` private-key path); when none is given it uses
// SignersFromEnv (ssh-agent, then the default user keys). The first identity
// the relay accepts wins and its live net.Conn is returned.
func DialWithIdentities(ctx context.Context, raw string, identities []string) (net.Conn, error) {
	signers, cleanup, err := resolveSigners(identities)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	var lastErr error
	for _, sg := range signers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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

// DialAutoWithIdentities runs a Happy Eyeballs staggered race (DialSSH443AutoResult)
// between direct TCP (tcpAddr) and the :443 WebSocket endpoint (wsURL), returning
// the winning connection and whether :443 WebSocket won.
func DialAutoWithIdentities(ctx context.Context, tcpAddr, wsURL string, identities []string) (net.Conn, bool, error) {
	ctx, cancel := withHandshakeTimeout(ctx)
	defer cancel()
	return DialSSH443AutoResult(ctx,
		func(dctx context.Context) (net.Conn, error) {
			return dialTCPAuto(dctx, tcpAddr)
		},
		func(dctx context.Context) (net.Conn, error) {
			return DialWithIdentities(dctx, wsURL, identities)
		},
	)
}

// Proxy dials the ws:// or wss:// URL and splices the SSH byte stream between
// the WebSocket and stdin/stdout, so it can serve as an SSH ProxyCommand. It
// authenticates with identities (each a `-i` private-key path); when none is
// given it uses SignersFromEnv (ssh-agent, then the default user keys). The
// first identity the relay accepts wins, so a machine with several keys can
// upgrade with the one that belongs to a room.
//
// Nothing is written to stdout except the SSH byte stream: diagnostics belong
// on stderr, or they would corrupt the proxy's output.
func Proxy(ctx context.Context, raw string, identities []string, stdin io.Reader, stdout io.Writer) error {
	conn, err := DialWithIdentities(ctx, raw, identities)
	if err != nil {
		return err
	}
	return splice(conn, stdin, stdout)
}

// ProxyAuto runs a Happy Eyeballs race between direct TCP (tcpAddr) and the
// :443 WebSocket endpoint (wsURL) via DialAutoWithIdentities, then splices the
// winning socket between stdin and stdout for use as an SSH ProxyCommand.
func ProxyAuto(ctx context.Context, tcpAddr, wsURL string, identities []string, stdin io.Reader, stdout io.Writer) error {
	conn, usedWS, err := DialAutoWithIdentities(ctx, tcpAddr, wsURL, identities)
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
	return splice(conn, stdin, stdout)
}

func resolveSigners(identities []string) ([]ssh.Signer, func(), error) {
	if len(identities) == 0 {
		return signersFromEnv("")
	}
	var (
		out      []ssh.Signer
		cleanups []func()
	)
	cleanup := func() {
		for _, fn := range cleanups {
			fn()
		}
	}
	for _, id := range identities {
		s, fn, err := signersFromEnv(id)
		if err != nil {
			cleanup()
			return nil, func() {}, err
		}
		cleanups = append(cleanups, fn)
		out = append(out, s...)
	}
	return out, cleanup, nil
}

// splice bidirectional-copies until either side ends, then closes the transport.
func splice(conn net.Conn, stdin io.Reader, stdout io.Writer) error {
	go func() {
		_, _ = io.Copy(conn, stdin)
		// ssh closed our stdin (the session is over): end the transport so the
		// stdout copy unblocks and the proxy exits.
		_ = conn.Close()
	}()
	_, err := io.Copy(stdout, conn)
	_ = conn.Close()
	if err != nil && errors.Is(err, net.ErrClosed) {
		err = nil // a normal teardown, not a failure
	}
	return err
}
