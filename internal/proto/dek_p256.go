package proto

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
)

const (
	// AlertDomainPrefix prefixes both the payload AEAD AAD and the host
	// Ed25519 signature input for v1 sealed alert envelopes.
	AlertDomainPrefix = "tunn-alert-v1:"
	// AlertDismissDomainPrefix prefixes the host Ed25519 signature input for
	// v1 alert dismissals.
	AlertDismissDomainPrefix = "tunn-alert-dismiss-v1:"
	// AlertDEKInfoX25519 is the HKDF-SHA256 info string for legacy X25519
	// per-recipient alert DEK wraps (92-byte wire format).
	AlertDEKInfoX25519 = "tunn-alert-dek-v1"
	// DEKWrapP256Info is the HKDF-SHA256 info string for NIST P-256 ECDH
	// per-recipient DEK wraps (125-byte wire format), shared by both
	// AlertEnvelope and AgentsBlob.
	DEKWrapP256Info = "tunn-alert-dek-p256-v1"

	// P256UncompressedPubSize is the byte length of an uncompressed SEC1
	// NIST P-256 public key (0x04 || X(32) || Y(32)).
	P256UncompressedPubSize = 65
	// P256SharedSecretSize is the byte length of a raw NIST P-256 ECDH
	// X-coordinate shared secret.
	P256SharedSecretSize = 32
	// P256WrappedDEKSize is the exact wire byte length of a P-256 wrapped
	// 32-byte DEK: ephPub(65) || nonce(12) || ct(32) || tag(16) = 125 bytes.
	P256WrappedDEKSize = P256UncompressedPubSize + chacha20poly1305.NonceSize + 32 + chacha20poly1305.Overhead
	// X25519AlertWrappedDEKSize is the exact wire byte length of an X25519
	// wrapped alert DEK: ephPub(32) || nonce(12) || ct(32) || tag(16) = 92 bytes.
	X25519AlertWrappedDEKSize = 32 + chacha20poly1305.NonceSize + 32 + chacha20poly1305.Overhead
)

// RecipientKey holds one authorized recipient public key for E2EE DEK wrapping:
// either a legacy Ed25519 public key (X25519 wrap) or a NIST P-256 ECDH public
// key (hardware-backed P-256 ECDH wrap).
type RecipientKey struct {
	Ed25519 ed25519.PublicKey
	P256    *ecdh.PublicKey
}

// Ed25519Recipient returns a RecipientKey carrying an Ed25519 public key.
func Ed25519Recipient(pub ed25519.PublicKey) RecipientKey {
	return RecipientKey{Ed25519: pub}
}

// P256Recipient returns a RecipientKey carrying a NIST P-256 ECDH public key.
func P256Recipient(pub *ecdh.PublicKey) RecipientKey {
	return RecipientKey{P256: pub}
}

// RecipientDecryptor unwraps a recipient-specific DEK from an AgentsBlob or
// AlertEnvelope without requiring raw private key bytes in Go memory.
type RecipientDecryptor interface {
	// Fingerprint optionally identifies this recipient key ("SHA256:...") when
	// opening a multi-recipient envelope directly. When empty, the envelope's
	// Keys map must contain exactly one entry (relay-trimmed wire form).
	Fingerprint() string
	// UnwrapAgentsDEK unwraps one base64-decoded DEK entry from AgentsBlob.Keys.
	UnwrapAgentsDEK(wrapped []byte) ([32]byte, bool)
	// UnwrapAlertDEK unwraps one base64-decoded DEK entry from AlertEnvelope.Keys.
	UnwrapAlertDEK(wrapped []byte) ([32]byte, bool)
}

