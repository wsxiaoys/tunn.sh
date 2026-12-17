package server

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

const (
	ticketPrefix   = "tk_"
	ticketHKDFInfo = "tunn.sh/enroll-ticket/v1"
)

var (
	errTicketInvalid = errors.New("invalid enrollment ticket")
	errTicketExpired = errors.New("expired enrollment ticket")
)

type ticketClaims struct {
	RoomID      string `json:"r"`
	Exp         int64  `json:"e"`
	ExpectedRev uint64 `json:"v,omitempty"` // >0 = strict single-use via Room.Rev; 0 = reusable until Exp
}

// deriveTicketKey derives the 32-byte HMAC-SHA256 signing key for stateless
// enrollment tickets from the SSH host private key so every edge sharing the
// same host key mints and verifies the same tickets.
func deriveTicketKey(cfg Config) ([]byte, error) {
	switch {
	case len(cfg.HostKeyPEM) > 0:
		return deriveTicketKeyFromPEM(cfg.HostKeyPEM)
	case cfg.HostKeyPath != "":
		pemBytes, err := os.ReadFile(cfg.HostKeyPath)
		if err != nil {
			return nil, fmt.Errorf("read host key for ticket derivation: %w", err)
		}
		return deriveTicketKeyFromPEM(pemBytes)
	default:
		var ikm [32]byte
		if _, err := rand.Read(ikm[:]); err != nil {
			return nil, fmt.Errorf("generate ephemeral ticket key: %w", err)
		}
		return hkdf.Key(sha256.New, ikm[:], nil, ticketHKDFInfo, 32)
	}
}

func deriveTicketKeyFromPEM(pemBytes []byte) ([]byte, error) {
	raw, err := gossh.ParseRawPrivateKey(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("parse host private key: %w", err)
	}
	var ikm []byte
	switch k := raw.(type) {
	case ed25519.PrivateKey:
		ikm = k.Seed()
	case *ed25519.PrivateKey:
		ikm = k.Seed()
	default:
		ikm, err = x509.MarshalPKCS8PrivateKey(raw)
		if err != nil {
			return nil, fmt.Errorf("marshal host private key: %w", err)
		}
	}
	return hkdf.Key(sha256.New, ikm, nil, ticketHKDFInfo, 32)
}

func (s *Server) mintTicket(roomID string, expectedRev uint64, ttl time.Duration) (string, error) {
	return s.mintTicketAt(roomID, expectedRev, time.Now(), ttl)
}

func (s *Server) mintTicketAt(roomID string, expectedRev uint64, now time.Time, ttl time.Duration) (string, error) {
	if len(s.ticketKey) == 0 {
		return "", errors.New("ticket signing key not initialized")
	}
	if roomID == "" {
		return "", errors.New("ticket room id is required")
	}
	if ttl <= 0 {
		return "", errors.New("ticket ttl must be positive")
	}
	claims := ticketClaims{
		RoomID:      roomID,
		Exp:         now.Add(ttl).Unix(),
		ExpectedRev: expectedRev,
	}
	rawJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(rawJSON)
	mac := hmac.New(sha256.New, s.ticketKey)
	_, _ = mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return ticketPrefix + payload + "." + sig, nil
}

func (s *Server) verifyTicket(raw string, now time.Time) (ticketClaims, error) {
	if len(s.ticketKey) == 0 {
		return ticketClaims{}, errTicketInvalid
	}
	rest, ok := strings.CutPrefix(raw, ticketPrefix)
	if !ok {
		return ticketClaims{}, errTicketInvalid
	}
	payload, sigEnc, ok := strings.Cut(rest, ".")
	if !ok || payload == "" || sigEnc == "" || strings.Contains(sigEnc, ".") {
		return ticketClaims{}, errTicketInvalid
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigEnc)
	if err != nil {
		return ticketClaims{}, errTicketInvalid
	}
	mac := hmac.New(sha256.New, s.ticketKey)
	_, _ = mac.Write([]byte(payload))
	if !hmac.Equal(gotSig, mac.Sum(nil)) {
		return ticketClaims{}, errTicketInvalid
	}
	rawJSON, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ticketClaims{}, errTicketInvalid
	}
	var claims ticketClaims
	if err := json.Unmarshal(rawJSON, &claims); err != nil {
		return ticketClaims{}, errTicketInvalid
	}
	if claims.RoomID == "" || claims.Exp <= 0 {
		return ticketClaims{}, errTicketInvalid
	}
	if now.Unix() > claims.Exp {
		return ticketClaims{}, errTicketExpired
	}
	return claims, nil
}
