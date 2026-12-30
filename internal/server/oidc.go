package server

import (
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"tunn.sh/internal/store"
)

const (
	oidcClockSkew          = 30 * time.Second
	oidcDefaultJWKSTTL     = 1 * time.Hour
	oidcMinJWKSTTL         = 1 * time.Minute
	oidcMaxJWKSTTL         = 24 * time.Hour
	oidcRefreshCooldown    = 30 * time.Second
	oidcMaxJWKSBytes       = 256 << 10
	oidcMaxTokenBytes      = 16 << 10
	oidcMaxJTILen          = 512
	oidcFetchTimeout       = 10 * time.Second
	oidcDefaultExternalTTL = 4 * time.Hour
	oidcMaxExternalTTL     = 24 * time.Hour
)

var (
	errOIDCInvalid         = errors.New("invalid OIDC token")
	errOIDCExpired         = errors.New("OIDC token has expired")
	errOIDCNotYetValid     = errors.New("OIDC token is not yet valid")
	errOIDCUnknownIssuer   = errors.New("untrusted OIDC issuer")
	errOIDCBadAudience     = errors.New("invalid OIDC audience")
	errOIDCReplay          = errors.New("OIDC token has already been used")
	errOIDCRuleMismatch    = errors.New("OIDC token does not match any room trust rule")
	errOIDCJWKSUnavailable = errors.New("OIDC signing keys unavailable")
)

// ExternalOIDCIssuerSpec configures an operator-allowlisted external OIDC
// issuer (e.g. GitHub Actions) for room-scoped workload enrollment.
type ExternalOIDCIssuerSpec struct {
	JWKSURI        string   `json:"jwks_uri"`
	RequiredClaims []string `json:"required_claims,omitempty"`
	TTL            string   `json:"ttl,omitempty"` // default "4h", must be > 0 and <= 24h
}

type oidcIssuer struct {
	issuer         string
	jwksURL        string
	upstream       string
	external       bool
	requiredClaims []string
	ttl            time.Duration
}

type oidcVerifiedToken struct {
	Issuer oidcIssuer
	RoomID string
	JTI    string
	Exp    time.Time
	Claims map[string]any
}

// ValidateOIDCIssuer validates an OIDC issuer URL: https:// (or http:// only
// for loopback hosts) with a non-empty host and no userinfo, query, or
// fragment. Any trailing slash is stripped to produce a canonical issuer value.
func ValidateOIDCIssuer(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("issuer is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid issuer URL %q: %w", raw, err)
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", fmt.Errorf("invalid issuer URL %q", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf("invalid issuer URL %q: http is only allowed for loopback hosts", raw)
		}
	default:
		return "", fmt.Errorf("invalid issuer URL %q: scheme must be https", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

func validateOIDCJWKSURI(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("jwks_uri is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid jwks_uri URL %q: %w", raw, err)
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", fmt.Errorf("invalid jwks_uri URL %q", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf("invalid jwks_uri URL %q: http is only allowed for loopback hosts", raw)
		}
	default:
		return "", fmt.Errorf("invalid jwks_uri URL %q: scheme must be https", raw)
	}
	return u.String(), nil
}

func isReservedOIDCClaim(k string) bool {
	switch k {
	case "iss", "aud", "exp", "nbf", "iat", "jti":
		return true
	default:
		return false
	}
}

func formatOIDCTTL(d time.Duration) string {
	if d > 0 {
		if d%time.Hour == 0 {
			return fmt.Sprintf("%dh", d/time.Hour)
		}
		if d%time.Minute == 0 {
			return fmt.Sprintf("%dm", d/time.Minute)
		}
	}
	return d.String()
}

