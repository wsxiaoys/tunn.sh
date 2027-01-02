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
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/flock"
)

const (
	// ExtManifestVersion is the supported extension release manifest schema version.
	ExtManifestVersion = 1
	// ExtManifestFilename is the signed extension release manifest asset name
	// published alongside client and extension binaries.
	ExtManifestFilename = "manifest-ext.json"
	// extManifestPayloadHeader domain-separates extension manifest signatures
	// from core v1 manifest.json signatures.
	extManifestPayloadHeader = "tunn-ext-release-v1"
)

// ExtArtifact describes one platform binary for an extension in manifest-ext.json.
type ExtArtifact struct {
	SHA256   string `json:"sha256"`
	Filename string `json:"filename"`
	Version  string `json:"version,omitempty"`
}

// ExtManifest is the signed extension release metadata published separately
// from core v1 manifest.json so older nodes never fail m.V != 1 checks.
type ExtManifest struct {
	V          int                               `json:"v"`
	ReleaseTS  int64                             `json:"release_ts"`
	Extensions map[string]map[string]ExtArtifact `json:"extensions"`
	Sig        string                            `json:"sig,omitempty"`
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

func isValidArtifactFilename(s string) bool {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\ \t\r\n") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func isValidArtifactVersion(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

// CanonicalExtManifestPayload builds the deterministic UTF-8, newline-terminated
// signing transcript for m.
func CanonicalExtManifestPayload(m ExtManifest) ([]byte, error) {
	if m.V != ExtManifestVersion {
		return nil, fmt.Errorf("selfupdate: unsupported ext manifest version %d", m.V)
	}
	if m.ReleaseTS <= 0 {
		return nil, fmt.Errorf("selfupdate: invalid ext manifest release_ts %d", m.ReleaseTS)
	}
	if len(m.Extensions) == 0 {
		return nil, errors.New("selfupdate: ext manifest contains no extensions")
	}

	extNames := make([]string, 0, len(m.Extensions))
	for name, plats := range m.Extensions {
		if !ValidExtName(name) {
			return nil, fmt.Errorf("selfupdate: invalid ext manifest extension name %q", name)
		}
		if len(plats) == 0 {
			return nil, fmt.Errorf("selfupdate: ext manifest extension %q contains no platforms", name)
		}
		extNames = append(extNames, name)
	}
	slices.Sort(extNames)

	var b strings.Builder
	b.WriteString(extManifestPayloadHeader)
	b.WriteByte('\n')
	b.WriteString("release_ts=")
	b.WriteString(strconv.FormatInt(m.ReleaseTS, 10))
	b.WriteByte('\n')
	for _, name := range extNames {
		plats := m.Extensions[name]
		platforms := make([]string, 0, len(plats))
		for p := range plats {
			if !isValidPlatform(p) {
				return nil, fmt.Errorf("selfupdate: invalid ext manifest platform %q for %q", p, name)
			}
			platforms = append(platforms, p)
		}
		slices.Sort(platforms)
		for _, p := range platforms {
			art := plats[p]
			if !isValidLowerSHA256(art.SHA256) {
				return nil, fmt.Errorf("selfupdate: invalid ext manifest sha256 for %s %s", name, p)
			}
			if !isValidArtifactFilename(art.Filename) {
				return nil, fmt.Errorf("selfupdate: invalid ext manifest filename %q for %s %s", art.Filename, name, p)
			}
			if !isValidArtifactVersion(art.Version) {
				return nil, fmt.Errorf("selfupdate: invalid ext manifest version %q for %s %s", art.Version, name, p)
			}
			b.WriteString(name)
			b.WriteByte('/')
			b.WriteString(p)
			b.WriteByte('=')
			b.WriteString(art.SHA256)
			b.WriteByte(' ')
			b.WriteString(art.Filename)
			if art.Version != "" {
				b.WriteByte(' ')
				b.WriteString(art.Version)
			}
			b.WriteByte('\n')
		}
	}
	return []byte(b.String()), nil
}

// SignExtManifest computes the canonical payload for m, signs it with signer,
// and returns a copy of m with Sig populated.
func SignExtManifest(m ExtManifest, signer ssh.Signer) (ExtManifest, error) {
	if signer == nil {
		return ExtManifest{}, errors.New("selfupdate: nil ext manifest signer")
	}
	payload, err := CanonicalExtManifestPayload(m)
	if err != nil {
		return ExtManifest{}, err
	}
	sig, err := signer.Sign(rand.Reader, payload)
	if err != nil {
		return ExtManifest{}, fmt.Errorf("selfupdate: sign ext manifest: %w", err)
	}
	m.Sig = base64.StdEncoding.EncodeToString(ssh.Marshal(sig))
	return m, nil
}

// ParseAndVerifyExtManifest parses raw JSON into an ExtManifest and
// cryptographically verifies its SSH signature against at least one public key
// in pubKeysRaw.
func ParseAndVerifyExtManifest(raw []byte, pubKeysRaw string) (ExtManifest, error) {
	m, _, err := parseAndVerifyExtManifestWithKey(raw, pubKeysRaw)
	return m, err
}

func parseAndVerifyExtManifestWithKey(raw []byte, pubKeysRaw string) (ExtManifest, string, error) {
	var m ExtManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return ExtManifest{}, "", fmt.Errorf("selfupdate: parse ext manifest: %w", err)
	}
	payload, err := CanonicalExtManifestPayload(m)
	if err != nil {
		return ExtManifest{}, "", err
	}
	if strings.TrimSpace(m.Sig) == "" {
		return ExtManifest{}, "", errors.New("selfupdate: ext manifest missing signature")
	}
	keys, err := parseReleasePubKeys(pubKeysRaw)
	if err != nil {
		return ExtManifest{}, "", err
	}
	sigBytes, err := base64.StdEncoding.DecodeString(m.Sig)
	if err != nil {
		return ExtManifest{}, "", fmt.Errorf("selfupdate: decode ext manifest signature: %w", err)
	}
	var sig ssh.Signature
	if err := ssh.Unmarshal(sigBytes, &sig); err != nil {
		return ExtManifest{}, "", fmt.Errorf("selfupdate: unmarshal ext manifest signature: %w", err)
	}
	if sig.Format == "" || len(sig.Blob) == 0 || len(sig.Rest) != 0 {
		return ExtManifest{}, "", errors.New("selfupdate: malformed ext manifest signature")
	}
	for _, pub := range keys {
		if err := pub.Verify(payload, &sig); err == nil {
			return m, pub.Type(), nil
		}
	}
	return ExtManifest{}, "", errors.New("selfupdate: ext manifest signature verification failed")
}

// ExtManifestURLFor derives the sibling manifest-ext.json URL for binaryURL by
// replacing its final path segment and validating against AllowedURLPrefix.
func ExtManifestURLFor(binaryURL string) (string, error) {
	if err := ValidateDownloadURL(binaryURL, AllowedURLPrefix); err != nil {
		return "", err
	}
	u, err := url.Parse(binaryURL)
	if err != nil {
		return "", fmt.Errorf("selfupdate: invalid download URL %q", binaryURL)
	}
	idx := strings.LastIndex(u.Path, "/")
	if idx < 0 || idx == len(u.Path)-1 {
		return "", fmt.Errorf("selfupdate: cannot derive ext manifest URL from %q", binaryURL)
	}
	u.Path = u.Path[:idx+1] + ExtManifestFilename
	u.RawPath = ""
	manifestURL := u.String()
	if err := ValidateDownloadURL(manifestURL, AllowedURLPrefix); err != nil {
		return "", err
	}
	return manifestURL, nil
}

// ExtManifestURLForBase derives <baseURL>/manifest-ext.json and validates it
// against AllowedURLPrefix.
func ExtManifestURLForBase(baseURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("selfupdate: empty base URL")
	}
	manifestURL := base + "/" + ExtManifestFilename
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

// FetchExtManifest downloads manifest-ext.json from manifestURL, validates it
// against AllowedURLPrefix, and verifies its signature when effective
// ReleasePubKeys is non-empty.
func FetchExtManifest(ctx context.Context, manifestURL string, client *http.Client, pubKeysOverride *string) (ExtManifest, error) {
	if err := ValidateDownloadURL(manifestURL, AllowedURLPrefix); err != nil {
		return ExtManifest{}, err
	}
	raw, err := fetchManifestHTTP(ctx, manifestURL, client)
	if err != nil {
		return ExtManifest{}, err
	}
	pubKeys := ReleasePubKeys
	if pubKeysOverride != nil {
		pubKeys = *pubKeysOverride
	}
	if pubKeys != "" {
		return ParseAndVerifyExtManifest(raw, pubKeys)
	}
	var m ExtManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return ExtManifest{}, fmt.Errorf("selfupdate: parse ext manifest: %w", err)
	}
	if _, err := CanonicalExtManifestPayload(m); err != nil {
		return ExtManifest{}, err
	}
	return m, nil
}

