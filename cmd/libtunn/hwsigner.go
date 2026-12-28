// Non-exportable hardware signer and P-256 ECDH callback bridge for cmd/libtunn.
//
// Kept out of export.go (no import "C") so every signer, DER conversion, key
// specifier parser, and callback path can be unit-tested directly under
// CGO_ENABLED=0 (mirroring keyapi.go and tunapi.go).
package main

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"sync/atomic"

	"golang.org/x/crypto/cryptobyte"
	"golang.org/x/crypto/cryptobyte/asn1"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// hwMaxSignatureDERBytes is the buffer capacity Go provides to the native
// hardware signer callback for an ASN.1 DER NIST P-256 ECDSA signature.
// A valid DER SEQUENCE { INTEGER r, INTEGER s } for P-256 is at most 72 bytes
// (2 + 2 + 33 + 2 + 33); 128 bytes gives safe headroom while strictly bounding
// native output length.
const hwMaxSignatureDERBytes = 128

var (
	errNoHardwareSignerCallback = errors.New("hwsigner: no hardware signer callback registered")
	errNoHardwareECDHCallback   = errors.New("hwsigner: no hardware ECDH callback registered")
)

// hardwareSignFunc invokes the native keystore (Apple Secure Enclave or Android
// StrongBox/TEE) to hash payload with SHA-256 and sign it with the NIST P-256
// key identified by keyID, returning an ASN.1 DER X9.62 signature
// (`SEQUENCE { INTEGER r, INTEGER s }`).
type hardwareSignFunc func(keyID string, payload []byte) ([]byte, error)

// hardwareECDHFunc invokes the native keystore to compute the raw 32-byte
// NIST P-256 ECDH shared secret (X coordinate) between keyID and the 65-byte
// uncompressed SEC1 peer public key (0x04 || X || Y).
type hardwareECDHFunc func(keyID string, peerPubUncompressed []byte) ([]byte, error)

// hardwareSignerCallback stores the optional process-wide native signing hook
// registered by Swift (Runner / PacketTunnel) or Kotlin/JNI (MainActivity /
// TunnVpnRuntime) via tunn_set_hardware_signer_callback.
var hardwareSignerCallback atomic.Pointer[hardwareSignFunc]

func setHardwareSignerCallback(fn hardwareSignFunc) {
	if fn == nil {
		hardwareSignerCallback.Store(nil)
		return
	}
	hardwareSignerCallback.Store(&fn)
}

func currentHardwareSignerCallback() hardwareSignFunc {
	if p := hardwareSignerCallback.Load(); p != nil {
		return *p
	}
	return nil
}

// hardwareECDHCallback stores the optional process-wide native P-256 ECDH hook
// registered via tunn_set_hardware_ecdh_callback so cmd/libtunn can unwrap
// P-256 sealed room-agent blobs without private key bytes in Go memory.
var hardwareECDHCallback atomic.Pointer[hardwareECDHFunc]

func setHardwareECDHCallback(fn hardwareECDHFunc) {
	if fn == nil {
		hardwareECDHCallback.Store(nil)
		return
	}
	hardwareECDHCallback.Store(&fn)
}

func currentHardwareECDHCallback() hardwareECDHFunc {
	if p := hardwareECDHCallback.Load(); p != nil {
		return *p
	}
	return nil
}

// hardwareKeySpec is the canonical structured JSON key specifier accepted in
// place of an OpenSSH PEM private key (or legacy base64 Ed25519 seed in
// tunn_open_room_agents_blob) across every cmd/libtunn FFI surface:
//
//	{"hw_key_id":"<native key tag/alias>","hw_public_key_openssh":"ecdsa-sha2-nistp256 AAAA..."}
//
// Because neither PEM keys ("-----BEGIN ...") nor standard base64 seeds can
// start with "{", detection is unambiguous and fail-closed.
type hardwareKeySpec struct {
	KeyID            string `json:"hw_key_id"`
	PublicKeyOpenSSH string `json:"hw_public_key_openssh"`
}