// P256Decryptor implements RecipientDecryptor for a NIST P-256 recipient key
// using a caller-supplied ECDH function so hardware-backed callers (Secure
// Enclave / StrongBox) never expose private key bytes to Go memory.
type P256Decryptor struct {
	// FP is the optional SSH SHA256 fingerprint ("SHA256:...") of the
	// recipient key. Empty enforces len(Keys) == 1 (relay-trimmed form).
	FP string
	// PubUncompressed is the recipient's 65-byte uncompressed SEC1 P-256
	// public key (0x04 || X || Y).
	PubUncompressed []byte
	// ECDH computes the 32-byte raw P-256 ECDH shared secret (X coordinate)
	// against the 65-byte uncompressed SEC1 ephemeral public key.
	ECDH func(ephPubUncompressed []byte) ([]byte, error)
}

// NewSoftwareP256Decryptor builds a P256Decryptor backed by an in-memory NIST
// P-256 *ecdh.PrivateKey. Returns nil if priv is nil or not on P-256.
func NewSoftwareP256Decryptor(priv *ecdh.PrivateKey, fp string) *P256Decryptor {
	if priv == nil || priv.Curve() != ecdh.P256() {
		return nil
	}
	pubBytes := priv.PublicKey().Bytes()
	return &P256Decryptor{
		FP:              fp,
		PubUncompressed: pubBytes,
		ECDH: func(ephPubUncompressed []byte) ([]byte, error) {
			ephPub, err := ecdh.P256().NewPublicKey(ephPubUncompressed)
			if err != nil {
				return nil, err
			}
			return priv.ECDH(ephPub)
		},
	}
}

// Fingerprint implements RecipientDecryptor.
func (d *P256Decryptor) Fingerprint() string {
	if d == nil {
		return ""
	}
	return d.FP
}

// UnwrapAgentsDEK implements RecipientDecryptor using the 125-byte P-256 wrap format.
func (d *P256Decryptor) UnwrapAgentsDEK(wrapped []byte) ([32]byte, bool) {
	if d == nil {
		return [32]byte{}, false
	}
	return UnwrapDEKP256(wrapped, d.PubUncompressed, d.ECDH)
}

// UnwrapAlertDEK implements RecipientDecryptor using the 125-byte P-256 wrap format.
func (d *P256Decryptor) UnwrapAlertDEK(wrapped []byte) ([32]byte, bool) {
	if d == nil {
		return [32]byte{}, false
	}
	return UnwrapDEKP256(wrapped, d.PubUncompressed, d.ECDH)
}

// Ed25519Decryptor implements RecipientDecryptor for a legacy 32-byte Ed25519
// seed (unwrapping 80-byte NaCl sealed boxes for AgentsBlob and 92-byte X25519
// HKDF/ChaCha20-Poly1305 wraps for AlertEnvelope).
type Ed25519Decryptor struct {
	// FP is the optional SSH SHA256 fingerprint ("SHA256:...") of the
	// recipient key. Empty enforces len(Keys) == 1 (relay-trimmed form).
	FP   string
	Seed []byte
}

// Fingerprint implements RecipientDecryptor.
func (d *Ed25519Decryptor) Fingerprint() string {
	if d == nil {
		return ""
	}
	return d.FP
}

func (d *Ed25519Decryptor) deriveX25519() (priv, pub [32]byte, ok bool) {
	if d == nil || len(d.Seed) != ed25519.SeedSize {
		return [32]byte{}, [32]byte{}, false
	}
	h := sha512.Sum512(d.Seed)
	copy(priv[:], h[:32])
	pubSlice, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil || len(pubSlice) != 32 {
		return [32]byte{}, [32]byte{}, false
	}
	copy(pub[:], pubSlice)
	return priv, pub, true
}

// UnwrapAgentsDEK implements RecipientDecryptor for 80-byte NaCl sealed boxes.
func (d *Ed25519Decryptor) UnwrapAgentsDEK(wrapped []byte) ([32]byte, bool) {
	priv, pub, ok := d.deriveX25519()
	if !ok {
		return [32]byte{}, false
	}
	dekSlice, ok := box.OpenAnonymous(nil, wrapped, &pub, &priv)
	if !ok || len(dekSlice) != 32 {
		return [32]byte{}, false
	}
	var dek [32]byte
	copy(dek[:], dekSlice)
	return dek, true
}

