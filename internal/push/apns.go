// Package push sends end-to-end encrypted agent alerts to paired mobile apps
// over APNs HTTP/2 (iOS) and FCM HTTP v1 (Android). The edge holds no key that
// opens an AlertEnvelope: it relays only the opaque ciphertext, signature, and
// the single recipient's wrapped DEK.
package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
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

	"tunn.sh/internal/proto"
)

const (
	apnsProdBaseURL    = "https://api.push.apple.com"
	apnsSandboxBaseURL = "https://api.sandbox.push.apple.com"

	// APNs expires provider JWTs after 60 minutes; rotate at 50 minutes to
	// leave comfortable margin against clock skew and in-flight requests.
	defaultJWTTTL = 50 * time.Minute

	defaultHTTPTimeout = 10 * time.Second
)

// ErrBadToken indicates the push service (APNs or FCM) rejected the device
// token as invalid or unregistered. Callers may prune the stored endpoint if
// its token has not changed.
var ErrBadToken = errors.New("push: invalid or unregistered device token")

// Live Activity / Live Status event kinds.
const (
	LiveEventStart  = "start"
	LiveEventUpdate = "update"
	LiveEventEnd    = "end"
)

// Endpoint token kinds, used by Sender to prune only the specific token field
// that APNs/FCM rejected with ErrBadToken.
const (
	TokenKindDevice     = ""
	TokenKindLiveStart  = "live_start"
	TokenKindLiveUpdate = "live_update"
)

// LiveSummary is a desensitized room-level agent count update delivered via
// APNs Live Activity pushes (iOS) or data-only FCM messages (Android).
type LiveSummary struct {
	Event        string
	Working      int
	Blocked      int
	Error        int
	Done         int
	HighPriority bool
	Timestamp    time.Time
	StaleAfter   time.Duration
}

func validLiveEvent(event string) bool {
	switch event {
	case LiveEventStart, LiveEventUpdate, LiveEventEnd:
		return true
	}
	return false
}

// formatLiveSummaryBody renders desensitized count text for an APNs
// liveactivity start alert banner (never includes tab titles, paths, or msgs).
func formatLiveSummaryBody(s LiveSummary) string {
	if s.Blocked <= 0 && s.Error <= 0 && s.Working <= 0 {
		if s.Done > 0 {
			return "All done"
		}
		return "Agents active"
	}
	var parts []string
	if s.Blocked > 0 {
		parts = append(parts, fmt.Sprintf("%d blocked", s.Blocked))
	}
	if s.Error > 0 {
		parts = append(parts, fmt.Sprintf("%d error", s.Error))
	}
	if s.Done > 0 {
		parts = append(parts, fmt.Sprintf("%d done", s.Done))
	}
	if s.Working > 0 {
		parts = append(parts, fmt.Sprintf("%d working", s.Working))
	}
	return strings.Join(parts, "  ")
}

// Endpoint identifies a target device and the node context needed to build the
// push payload.
type Endpoint struct {
	FP        string
	Platform  string
	Env       string
	Token     string
	TokenKind string
	Room      string
	Node      string
}

// Provider delivers one sealed alert envelope (already trimmed to ep.FP),
// host-signed alert dismissal, or desensitized live summary to a single push
// endpoint.
type Provider interface {
	Push(ctx context.Context, ep Endpoint, env *proto.AlertEnvelope) error
	Dismiss(ctx context.Context, ep Endpoint, d *proto.AlertDismiss) error
	PushLive(ctx context.Context, ep Endpoint, summary LiveSummary) error
}

// Config configures the APNs HTTP/2 provider.
type Config struct {
	KeyID    string
	TeamID   string
	BundleID string
	KeyP8    string

	// Optional overrides for tests.
	BaseURL    string
	HTTPClient *http.Client
	Now        func() time.Time
	JWTTTL     time.Duration
}

// APNs delivers sealed alerts to Apple Push Notification service over HTTP/2.
type APNs struct {
	keyID    string
	teamID   string
	bundleID string
	key      *ecdsa.PrivateKey
	baseURL  string
	client   *http.Client
	now      func() time.Time
	jwtTTL   time.Duration

	mu          sync.Mutex
	jwtToken    string
	jwtIssuedAt time.Time
}

