package server

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"
)

const (
	relayTokenRoomDomain = "tunn-relay-room-v1"
	relayTokenSigDomain  = "tunn-relay-token-v1\n"

	relayTokenRoleA byte = 'A'
	relayTokenRoleB byte = 'B'

	relayTokenPayloadLen = 17 // vni(4) + exp(4) + role(1) + room_hash(8)
	relayTokenRawLen     = relayTokenPayloadLen + ed25519.SignatureSize
	relayTokenLen        = 108 // base64.RawURLEncoding.EncodedLen(relayTokenRawLen)

	relayTokenTTL = 60 * time.Second
)

// relayTokenClaims holds the verified payload fields of a compact Ed25519
// external-relay bind token.
type relayTokenClaims struct {
	VNI      uint32
	Exp      time.Time
	Role     byte
	RoomHash [8]byte
}

// roomHash returns the first 8 bytes of SHA-256("tunn-relay-room-v1" || roomID).
func roomHash(roomID string) [8]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(relayTokenRoomDomain))
	_, _ = h.Write([]byte(roomID))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	var out [8]byte
	copy(out[:], sum[:8])
	return out
}

// signRelayToken mints a compact 108-char Ed25519-signed Geneve bind token for
// an external relay:
//
//	payload (17 B) = vni(4, BE) || exp(4, BE, unix s) || role(1: 'A'|'B') || room_hash(8)
//	sig     (64 B) = ed25519.Sign(priv, "tunn-relay-token-v1\n" || payload)
//	token          = base64.RawURLEncoding(payload || sig)
func signRelayToken(priv ed25519.PrivateKey, vni uint32, roomID string, role byte, exp time.Time) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("relay token: invalid Ed25519 private key")
	}
	if role != relayTokenRoleA && role != relayTokenRoleB {
		return "", fmt.Errorf("relay token: invalid role %q", role)
	}
	expUnix := exp.Unix()
	if expUnix < 0 || expUnix > math.MaxUint32 {
		return "", fmt.Errorf("relay token: expiry %d out of uint32 range", expUnix)
	}

	var payload [relayTokenPayloadLen]byte
	binary.BigEndian.PutUint32(payload[0:4], vni)
	binary.BigEndian.PutUint32(payload[4:8], uint32(expUnix))
	payload[8] = role
	rh := roomHash(roomID)
	copy(payload[9:17], rh[:])

	var msg [len(relayTokenSigDomain) + relayTokenPayloadLen]byte
	copy(msg[:], relayTokenSigDomain)
	copy(msg[len(relayTokenSigDomain):], payload[:])
	sig := ed25519.Sign(priv, msg[:])

	var raw [relayTokenRawLen]byte
	copy(raw[:relayTokenPayloadLen], payload[:])
	copy(raw[relayTokenPayloadLen:], sig)
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// parseRelayToken decodes and verifies a compact external-relay token against
// pub, returning its payload claims.
func parseRelayToken(pub ed25519.PublicKey, token string) (relayTokenClaims, error) {
	if len(pub) != ed25519.PublicKeySize {
		return relayTokenClaims{}, errors.New("relay token: invalid Ed25519 public key")
	}
	if len(token) != relayTokenLen {
		return relayTokenClaims{}, fmt.Errorf("relay token: invalid length %d", len(token))
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return relayTokenClaims{}, fmt.Errorf("relay token: decode: %w", err)
	}
	if len(raw) != relayTokenRawLen {
		return relayTokenClaims{}, fmt.Errorf("relay token: decoded length %d", len(raw))
	}

	payload := raw[:relayTokenPayloadLen]
	sig := raw[relayTokenPayloadLen:]

	var msg [len(relayTokenSigDomain) + relayTokenPayloadLen]byte
	copy(msg[:], relayTokenSigDomain)
	copy(msg[len(relayTokenSigDomain):], payload)
	if !ed25519.Verify(pub, msg[:], sig) {
		return relayTokenClaims{}, errors.New("relay token: signature verification failed")
	}

	role := payload[8]
	if role != relayTokenRoleA && role != relayTokenRoleB {
		return relayTokenClaims{}, fmt.Errorf("relay token: invalid role %q", role)
	}

	var claims relayTokenClaims
	claims.VNI = binary.BigEndian.Uint32(payload[0:4])
	claims.Exp = time.Unix(int64(binary.BigEndian.Uint32(payload[4:8])), 0).UTC()
	claims.Role = role
	copy(claims.RoomHash[:], payload[9:17])
	return claims, nil
}
