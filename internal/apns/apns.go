// Package apns sends opaque, end-to-end encrypted push notifications to Apple
// Push Notification service (APNs) over HTTP/2 using ES256 provider JWTs.
//
// Credentials (p8 private key, Key ID, Team ID, bundle ID) stay operator-local
// in environment variables. When unset, NewFromEnv returns (nil, nil) so the
// edge stays cleanly inert — never a panic and never a fake token.
//
// The edge never parses or inspects the sealed-box payload; it embeds the
// caller's base64 string verbatim under "tunn_box" alongside a generic alert
// envelope so Apple and the edge both see only ciphertext.
package apns

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// APNs endpoints.
const (
	ProductionEndpoint = "https://api.push.apple.com"
	SandboxEndpoint    = "https://api.sandbox.push.apple.com"
)

// Environment variable names read by ConfigFromEnv.
const (
	EnvKeyPEM   = "TUNN_APNS_KEY"
	EnvKeyPath  = "TUNN_APNS_KEY_PATH"
	EnvKeyID    = "TUNN_APNS_KEY_ID"
	EnvTeamID   = "TUNN_APNS_TEAM_ID"
	EnvBundleID = "TUNN_APNS_BUNDLE_ID"
	EnvMode     = "TUNN_APNS_ENV" // "production" (default) or "sandbox"
)

// tokenTTL is how long a signed provider JWT is reused before re-signing.
// Apple allows up to 60 minutes and rejects tokens generated too frequently.
const tokenTTL = 50 * time.Minute

// maxDeviceTokenLen bounds an APNs hex device token (currently 64–200 hex
// chars; 512 is generous while rejecting pathological inputs).
const maxDeviceTokenLen = 512

// Config holds operator-local APNs credentials.
type Config struct {
	KeyPEM   []byte // inline PKCS#8 ECDSA P-256 PEM (.p8 contents)
	KeyPath  string // path to .p8 file (alternative to KeyPEM)
	KeyID    string // Apple 10-char APNs Auth Key ID
	TeamID   string // Apple 10-char Team ID
	BundleID string // iOS app bundle identifier (apns-topic header)
	Sandbox  bool   // true → SandboxEndpoint, false → ProductionEndpoint

	// Endpoint overrides ProductionEndpoint / SandboxEndpoint (for tests).
	Endpoint string
	// HTTPClient overrides the default HTTP/2 client (for tests).
	HTTPClient *http.Client
	// Now overrides time.Now (for tests).
	Now func() time.Time
}

// ConfigFromEnv builds a Config from TUNN_APNS_* environment variables.
func ConfigFromEnv() Config {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv(EnvMode)))
	return Config{
		KeyPEM:   []byte(os.Getenv(EnvKeyPEM)),
		KeyPath:  strings.TrimSpace(os.Getenv(EnvKeyPath)),
		KeyID:    strings.TrimSpace(os.Getenv(EnvKeyID)),
		TeamID:   strings.TrimSpace(os.Getenv(EnvTeamID)),
		BundleID: strings.TrimSpace(os.Getenv(EnvBundleID)),
		Sandbox:  mode == "sandbox" || mode == "development" || mode == "dev",
	}
}

// Empty reports whether no APNs credential fields are configured at all.
func (c Config) Empty() bool {
	return len(bytes.TrimSpace(c.KeyPEM)) == 0 &&
		c.KeyPath == "" &&
		c.KeyID == "" &&
		c.TeamID == "" &&
		c.BundleID == ""
}

// Client sends sealed-box alerts to APNs over HTTP/2.
type Client struct {
	key      *ecdsa.PrivateKey
	keyID    string
	teamID   string
	bundleID string
	endpoint string
	http     *http.Client
	now      func() time.Time

	mu       sync.Mutex
	jwt      string
	jwtUntil time.Time
}

// New validates cfg and returns an APNs Client, or (nil, nil) when cfg is
// completely empty (push unconfigured / inert). Partial or malformed config
// returns an error so operator typos fail loudly at startup.
func New(cfg Config) (*Client, error) {
	if cfg.Empty() {
		return nil, nil
	}
	if len(bytes.TrimSpace(cfg.KeyPEM)) > 0 && cfg.KeyPath != "" {
		return nil, errors.New("apns: both KeyPEM and KeyPath are set; use one")
	}
	pemBytes := cfg.KeyPEM
	if len(bytes.TrimSpace(pemBytes)) == 0 {
		if cfg.KeyPath == "" {
			return nil, errors.New("apns: missing p8 key (set TUNN_APNS_KEY or TUNN_APNS_KEY_PATH)")
		}
		var err error
		pemBytes, err = os.ReadFile(cfg.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("apns: read key: %w", err)
		}
	}
	if cfg.KeyID == "" {
		return nil, errors.New("apns: missing key id (TUNN_APNS_KEY_ID)")
	}
	if cfg.TeamID == "" {
		return nil, errors.New("apns: missing team id (TUNN_APNS_TEAM_ID)")
	}
	if cfg.BundleID == "" {
		return nil, errors.New("apns: missing bundle id (TUNN_APNS_BUNDLE_ID)")
	}
	key, err := parseP8Key(pemBytes)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(cfg.Endpoint, "/")
	if endpoint == "" {
		if cfg.Sandbox {
			endpoint = SandboxEndpoint
		} else {
			endpoint = ProductionEndpoint
		}
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				ForceAttemptHTTP2: true,
			},
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Client{
		key:      key,
		keyID:    cfg.KeyID,
		teamID:   cfg.TeamID,
		bundleID: cfg.BundleID,
		endpoint: endpoint,
		http:     hc,
		now:      nowFn,
	}, nil
}

