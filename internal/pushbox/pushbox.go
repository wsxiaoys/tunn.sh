// Package pushbox seals and opens offline push notification payloads using
// NaCl anonymous sealed boxes (Curve25519 + XSalsa20-Poly1305, standard base64
// wire encoding). Each recipient device's X25519 encryption key is derived
// directly from its existing Ed25519 room device key (RFC 8032 scalar clamp
// for the private key; birational Edwards→Montgomery conversion for the public
// key), matching internal/webnoise and the Flutter client's pinenacl SealedBox.
//
// Only the node (to seal) and client tests (to verify opening) import this
// package: the tunn.sh edge server must never link it (checked in deps_test.go),
// preserving the blind-relay promise.
package pushbox

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"filippo.io/edwards25519"
	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// ErrOpenFailed is returned when a sealed box cannot be decrypted or
// authenticated by the supplied key.
var ErrOpenFailed = errors.New("pushbox: failed to open sealed box")

// X25519PublicFromEd25519 converts an Ed25519 public key to its X25519
// Montgomery form.
func X25519PublicFromEd25519(pub ed25519.PublicKey) ([32]byte, error) {
	var out [32]byte
	if len(pub) != ed25519.PublicKeySize {
		return out, errors.New("pushbox: bad ed25519 public key")
	}
	p, err := new(edwards25519.Point).SetBytes(pub)
	if err != nil {
		return out, fmt.Errorf("pushbox: ed25519 point: %w", err)
	}
	copy(out[:], p.BytesMontgomery())
	return out, nil
}

// X25519PublicFromSSH parses an authorized_keys line ("ssh-ed25519 AAAA…") and
// returns its X25519 public key.
func X25519PublicFromSSH(authorizedKey string) ([32]byte, error) {
	var out [32]byte
	pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil {
		return out, fmt.Errorf("pushbox: parse authorized key: %w", err)
	}
	return X25519PublicFromSSHKey(pk)
}

// X25519PublicFromSSHKey converts an ssh.PublicKey (must be ssh-ed25519) into
// its X25519 public key.
func X25519PublicFromSSHKey(pk ssh.PublicKey) ([32]byte, error) {
	var out [32]byte
	cpk, ok := pk.(ssh.CryptoPublicKey)
	if !ok {
		return out, errors.New("pushbox: not an ed25519 key")
	}
	ed, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
	if !ok {
		return out, errors.New("pushbox: not an ed25519 key")
	}
	return X25519PublicFromEd25519(ed)
}

// X25519KeypairFromEd25519 derives the X25519 public and private keys of an
// Ed25519 private key (RFC 8032: clamped SHA-512 of the 32-byte seed).
func X25519KeypairFromEd25519(priv ed25519.PrivateKey) (pub, sec [32]byte, err error) {
	if len(priv) != ed25519.PrivateKeySize {
		return pub, sec, errors.New("pushbox: bad ed25519 private key")
	}
	h := sha512.Sum512(priv.Seed())
	copy(sec[:], h[:32])
	sec[0] &= 248
	sec[31] &= 127
	sec[31] |= 64
	pub, err = X25519PublicFromEd25519(priv.Public().(ed25519.PublicKey))
	return pub, sec, err
}

// Seal encrypts plaintext into a base64-encoded NaCl anonymous sealed box for
// recipientPub.
func Seal(recipientPub [32]byte, plaintext []byte) (string, error) {
	return SealWithRand(recipientPub, plaintext, rand.Reader)
}

// SealWithRand encrypts plaintext using randSrc for the ephemeral keypair
// (used by deterministic cross-language vector tests).
func SealWithRand(recipientPub [32]byte, plaintext []byte, randSrc io.Reader) (string, error) {
	sealed, err := box.SealAnonymous(nil, plaintext, &recipientPub, randSrc)
	if err != nil {
		return "", fmt.Errorf("pushbox: seal: %w", err)
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Open decodes and decrypts a base64-encoded NaCl anonymous sealed box with the
// recipient's X25519 keypair.
func Open(recipientPub, recipientPriv [32]byte, encoded string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOpenFailed, err)
	}
	pt, ok := box.OpenAnonymous(nil, raw, &recipientPub, &recipientPriv)
	if !ok {
		return nil, ErrOpenFailed
	}
	return pt, nil
}

// SealPayload marshals p as JSON and seals it for recipientPub.
func SealPayload(recipientPub [32]byte, p proto.NotifyPayload) (string, error) {
	return SealPayloadWithRand(recipientPub, p, rand.Reader)
}

// SealPayloadWithRand marshals p as JSON and seals it using randSrc.
func SealPayloadWithRand(recipientPub [32]byte, p proto.NotifyPayload, randSrc io.Reader) (string, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return SealWithRand(recipientPub, b, randSrc)
}

// OpenPayload opens a base64 sealed box with an Ed25519 device private key and
// unmarshals the NotifyPayload JSON inside.
func OpenPayload(devicePriv ed25519.PrivateKey, encoded string) (proto.NotifyPayload, error) {
	pub, sec, err := X25519KeypairFromEd25519(devicePriv)
	if err != nil {
		return proto.NotifyPayload{}, err
	}
	pt, err := Open(pub, sec, encoded)
	if err != nil {
		return proto.NotifyPayload{}, err
	}
	var p proto.NotifyPayload
	if err := json.Unmarshal(pt, &p); err != nil {
		return proto.NotifyPayload{}, fmt.Errorf("pushbox: unmarshal payload: %w", err)
	}
	return p, nil
}
