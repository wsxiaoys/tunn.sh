package selfupdate

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	// ManifestVersion is the supported release manifest schema version.
	ManifestVersion = 2
	// ManifestFilename is the release manifest asset name alongside client and
	// extension binaries.
	ManifestFilename = "manifest.json"
	// manifestPayloadHeader domain-separates release manifest signatures.
	manifestPayloadHeader = "tunn-release-v2"
)

// DefaultReleasePubKeys contains the official post-quantum OpenSSH
// (ssh-mldsa44-ed25519) public keys trusted to sign release manifests:
// primary CI signing key and offline cold-reserve backup key.
const DefaultReleasePubKeys = "ssh-mldsa44-ed25519 AAAAE3NzaC1tbGRzYTQ0LWVkMjU1MTkAAAVA6U422LlN1sYeX3se2HhofVvGfn8tc07a8f5RqBSND2s6HX03xKqE9MmfAswl2vH6+pZ4BstkIwKSchHCBOrTAT9mPGZDQBwSoHBHJu9jqVJNqiOBwmvkzbtJvUxELk6P3v1+RrK6qofcZ0CyRdaKz6qG1pK8EDLMTurQgiNS0SR/sljU8GJp+fn01VXEq61QUiEgePeX5td6XywdrCt+WRggajzOb+duLVZIEV+BvtXzHLoWulV612QWnCR0ssXqVmT5MynuvtcM/uOMQaBdCbJ6H0etuoE/cMhxygcJUdBlBIqWHbUZOMVti69gmqMG0LLPU8aHL0w3ZETyTVUz48uobOuPh9AXj+o/NGaiGr7gSg+nR9Iy0tJtrD+E5i2vYM8HNvgzgvzetBrkLmZpL9dQzpg+Qh2XNLpJUjNluJpK6cJ2lZRWQokMCqFSlS/SkXPzkpgdayAy8B/BjarOErAnQBYZSg73CA0awzQ0jdTebrPjypRVa6TADxYKNBo3y3nmjQAc+pYgL5sZEXf9+y8rp/PWPUIiRNMH3dpWaKBN62jlsjUlYCR8S9R7rFEXKyIR5gJCRHdxh5KY2F9e1IBHhCYlgkGiChANErS686ljKUTZr3/Kh3+xeKXOuSrLAAp848Mf8GksT1cpDXgmKaLguUbUAp9JXERML/tI2USWieKq6TNzwDLLWUFCUl2b6jDZOu0TOe4kcvW1B/rZffTGx4HB383NqC1k867RnugpIjPNZYaQ63ROsnBQf0dWJ4wCUmwrAocuQxadRxXco7ZZL9K3bncKA6fIq4qRWG6GNRMk0b44ZeAeBbJkxHdin8fo5bymSgACEEO240ZDV4asqapsPcEhLoTW7SsnLhIOX2D88fcf8vHfJaOf3KzIRKiow/P5xaiU29SPlIL1+uqfL8Tt2CEY6roFHMj+kTvSVFVMTbBAcpMnJuuQJhy6K56z1XV9AjWu7KfDR++yU4EjPr3W7dmM3RP61h3Mk2DogNE3983oCFEU48628KQL09nH/K7OCQG1iCGmCbavjLfC5HgHGKshjAtZvJ67r4Cm7fCXqIYkhOALyPM5bBTcqJecZXhPLuRkx92/ed0pyD7o6K9JycQwf0+KsKBl6xpdj2eerFvWxyZd6SR0Sw7nBmro0hBlbaobqWIM1wwXCNT4ES8ETo1omt1snkOkauP7SdXlG1XYzTkUa5XycpbNTIYUnIQkicvnUc+Kup65ul38f71kdEpnFzC0dzeD6+QiTmZQGLGp/fkGxlHhI2ftWbDu/Uei2+Qf3aT673TJzn/V1JThz/ee7RIR6TFgkF6z5KXy/HhVnxmVHYocsHw98hgChctpmVQvk8rzq0R7UrtkZDlqJkjp7Wl3ox50cSEe45T9iVqh9Hpyyu8L0FL3JqBUmZlFOJcOXs3Ld8H98MiPuaFsu7rfmIE47bwqmhVs4fJl+47y1yesK9ya21/64brzolswipCRLYYtMZe1DcGDhzDtpMLgzcAYp2rtQJqFY/WvEHmx86GL+2mTny7EG5756AsMjGFcTao2SHLWxcLxKUdqdmH4WL7K/kGtF3ELgb9KedNTcoSK/09LlPd29yDZaGvUg8l2SMMuSVopWaj9+ppfP5jNWOnQvQoihM5rjSDjG6HnHXZW8MjBLsHhkykKQnZUDDx90lKN0T57EjdEoQRobSOjacckDD99MTu4FujEoJ2K8zHT+wOloCAv1kjdPm4ClgWQvd1fnIow/VfJbdA4pclmuye4APNQ5zmbvNmiecZa77dcwkQcRpJ9\n" +
	"ssh-mldsa44-ed25519 AAAAE3NzaC1tbGRzYTQ0LWVkMjU1MTkAAAVAjWv0cuUPN/FFE3U5PUovKCXOnHJ5nDy0AjyHUPNywaKS0/c9DiGnweGS3X3vuRR9vVBodY3VMt4SBdV3COEzxjGV2rXSCUt4PMRovBp/u1Tj795LO+Femoajuc1xVQI6ux4RR1fRhxVoazAefq6Q7rNBwS+yX23lLbb6IdVEqdiesT870cMhiMVQSo52ns77YB2pdY3/ZKM+FTtZaiIZ272qnjWuctgfcdOv0K5XcRSVEOMnHb4TclpSzkHa86+6v93aoub6nst/tehg7zNXHFXdLaiU2JplbR3P+MjKOuuEALfdwY7d1UCeds3U4SmiVJkSmpoITH55S4CA8eOkcpxHyKpAeFGB23TcUCEog1am4wi0NSXTklLV19gUcM98uuyf3EEYGIeWb3Ggo52U6S+xUdHvI6L4POHHPk8GvMQ/lZZ5xpojAV0t1pkQXaNXEL2Gs1u57wdqyOq2FlvzlLcJl7hrGvP9oGfgtrpCOYbfJC9JLuutoVAqtOahRI6IrHQlw26K98kCzutt38tPFe5AUpNmBvfkWlDa10NAQlzh/bs+rC18YADZfKE08hm/8shAK/JoU9CJcf21nKum0zjI64+gGkzzKmeffyo727/oSgfaJRl6rrzjuffpQpE2VfLyJizKqjUfpqu15F5DVU/LbWI8TTYUkSVlQXdvfXBzoB0Ivp7R3gcpHAPLfF7vi0wS0WvwtBBWLVpCO1DFDWsgUInbdK8Kg60LIC2PXCKi0L/K2GL5F4/RUOkjmMU6XyURAe4+8eh0Zk+u8dnZu8KztUv47rtDBo+I56qsh5CGoFod1Yo9dmZsBPJVavEV5sPcX48vcTGDIXPNKk/qIadeiGZ5+JT+iMtzyK0SB6UzDXJxeGlHCwb9rHUVX2PN8T9gW+TFat4kBFGkc4YaIaBOioFyONjefq6/ZUDwArZpU+KHqaKJGT3POK6fK90F4VDslFRyoIORkWv+OtfA9Dwk2JheHRAG7Umy2xHvC7eX1ZScu5W6uGAbZaHnStA2Smo8T6kRXiu6UMRLwu0TnRFUZwRN22Bt3/D/NfEgbQEwdUYEKw+n0GABqmeaP4FZbMPrdb64PNynPifsOlp4IPnz6j5rarUSMSHgyTHwI+NucsRsrmEBSVcWtF/i8JBE/sAzi3Ar/LDLa8axRJONMp/BaybLonjxaXJDJyzZJjqAq/E/X2tT5aIXcp2T/yXThpvkvlefKZYNk0ygt2rk+WSr5Q840TSHAftpUtY48PA8PLLWfTARqA+NPiPwZE5bgEbDgKLYkWtrU5AFN37uZdwdH35sG2nnifruw7SPDzyvmkUu0WA1gM8t1GgEotEkdbOu70r3msR1Lt2dvU/yzKk52oq+Vwq1ANvzZeS7G2k5WK3d5/WVPeq0YBQChSCGH9Pq45vk/kt9Gu9sr17AF6mFlrCmC7ga4KOEXG2+hLhIuYbOzjIfhxXLMcIakFjlVQZImNWn8NZcmtUUAqAaas4rYaTeLmkq62Hux/gwHDfQtK3fq3FSKMssU2WvDPO+2wFu4FHALG/1Cyct3L0fWccjmQ3tsQGzTxhEB+TXVXSyxNQQx0d4oaPSQIVJpR8dtI79BSegtO/Yd7+XyIzr/lruCZs4iiNeQaa6YEjrYP5+L9bsPWTBssrF4hosZDIlxJf9xi38KrY9WI044YN6Q0H1xmkZK5h9JWZFZwUssbtsuUmBpv+ySvYeCv70/hnnQ4d9wZnMsZTZoiGz2d6m3OkBt+fD6W13iQi5KSW6syrsh9pGYh5iAW4lSqd3CN4o"

