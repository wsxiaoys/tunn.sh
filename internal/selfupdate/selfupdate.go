// Package selfupdate implements the shared binary self-update primitives used
// by both the node daemon (internal/node) and the caller-side background sync
// (internal/clientsync).
package selfupdate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/buildinfo"
	"tunn.sh/internal/env"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/winconsole"
)

// PreflightTimeout bounds the `tmp version` smoke check.
const PreflightTimeout = 5 * time.Second

// DefaultAllowedURLPrefix pins self-update downloads to official GitHub
// Release assets so a compromised relay cannot redirect clients to an
// attacker-controlled binary URL or force an ssh download fallback.
const DefaultAllowedURLPrefix = "https://github.com/wsxiaoys/tunn.sh/releases/download/"

// AllowedURLPrefix restricts self-update binary downloads to URLs under this
// prefix and refuses ssh command fallback when non-empty. Self-hosted builds
// can override it at link time via:
//
//	-ldflags "-X tunn.sh/internal/selfupdate.AllowedURLPrefix=https://releases.example.com/"
//
// Setting it to "" disables URL prefix pinning and allows ssh download fallback.
var AllowedURLPrefix = DefaultAllowedURLPrefix

// maxDownloadBytes caps HTTP(S) client binary downloads (test seam).
var maxDownloadBytes int64 = 256 << 20

const defaultDownloadTimeout = 5 * time.Minute

