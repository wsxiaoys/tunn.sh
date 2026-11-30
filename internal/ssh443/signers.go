package ssh443

import (
	"errors"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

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