func parseExternalOIDCIssuer(rawIssuer string, spec ExternalOIDCIssuerSpec) (oidcIssuer, error) {
	canon, err := ValidateOIDCIssuer(rawIssuer)
	if err != nil {
		return oidcIssuer{}, err
	}
	jwksURL, err := validateOIDCJWKSURI(spec.JWKSURI)
	if err != nil {
		return oidcIssuer{}, fmt.Errorf("issuer %q: %w", canon, err)
	}
	var reqClaims []string
	if len(spec.RequiredClaims) > 0 {
		seen := make(map[string]bool, len(spec.RequiredClaims))
		reqClaims = make([]string, 0, len(spec.RequiredClaims))
		for _, raw := range spec.RequiredClaims {
			c := strings.TrimSpace(raw)
			if c == "" {
				return oidcIssuer{}, fmt.Errorf("issuer %q: required_claims contains an empty claim", canon)
			}
			if strings.ContainsAny(c, " \t\r\n") {
				return oidcIssuer{}, fmt.Errorf("issuer %q: required_claims %q must not contain whitespace", canon, c)
			}
			if isReservedOIDCClaim(c) {
				return oidcIssuer{}, fmt.Errorf("issuer %q: required_claims cannot include reserved JWT claim %q", canon, c)
			}
			if seen[c] {
				return oidcIssuer{}, fmt.Errorf("issuer %q: duplicate required_claims entry %q", canon, c)
			}
			seen[c] = true
			reqClaims = append(reqClaims, c)
		}
	}
	ttl := oidcDefaultExternalTTL
	if rawTTL := strings.TrimSpace(spec.TTL); rawTTL != "" {
		d, err := time.ParseDuration(rawTTL)
		if err != nil {
			return oidcIssuer{}, fmt.Errorf("issuer %q: invalid ttl %q: %w", canon, rawTTL, err)
		}
		if d <= 0 || d > oidcMaxExternalTTL {
			return oidcIssuer{}, fmt.Errorf("issuer %q: ttl %s must be > 0 and <= %s", canon, d, oidcMaxExternalTTL)
		}
		ttl = d
	}
	return oidcIssuer{
		issuer:         canon,
		jwksURL:        jwksURL,
		external:       true,
		requiredClaims: reqClaims,
		ttl:            ttl,
	}, nil
}

// ValidateExternalOIDCIssuer validates an external OIDC issuer URL and spec,
// returning the canonical issuer URL and normalized spec (with default TTL
// populated).
func ValidateExternalOIDCIssuer(rawIssuer string, spec ExternalOIDCIssuerSpec) (string, ExternalOIDCIssuerSpec, error) {
	parsed, err := parseExternalOIDCIssuer(rawIssuer, spec)
	if err != nil {
		return "", ExternalOIDCIssuerSpec{}, err
	}
	return parsed.issuer, ExternalOIDCIssuerSpec{
		JWKSURI:        parsed.jwksURL,
		RequiredClaims: parsed.requiredClaims,
		TTL:            formatOIDCTTL(parsed.ttl),
	}, nil
}

func parseExternalOIDCIssuers(raw map[string]ExternalOIDCIssuerSpec, existing map[string]oidcIssuer) (map[string]oidcIssuer, error) {
	if len(raw) == 0 {
		return existing, nil
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := existing
	if out == nil {
		out = make(map[string]oidcIssuer, len(raw))
	}
	seenExternal := make(map[string]bool, len(raw))
	for _, rawIssuer := range keys {
		parsed, err := parseExternalOIDCIssuer(rawIssuer, raw[rawIssuer])
		if err != nil {
			return nil, fmt.Errorf("bad external OIDC issuer %q: %w", rawIssuer, err)
		}
		if seenExternal[parsed.issuer] {
			return nil, fmt.Errorf("bad external OIDC issuer %q: duplicate canonical issuer %q", rawIssuer, parsed.issuer)
		}
		if prev, dup := out[parsed.issuer]; dup {
			return nil, fmt.Errorf("bad external OIDC issuer %q: issuer %q collides with exec upstream %q", rawIssuer, parsed.issuer, prev.upstream)
		}
		seenExternal[parsed.issuer] = true
		out[parsed.issuer] = parsed
	}
	return out, nil
}

func (s *Server) externalOIDCIssuers() []oidcIssuer {
	var out []oidcIssuer
	for _, iss := range s.oidcIssuers {
		if iss.external {
			out = append(out, iss)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].issuer < out[j].issuer })
	return out
}