// NewAPNsFromEnv builds an APNs Provider from operator environment variables:
// TUNN_APNS_KEY_ID, TUNN_APNS_TEAM_ID, TUNN_APNS_BUNDLE_ID, and
// TUNN_APNS_KEY_P8. If any variable is unset, it returns a real nil Provider
// and nil error.
func NewAPNsFromEnv() (Provider, error) {
	cfg := Config{
		KeyID:    strings.TrimSpace(os.Getenv("TUNN_APNS_KEY_ID")),
		TeamID:   strings.TrimSpace(os.Getenv("TUNN_APNS_TEAM_ID")),
		BundleID: strings.TrimSpace(os.Getenv("TUNN_APNS_BUNDLE_ID")),
		KeyP8:    strings.TrimSpace(os.Getenv("TUNN_APNS_KEY_P8")),
	}
	if cfg.KeyID == "" || cfg.TeamID == "" || cfg.BundleID == "" || cfg.KeyP8 == "" {
		return nil, nil
	}
	return NewAPNs(cfg)
}

// NewAPNs constructs an APNs provider from cfg.
func NewAPNs(cfg Config) (*APNs, error) {
	if cfg.KeyID == "" || cfg.TeamID == "" || cfg.BundleID == "" || cfg.KeyP8 == "" {
		return nil, errors.New("push: incomplete APNs config")
	}
	key, err := parseP8Key(cfg.KeyP8)
	if err != nil {
		return nil, err
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &APNs{
		keyID:    cfg.KeyID,
		teamID:   cfg.TeamID,
		bundleID: cfg.BundleID,
		key:      key,
		baseURL:  strings.TrimRight(cfg.BaseURL, "/"),
		client:   client,
		now:      nowFn,
		jwtTTL:   defaultPositive(cfg.JWTTTL, defaultJWTTTL),
	}, nil
}

// decodeCompactBase64 strips ASCII whitespace and decodes standard or raw base64.
func decodeCompactBase64(raw string) ([]byte, error) {
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, raw)
	if dec, err := base64.StdEncoding.DecodeString(compact); err == nil {
		return dec, nil
	}
	return base64.RawStdEncoding.DecodeString(compact)
}

// parseP8Key accepts either raw PEM PKCS#8 content or base64-encoded PEM.
func parseP8Key(raw string) (*ecdsa.PrivateKey, error) {
	raw = strings.TrimSpace(raw)
	pemBytes := []byte(raw)
	if !strings.HasPrefix(raw, "-----BEGIN") {
		var err error
		if pemBytes, err = decodeCompactBase64(raw); err != nil {
			return nil, fmt.Errorf("push: decode APNs p8 key: %w", err)
		}
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("push: APNs p8 key is not valid PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("push: parse APNs PKCS8 key: %w", err)
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("push: APNs p8 key is not ECDSA")
	}
	if ecKey.Curve != elliptic.P256() {
		return nil, errors.New("push: APNs p8 key must use P-256 curve")
	}
	return ecKey, nil
}

type apnsPayload struct {
	APS  apsBody     `json:"aps"`
	Tunn tunnPayload `json:"tunn"`
}

type apsBody struct {
	Alert             apsAlert `json:"alert"`
	MutableContent    int      `json:"mutable-content"`
	Sound             string   `json:"sound"`
	InterruptionLevel string   `json:"interruption-level"`
}

type apsAlert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type tunnPayload struct {
	V    int    `json:"v"`
	ID   string `json:"id"`
	Room string `json:"room"`
	Node string `json:"node"`
	CT   string `json:"ct"`
	Sig  string `json:"sig"`
	Key  string `json:"key"`
}

type apnsBackgroundPayload struct {
	APS  apsBackgroundBody  `json:"aps"`
	Tunn tunnDismissPayload `json:"tunn"`
}

type apsBackgroundBody struct {
	ContentAvailable int `json:"content-available"`
}

type tunnDismissPayload struct {
	V      int    `json:"v"`
	Action string `json:"action"`
	ID     string `json:"id"`
	Room   string `json:"room"`
	Node   string `json:"node"`
	Sig    string `json:"sig"`
}

type apnsErrorResp struct {
	Reason string `json:"reason"`
}

type apnsLivePayload struct {
	APS apsLiveBody `json:"aps"`
}

type apsLiveAlert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Sound string `json:"sound,omitempty"`
}