// ReleasePubKeys holds newline- or comma-separated OpenSSH authorized_keys
// entries trusted to verify release manifest.json signatures. Self-hosted
// builds can override it at link time via:
//
//	-ldflags "-X 'tunn.sh/internal/selfupdate.ReleasePubKeys=...'"
//
// Setting it to "" disables manifest signature verification.
var ReleasePubKeys = DefaultReleasePubKeys

// maxManifestBytes caps HTTP(S) manifest.json fetches (test seam).
var maxManifestBytes int64 = 64 << 10

// Manifest is the signed release metadata shipped alongside client and
// extension binaries.
type Manifest struct {
	V          int                          `json:"v"`
	ReleaseTS  int64                        `json:"release_ts"`
	Clients    map[string]string            `json:"clients"`
	Extensions map[string]map[string]string `json:"extensions,omitempty"`
	Sig        string                       `json:"sig,omitempty"`
}

// ValidExtName reports whether name matches ^[a-z0-9][a-z0-9-]{0,31}$.
func ValidExtName(name string) bool {
	if len(name) == 0 || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return false
			}
		} else {
			if !isLower && !isDigit && c != '-' {
				return false
			}
		}
	}
	return true
}

// ExtBinaryName returns the platform-appropriate extension binary filename
// ("tunn-<name>.exe" on Windows, "tunn-<name>" elsewhere).
func ExtBinaryName(name string) string {
	return ExtBinaryNameFor(name, runtime.GOOS)
}