// ExternalOIDCIssuers returns the sorted canonical URLs of configured
// external OIDC issuers.
func (s *Server) ExternalOIDCIssuers() []string {
	ext := s.externalOIDCIssuers()
	if len(ext) == 0 {
		return nil
	}
	out := make([]string, len(ext))
	for i, iss := range ext {
		out[i] = iss.issuer
	}
	return out
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type rawJWKS struct {
	Keys []rawJWK `json:"keys"`
}

type rawJWK struct {
	Kty string `json:"kty"`
	Use string `json:"use,omitempty"`
	Alg string `json:"alg,omitempty"`
	Kid string `json:"kid,omitempty"`
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
	N   string `json:"n,omitempty"`
	E   string `json:"e,omitempty"`
}

type jwkKey struct {
	kid string
	alg string // "EdDSA", "ES256", or "RS256"
	pub crypto.PublicKey
}

type jwksEntry struct {
	keys          map[string]jwkKey
	allKeys       []jwkKey
	fetchedAt     time.Time
	expiresAt     time.Time
	lastAttemptAt time.Time
}

type jwksCache struct {
	client   *http.Client
	now      func() time.Time
	cooldown time.Duration

	mu      sync.Mutex
	entries map[string]*jwksEntry
	sf      singleflight.Group
}

func newJWKSCache(client *http.Client) *jwksCache {
	if client == nil {
		client = newExecHTTPClient()
	}
	return &jwksCache{
		client:   client,
		now:      time.Now,
		cooldown: oidcRefreshCooldown,
		entries:  make(map[string]*jwksEntry),
	}
}

func (c *jwksCache) currentTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *jwksCache) refreshCooldown() time.Duration {
	if c != nil && c.cooldown > 0 {
		return c.cooldown
	}
	return oidcRefreshCooldown
}

func (c *jwksCache) getKeys(ctx context.Context, iss oidcIssuer, kid string) ([]jwkKey, error) {
	now := c.currentTime()
	c.mu.Lock()
	entry := c.entries[iss.issuer]
	if entry != nil && now.Before(entry.expiresAt) {
		if kid != "" {
			if k, ok := entry.keys[kid]; ok {
				c.mu.Unlock()
				return []jwkKey{k}, nil
			}
			if now.Sub(entry.lastAttemptAt) < c.refreshCooldown() {
				c.mu.Unlock()
				return nil, errOIDCInvalid
			}
		} else if len(entry.allKeys) > 0 {
			keys := append([]jwkKey(nil), entry.allKeys...)
			c.mu.Unlock()
			return keys, nil
		}
	}
	c.mu.Unlock()

	v, err, _ := c.sf.Do(iss.issuer, func() (any, error) {
		now := c.currentTime()
		c.mu.Lock()
		cur := c.entries[iss.issuer]
		if cur != nil && now.Before(cur.expiresAt) {
			if kid != "" {
				if _, ok := cur.keys[kid]; ok {
					c.mu.Unlock()
					return cur, nil
				}
				if now.Sub(cur.lastAttemptAt) < c.refreshCooldown() {
					c.mu.Unlock()
					return cur, nil
				}
			} else if len(cur.allKeys) > 0 {
				c.mu.Unlock()
				return cur, nil
			}
		}
		c.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), oidcFetchTimeout)
		defer cancel()
		fresh, fetchErr := c.fetchJWKS(fetchCtx, iss.jwksURL, now)
		if fetchErr != nil {
			c.mu.Lock()
			if cur := c.entries[iss.issuer]; cur != nil {
				cur.lastAttemptAt = now
			}
			c.mu.Unlock()
			return nil, fetchErr
		}
		c.mu.Lock()
		c.entries[iss.issuer] = fresh
		c.mu.Unlock()
		return fresh, nil
	})
	if err != nil {
		return nil, err
	}
	got, _ := v.(*jwksEntry)
	if got == nil {
		return nil, errOIDCJWKSUnavailable
	}
	if kid != "" {
		k, ok := got.keys[kid]
		if !ok {
			return nil, errOIDCInvalid
		}
		return []jwkKey{k}, nil
	}
	if len(got.allKeys) == 0 {
		return nil, errOIDCInvalid
	}
	return append([]jwkKey(nil), got.allKeys...), nil
}

