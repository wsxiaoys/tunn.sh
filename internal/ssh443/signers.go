package ssh443

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// PassphraseProtectedError reports that an SSH private key is encrypted with a
// passphrase and cannot be unlocked unattended (no matching key in ssh-agent).
type PassphraseProtectedError struct {
	Path string
}

func (e *PassphraseProtectedError) Error() string {
	return fmt.Sprintf(
		"identity key %s is passphrase-protected; tunn cannot unlock it unattended — use an unencrypted key, or load it into ssh-agent",
		e.Path,
	)
}

// CheckIdentity reports whether identity can be used unattended by stock ssh.
// It returns *PassphraseProtectedError when the key is encrypted and no
// matching signer is held by ssh-agent at SSH_AUTH_SOCK. It returns nil for an
// unencrypted key, an empty path, or a path that does not exist or cannot be
// read (stock ssh already reports a missing key).
func CheckIdentity(identity string) error {
	if identity == "" {
		return nil
	}
	_, err := signerFromFile(identity)
	if err == nil {
		return nil
	}
	var perr *ssh.PassphraseMissingError
	if !errors.As(err, &perr) {
		return nil
	}
	if _, closer, ok := agentSignerFor(identity, perr.PublicKey); ok {
		if closer != nil {
			_ = closer.Close()
		}
		return nil
	}
	return &PassphraseProtectedError{Path: identity}
}

// SignersFromEnv returns the SSH identities a caller can authenticate the :443
// upgrade with, in priority order:
//
//   - an explicit identity file (a `-i` path), if given;
//   - the keys held by the ssh-agent at SSH_AUTH_SOCK;
//   - the default user keys ~/.ssh/id_ed25519 and ~/.ssh/id_rsa, when they are
//     unencrypted.
//
// The caller tries each in turn: the relay accepts the upgrade only for a key
// it knows as a room member, so a machine with several identities may need more
// than one attempt.
//
// Note: any ssh-agent socket opened by SignersFromEnv stays open for the
// lifetime of the returned agent signers. Internal callers that use the signers
// for a single dial (such as DialWithIdentities) use signersFromEnv so the
// agent sockets are closed once authentication completes.
func SignersFromEnv(identity string) ([]ssh.Signer, error) {
	signers, _, err := signersFromEnv(identity)
	return signers, err
}

// signersFromEnv is the internal counterpart to SignersFromEnv that also
// returns a cleanup function closing every ssh-agent Unix socket opened while
// loading signers.
func signersFromEnv(identity string) ([]ssh.Signer, func(), error) {
	var closers []io.Closer
	cleanup := func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}
	if identity != "" {
		s, err := signerFromFile(identity)
		if err != nil {
			var perr *ssh.PassphraseMissingError
			if errors.As(err, &perr) {
				if as, closer, ok := agentSignerFor(identity, perr.PublicKey); ok {
					if closer != nil {
						closers = append(closers, closer)
					}
					return []ssh.Signer{as}, cleanup, nil
				}
				return nil, cleanup, &PassphraseProtectedError{Path: identity}
			}
			return nil, cleanup, err
		}
		return []ssh.Signer{s}, cleanup, nil
	}
	var out []ssh.Signer
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if s, closer, err := signersFromAgent(sock); err == nil {
			if len(s) > 0 {
				out = append(out, s...)
				closers = append(closers, closer)
			} else if closer != nil {
				_ = closer.Close()
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range []string{"id_ed25519", "id_rsa"} {
			if s, err := signerFromFile(filepath.Join(home, ".ssh", name)); err == nil {
				out = append(out, s)
			}
		}
	}
	if len(out) == 0 {
		cleanup()
		return nil, func() {}, errors.New("ssh443: no SSH identity (ssh-agent, -i, or ~/.ssh/id_ed25519)")
	}
	return out, cleanup, nil
}

// signerFromFile parses one unencrypted OpenSSH private key.
func signerFromFile(path string) (ssh.Signer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(b)
}

// agentSignerFor returns the ssh-agent signer matching pub (or, when pub is
// nil because the private key format omits it, the sibling <identity>.pub),
// along with the underlying agent socket closer. If no key matches, the agent
// socket is closed before returning.
func agentSignerFor(identity string, pub ssh.PublicKey) (ssh.Signer, io.Closer, bool) {
	if pub == nil {
		if b, err := os.ReadFile(identity + ".pub"); err == nil {
			if parsed, _, _, _, err := ssh.ParseAuthorizedKey(b); err == nil {
				pub = parsed
			}
		}
	}
	if pub == nil {
		return nil, nil, false
	}
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil, nil, false
	}
	signers, closer, err := signersFromAgent(sock)
	if err != nil {
		return nil, nil, false
	}
	want := pub.Marshal()
	for _, s := range signers {
		if bytes.Equal(s.PublicKey().Marshal(), want) {
			return s, closer, true
		}
	}
	if closer != nil {
		_ = closer.Close()
	}
	return nil, nil, false
}

// signersFromAgent lists the signers an ssh-agent can offer and returns the
// underlying Unix socket closer so callers can close it once authentication
// finishes.
func signersFromAgent(sock string) ([]ssh.Signer, io.Closer, error) {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, nil, err
	}
	signers, err := agent.NewClient(conn).Signers()
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return signers, conn, nil
}