// ExtBinaryNameFor returns the extension executable filename for goos.
func ExtBinaryNameFor(name, goos string) string {
	if goos == "windows" {
		return "tunn-" + name + ".exe"
	}
	return "tunn-" + name
}

func extTempPatternFor(name, goos string) string {
	if goos == "windows" {
		return "tunn-" + name + ".dl.*.exe"
	}
	return "tunn-" + name + ".dl.*"
}

// ExtArtifactFilename returns the release artifact filename for an extension
// and platform (e.g. "tunn-app-linux-amd64" or "tunn-app-windows-amd64.exe").
func ExtArtifactFilename(name, platform string) (string, bool) {
	if !ValidExtName(name) {
		return "", false
	}
	goos, goarch, ok := strings.Cut(platform, "/")
	if !ok {
		return "", false
	}
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", false
	}
	switch goos {
	case "linux", "darwin":
		return "tunn-" + name + "-" + goos + "-" + goarch, true
	case "windows":
		return "tunn-" + name + "-windows-" + goarch + ".exe", true
	default:
		return "", false
	}
}

// ParseExtArtifactFilename parses a generic extension release artifact name
// matching tunn-<ext>-<os>-<arch> (or tunn-<ext>-windows-<arch>.exe).
// Core client binaries (tunn-<os>-<arch>[.exe]) return ok=false.
func ParseExtArtifactFilename(filename string) (extName, platform string, ok bool) {
	if !strings.HasPrefix(filename, "tunn-") {
		return "", "", false
	}
	rest := strings.TrimPrefix(filename, "tunn-")
	hasExe := strings.HasSuffix(rest, ".exe")
	if hasExe {
		rest = strings.TrimSuffix(rest, ".exe")
	}
	// Parse from the right so hyphenated extension names (e.g. my-ext) work.
	idxArch := strings.LastIndexByte(rest, '-')
	if idxArch <= 0 || idxArch == len(rest)-1 {
		return "", "", false
	}
	goarch := rest[idxArch+1:]
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", "", false
	}
	beforeArch := rest[:idxArch]
	idxOS := strings.LastIndexByte(beforeArch, '-')
	if idxOS <= 0 || idxOS == len(beforeArch)-1 {
		return "", "", false
	}
	goos := beforeArch[idxOS+1:]
	switch goos {
	case "linux", "darwin":
		if hasExe {
			return "", "", false
		}
	case "windows":
		if !hasExe {
			return "", "", false
		}
	default:
		return "", "", false
	}
	name := beforeArch[:idxOS]
	if !ValidExtName(name) {
		return "", "", false
	}
	return name, goos + "/" + goarch, true
}

func isValidLowerSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isValidPlatform(p string) bool {
	goos, goarch, ok := strings.Cut(p, "/")
	if !ok || goos == "" || goarch == "" || strings.Contains(goarch, "/") {
		return false
	}
	for _, part := range []string{goos, goarch} {
		for i := 0; i < len(part); i++ {
			c := part[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
				return false
			}
		}
	}
	return true
}

// CanonicalManifestPayload builds the deterministic UTF-8, newline-terminated
// signing transcript for m.
func CanonicalManifestPayload(m Manifest) ([]byte, error) {
	if m.V != ManifestVersion {
		return nil, fmt.Errorf("selfupdate: unsupported manifest version %d", m.V)
	}
	if m.ReleaseTS <= 0 {
		return nil, fmt.Errorf("selfupdate: invalid manifest release_ts %d", m.ReleaseTS)
	}
	if len(m.Clients) == 0 {
		return nil, errors.New("selfupdate: manifest contains no clients")
	}

	platforms := make([]string, 0, len(m.Clients))
	for p, sum := range m.Clients {
		if !isValidPlatform(p) {
			return nil, fmt.Errorf("selfupdate: invalid manifest platform %q", p)
		}
		if !isValidLowerSHA256(sum) {
			return nil, fmt.Errorf("selfupdate: invalid manifest sha256 for %q", p)
		}
		platforms = append(platforms, p)
	}
	slices.Sort(platforms)

	extNames := make([]string, 0, len(m.Extensions))
	for name, plats := range m.Extensions {
		if !ValidExtName(name) {
			return nil, fmt.Errorf("selfupdate: invalid manifest extension name %q", name)
		}
		if len(plats) == 0 {
			return nil, fmt.Errorf("selfupdate: manifest extension %q contains no platforms", name)
		}
		for p, sum := range plats {
			if !isValidPlatform(p) {
				return nil, fmt.Errorf("selfupdate: invalid manifest platform %q for extension %q", p, name)
			}
			if !isValidLowerSHA256(sum) {
				return nil, fmt.Errorf("selfupdate: invalid manifest sha256 for extension %s %s", name, p)
			}
		}
		extNames = append(extNames, name)
	}
	slices.Sort(extNames)

	var b strings.Builder
	b.WriteString(manifestPayloadHeader)
	b.WriteByte('\n')
	b.WriteString("release_ts=")
	b.WriteString(strconv.FormatInt(m.ReleaseTS, 10))
	b.WriteByte('\n')
	for _, p := range platforms {
		b.WriteString("client:")
		b.WriteString(p)
		b.WriteByte('=')
		b.WriteString(m.Clients[p])
		b.WriteByte('\n')
	}
	for _, name := range extNames {
		plats := m.Extensions[name]
		extPlats := make([]string, 0, len(plats))
		for p := range plats {
			extPlats = append(extPlats, p)
		}
		slices.Sort(extPlats)
		for _, p := range extPlats {
			b.WriteString("ext:")
			b.WriteString(name)
			b.WriteByte(':')
			b.WriteString(p)
			b.WriteByte('=')
			b.WriteString(plats[p])
			b.WriteByte('\n')
		}
	}
	return []byte(b.String()), nil
}

// SignManifest computes the canonical payload for m, signs it with signer, and
// returns a copy of m with Sig populated.
func SignManifest(m Manifest, signer ssh.Signer) (Manifest, error) {
	if signer == nil {
		return Manifest{}, errors.New("selfupdate: nil manifest signer")
	}
	payload, err := CanonicalManifestPayload(m)
	if err != nil {
		return Manifest{}, err
	}
	sig, err := signer.Sign(rand.Reader, payload)
	if err != nil {
		return Manifest{}, fmt.Errorf("selfupdate: sign manifest: %w", err)
	}
	m.Sig = base64.StdEncoding.EncodeToString(ssh.Marshal(sig))
	return m, nil
}

func parseReleasePubKeys(raw string) ([]ssh.PublicKey, error) {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ','
	})
	var keys []ssh.PublicKey
	for _, line := range parts {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			return nil, fmt.Errorf("selfupdate: parse release public key: %w", err)
		}
		keys = append(keys, pub)
	}
	if len(keys) == 0 {
		return nil, errors.New("selfupdate: no release public keys configured")
	}
	return keys, nil
}