func (c *jwksCache) fetchJWKS(ctx context.Context, jwksURL string, now time.Time) (*jwksEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errOIDCJWKSUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errOIDCJWKSUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("%w: HTTP %d", errOIDCJWKSUnavailable, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxJWKSBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errOIDCJWKSUnavailable, err)
	}
	if len(body) > oidcMaxJWKSBytes {
		return nil, fmt.Errorf("%w: JWKS response too large", errOIDCJWKSUnavailable)
	}
	keysByKid, allKeys, err := parseJWKS(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errOIDCJWKSUnavailable, err)
	}
	ttl := parseCacheControlMaxAge(resp.Header.Get("Cache-Control"))
	return &jwksEntry{
		keys:          keysByKid,
		allKeys:       allKeys,
		fetchedAt:     now,
		expiresAt:     now.Add(ttl),
		lastAttemptAt: now,
	}, nil
}

func parseCacheControlMaxAge(hdr string) time.Duration {
	for _, part := range strings.Split(hdr, ",") {
		part = strings.TrimSpace(part)
		if len(part) < len("max-age=") || !strings.EqualFold(part[:len("max-age=")], "max-age=") {
			continue
		}
		val := strings.TrimSpace(part[len("max-age="):])
		val = strings.Trim(val, `"`)
		secs, err := strconv.ParseInt(val, 10, 64)
		if err != nil || secs < 0 {
			continue
		}
		d := time.Duration(secs) * time.Second
		if d < oidcMinJWKSTTL {
			return oidcMinJWKSTTL
		}
		if d > oidcMaxJWKSTTL {
			return oidcMaxJWKSTTL
		}
		return d
	}
	return oidcDefaultJWKSTTL
}

func parseJWKS(data []byte) (map[string]jwkKey, []jwkKey, error) {
	var doc rawJWKS
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse jwks: %w", err)
	}
	byKid := make(map[string]jwkKey, len(doc.Keys))
	all := make([]jwkKey, 0, len(doc.Keys))
	for _, rk := range doc.Keys {
		k, ok := parseJWK(rk)
		if !ok {
			continue
		}
		all = append(all, k)
		if k.kid != "" {
			if _, dup := byKid[k.kid]; !dup {
				byKid[k.kid] = k
			}
		}
	}
	if len(all) == 0 {
		return nil, nil, errors.New("jwks contains no supported signing keys")
	}
	return byKid, all, nil
}

func parseJWK(rk rawJWK) (jwkKey, bool) {
	if rk.Use != "" && rk.Use != "sig" {
		return jwkKey{}, false
	}
	switch rk.Kty {
	case "OKP":
		if rk.Crv != "Ed25519" {
			return jwkKey{}, false
		}
		if rk.Alg != "" && rk.Alg != "EdDSA" {
			return jwkKey{}, false
		}
		x, err := base64.RawURLEncoding.DecodeString(rk.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return jwkKey{}, false
		}
		return jwkKey{kid: rk.Kid, alg: "EdDSA", pub: ed25519.PublicKey(x)}, true

	case "EC":
		if rk.Crv != "P-256" {
			return jwkKey{}, false
		}
		if rk.Alg != "" && rk.Alg != "ES256" {
			return jwkKey{}, false
		}
		xb, err := base64.RawURLEncoding.DecodeString(rk.X)
		if err != nil || len(xb) == 0 || len(xb) > 32 {
			return jwkKey{}, false
		}
		yb, err := base64.RawURLEncoding.DecodeString(rk.Y)
		if err != nil || len(yb) == 0 || len(yb) > 32 {
			return jwkKey{}, false
		}
		var uncompressed [65]byte
		uncompressed[0] = 0x04
		copy(uncompressed[1+(32-len(xb)):33], xb)
		copy(uncompressed[33+(32-len(yb)):65], yb)
		if _, err := ecdh.P256().NewPublicKey(uncompressed[:]); err != nil {
			return jwkKey{}, false
		}
		pub := &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(xb),
			Y:     new(big.Int).SetBytes(yb),
		}
		return jwkKey{kid: rk.Kid, alg: "ES256", pub: pub}, true

	case "RSA":
		if rk.Alg != "" && rk.Alg != "RS256" {
			return jwkKey{}, false
		}
		nb, err := base64.RawURLEncoding.DecodeString(rk.N)
		if err != nil || len(nb) == 0 {
			return jwkKey{}, false
		}
		eb, err := base64.RawURLEncoding.DecodeString(rk.E)
		if err != nil || len(eb) == 0 || len(eb) > 8 {
			return jwkKey{}, false
		}
		n := new(big.Int).SetBytes(nb)
		if n.BitLen() < 2048 {
			return jwkKey{}, false
		}
		eBig := new(big.Int).SetBytes(eb)
		if !eBig.IsInt64() {
			return jwkKey{}, false
		}
		eVal := eBig.Int64()
		if eVal < 3 || eVal%2 == 0 || eVal > math.MaxInt32 {
			return jwkKey{}, false
		}
		return jwkKey{kid: rk.Kid, alg: "RS256", pub: &rsa.PublicKey{N: n, E: int(eVal)}}, true

	default:
		return jwkKey{}, false
	}
}

