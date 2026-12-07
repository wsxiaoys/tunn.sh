package push

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/proto"
)

const (
	fcmDefaultBaseURL  = "https://fcm.googleapis.com"
	fcmDefaultTokenURL = "https://oauth2.googleapis.com/token"
	fcmMessagingScope  = "https://www.googleapis.com/auth/firebase.messaging"
	fcmJWTGrantType    = "urn:ietf:params:oauth:grant-type:jwt-bearer"

	// Refresh cached OAuth2 access tokens 5 minutes before expiry to leave
	// margin against clock skew and in-flight requests.
	defaultFCMTokenMargin = 5 * time.Minute

	fcmJWTExpirySeconds = 3600
)

// FCMConfig configures the Firebase Cloud Messaging HTTP v1 provider.
type FCMConfig struct {
	// ServiceAccountJSON is a Google service account JSON document, provided as
	// raw JSON or standard/raw base64-encoded JSON.
	ServiceAccountJSON string
	// ProjectID optionally overrides the project_id field from ServiceAccountJSON.
	ProjectID string

	// Optional overrides for tests.
	BaseURL     string
	TokenURL    string
	HTTPClient  *http.Client
	Now         func() time.Time
	TokenMargin time.Duration
}

// FCM delivers sealed alerts to Android devices via FCM HTTP v1 using OAuth2
// service account JWT grants.
type FCM struct {
	projectID   string
	clientEmail string
	key         *rsa.PrivateKey
	baseURL     string
	tokenURL    string
	client      *http.Client
	now         func() time.Time
	tokenMargin time.Duration

	mu             sync.Mutex
	accessToken    string
	tokenExpiresAt time.Time
}

type fcmServiceAccount struct {
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

// NewFCMFromEnv builds an FCM Provider from operator environment variables:
// TUNN_FCM_SERVICE_ACCOUNT_JSON (raw or base64-encoded JSON) and optional
// TUNN_FCM_PROJECT_ID (overrides project_id in the service account JSON).
// If TUNN_FCM_SERVICE_ACCOUNT_JSON is unset/empty, it returns a real nil
// Provider and nil error.
func NewFCMFromEnv() (Provider, error) {
	rawJSON := strings.TrimSpace(os.Getenv("TUNN_FCM_SERVICE_ACCOUNT_JSON"))
	if rawJSON == "" {
		return nil, nil
	}
	return NewFCM(FCMConfig{
		ServiceAccountJSON: rawJSON,
		ProjectID:          strings.TrimSpace(os.Getenv("TUNN_FCM_PROJECT_ID")),
	})
}

// NewFCM constructs an FCM HTTP v1 provider from cfg.
func NewFCM(cfg FCMConfig) (*FCM, error) {
	sa, err := parseFCMServiceAccount(cfg.ServiceAccountJSON)
	if err != nil {
		return nil, err
	}
	projectID := strings.TrimSpace(cfg.ProjectID)
	if projectID == "" {
		projectID = strings.TrimSpace(sa.ProjectID)
	}
	clientEmail := strings.TrimSpace(sa.ClientEmail)
	if projectID == "" || clientEmail == "" || strings.TrimSpace(sa.PrivateKey) == "" {
		return nil, errors.New("push: incomplete FCM service account config")
	}
	key, err := parseRSAPrivateKey(sa.PrivateKey)
	if err != nil {
		return nil, err
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = fcmDefaultBaseURL
	}
	tokenURL := strings.TrimSpace(cfg.TokenURL)
	if tokenURL == "" {
		tokenURL = strings.TrimSpace(sa.TokenURI)
	}
	if tokenURL == "" {
		tokenURL = fcmDefaultTokenURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	margin := cfg.TokenMargin
	if margin <= 0 {
		margin = defaultFCMTokenMargin
	}

	return &FCM{
		projectID:   projectID,
		clientEmail: clientEmail,
		key:         key,
		baseURL:     baseURL,
		tokenURL:    tokenURL,
		client:      client,
		now:         nowFn,
		tokenMargin: margin,
	}, nil
}

// parseFCMServiceAccount accepts either raw JSON or base64-encoded JSON.
func parseFCMServiceAccount(raw string) (fcmServiceAccount, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fcmServiceAccount{}, errors.New("push: empty FCM service account JSON")
	}
	jsonBytes := []byte(raw)
	if !strings.HasPrefix(raw, "{") {
		compact := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, raw)
		dec, err := base64.StdEncoding.DecodeString(compact)
		if err != nil {
			dec, err = base64.RawStdEncoding.DecodeString(compact)
			if err != nil {
				return fcmServiceAccount{}, fmt.Errorf("push: decode FCM service account JSON: %w", err)
			}
		}
		jsonBytes = dec
	}
	var sa fcmServiceAccount
	if err := json.Unmarshal(jsonBytes, &sa); err != nil {
		return fcmServiceAccount{}, fmt.Errorf("push: parse FCM service account JSON: %w", err)
	}
	return sa, nil
}