type parsedHardwareKey struct {
	keyID   string
	pub     ssh.PublicKey
	ecdhPub *ecdh.PublicKey
	fp      string
}

// isHardwareKeySpec reports whether raw uses the JSON hardware key specifier
// envelope rather than a PEM private key or base64 seed.
func isHardwareKeySpec(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), "{")
}

// parseHardwareKeySpec strictly validates a JSON hardware key specifier and
// returns its key ID, OpenSSH public key, NIST P-256 ECDH public key, and
// SHA-256 fingerprint. Rejects unknown fields, trailing data, empty/NUL key
// IDs, authorized_keys options, and non-P-256 or off-curve keys.
func parseHardwareKeySpec(raw string) (parsedHardwareKey, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return parsedHardwareKey{}, errors.New("hwsigner: expected JSON hardware key specifier")
	}

	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var spec hardwareKeySpec
	if err := dec.Decode(&spec); err != nil {
		return parsedHardwareKey{}, fmt.Errorf("hwsigner: parse key spec: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return parsedHardwareKey{}, errors.New("hwsigner: trailing data after key spec JSON")
	}

	if strings.TrimSpace(spec.KeyID) == "" {
		return parsedHardwareKey{}, errors.New("hwsigner: empty hw_key_id")
	}
	if strings.ContainsRune(spec.KeyID, 0) {
		return parsedHardwareKey{}, errors.New("hwsigner: hw_key_id contains NUL byte")
	}

	pubLine := strings.TrimSpace(spec.PublicKeyOpenSSH)
	if pubLine == "" {
		return parsedHardwareKey{}, errors.New("hwsigner: empty hw_public_key_openssh")
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(pubLine))
	if err != nil {
		return parsedHardwareKey{}, fmt.Errorf("hwsigner: parse hw_public_key_openssh: %w", err)
	}
	if len(options) != 0 {
		return parsedHardwareKey{}, errors.New("hwsigner: hw_public_key_openssh must not include key options")
	}
	if strings.TrimSpace(string(rest)) != "" {
		return parsedHardwareKey{}, errors.New("hwsigner: hw_public_key_openssh must contain a single key")
	}
	if pub.Type() != ssh.KeyAlgoECDSA256 {
		return parsedHardwareKey{}, fmt.Errorf("hwsigner: hardware key must be %s, got %s", ssh.KeyAlgoECDSA256, pub.Type())
	}
	cpk, ok := pub.(ssh.CryptoPublicKey)
	if !ok {
		return parsedHardwareKey{}, errors.New("hwsigner: public key does not expose crypto.PublicKey")
	}
	ecPub, ok := cpk.CryptoPublicKey().(*ecdsa.PublicKey)
	if !ok || ecPub == nil || ecPub.Curve != elliptic.P256() {
		return parsedHardwareKey{}, errors.New("hwsigner: hardware public key must use NIST P-256 curve")
	}
	ecdhPub, err := ecPub.ECDH()
	if err != nil {
		return parsedHardwareKey{}, fmt.Errorf("hwsigner: invalid NIST P-256 public key: %w", err)
	}
	if len(ecdhPub.Bytes()) != proto.P256UncompressedPubSize {
		return parsedHardwareKey{}, errors.New("hwsigner: unexpected P-256 public key encoding")
	}

	return parsedHardwareKey{
		keyID:   spec.KeyID,
		pub:     pub,
		ecdhPub: ecdhPub,
		fp:      ssh.FingerprintSHA256(pub),
	}, nil
}

// parseSigner builds an ssh.Signer from either a JSON hardware key specifier
// (delegating signing to the process-wide native hardware signer callback) or
// a legacy OpenSSH/PEM private key string.
func parseSigner(keySpec string) (ssh.Signer, error) {
	if isHardwareKeySpec(keySpec) {
		hw, err := parseHardwareKeySpec(keySpec)
		if err != nil {
			return nil, err
		}
		if currentHardwareSignerCallback() == nil {
			return nil, errNoHardwareSignerCallback
		}
		return &hardwareSigner{
			keyID: hw.keyID,
			pub:   hw.pub,
		}, nil
	}
	return ssh.ParsePrivateKey([]byte(keySpec))
}