func verifyJWSSignature(alg string, key jwkKey, signingInput, sig []byte) bool {
	if key.alg != alg {
		return false
	}
	switch alg {
	case "EdDSA":
		pub, ok := key.pub.(ed25519.PublicKey)
		if !ok || len(sig) != ed25519.SignatureSize {
			return false
		}
		return ed25519.Verify(pub, signingInput, sig)
	case "ES256":
		pub, ok := key.pub.(*ecdsa.PublicKey)
		if !ok || len(sig) != 64 {
			return false
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		if r.Sign() <= 0 || s.Sign() <= 0 {
			return false
		}
		h := sha256.Sum256(signingInput)
		return ecdsa.Verify(pub, h[:], r, s)
	case "RS256":
		pub, ok := key.pub.(*rsa.PublicKey)
		if !ok {
			return false
		}
		h := sha256.Sum256(signingInput)
		return rsa.VerifyPKCS1v15(pub, crypto.SHA256, h[:], sig) == nil
	default:
		return false
	}
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid,omitempty"`
	Typ string `json:"typ,omitempty"`
}

func (s *Server) verifyOIDCToken(ctx context.Context, raw string, now time.Time) (oidcVerifiedToken, error) {
	if raw == "" || len(raw) > oidcMaxTokenBytes || strings.ContainsAny(raw, " \t\r\n\x00") {
		return oidcVerifiedToken{}, errOIDCInvalid
	}
	hdrB64, rest, ok := strings.Cut(raw, ".")
	if !ok || hdrB64 == "" {
		return oidcVerifiedToken{}, errOIDCInvalid
	}
	payB64, sigB64, ok := strings.Cut(rest, ".")
	if !ok || payB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return oidcVerifiedToken{}, errOIDCInvalid
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(hdrB64)
	if err != nil {
		return oidcVerifiedToken{}, errOIDCInvalid
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return oidcVerifiedToken{}, errOIDCInvalid
	}
	switch hdr.Alg {
	case "EdDSA", "ES256", "RS256":
	default:
		return oidcVerifiedToken{}, errOIDCInvalid
	}

	payBytes, err := base64.RawURLEncoding.DecodeString(payB64)
	if err != nil {
		return oidcVerifiedToken{}, errOIDCInvalid
	}
	var claims map[string]any
	if err := json.Unmarshal(payBytes, &claims); err != nil || claims == nil {
		return oidcVerifiedToken{}, errOIDCInvalid
	}

	iss, _ := claims["iss"].(string)
	if iss == "" {
		return oidcVerifiedToken{}, errOIDCUnknownIssuer
	}
	issuerCfg, ok := s.oidcIssuers[iss]
	if !ok {
		return oidcVerifiedToken{}, errOIDCUnknownIssuer
	}
	if s.jwksCache == nil {
		return oidcVerifiedToken{}, errOIDCJWKSUnavailable
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return oidcVerifiedToken{}, errOIDCInvalid
	}

	keys, err := s.jwksCache.getKeys(ctx, issuerCfg, hdr.Kid)
	if err != nil {
		return oidcVerifiedToken{}, err
	}
	signingInput := []byte(hdrB64 + "." + payB64)
	verified := false
	for _, k := range keys {
		if verifyJWSSignature(hdr.Alg, k, signingInput, sigBytes) {
			verified = true
			break
		}
	}
	if !verified {
		return oidcVerifiedToken{}, errOIDCInvalid
	}

	expTime, ok := jwtNumericDate(claims["exp"])
	if !ok {
		return oidcVerifiedToken{}, errOIDCInvalid
	}
	if now.After(expTime.Add(oidcClockSkew)) {
		return oidcVerifiedToken{}, errOIDCExpired
	}
	if rawNBF, hasNBF := claims["nbf"]; hasNBF {
		nbfTime, ok := jwtNumericDate(rawNBF)
		if !ok {
			return oidcVerifiedToken{}, errOIDCInvalid
		}
		if now.Add(oidcClockSkew).Before(nbfTime) {
			return oidcVerifiedToken{}, errOIDCNotYetValid
		}
	}

	jti, _ := claims["jti"].(string)
	if jti == "" || strings.TrimSpace(jti) != jti || len(jti) > oidcMaxJTILen {
		return oidcVerifiedToken{}, errOIDCInvalid
	}

	roomID, ok := extractOIDCRoomID(claims["aud"], publicHost(s.Public))
	if !ok {
		return oidcVerifiedToken{}, errOIDCBadAudience
	}

	return oidcVerifiedToken{
		Issuer: issuerCfg,
		RoomID: roomID,
		JTI:    jti,
		Exp:    expTime,
		Claims: claims,
	}, nil
}

func jwtNumericDate(v any) (time.Time, bool) {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return time.Time{}, false
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*float64(time.Second))).UTC(), true
}