// parseRSAPrivateKey parses a PEM-encoded RSA private key in either PKCS#8 or
// PKCS#1 format.
func parseRSAPrivateKey(raw string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(raw)))
	if block == nil {
		return nil, errors.New("push: FCM private key is not valid PEM")
	}
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("push: FCM private key is not RSA")
		}
		return rsaKey, nil
	} else {
		rsaKey, pkcs1Err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if pkcs1Err == nil {
			return rsaKey, nil
		}
		return nil, fmt.Errorf("push: parse FCM private key: %w", err)
	}
}

type fcmRequest struct {
	Message fcmMessage `json:"message"`
}

type fcmMessage struct {
	Token   string           `json:"token"`
	Android fcmAndroidConfig `json:"android"`
	Data    any              `json:"data"`
}

type fcmAndroidConfig struct {
	Priority    string `json:"priority"`
	CollapseKey string `json:"collapse_key,omitempty"`
	TTL         string `json:"ttl,omitempty"`
}

type fcmData struct {
	V           string `json:"v"`
	ID          string `json:"id"`
	Room        string `json:"room"`
	Node        string `json:"node"`
	HostEd25519 string `json:"host_ed25519"`
	CT          string `json:"ct"`
	Sig         string `json:"sig"`
	Key         string `json:"key"`
}

type fcmDismissData struct {
	V      string `json:"v"`
	Action string `json:"action"`
	ID     string `json:"id"`
	Room   string `json:"room"`
	Node   string `json:"node"`
	Sig    string `json:"sig"`
}

type fcmLiveData struct {
	TunnV       string `json:"tunn_v"`
	TunnKind    string `json:"tunn_kind"`
	TunnEvent   string `json:"tunn_event"`
	TunnWorking string `json:"tunn_working"`
	TunnBlocked string `json:"tunn_blocked"`
	TunnError   string `json:"tunn_error"`
	TunnDone    string `json:"tunn_done"`
	TunnTS      string `json:"tunn_ts"`
}

type fcmOAuthResp struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

type fcmErrorResp struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Details []struct {
			Type      string `json:"@type"`
			ErrorCode string `json:"errorCode"`
		} `json:"details"`
	} `json:"error"`
}