// signerHardwareKeyID returns the native hardware key ID if signer is a
// *hardwareSigner, or "" for software PEM signers.
func signerHardwareKeyID(signer ssh.Signer) string {
	if hs, ok := signer.(*hardwareSigner); ok && hs != nil {
		return hs.keyID
	}
	return ""
}

// hardwareSigner implements ssh.Signer and ssh.AlgorithmSigner backed by a
// non-exportable NIST P-256 hardware key accessed exclusively via the native
// C callback registered by tunn_set_hardware_signer_callback.
type hardwareSigner struct {
	keyID string
	pub   ssh.PublicKey
}

var (
	_ ssh.Signer          = (*hardwareSigner)(nil)
	_ ssh.AlgorithmSigner = (*hardwareSigner)(nil)
)

// PublicKey implements ssh.Signer.
func (s *hardwareSigner) PublicKey() ssh.PublicKey {
	return s.pub
}

// Sign implements ssh.Signer. It delegates SHA-256 + ECDSA-P256 signing of
// data to the registered native callback (expecting an ASN.1 DER X9.62
// signature) and converts (r, s) to an OpenSSH ecdsa-sha2-nistp256 signature.
func (s *hardwareSigner) Sign(_ io.Reader, data []byte) (*ssh.Signature, error) {
	cb := currentHardwareSignerCallback()
	if cb == nil {
		return nil, errNoHardwareSignerCallback
	}
	derSig, err := cb(s.keyID, data)
	if err != nil {
		return nil, fmt.Errorf("hwsigner: native sign failed: %w", err)
	}
	r, sigS, err := parseECDSAP256SignatureDER(derSig)
	if err != nil {
		return nil, err
	}
	blob := ssh.Marshal(struct {
		R *big.Int
		S *big.Int
	}{
		R: r,
		S: sigS,
	})
	return &ssh.Signature{
		Format: ssh.KeyAlgoECDSA256,
		Blob:   blob,
	}, nil
}

// SignWithAlgorithm implements ssh.AlgorithmSigner, accepting only "" or
// ecdsa-sha2-nistp256 and failing closed on any other requested algorithm.
func (s *hardwareSigner) SignWithAlgorithm(rand io.Reader, data []byte, algorithm string) (*ssh.Signature, error) {
	if algorithm != "" && algorithm != ssh.KeyAlgoECDSA256 {
		return nil, fmt.Errorf("hwsigner: unsupported signature algorithm %q", algorithm)
	}
	return s.Sign(rand, data)
}

// parseECDSAP256SignatureDER strictly decodes an ASN.1 DER X9.62 ECDSA
// signature (`SEQUENCE { INTEGER r, INTEGER s }`) for NIST P-256, enforcing
// canonical DER encoding, no trailing bytes, and 0 < r, s < N.
func parseECDSAP256SignatureDER(der []byte) (*big.Int, *big.Int, error) {
	if len(der) == 0 || len(der) > hwMaxSignatureDERBytes {
		return nil, nil, fmt.Errorf("hwsigner: invalid DER signature length %d", len(der))
	}
	input := cryptobyte.String(der)
	var inner cryptobyte.String
	if !input.ReadASN1(&inner, asn1.SEQUENCE) || !input.Empty() {
		return nil, nil, errors.New("hwsigner: invalid ASN.1 DER signature sequence")
	}
	var r, s big.Int
	if !inner.ReadASN1Integer(&r) || !inner.ReadASN1Integer(&s) || !inner.Empty() {
		return nil, nil, errors.New("hwsigner: invalid ASN.1 DER signature integers")
	}
	order := elliptic.P256().Params().N
	if r.Sign() <= 0 || r.Cmp(order) >= 0 || s.Sign() <= 0 || s.Cmp(order) >= 0 {
		return nil, nil, errors.New("hwsigner: ECDSA signature components out of P-256 range")
	}
	return &r, &s, nil
}
