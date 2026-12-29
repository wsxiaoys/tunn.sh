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
	ticketPrefix        = "tk_"
	ticketHKDFInfo      = "tunn.sh/enroll-ticket/v1"
	exposeHostHKDFInfo  = "tunn.sh/expose-host/v1"
	selfEnrollTicketTTL = 5 * time.Minute
)

var (
	errTicketInvalid = errors.New("invalid enrollment ticket")
	errTicketExpired = errors.New("expired enrollment ticket")
)

type ticketClaims struct {
	RoomID      string `json:"r"`
	Exp         int64  `json:"e"`
	ExpectedRev uint64 `json:"v,omitempty"` // >0 = strict single-use via Room.Rev; 0 = reusable until Exp
	Upstream    string `json:"u,omitempty"`
	Restricted  *bool  `json:"res,omitempty"` // nil defaults to true
}

func (c ticketClaims) isRestricted() bool {
	if c.Restricted == nil {
		return true
	}
	return *c.Restricted
}

type hostKeyMaterial struct {
	ticketKey     []byte
	exposeHostKey []byte
	execSigner    ed25519.PrivateKey
}

// loadHostKeyMaterial derives domain-separated 32-byte HKDF-SHA256 keys from
// the SSH host private key — ticketKey for stateless enrollment tickets and
// exposeHostKey for HMAC-derived public expose hostnames (so every edge sharing
// the same host key derives identical labels) — and, when the host key is
// Ed25519, returns the private key for signing exec upstream requests.
func loadHostKeyMaterial(cfg Config) (hostKeyMaterial, error) {
	switch {
	case len(cfg.HostKeyPEM) > 0:
		return hostKeyMaterialFromPEM(cfg.HostKeyPEM)
	case cfg.HostKeyPath != "":
		pemBytes, err := os.ReadFile(cfg.HostKeyPath)
		if err != nil {
			return hostKeyMaterial{}, fmt.Errorf("read host key: %w", err)
		}
		return hostKeyMaterialFromPEM(pemBytes)
	default:
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return hostKeyMaterial{}, fmt.Errorf("generate ephemeral host key: %w", err)
		}
		return deriveHostKeyMaterial(priv.Seed(), priv)
	}
}

func hostKeyMaterialFromPEM(pemBytes []byte) (hostKeyMaterial, error) {
	raw, err := gossh.ParseRawPrivateKey(pemBytes)
	if err != nil {
		return hostKeyMaterial{}, fmt.Errorf("parse host private key: %w", err)
	}
	var (
		ikm        []byte
		execSigner ed25519.PrivateKey
	)
	switch k := raw.(type) {
	case ed25519.PrivateKey:
		ikm = k.Seed()
		execSigner = append(ed25519.PrivateKey(nil), k...)
	case *ed25519.PrivateKey:
		ikm = k.Seed()
		execSigner = append(ed25519.PrivateKey(nil), (*k)...)
	default:
		ikm, err = x509.MarshalPKCS8PrivateKey(raw)
		if err != nil {
			return hostKeyMaterial{}, fmt.Errorf("marshal host private key: %w", err)
		}
	}
	return deriveHostKeyMaterial(ikm, execSigner)
}

func deriveHostKeyMaterial(ikm []byte, execSigner ed25519.PrivateKey) (hostKeyMaterial, error) {
	tk, err := hkdf.Key(sha256.New, ikm, nil, ticketHKDFInfo, 32)
	if err != nil {
		return hostKeyMaterial{}, fmt.Errorf("derive ticket key: %w", err)
	}
	ek, err := hkdf.Key(sha256.New, ikm, nil, exposeHostHKDFInfo, 32)
	if err != nil {
		return hostKeyMaterial{}, fmt.Errorf("derive expose host key: %w", err)
	}
	return hostKeyMaterial{
		ticketKey:     tk,
		exposeHostKey: ek,
		execSigner:    execSigner,
	}, nil
}

func (s *Server) mintTicket(roomID string, expectedRev uint64, upstream string, ttl time.Duration) (string, error) {
	return s.mintTicketAtWithRestricted(roomID, expectedRev, upstream, nil, time.Now(), ttl)
}

func (s *Server) mintTicketWithRestricted(roomID string, expectedRev uint64, upstream string, restricted bool, ttl time.Duration) (string, error) {
	return s.mintTicketAtWithRestricted(roomID, expectedRev, upstream, &restricted, time.Now(), ttl)
}

func (s *Server) mintTicketAt(roomID string, expectedRev uint64, upstream string, now time.Time, ttl time.Duration) (string, error) {
	return s.mintTicketAtWithRestricted(roomID, expectedRev, upstream, nil, now, ttl)
}

func (s *Server) mintTicketAtWithRestricted(roomID string, expectedRev uint64, upstream string, restricted *bool, now time.Time, ttl time.Duration) (string, error) {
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
		Upstream:    upstream,
		Restricted:  restricted,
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