// Push sends one sealed data-only alert envelope to ep via FCM HTTP v1.
// The caller must have already trimmed env.Keys to contain only ep.FP.
func (f *FCM) Push(ctx context.Context, ep Endpoint, env *proto.AlertEnvelope) error {
	if env == nil {
		return errors.New("push: nil alert envelope")
	}
	if ep.FP == "" || ep.Token == "" {
		return errors.New("push: endpoint missing fingerprint or token")
	}
	if len(env.Keys) != 1 {
		return fmt.Errorf("push: envelope must carry exactly 1 recipient key, got %d", len(env.Keys))
	}
	wrappedKey, ok := env.Keys[ep.FP]
	if !ok || wrappedKey == "" {
		return errors.New("push: envelope key does not match endpoint fingerprint")
	}

	body, err := json.Marshal(fcmRequest{
		Message: fcmMessage{
			Token: ep.Token,
			Android: fcmAndroidConfig{
				Priority: "HIGH",
			},
			Data: fcmData{
				V:           "1",
				ID:          env.ID,
				Room:        ep.Room,
				Node:        ep.Node,
				HostEd25519: ep.HostEd25519,
				CT:          env.CT,
				Sig:         env.Sig,
				Key:         wrappedKey,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("push: marshal FCM payload: %w", err)
	}
	return f.sendMessage(ctx, body)
}

// Dismiss sends a data-only FCM HTTP v1 message instructing the paired Android
// app to withdraw any delivered notification matching d.ID.
func (f *FCM) Dismiss(ctx context.Context, ep Endpoint, d *proto.AlertDismiss) error {
	if !proto.AlertDismissWithinCap(d) {
		return errors.New("push: invalid alert dismiss")
	}
	if ep.FP == "" || ep.Token == "" {
		return errors.New("push: endpoint missing fingerprint or token")
	}

	body, err := json.Marshal(fcmRequest{
		Message: fcmMessage{
			Token: ep.Token,
			Android: fcmAndroidConfig{
				Priority: "HIGH",
			},
			Data: fcmDismissData{
				V:      "1",
				Action: "dismiss",
				ID:     d.ID,
				Room:   ep.Room,
				Node:   ep.Node,
				Sig:    d.Sig,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("push: marshal FCM dismiss payload: %w", err)
	}
	return f.sendMessage(ctx, body)
}

// PushLive sends a desensitized data-only live summary update to ep via FCM
// HTTP v1 so the paired Android app can render or clear its ongoing status
// notification.
func (f *FCM) PushLive(ctx context.Context, ep Endpoint, summary LiveSummary) error {
	if ep.FP == "" || ep.Token == "" {
		return errors.New("push: endpoint missing fingerprint or token")
	}
	if !validLiveEvent(summary.Event) {
		return fmt.Errorf("push: unsupported live event %q", summary.Event)
	}
	ts := summary.Timestamp
	if ts.IsZero() {
		ts = f.now()
	}
	ts = ts.UTC()

	priority := "normal"
	if summary.HighPriority || summary.Event == LiveEventEnd {
		priority = "high"
	}
	event := LiveEventUpdate
	if summary.Event == LiveEventEnd {
		event = LiveEventEnd
	}
	collapseKey := ""
	if ep.Room != "" {
		collapseKey = "tunn_live_" + ep.Room
	}

	body, err := json.Marshal(fcmRequest{
		Message: fcmMessage{
			Token: ep.Token,
			Android: fcmAndroidConfig{
				Priority:    priority,
				CollapseKey: collapseKey,
				TTL:         "120s",
			},
			Data: fcmLiveData{
				TunnV:       "1",
				TunnKind:    "live_summary",
				TunnEvent:   event,
				TunnWorking: strconv.Itoa(summary.Working),
				TunnBlocked: strconv.Itoa(summary.Blocked),
				TunnError:   strconv.Itoa(summary.Error),
				TunnDone:    strconv.Itoa(summary.Done),
				TunnTS:      strconv.FormatInt(ts.Unix(), 10),
			},
		},
	})
	if err != nil {
		return fmt.Errorf("push: marshal FCM live payload: %w", err)
	}
	return f.sendMessage(ctx, body)
}

func (f *FCM) sendMessage(ctx context.Context, body []byte) error {
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := f.bearerToken(ctx)
		if err != nil {
			return err
		}
		unauthorized, err := f.sendMessageOnce(ctx, tok, body)
		if !unauthorized {
			return err
		}
		f.invalidateToken(tok)
		if attempt == 1 {
			return err
		}
	}
	return nil
}

func (f *FCM) sendMessageOnce(ctx context.Context, tok string, body []byte) (unauthorized bool, err error) {
	endpoint := f.baseURL + "/v1/projects/" + url.PathEscape(f.projectID) + "/messages:send"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("push: build FCM request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")

	resp, err := f.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("push: fcm request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, nil
	}

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var errBody fcmErrorResp
	_ = json.Unmarshal(respBytes, &errBody)

	var fcmCode string
	for _, d := range errBody.Error.Details {
		if d.ErrorCode != "" {
			fcmCode = d.ErrorCode
			break
		}
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return true, formatFCMError(resp.StatusCode, fcmCode, errBody.Error.Status, errBody.Error.Message)
	}

	if resp.StatusCode == http.StatusNotFound && fcmCode == "UNREGISTERED" {
		return false, fmt.Errorf("%w (status %d, code %q, status %q)", ErrBadToken, resp.StatusCode, fcmCode, errBody.Error.Status)
	}

	if resp.StatusCode == http.StatusBadRequest && isInvalidRegistrationTokenMsg(errBody.Error.Message) {
		return false, fmt.Errorf("%w (status %d, code %q, message %q)", ErrBadToken, resp.StatusCode, fcmCode, errBody.Error.Message)
	}

	return false, formatFCMError(resp.StatusCode, fcmCode, errBody.Error.Status, errBody.Error.Message)
}

func isInvalidRegistrationTokenMsg(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "registration token") || strings.Contains(lower, "not a valid fcm")
}

func formatFCMError(httpStatus int, fcmCode, apiStatus, msg string) error {
	switch {
	case fcmCode != "" && msg != "":
		return fmt.Errorf("push: fcm status %d (%s: %s)", httpStatus, fcmCode, msg)
	case fcmCode != "":
		return fmt.Errorf("push: fcm status %d (%s)", httpStatus, fcmCode)
	case apiStatus != "" && msg != "":
		return fmt.Errorf("push: fcm status %d (%s: %s)", httpStatus, apiStatus, msg)
	case apiStatus != "":
		return fmt.Errorf("push: fcm status %d (%s)", httpStatus, apiStatus)
	case msg != "":
		return fmt.Errorf("push: fcm status %d (%s)", httpStatus, msg)
	default:
		return fmt.Errorf("push: fcm status %d", httpStatus)
	}
}

func (f *FCM) invalidateToken(used string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.accessToken == used {
		f.accessToken = ""
		f.tokenExpiresAt = time.Time{}
	}
}

func (f *FCM) bearerToken(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	now := f.now()
	if f.accessToken != "" && now.Before(f.tokenExpiresAt.Add(-f.tokenMargin)) {
		return f.accessToken, nil
	}

	assertion, err := signRS256JWT(f.key, f.clientEmail, f.tokenURL, now.Unix())
	if err != nil {
		return "", err
	}

	form := url.Values{
		"grant_type": {fcmJWTGrantType},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("push: build FCM oauth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := f.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("push: fcm oauth request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if err != nil {
		return "", fmt.Errorf("push: read FCM oauth response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("push: fcm oauth status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var tokResp fcmOAuthResp
	if err := json.Unmarshal(respBytes, &tokResp); err != nil {
		return "", fmt.Errorf("push: decode FCM oauth response: %w", err)
	}
	if tokResp.AccessToken == "" {
		return "", errors.New("push: fcm oauth response missing access_token")
	}

	expiresIn := time.Duration(tokResp.ExpiresIn) * time.Second
	if expiresIn <= 0 {
		expiresIn = fcmJWTExpirySeconds * time.Second
	}
	f.accessToken = tokResp.AccessToken
	f.tokenExpiresAt = now.Add(expiresIn)
	return f.accessToken, nil
}

func signRS256JWT(key *rsa.PrivateKey, clientEmail, tokenURI string, iat int64) (string, error) {
	header, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}{
		Alg: "RS256",
		Typ: "JWT",
	})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(struct {
		Iss   string `json:"iss"`
		Sub   string `json:"sub"`
		Aud   string `json:"aud"`
		Scope string `json:"scope"`
		Iat   int64  `json:"iat"`
		Exp   int64  `json:"exp"`
	}{
		Iss:   clientEmail,
		Sub:   clientEmail,
		Aud:   tokenURI,
		Scope: fcmMessagingScope,
		Iat:   iat,
		Exp:   iat + fcmJWTExpirySeconds,
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("push: sign FCM JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