type apsLiveBody struct {
	Timestamp      int64               `json:"timestamp"`
	Event          string              `json:"event"`
	ContentState   apnsLiveContent     `json:"content-state"`
	AttributesType string              `json:"attributes-type,omitempty"`
	Attributes     *apnsLiveAttributes `json:"attributes,omitempty"`
	StaleDate      int64               `json:"stale-date,omitempty"`
	DismissalDate  int64               `json:"dismissal-date,omitempty"`
	Alert          *apsLiveAlert       `json:"alert,omitempty"`
}

type apnsLiveAttributes struct{}

type apnsLiveContent struct {
	Working int `json:"working"`
	Blocked int `json:"blocked"`
	Error   int `json:"error"`
	Done    int `json:"done"`
}

func validateAlertPush(ep Endpoint, env *proto.AlertEnvelope) (string, error) {
	if env == nil {
		return "", errors.New("push: nil alert envelope")
	}
	if ep.FP == "" || ep.Token == "" {
		return "", errors.New("push: endpoint missing fingerprint or token")
	}
	if len(env.Keys) != 1 {
		return "", fmt.Errorf("push: envelope must carry exactly 1 recipient key, got %d", len(env.Keys))
	}
	wrappedKey, ok := env.Keys[ep.FP]
	if !ok || wrappedKey == "" {
		return "", errors.New("push: envelope key does not match endpoint fingerprint")
	}
	return wrappedKey, nil
}

func validateDismissPush(ep Endpoint, d *proto.AlertDismiss) error {
	if !proto.AlertDismissWithinCap(d) {
		return errors.New("push: invalid alert dismiss")
	}
	if ep.FP == "" || ep.Token == "" {
		return errors.New("push: endpoint missing fingerprint or token")
	}
	return nil
}

func validateLivePush(ep Endpoint, summary LiveSummary, now func() time.Time) (time.Time, error) {
	if ep.FP == "" || ep.Token == "" {
		return time.Time{}, errors.New("push: endpoint missing fingerprint or token")
	}
	if !validLiveEvent(summary.Event) {
		return time.Time{}, fmt.Errorf("push: unsupported live event %q", summary.Event)
	}
	ts := summary.Timestamp
	if ts.IsZero() {
		ts = now()
	}
	return ts.UTC(), nil
}

// Push sends one sealed alert envelope to ep via APNs. The caller must have
// already trimmed env.Keys to contain only ep.FP.
func (a *APNs) Push(ctx context.Context, ep Endpoint, env *proto.AlertEnvelope) error {
	wrappedKey, err := validateAlertPush(ep, env)
	if err != nil {
		return err
	}

	body, err := json.Marshal(apnsPayload{
		APS: apsBody{
			Alert: apsAlert{
				Title: "tunn.sh",
				Body:  "An agent needs your attention",
			},
			MutableContent:    1,
			Sound:             "default",
			InterruptionLevel: "active",
		},
		Tunn: tunnPayload{
			V:    1,
			ID:   env.ID,
			Room: ep.Room,
			Node: ep.Node,
			CT:   env.CT,
			Sig:  env.Sig,
			Key:  wrappedKey,
		},
	})
	if err != nil {
		return fmt.Errorf("push: marshal payload: %w", err)
	}
	return a.sendRequest(ctx, ep, a.bundleID, "alert", "10", env.ID, body)
}

// Dismiss sends a silent background APNs push instructing the paired app to
// withdraw any delivered notification matching d.ID.
func (a *APNs) Dismiss(ctx context.Context, ep Endpoint, d *proto.AlertDismiss) error {
	if err := validateDismissPush(ep, d); err != nil {
		return err
	}

	collapseID := "dismiss:" + d.ID
	if len(collapseID) > 64 {
		collapseID = d.ID
	}
	body, err := json.Marshal(apnsBackgroundPayload{
		APS: apsBackgroundBody{
			ContentAvailable: 1,
		},
		Tunn: tunnDismissPayload{
			V:      1,
			Action: "dismiss",
			ID:     d.ID,
			Room:   ep.Room,
			Node:   ep.Node,
			Sig:    d.Sig,
		},
	})
	if err != nil {
		return fmt.Errorf("push: marshal dismiss payload: %w", err)
	}
	return a.sendRequest(ctx, ep, a.bundleID, "background", "5", collapseID, body)
}