// CleanupStaleExtBackups best-effort deletes unlocked .old and .old.* backup
// binaries for extension name in cacheDir under a non-blocking try-lock.
func CleanupStaleExtBackups(cacheDir, name string) {
	if cacheDir == "" || !ValidExtName(name) {
		return
	}
	dst := filepath.Join(cacheDir, ExtBinaryName(name))
	if !hasStaleBackups(dst) {
		return
	}
	guard, err := flock.TryLock(updateLockPath(dst), 0o644)
	if err != nil {
		return
	}
	defer guard.Release()
	removeStaleBackups(dst)
}

// ExtDownloadConfig configures one extension binary download and atomic swap.
type ExtDownloadConfig struct {
	// Name is the validated extension name (e.g. "app").
	Name string
	// URL is an HTTP(S) URL to fetch the extension binary from.
	URL string
	// HTTPClient is an optional HTTP client used when URL is non-empty.
	HTTPClient *http.Client
	// DownloadStream, when non-nil and URL is empty, opens an in-process byte
	// stream (e.g. SSH `download ext <name> <os>/<arch>`).
	DownloadStream func(ctx context.Context) (io.ReadCloser, error)
	// CacheDir holds both the temporary download file and the final
	// tunn-<name>[.exe] binary.
	CacheDir string
	// WantSHA is the expected hex-encoded SHA-256 digest of the extension
	// binary. When empty and manifest verification is active, the SHA-256 is
	// taken from the verified manifest-ext.json entry.
	WantSHA string
	// Preflight verifies the downloaded binary before replacement. Defaults to Preflight.
	Preflight func(ctx context.Context, path string) error
	// BeforeReplace, when non-nil, runs after download, SHA-256 verification,
	// and preflight, immediately before ReplaceFile. Callers use this to wait
	// for idle and/or stop the running extension child before atomic replace
	// (mandatory on Windows before ReplaceFile).
	BeforeReplace func(ctx context.Context) error
	// Replace installs the verified temp file over dst. Defaults to ReplaceFile.
	Replace func(src, dst string) error
	// Platform overrides the target "<os>/<arch>" key looked up in
	// manifest-ext.json. Defaults to runtime.GOOS + "/" + runtime.GOARCH.
	Platform string
	// ReleasePubKeys overrides package-level ReleasePubKeys for manifest-ext.json
	// verification (optional test seam).
	ReleasePubKeys *string
	// Log receives concise verification log lines when non-nil.
	Log io.Writer
}