func extractOIDCRoomID(aud any, host string) (string, bool) {
	prefix := "https://" + host + "/rooms/"
	var list []string
	switch v := aud.(type) {
	case string:
		list = []string{v}
	case []any:
		list = make([]string, 0, len(v))
		for _, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return "", false
			}
			list = append(list, s)
		}
	default:
		return "", false
	}
	var roomID string
	for _, a := range list {
		if !strings.HasPrefix(a, prefix) {
			continue
		}
		cand := strings.TrimPrefix(a, prefix)
		if cand == "" || strings.ContainsAny(cand, "/?# \t\r\n") {
			return "", false
		}
		if roomID != "" && roomID != cand {
			return "", false
		}
		roomID = cand
	}
	return roomID, roomID != ""
}

func ruleMeetsIssuerPolicy(rule store.OIDCRule, iss oidcIssuer) error {
	if !iss.external {
		return nil
	}
	if len(rule.Claims) == 0 {
		return fmt.Errorf("external OIDC issuer %s requires at least one claim", iss.issuer)
	}
	for k, v := range rule.Claims {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return fmt.Errorf("OIDC rule claim %q must have a non-empty key and value", k)
		}
		if isReservedOIDCClaim(k) {
			return fmt.Errorf("claim %q is reserved and cannot be used in an OIDC rule", k)
		}
	}
	for _, req := range iss.requiredClaims {
		if val, ok := rule.Claims[req]; !ok || strings.TrimSpace(val) == "" {
			return fmt.Errorf("issuer %s requires claim %q", iss.issuer, req)
		}
	}
	return nil
}

func matchOIDCRule(rules []store.OIDCRule, iss oidcIssuer, claims map[string]any) (store.OIDCRule, bool) {
	for _, rule := range rules {
		if rule.Issuer != iss.issuer {
			continue
		}
		if ruleMeetsIssuerPolicy(rule, iss) != nil {
			continue
		}
		matched := true
		for k, want := range rule.Claims {
			got, ok := claims[k].(string)
			if !ok || got != want {
				matched = false
				break
			}
		}
		if matched {
			return rule, true
		}
	}
	return store.OIDCRule{}, false
}