// PushLive sends a desensitized Live Activity start, update, or end push to ep
// via APNs HTTP/2 using the `.push-type.liveactivity` topic.
func (a *APNs) PushLive(ctx context.Context, ep Endpoint, summary LiveSummary) error {
	ts, err := validateLivePush(ep, summary, a.now)
	if err != nil {
		return err
	}

	aps := apsLiveBody{
		Timestamp: ts.Unix(),
		Event:     summary.Event,
		ContentState: apnsLiveContent{
			Working: summary.Working,
			Blocked: summary.Blocked,
			Error:   summary.Error,
			Done:    summary.Done,
		},
	}
	staleAfter := summary.StaleAfter
	if staleAfter <= 0 {
		staleAfter = 15 * time.Minute
	}
	switch summary.Event {
	case LiveEventStart:
		aps.AttributesType = "TunnAgentsAttributes"
		aps.Attributes = &apnsLiveAttributes{}
		aps.StaleDate = ts.Add(staleAfter).Unix()
		aps.Alert = &apsLiveAlert{
			Title: "tunn.sh",
			Body:  formatLiveSummaryBody(summary),
			Sound: "silent.caf",
		}
	case LiveEventUpdate:
		aps.StaleDate = ts.Add(staleAfter).Unix()
	case LiveEventEnd:
		dismissal := ts.Add(-time.Hour).Unix()
		if dismissal < 1 {
			dismissal = 1
		}
		aps.DismissalDate = dismissal
	}

	body, err := json.Marshal(apnsLivePayload{APS: aps})
	if err != nil {
		return fmt.Errorf("push: marshal live payload: %w", err)
	}
	priority := "5"
	if summary.HighPriority || summary.Event == LiveEventStart || summary.Event == LiveEventEnd {
		priority = "10"
	}
	return a.sendRequest(ctx, ep, a.bundleID+".push-type.liveactivity", "liveactivity", priority, "", body)
}

func (a *APNs) sendRequest(ctx context.Context, ep Endpoint, topic, pushType, priority, collapseID string, body []byte) error {
	base, err := a.endpointBaseURL(ep.Env)
	if err != nil {
		return err
	}
	jwt, err := a.bearerToken()
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/3/device/"+ep.Token, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("push: build request: %w", err)
	}
	req.Header.Set("authorization", "bearer "+jwt)
	req.Header.Set("apns-topic", topic)
	req.Header.Set("apns-push-type", pushType)
	req.Header.Set("apns-priority", priority)
	if collapseID != "" {
		req.Header.Set("apns-collapse-id", collapseID)
	}
	req.Header.Set("content-type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("push: apns request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var errBody apnsErrorResp
	_ = json.Unmarshal(respBytes, &errBody)
	reason := errBody.Reason

	if (resp.StatusCode == http.StatusGone && (reason == "" || reason == "Unregistered")) ||
		(resp.StatusCode == http.StatusBadRequest && reason == "BadDeviceToken") {
		return fmt.Errorf("%w (status %d, reason %q)", ErrBadToken, resp.StatusCode, reason)
	}
	if reason != "" {
		return fmt.Errorf("push: apns status %d (%s)", resp.StatusCode, reason)
	}
	return fmt.Errorf("push: apns status %d", resp.StatusCode)
}

func (a *APNs) endpointBaseURL(env string) (string, error) {
	if a.baseURL != "" {
		return a.baseURL, nil
	}
	switch env {
	case "prod":
		return apnsProdBaseURL, nil
	case "sandbox":
		return apnsSandboxBaseURL, nil
	default:
		return "", fmt.Errorf("push: unsupported APNs env %q", env)
	}
}

func (a *APNs) bearerToken() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now()
	if a.jwtToken != "" && now.Sub(a.jwtIssuedAt) < a.jwtTTL {
		return a.jwtToken, nil
	}
	tok, err := signES256JWT(a.key, a.keyID, a.teamID, now.Unix())
	if err != nil {
		return "", err
	}
	a.jwtToken = tok
	a.jwtIssuedAt = now
	return tok, nil
}

func signES256JWT(key *ecdsa.PrivateKey, keyID, teamID string, iat int64) (string, error) {
	header, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}{
		Alg: "ES256",
		Kid: keyID,
		Typ: "JWT",
	})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
	}{
		Iss: teamID,
		Iat: iat,
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", fmt.Errorf("push: sign JWT: %w", err)
	}

	// JWS ES256 encodes (r, s) as fixed 32-byte big-endian integers concatenated.
	var sig [64]byte
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig[:]), nil
}