// Desc describes the client's mode and topic for startup logs (never keys).
func (c *Client) Desc() string {
	if c == nil {
		return "off (not configured)"
	}
	env := "production"
	if c.endpoint == SandboxEndpoint {
		env = "sandbox"
	}
	return fmt.Sprintf("%s (topic %s)", env, c.bundleID)
}

// Send delivers sealedPayload (opaque base64 sealed box) to deviceToken via
// APNs. The client never inspects or decodes sealedPayload.
func (c *Client) Send(ctx context.Context, deviceToken, sealedPayload string) error {
	if c == nil {
		return nil
	}
	tok, err := cleanDeviceToken(deviceToken)
	if err != nil {
		return err
	}
	if sealedPayload == "" {
		return errors.New("apns: empty payload")
	}
	bearer, err := c.token()
	if err != nil {
		return err
	}

	body, err := json.Marshal(apnsBody{
		APS: apnsAPS{
			Alert: apnsAlert{
				Title: "tunn.sh",
				Body:  "Agent update",
			},
			Sound:          "default",
			MutableContent: 1,
		},
		TunnBox: sealedPayload,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/3/device/"+tok, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "bearer "+bearer)
	req.Header.Set("apns-topic", c.bundleID)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("content-type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("apns: post: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var apnsErr struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(respBody, &apnsErr)
	if apnsErr.Reason != "" {
		return fmt.Errorf("apns: status %d (%s)", resp.StatusCode, apnsErr.Reason)
	}
	return fmt.Errorf("apns: status %d", resp.StatusCode)
}

type apnsBody struct {
	APS     apnsAPS `json:"aps"`
	TunnBox string  `json:"tunn_box"`
}

type apnsAPS struct {
	Alert          apnsAlert `json:"alert"`
	Sound          string    `json:"sound,omitempty"`
	MutableContent int       `json:"mutable-content,omitempty"`
}

type apnsAlert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// token returns a cached ES256 JWT or signs a fresh one.
func (c *Client) token() (string, error) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jwt != "" && now.Before(c.jwtUntil) {
		return c.jwt, nil
	}
	jwt, err := signJWT(c.key, c.keyID, c.teamID, now)
	if err != nil {
		return "", err
	}
	c.jwt = jwt
	c.jwtUntil = now.Add(tokenTTL)
	return jwt, nil
}

// signJWT creates a compact JWS ES256 token for APNs:
// base64url(header) + "." + base64url(claims) + "." + base64url(r||s).
func signJWT(key *ecdsa.PrivateKey, keyID, teamID string, now time.Time) (string, error) {
	hdr, err := json.Marshal(struct {
		Alg string `json:"alg"`
		KID string `json:"kid"`
	}{Alg: "ES256", KID: keyID})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(struct {
		ISS string `json:"iss"`
		IAT int64  `json:"iat"`
	}{ISS: teamID, IAT: now.Unix()})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", fmt.Errorf("apns: sign jwt: %w", err)
	}
	var sig [64]byte
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig[:]), nil
}

// parseP8Key parses an Apple APNs .p8 PEM private key (PKCS#8 ECDSA P-256).
func parseP8Key(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("apns: invalid p8 PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		ec, ecErr := x509.ParseECPrivateKey(block.Bytes)
		if ecErr != nil {
			return nil, fmt.Errorf("apns: parse p8 key: %w", err)
		}
		parsed = ec
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("apns: p8 key must be ECDSA P-256")
	}
	return key, nil
}

// cleanDeviceToken validates an APNs hex device token so it cannot inject
// URL path segments or query parameters.
func cleanDeviceToken(raw string) (string, error) {
	tok := strings.TrimSpace(raw)
	if tok == "" || len(tok) > maxDeviceTokenLen || len(tok)%2 != 0 {
		return "", errors.New("apns: invalid device token")
	}
	if _, err := hex.DecodeString(tok); err != nil {
		return "", errors.New("apns: device token must be hex")
	}
	return strings.ToLower(tok), nil
}