// ParseAndVerifyManifest parses raw JSON into a Manifest and cryptographically
// verifies its SSH signature against at least one public key in pubKeysRaw.
func ParseAndVerifyManifest(raw []byte, pubKeysRaw string) (Manifest, error) {
	m, _, err := parseAndVerifyManifestWithKey(raw, pubKeysRaw)
	return m, err
}

func parseAndVerifyManifestWithKey(raw []byte, pubKeysRaw string) (Manifest, string, error) {
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, "", fmt.Errorf("selfupdate: parse manifest: %w", err)
	}
	payload, err := CanonicalManifestPayload(m)
	if err != nil {
		return Manifest{}, "", err
	}
	if strings.TrimSpace(m.Sig) == "" {
		return Manifest{}, "", errors.New("selfupdate: manifest missing signature")
	}
	keys, err := parseReleasePubKeys(pubKeysRaw)
	if err != nil {
		return Manifest{}, "", err
	}
	sigBytes, err := base64.StdEncoding.DecodeString(m.Sig)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("selfupdate: decode manifest signature: %w", err)
	}
	var sig ssh.Signature
	if err := ssh.Unmarshal(sigBytes, &sig); err != nil {
		return Manifest{}, "", fmt.Errorf("selfupdate: unmarshal manifest signature: %w", err)
	}
	if sig.Format == "" || len(sig.Blob) == 0 || len(sig.Rest) != 0 {
		return Manifest{}, "", errors.New("selfupdate: malformed manifest signature")
	}
	for _, pub := range keys {
		if err := pub.Verify(payload, &sig); err == nil {
			return m, pub.Type(), nil
		}
	}
	return Manifest{}, "", errors.New("selfupdate: manifest signature verification failed")
}

// ManifestURLFor derives the sibling manifest.json URL for binaryURL by
// replacing its final path segment and validating the result against
// AllowedURLPrefix.
func ManifestURLFor(binaryURL string) (string, error) {
	if err := ValidateDownloadURL(binaryURL, AllowedURLPrefix); err != nil {
		return "", err
	}
	u, err := url.Parse(binaryURL)
	if err != nil {
		return "", fmt.Errorf("selfupdate: invalid download URL %q", binaryURL)
	}
	idx := strings.LastIndex(u.Path, "/")
	if idx < 0 || idx == len(u.Path)-1 {
		return "", fmt.Errorf("selfupdate: cannot derive manifest URL from %q", binaryURL)
	}
	u.Path = u.Path[:idx+1] + ManifestFilename
	u.RawPath = ""
	manifestURL := u.String()
	if err := ValidateDownloadURL(manifestURL, AllowedURLPrefix); err != nil {
		return "", err
	}
	return manifestURL, nil
}

// ManifestURLForBase derives <baseURL>/manifest.json and validates it against
// AllowedURLPrefix.
func ManifestURLForBase(baseURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("selfupdate: empty base URL")
	}
	manifestURL := base + "/" + ManifestFilename
	if err := ValidateDownloadURL(manifestURL, AllowedURLPrefix); err != nil {
		return "", err
	}
	return manifestURL, nil
}

// FetchManifest downloads manifest.json from manifestURL, validates it against
// AllowedURLPrefix, and verifies its signature when effective ReleasePubKeys is
// non-empty.
func FetchManifest(ctx context.Context, manifestURL string, client *http.Client, pubKeysOverride *string) (Manifest, error) {
	if err := ValidateDownloadURL(manifestURL, AllowedURLPrefix); err != nil {
		return Manifest{}, err
	}
	raw, err := fetchManifestHTTP(ctx, manifestURL, client)
	if err != nil {
		return Manifest{}, err
	}
	pubKeys := ReleasePubKeys
	if pubKeysOverride != nil {
		pubKeys = *pubKeysOverride
	}
	if pubKeys != "" {
		return ParseAndVerifyManifest(raw, pubKeys)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("selfupdate: parse manifest: %w", err)
	}
	if _, err := CanonicalManifestPayload(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func fetchManifestHTTP(ctx context.Context, rawURL string, client *http.Client) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || u.Host == "" {
		return nil, fmt.Errorf("selfupdate: invalid manifest URL %q", rawURL)
	}
	if client == nil {
		client = defaultHTTPClient()
	} else if client.CheckRedirect == nil {
		cp := *client
		cp.CheckRedirect = defaultHTTPClient().CheckRedirect
		client = &cp
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("selfupdate: manifest unexpected HTTP status %s", resp.Status)
	}
	limit := maxManifestBytes
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("selfupdate: manifest exceeds %d bytes", limit)
	}
	return raw, nil
}
