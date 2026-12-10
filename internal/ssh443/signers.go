package ssh443

import (
	"bytes"
	"errors"
	"fmt"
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
	if _, ok := agentSignerFor(identity, perr.PublicKey); ok {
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
func SignersFromEnv(identity string) ([]ssh.Signer, error) {
	if identity != "" {
		s, err := signerFromFile(identity)
		if err != nil {
			var perr *ssh.PassphraseMissingError
			if errors.As(err, &perr) {
				if as, ok := agentSignerFor(identity, perr.PublicKey); ok {
					return []ssh.Signer{as}, nil
				}
				return nil, &PassphraseProtectedError{Path: identity}
			}
			return nil, err
		}
		return []ssh.Signer{s}, nil
	}
	var out []ssh.Signer
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if s, err := signersFromAgent(sock); err == nil {
			out = append(out, s...)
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
		return nil, errors.New("ssh443: no SSH identity (ssh-agent, -i, or ~/.ssh/id_ed25519)")
	}
	return out, nil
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
// nil because the private key format omits it, the sibling <identity>.pub).
func agentSignerFor(identity string, pub ssh.PublicKey) (ssh.Signer, bool) {
	if pub == nil {
		if b, err := os.ReadFile(identity + ".pub"); err == nil {
			if parsed, _, _, _, err := ssh.ParseAuthorizedKey(b); err == nil {
				pub = parsed
			}
		}
	}
	if pub == nil {
		return nil, false
	}
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil, false
	}
	signers, err := signersFromAgent(sock)
	if err != nil {
		return nil, false
	}
	want := pub.Marshal()
	for _, s := range signers {
		if bytes.Equal(s.PublicKey().Marshal(), want) {
			return s, true
		}
	}
	return nil, false
}

// signersFromAgent lists the signers an ssh-agent can offer. The agent socket
// is closed when the returned signers are no longer used; a live agent.Signer
// keeps talking to the agent, so the connection outlives this call.
func signersFromAgent(sock string) ([]ssh.Signer, error) {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, err
	}
	signers, err := agent.NewClient(conn).Signers()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return signers, nil
}