// DownloadExt fetches an extension binary into a unique temp file in
// cfg.CacheDir, verifies its manifest-ext.json signature (when ReleasePubKeys
// is non-empty) and SHA-256, chmods it 0755, runs `<tmp> version` preflight,
// invokes optional BeforeReplace, and atomically replaces
// <CacheDir>/tunn-<name>[.exe].
func DownloadExt(ctx context.Context, cfg ExtDownloadConfig) error {
	if !ValidExtName(cfg.Name) {
		return fmt.Errorf("selfupdate: invalid extension name %q", cfg.Name)
	}
	pubKeys := ReleasePubKeys
	if cfg.ReleasePubKeys != nil {
		pubKeys = *cfg.ReleasePubKeys
	}
	if AllowedURLPrefix != "" && cfg.URL == "" {
		return fmt.Errorf("selfupdate: refusing extension download without URL under allowed prefix %q", AllowedURLPrefix)
	}
	if pubKeys != "" && cfg.URL == "" {
		return errors.New("selfupdate: refusing unsigned extension download without URL when release manifest verification is enabled")
	}
	if cfg.URL == "" && cfg.DownloadStream == nil {
		return errors.New("selfupdate: empty extension download source")
	}
	if cfg.URL != "" {
		if err := ValidateDownloadURL(cfg.URL, AllowedURLPrefix); err != nil {
			return err
		}
	}
	if cfg.CacheDir == "" {
		return errors.New("selfupdate: empty cache dir")
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o755); err != nil {
		return err
	}

	wantSHA := strings.ToLower(strings.TrimSpace(cfg.WantSHA))
	var (
		verifiedManifest  bool
		verifiedKeyAlgo   string
		verifiedReleaseTS int64
	)
	if pubKeys != "" {
		platform := cfg.Platform
		if platform == "" {
			platform = runtime.GOOS + "/" + runtime.GOARCH
		}
		manifestURL, err := ExtManifestURLFor(cfg.URL)
		if err != nil {
			return err
		}
		rawManifest, err := fetchManifestHTTP(ctx, manifestURL, cfg.HTTPClient)
		if err != nil {
			return err
		}
		m, keyAlgo, err := parseAndVerifyExtManifestWithKey(rawManifest, pubKeys)
		if err != nil {
			return err
		}
		extPlats, ok := m.Extensions[cfg.Name]
		if !ok {
			return fmt.Errorf("selfupdate: ext manifest missing extension %q", cfg.Name)
		}
		art, ok := extPlats[platform]
		if !ok {
			return fmt.Errorf("selfupdate: ext manifest missing platform %q for %q", platform, cfg.Name)
		}
		u, err := url.Parse(cfg.URL)
		if err != nil || path.Base(u.Path) != art.Filename {
			return fmt.Errorf("selfupdate: ext manifest filename %q does not match download URL %q", art.Filename, cfg.URL)
		}
		if wantSHA != "" && art.SHA256 != wantSHA {
			return fmt.Errorf("selfupdate: ext manifest sha256 mismatch for %s %s (manifest %s…, want %s…)",
				cfg.Name, platform, shaPrefix(art.SHA256), shaPrefix(wantSHA))
		}
		wantSHA = art.SHA256
		verifiedManifest = true
		verifiedKeyAlgo = keyAlgo
		verifiedReleaseTS = m.ReleaseTS
	}

	preflight := cfg.Preflight
	if preflight == nil {
		preflight = Preflight
	}
	replace := cfg.Replace
	if replace == nil {
		replace = ReplaceFile
	}

	dst := filepath.Join(cfg.CacheDir, ExtBinaryName(cfg.Name))
	CleanupStaleExtBackups(cfg.CacheDir, cfg.Name)

	f, err := os.CreateTemp(cfg.CacheDir, extTempPatternFor(cfg.Name, runtime.GOOS))
	if err != nil {
		return err
	}
	tmp := f.Name()
	var dlErr error
	if cfg.URL != "" {
		dlErr = downloadHTTP(ctx, cfg.URL, cfg.HTTPClient, f)
		if cerr := f.Close(); dlErr == nil {
			dlErr = cerr
		}
	} else {
		rc, serr := cfg.DownloadStream(ctx)
		if serr != nil {
			dlErr = serr
		} else {
			limit := maxDownloadBytes
			n, copyErr := io.Copy(f, io.LimitReader(rc, limit+1))
			closeErr := rc.Close()
			if copyErr != nil {
				dlErr = copyErr
			} else if n > limit {
				dlErr = fmt.Errorf("selfupdate: download exceeds %d bytes", limit)
			} else if closeErr != nil {
				dlErr = closeErr
			}
		}
		if cerr := f.Close(); dlErr == nil {
			dlErr = cerr
		}
	}
	if dlErr != nil {
		_ = os.Remove(tmp)
		return dlErr
	}
	got, err := FileSHA256(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if wantSHA != "" && got != wantSHA {
		_ = os.Remove(tmp)
		return fmt.Errorf("checksum mismatch for tunn-%s (got %s…, want %s…)", cfg.Name, shaPrefix(got), shaPrefix(wantSHA))
	}
	if verifiedManifest && cfg.Log != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: verified manifest-ext.json for %s (%s, release_ts %d) and sha256 %s…\n",
			cfg.Name, verifiedKeyAlgo, verifiedReleaseTS, shaPrefix(got))
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := preflight(ctx, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if cfg.BeforeReplace != nil {
		if err := cfg.BeforeReplace(ctx); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := replace(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
