package ssh443

import (
	"context"
	"errors"
	"io"
	"net"

	"golang.org/x/crypto/ssh"
)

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
