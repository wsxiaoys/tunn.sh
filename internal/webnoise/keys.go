package webnoise

import (
	"crypto/ed25519"
	"errors"
	"strings"

	"golang.org/x/crypto/ssh"
)

// authorizedKey formats an Ed25519 public key as "ssh-ed25519 AAAA…".
func authorizedKey(pub ed25519.PublicKey) string {
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk)))
}

// AuthorizedKey formats an Ed25519 public key as "ssh-ed25519 AAAA…".
func AuthorizedKey(pub ed25519.PublicKey) string { return authorizedKey(pub) }

// X25519FromSSH returns the X25519 form of an ssh-ed25519 public key
// (wire or authorized_keys format); other key types fail.
func X25519FromSSH(pk ssh.PublicKey) ([]byte, error) {
	cpk, ok := pk.(ssh.CryptoPublicKey)
	if !ok {
		return nil, errors.New("not an ed25519 key")
	}
	ed, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("not an ed25519 key")
	}
	return X25519Public(ed)
}