// UnwrapAlertDEK implements RecipientDecryptor for 92-byte X25519 alert wraps.
func (d *Ed25519Decryptor) UnwrapAlertDEK(wrapped []byte) ([32]byte, bool) {
	if len(wrapped) != X25519AlertWrappedDEKSize {
		return [32]byte{}, false
	}
	priv, pub, ok := d.deriveX25519()
	if !ok {
		return [32]byte{}, false
	}
	ephPub := wrapped[:32]
	wrapNonce := wrapped[32 : 32+chacha20poly1305.NonceSize]
	wrapCT := wrapped[32+chacha20poly1305.NonceSize:]

	shared, err := curve25519.X25519(priv[:], ephPub)
	if err != nil {
		return [32]byte{}, false
	}
	salt := make([]byte, 0, 64)
	salt = append(salt, ephPub...)
	salt = append(salt, pub[:]...)
	wrapKey, err := hkdf.Key(sha256.New, shared, salt, AlertDEKInfoX25519, chacha20poly1305.KeySize)
	if err != nil {
		return [32]byte{}, false
	}
	wrapAEAD, err := chacha20poly1305.New(wrapKey)
	if err != nil {
		return [32]byte{}, false
	}
	dekSlice, err := wrapAEAD.Open(nil, wrapNonce, wrapCT, nil)
	if err != nil || len(dekSlice) != 32 {
		return [32]byte{}, false
	}
	var dek [32]byte
	copy(dek[:], dekSlice)
	return dek, true
}

// WrapDEKP256 wraps a 32-byte DEK for recipPub (NIST P-256) using a freshly
// generated ephemeral P-256 keypair, HKDF-SHA256, and ChaCha20-Poly1305.
//
// Wire format (125 bytes):
//
//	ephPubUncompressed(65, 0x04||X||Y) || nonce(12) || ct(32) || tag(16)
func WrapDEKP256(dek []byte, recipPub *ecdh.PublicKey, rng io.Reader) ([]byte, error) {
	if rng == nil {
		return nil, errors.New("proto: nil rng")
	}
	if recipPub == nil || recipPub.Curve() != ecdh.P256() {
		return nil, errors.New("proto: recipient key must be P-256")
	}
	ephPriv, err := ecdh.P256().GenerateKey(rng)
	if err != nil {
		return nil, fmt.Errorf("proto: generate ephemeral P-256 key: %w", err)
	}
	var wrapNonce [chacha20poly1305.NonceSize]byte
	if _, err := io.ReadFull(rng, wrapNonce[:]); err != nil {
		return nil, fmt.Errorf("proto: read P-256 wrap nonce: %w", err)
	}
	return WrapDEKP256WithEphemeral(dek, recipPub, ephPriv, wrapNonce[:])
}