// ValidateDownloadURL validates that rawURL is a well-formed http/https URL
// with a non-empty host, and when allowedPrefix is non-empty, that rawURL
// strictly stays beneath allowedPrefix without userinfo, query, fragment,
// path traversal, or encoded separator tricks.
func ValidateDownloadURL(rawURL, allowedPrefix string) error {
	u, err := url.Parse(rawURL)
	if err != nil || (!strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || u.Host == "" {
		return fmt.Errorf("selfupdate: invalid download URL %q", rawURL)
	}
	if allowedPrefix == "" {
		return nil
	}
	p, err := url.Parse(allowedPrefix)
	if err != nil || (!strings.EqualFold(p.Scheme, "http") && !strings.EqualFold(p.Scheme, "https")) || p.Host == "" {
		return fmt.Errorf("selfupdate: invalid allowed URL prefix %q", allowedPrefix)
	}
	prefixPath := p.Path
	if !strings.HasSuffix(prefixPath, "/") {
		prefixPath += "/"
	}
	if !strings.EqualFold(u.Scheme, p.Scheme) {
		return fmt.Errorf("selfupdate: download URL scheme %q does not match allowed prefix %q", u.Scheme, allowedPrefix)
	}
	if !strings.EqualFold(u.Host, p.Host) {
		return fmt.Errorf("selfupdate: download URL host %q does not match allowed prefix %q", u.Host, allowedPrefix)
	}
	if u.User != nil {
		return fmt.Errorf("selfupdate: download URL must not contain userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("selfupdate: download URL must not contain a query string")
	}
	if u.Fragment != "" || strings.Contains(rawURL, "#") {
		return fmt.Errorf("selfupdate: download URL must not contain a fragment")
	}
	for i := 0; i < len(rawURL); i++ {
		if rawURL[i] <= 0x20 || rawURL[i] == 0x7f {
			return fmt.Errorf("selfupdate: download URL must not contain whitespace or control characters")
		}
	}
	escaped := u.EscapedPath()
	if strings.Contains(u.Path, `\`) || strings.Contains(escaped, `\`) {
		return fmt.Errorf("selfupdate: download URL path must not contain backslashes")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("selfupdate: download URL path must not contain dot segments")
		}
	}
	lowerRaw := strings.ToLower(rawURL)
	lowerEsc := strings.ToLower(escaped)
	for _, enc := range []string{"%2e", "%2f", "%5c"} {
		if strings.Contains(lowerRaw, enc) || strings.Contains(lowerEsc, enc) {
			return fmt.Errorf("selfupdate: download URL path must not contain percent-encoded %s", enc)
		}
	}
	if !strings.HasPrefix(u.Path, prefixPath) || len(u.Path) <= len(prefixPath) {
		return fmt.Errorf("selfupdate: download URL %q is outside allowed prefix %q", rawURL, allowedPrefix)
	}
	rel := u.Path[len(prefixPath):]
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("selfupdate: download URL %q has invalid relative asset path", rawURL)
		}
	}
	return nil
}

// BinaryName returns the platform-appropriate tunn executable filename
// ("tunn.exe" on Windows, "tunn" elsewhere).
func BinaryName() string {
	return BinaryNameFor(runtime.GOOS)
}

// BinaryNameFor returns the tunn executable filename for goos.
func BinaryNameFor(goos string) string {
	if goos == "windows" {
		return "tunn.exe"
	}
	return "tunn"
}

func tempPatternFor(goos string) string {
	if goos == "windows" {
		return "tunn.dl.*.exe"
	}
	return "tunn.dl.*"
}

// Eligible reports whether the running executable is the update-managed binary
// at <cache>/tunn: the resolved executable path equals it and the entry is not
// a symlink. A dev, test or package-managed binary is therefore never clobbered.
// TUNN_SYNC=false disables self-updates entirely.
//
// execPath is optional; when nil it defaults to os.Executable.
func Eligible(cache string, execPath func() (string, error)) bool {
	if !env.Bool("TUNN_SYNC", true) {
		return false
	}
	if execPath == nil {
		execPath = os.Executable
	}
	exe, err := execPath()
	if err != nil {
		return false
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return false
	}
	bin := filepath.Join(cache, BinaryName())
	fi, err := os.Lstat(bin)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	resolvedBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return false
	}
	return sameBinaryPath(runtime.GOOS, exe, resolvedBin)
}

func sameBinaryPath(goos, a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if goos == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// FileSHA256 returns the hex-encoded SHA-256 digest of the file at path.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func preflightCmd(ctx context.Context, path string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, "version")
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	return cmd
}

// Preflight runs the freshly downloaded binary with `version` and requires a
// zero exit within PreflightTimeout, so a corrupt or foreign binary never
// replaces a working <cache>/tunn.
func Preflight(ctx context.Context, path string) error {
	cctx, cancel := context.WithTimeout(ctx, PreflightTimeout)
	defer cancel()
	cmd := preflightCmd(cctx, path)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pre-flight check failed: %w", err)
	}
	return nil
}

// ReplaceFile atomically renames src over dst. On macOS, renaming over the
// running binary can fail with EPERM (and on some systems EBUSY/ETXTBSY); in
// that case it moves dst aside, renames src into place and drops the
// moved-aside file. If the retry rename fails the old file is restored so the
// installation never loses its only binary. Any other error is returned
// unchanged without touching dst.
func ReplaceFile(src, dst string) error {
	return ReplaceFileWith(src, dst, os.Rename)
}

func updateLockPath(dst string) string {
	return filepath.Join(filepath.Dir(dst), filepath.Base(dst)+".update.lock")
}

func uniqueBackupPath(dst string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s.old.%d.%x", dst, os.Getpid(), time.Now().UnixNano())
	}
	return dst + ".old." + strconv.Itoa(os.Getpid()) + "." + hex.EncodeToString(b[:])
}

func isBackupName(base, name string) bool {
	return name == base+".old" || strings.HasPrefix(name, base+".old.")
}

func hasStaleBackups(dst string) bool {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if isBackupName(base, e.Name()) {
			return true
		}
	}
	return false
}

// removeStaleBackups best-effort deletes dst.old and any dst.old.* files in
// dst's directory, ignoring failures (e.g. a locked binary on Windows).
// Callers MUST hold updateLockPath(dst) so an active concurrent swap's
// rollback backup is never removed mid-flight.
func removeStaleBackups(dst string) {
	dir := filepath.Dir(dst)
	base := filepath.Base(dst)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if isBackupName(base, e.Name()) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// CleanupStaleBackups best-effort deletes unlocked .old and .old.* backup
// binaries in cacheDir under a non-blocking .update.lock try-lock. If another
// process holds .update.lock (an active binary swap), CleanupStaleBackups
// returns immediately without touching any backup file.
func CleanupStaleBackups(cacheDir string) {
	if cacheDir == "" {
		return
	}
	dst := filepath.Join(cacheDir, BinaryName())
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

// ReplaceFileWith is ReplaceFile with a caller-supplied rename function (for
// tests). When rename is nil it defaults to os.Rename.
func ReplaceFileWith(src, dst string, rename func(oldpath, newpath string) error) error {
	if rename == nil {
		rename = os.Rename
	}
	guard, err := flock.Lock(updateLockPath(dst), 0o644)
	if err != nil {
		return fmt.Errorf("selfupdate: lock: %w", err)
	}
	defer guard.Release()

	err = rename(src, dst)
	if err == nil {
		removeStaleBackups(dst)
		return nil
	}
	if !isBusyRenameErr(err) {
		return err
	}
	// Move the existing binary aside to a per-attempt unique backup name,
	// install the new one, then best-effort remove stale backups while holding
	// .update.lock. Using <dst>.old.<pid>.<rand-hex> avoids colliding with
	// locked backups from earlier attempts by the same or another PID.
	// If the move-aside fails (e.g. dst does not exist) there is nothing to
	// restore, so surface the original rename error.
	bak := uniqueBackupPath(dst)
	if rerr := rename(dst, bak); rerr != nil {
		return err
	}
	if rerr := rename(src, dst); rerr != nil {
		if restoreErr := rename(bak, dst); restoreErr != nil {
			return fmt.Errorf("%w (restoring old client failed: %v)", err, restoreErr)
		}
		return err
	}
	removeStaleBackups(dst)
	return nil
}

// DownloadConfig configures one binary download and atomic replacement.
type DownloadConfig struct {
	// URL is an HTTP(S) URL to fetch the binary from. When non-empty, Download
	// streams from URL via HTTP(S) instead of calling DownloadStream.
	URL string
	// HTTPClient is an optional HTTP client used when URL is non-empty.
	// When nil, a default client with a 5-minute timeout and redirect policy
	// (up to 10 redirects, http/https only, no https->http downgrade) is used.
	HTTPClient *http.Client
	// DownloadStream, when non-nil and URL is empty, opens an in-process byte
	// stream for the binary. The returned ReadCloser is copied to the temp file
	// and closed before SHA-256 verification; any close error aborts the
	// download.
	DownloadStream func(ctx context.Context) (io.ReadCloser, error)
	// CacheDir holds both the temporary download file and the final "tunn" binary.
	CacheDir string
	// WantSHA is the expected hex-encoded SHA-256 digest of the downloaded binary.
	WantSHA string
	// Preflight verifies the downloaded binary before replacement. Defaults to Preflight.
	Preflight func(ctx context.Context, path string) error
	// Replace installs the verified temp file over dst. Defaults to ReplaceFile.
	Replace func(src, dst string) error
	// Platform overrides the target "<os>/<arch>" key looked up in manifest.json.
	// Defaults to runtime.GOOS + "/" + runtime.GOARCH.
	Platform string
	// CurrentBuildTime overrides buildinfo.BuildTimestamp() for anti-rollback
	// checks (optional test seam). When nil, buildinfo.BuildTimestamp() is used.
	CurrentBuildTime *int64
	// ReleasePubKeys overrides package-level ReleasePubKeys for manifest
	// verification (optional test seam). When nil, ReleasePubKeys is used.
	ReleasePubKeys *string
	// Log receives concise verification log lines (signed manifest + SHA-256
	// confirmation) when non-nil. Never writes to stdout when nil.
	Log io.Writer
}

func defaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout: defaultDownloadTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
			}
			if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("refused https to http redirect downgrade")
			}
			return nil
		},
	}
}

func downloadHTTP(ctx context.Context, rawURL string, client *http.Client, dst *os.File) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("selfupdate: invalid download URL %q", rawURL)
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
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("selfupdate: unexpected HTTP status %s", resp.Status)
	}
	limit := maxDownloadBytes
	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("selfupdate: download exceeds %d bytes", limit)
	}
	return nil
}

// Download fetches the binary (over HTTP(S) when cfg.URL is set, or via
// cfg.DownloadStream) into a unique temp file in cfg.CacheDir, verifies its
// sha256 equals cfg.WantSHA, chmods it 0755, runs the pre-flight check, and
// only then replaces <CacheDir>/tunn. On any failure it removes the temp file
// and leaves any existing binary untouched.
//
// When AllowedURLPrefix is non-empty, cfg.URL is required and must satisfy
// ValidateDownloadURL before any temp file is created or HTTP request is made;
// falling back to cfg.DownloadStream is refused.
//
// When effective ReleasePubKeys is non-empty, cfg.URL is also required and the
// sibling manifest.json is fetched, cryptographically verified, matched against
// cfg.WantSHA for the target platform, and checked against the running binary's
// monotonic BuildTimestamp floor before downloading the binary.
func Download(ctx context.Context, cfg DownloadConfig) error {
	pubKeys := ReleasePubKeys
	if cfg.ReleasePubKeys != nil {
		pubKeys = *cfg.ReleasePubKeys
	}
	if AllowedURLPrefix != "" && cfg.URL == "" {
		return fmt.Errorf("selfupdate: refusing download without URL under allowed prefix %q", AllowedURLPrefix)
	}
	if pubKeys != "" && cfg.URL == "" {
		return errors.New("selfupdate: refusing unsigned download without URL when release manifest verification is enabled")
	}
	if cfg.URL == "" && cfg.DownloadStream == nil {
		return errors.New("selfupdate: empty download source")
	}
	if cfg.URL != "" {
		if err := ValidateDownloadURL(cfg.URL, AllowedURLPrefix); err != nil {
			return err
		}
	}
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
		manifestURL, err := ManifestURLFor(cfg.URL)
		if err != nil {
			return err
		}
		rawManifest, err := fetchManifestHTTP(ctx, manifestURL, cfg.HTTPClient)
		if err != nil {
			return err
		}
		m, keyAlgo, err := parseAndVerifyManifestWithKey(rawManifest, pubKeys)
		if err != nil {
			return err
		}
		wantSum, ok := m.Clients[platform]
		if !ok {
			return fmt.Errorf("selfupdate: release manifest missing platform %q", platform)
		}
		if cfg.WantSHA == "" || wantSum != cfg.WantSHA {
			return fmt.Errorf("selfupdate: release manifest sha256 mismatch for %s (manifest %s…, want %s…)", platform, shaPrefix(wantSum), shaPrefix(cfg.WantSHA))
		}
		currentBuildTime := buildinfo.BuildTimestamp()
		if cfg.CurrentBuildTime != nil {
			currentBuildTime = *cfg.CurrentBuildTime
		}
		if currentBuildTime > 0 && m.ReleaseTS < currentBuildTime {
			return fmt.Errorf("selfupdate: refusing rollback from build %d to older release %d", currentBuildTime, m.ReleaseTS)
		}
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

	dst := filepath.Join(cfg.CacheDir, BinaryName())
	CleanupStaleBackups(cfg.CacheDir)

	f, err := os.CreateTemp(cfg.CacheDir, tempPatternFor(runtime.GOOS))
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
		os.Remove(tmp)
		return dlErr
	}
	got, err := FileSHA256(tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if got != cfg.WantSHA {
		os.Remove(tmp)
		return fmt.Errorf("checksum mismatch for tunn client (got %s…, want %s…)", shaPrefix(got), shaPrefix(cfg.WantSHA))
	}
	if verifiedManifest && cfg.Log != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: verified manifest.json (%s, release_ts %d) and sha256 %s…\n",
			verifiedKeyAlgo, verifiedReleaseTS, shaPrefix(got))
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := preflight(ctx, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := replace(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func shaPrefix(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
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
	// taken from the verified manifest.json entry.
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
	// manifest.json. Defaults to runtime.GOOS + "/" + runtime.GOARCH.
	Platform string
	// ReleasePubKeys overrides package-level ReleasePubKeys for manifest.json
	// verification (optional test seam).
	ReleasePubKeys *string
	// Log receives concise verification log lines when non-nil.
	Log io.Writer
}

// DownloadExt fetches an extension binary into a unique temp file in
// cfg.CacheDir, verifies its manifest.json signature (when ReleasePubKeys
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
		wantFilename, ok := ExtArtifactFilename(cfg.Name, platform)
		if !ok {
			return fmt.Errorf("selfupdate: unsupported extension %q platform %q", cfg.Name, platform)
		}
		manifestURL, err := ManifestURLFor(cfg.URL)
		if err != nil {
			return err
		}
		rawManifest, err := fetchManifestHTTP(ctx, manifestURL, cfg.HTTPClient)
		if err != nil {
			return err
		}
		m, keyAlgo, err := parseAndVerifyManifestWithKey(rawManifest, pubKeys)
		if err != nil {
			return err
		}
		extPlats, ok := m.Extensions[cfg.Name]
		if !ok {
			return fmt.Errorf("selfupdate: manifest missing extension %q", cfg.Name)
		}
		manifestSHA, ok := extPlats[platform]
		if !ok {
			return fmt.Errorf("selfupdate: manifest missing platform %q for extension %q", platform, cfg.Name)
		}
		u, err := url.Parse(cfg.URL)
		if err != nil || path.Base(u.Path) != wantFilename {
			return fmt.Errorf("selfupdate: download URL %q does not match expected artifact %q", cfg.URL, wantFilename)
		}
		if wantSHA != "" && manifestSHA != wantSHA {
			return fmt.Errorf("selfupdate: manifest sha256 mismatch for %s %s (manifest %s…, want %s…)",
				cfg.Name, platform, shaPrefix(manifestSHA), shaPrefix(wantSHA))
		}
		wantSHA = manifestSHA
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
		fmt.Fprintf(cfg.Log, "tunn.sh: verified manifest.json for %s (%s, release_ts %d) and sha256 %s…\n",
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