// WrapDEKP256WithEphemeral wraps a 32-byte DEK for recipPub using caller-chosen
// ephemeral P-256 private key and 12-byte nonce. Used by WrapDEKP256 and
// deterministic cross-stack golden vector tests.
func WrapDEKP256WithEphemeral(dek []byte, recipPub *ecdh.PublicKey, ephPriv *ecdh.PrivateKey, wrapNonce []byte) ([]byte, error) {
	if len(dek) != 32 {
		return nil, fmt.Errorf("proto: invalid DEK length %d", len(dek))
	}
	if recipPub == nil || recipPub.Curve() != ecdh.P256() {
		return nil, errors.New("proto: recipient key must be P-256")
	}
	if ephPriv == nil || ephPriv.Curve() != ecdh.P256() {
		return nil, errors.New("proto: ephemeral key must be P-256")
	}
	if len(wrapNonce) != chacha20poly1305.NonceSize {
		return nil, fmt.Errorf("proto: invalid wrap nonce length %d", len(wrapNonce))
	}

	ephPubBytes := ephPriv.PublicKey().Bytes()
	recipPubBytes := recipPub.Bytes()
	if len(ephPubBytes) != P256UncompressedPubSize || ephPubBytes[0] != 0x04 {
		return nil, errors.New("proto: ephemeral P-256 public key is not uncompressed SEC1")
	}
	if len(recipPubBytes) != P256UncompressedPubSize || recipPubBytes[0] != 0x04 {
		return nil, errors.New("proto: recipient P-256 public key is not uncompressed SEC1")
	}

	shared, err := ephPriv.ECDH(recipPub)
	if err != nil {
		return nil, fmt.Errorf("proto: P-256 ECDH: %w", err)
	}
	if len(shared) != P256SharedSecretSize {
		return nil, fmt.Errorf("proto: unexpected P-256 shared secret length %d", len(shared))
	}

	salt := make([]byte, 0, 2*P256UncompressedPubSize)
	salt = append(salt, ephPubBytes...)
	salt = append(salt, recipPubBytes...)
	wrapKey, err := hkdf.Key(sha256.New, shared, salt, DEKWrapP256Info, chacha20poly1305.KeySize)
	if err != nil {
		return nil, fmt.Errorf("proto: HKDF-SHA256: %w", err)
	}
	wrapAEAD, err := chacha20poly1305.New(wrapKey)
	if err != nil {
		return nil, fmt.Errorf("proto: chacha20poly1305: %w", err)
	}

	wrapped := make([]byte, 0, P256WrappedDEKSize)
	wrapped = append(wrapped, ephPubBytes...)
	wrapped = append(wrapped, wrapNonce...)
	wrapped = wrapAEAD.Seal(wrapped, wrapNonce, dek, nil)
	return wrapped, nil
}

// UnwrapDEKP256 unwraps a 125-byte P-256 wrapped DEK using recipPubUncompressed
// (65-byte uncompressed SEC1 0x04||X||Y) and ecdhFn (computing the 32-byte raw
// P-256 ECDH shared secret against the 65-byte uncompressed ephemeral key).
//
// Validates both points on P-256 before invoking ecdhFn and fails closed on
// any malformed input, ECDH error, or AEAD authentication failure.
func UnwrapDEKP256(wrapped, recipPubUncompressed []byte, ecdhFn func(ephPubUncompressed []byte) ([]byte, error)) ([32]byte, bool) {
	if len(wrapped) != P256WrappedDEKSize || wrapped[0] != 0x04 {
		return [32]byte{}, false
	}
	if len(recipPubUncompressed) != P256UncompressedPubSize || recipPubUncompressed[0] != 0x04 || ecdhFn == nil {
		return [32]byte{}, false
	}
	if _, err := ecdh.P256().NewPublicKey(recipPubUncompressed); err != nil {
		return [32]byte{}, false
	}

	ephPub := wrapped[:P256UncompressedPubSize]
	if _, err := ecdh.P256().NewPublicKey(ephPub); err != nil {
		return [32]byte{}, false
	}
	ephPubCopy := make([]byte, P256UncompressedPubSize)
	copy(ephPubCopy, ephPub)

	shared, err := ecdhFn(ephPubCopy)
	if err != nil || len(shared) != P256SharedSecretSize {
		return [32]byte{}, false
	}

	salt := make([]byte, 0, 2*P256UncompressedPubSize)
	salt = append(salt, ephPub...)
	salt = append(salt, recipPubUncompressed...)
	wrapKey, err := hkdf.Key(sha256.New, shared, salt, DEKWrapP256Info, chacha20poly1305.KeySize)
	if err != nil {
		return [32]byte{}, false
	}
	wrapAEAD, err := chacha20poly1305.New(wrapKey)
	if err != nil {
		return [32]byte{}, false
	}

	wrapNonce := wrapped[P256UncompressedPubSize : P256UncompressedPubSize+chacha20poly1305.NonceSize]
	wrapCT := wrapped[P256UncompressedPubSize+chacha20poly1305.NonceSize:]
	dekSlice, err := wrapAEAD.Open(nil, wrapNonce, wrapCT, nil)
	if err != nil || len(dekSlice) != 32 {
		return [32]byte{}, false
	}
	var dek [32]byte
	copy(dek[:], dekSlice)
	return dek, true
}
