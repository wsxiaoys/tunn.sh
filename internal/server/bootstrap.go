package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Public is how clients reach tunn.sh ("tunn.sh" or "host:port").
type Public struct {
	Host string
	Port string // "22" when omitted
}

// ParsePublic parses "host" or "host:port".
func ParsePublic(s string) Public {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return Public{Host: h, Port: p}
	}
	return Public{Host: s, Port: "22"}
}

// Jump is the value for `ssh -J`.
func (p Public) Jump() string {
	if p.Port == "22" || p.Port == "" {
		return p.Host
	}
	return net.JoinHostPort(p.Host, p.Port)
}

// SSH is the stock ssh invocation reaching tunn.sh ("ssh tunn.sh",
// "ssh -p 2222 localhost").
func (p Public) SSH() string {
	if p.Port == "22" || p.Port == "" {
		return "ssh " + p.Host
	}
	return "ssh -p " + p.Port + " " + p.Host
}

// ── client binaries ────────────────────────────────────────────────────────

// client is one `tunn` binary known to this server, either present on disk
// (path != "") or referenced by checksum from SHA256SUMS (path == "").
type client struct {
	path      string
	filename  string // e.g. "tunn-linux-amd64", "tunn-windows-amd64.exe"
	platform  string // "darwin/arm64"
	fixedHash string // sha256 from SHA256SUMS when path == ""

	mu   sync.Mutex
	size int64
	mod  time.Time
	hash string
}

// clientSet is the set of `tunn` binaries this server can hand out, keyed by
// "<os>/<arch>" ("linux/amd64", "linux/arm64", "darwin/arm64").
type clientSet struct {
	byPlatform map[string]*client
	platforms  []string // sorted
}

func newClientSet() *clientSet {
	return &clientSet{byPlatform: map[string]*client{}}
}

// clientFilename returns the release artifact filename for platform (e.g.
// "tunn-linux-amd64" or "tunn-windows-amd64.exe").
func clientFilename(platform string) (string, bool) {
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
		return "tunn-" + goos + "-" + goarch, true
	case "windows":
		return "tunn-windows-" + goarch + ".exe", true
	default:
		return "", false
	}
}

func (cs *clientSet) add(platform, path string) {
	if cs.byPlatform == nil {
		cs.byPlatform = map[string]*client{}
	}
	if _, ok := cs.byPlatform[platform]; !ok {
		cs.platforms = append(cs.platforms, platform)
		sort.Strings(cs.platforms)
	}
	filename := filepath.Base(path)
	if _, ok := parseClientName(filename); !ok {
		if fn, ok := clientFilename(platform); ok {
			filename = fn
		}
	}
	cs.byPlatform[platform] = &client{path: path, filename: filename, platform: platform}
}

func (cs *clientSet) addSum(platform, filename, sum string) {
	if cs.byPlatform == nil {
		cs.byPlatform = map[string]*client{}
	}
	if _, ok := cs.byPlatform[platform]; !ok {
		cs.platforms = append(cs.platforms, platform)
		sort.Strings(cs.platforms)
	}
	cs.byPlatform[platform] = &client{filename: filename, platform: platform, fixedHash: sum}
}

func (cs *clientSet) hasLocalFiles() bool {
	if cs == nil {
		return false
	}
	for _, c := range cs.byPlatform {
		if c.path != "" {
			return true
		}
	}
	return false
}

func (cs *clientSet) get(platform string) (*client, bool) {
	c, ok := cs.byPlatform[platform]
	return c, ok
}

func (cs *clientSet) empty() bool { return len(cs.byPlatform) == 0 }

func (cs *clientSet) list() string { return strings.Join(cs.platforms, ", ") }

// parseClientName recognizes the release artifact names tunn-<os>-<arch>
// (and tunn-windows-<arch>.exe for Windows).
func parseClientName(name string) (platform string, ok bool) {
	if !strings.HasPrefix(name, "tunn-") {
		return "", false
	}
	rest := strings.TrimPrefix(name, "tunn-")
	hasExe := strings.HasSuffix(rest, ".exe")
	if hasExe {
		rest = strings.TrimSuffix(rest, ".exe")
	}
	parts := strings.Split(rest, "-")
	if len(parts) != 2 {
		return "", false
	}
	switch parts[0] {
	case "linux", "darwin":
		if hasExe {
			return "", false
		}
	case "windows":
		if !hasExe {
			return "", false
		}
	default:
		return "", false
	}
	switch parts[1] {
	case "amd64", "arm64":
	default:
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}

func isValidSHA256(s string) bool {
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

// loadClientSet builds the set from a directory of tunn-<os>-<arch> files
// and/or a SHA256SUMS manifest, or from a single client binary for the server's
// own platform. On-disk binaries take precedence over SHA256SUMS entries.
func loadClientSet(clientPath, clientsDir string) (*clientSet, error) {
	cs := newClientSet()
	if clientsDir != "" {
		entries, err := os.ReadDir(clientsDir)
		if err != nil {
			return nil, fmt.Errorf("clients: %w", err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			platform, ok := parseClientName(e.Name())
			if !ok {
				continue
			}
			cs.add(platform, filepath.Join(clientsDir, e.Name()))
		}
		sumsPath := filepath.Join(clientsDir, "SHA256SUMS")
		data, err := os.ReadFile(sumsPath)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("clients: %w", err)
		}
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				fields := strings.Fields(line)
				if len(fields) < 2 {
					continue
				}
				sum := strings.ToLower(fields[0])
				name := filepath.Base(strings.TrimPrefix(fields[1], "*"))
				platform, ok := parseClientName(name)
				if !ok {
					continue
				}
				if !isValidSHA256(sum) {
					return nil, fmt.Errorf("clients: invalid sha256 for %s in SHA256SUMS", name)
				}
				if _, exists := cs.byPlatform[platform]; !exists {
					cs.addSum(platform, name, sum)
				}
			}
		}
		if cs.empty() {
			return nil, fmt.Errorf("clients: no tunn-<os>-<arch> binaries or SHA256SUMS entries in %s", clientsDir)
		}
		return cs, nil
	}
	if clientPath != "" {
		cs.add(runtime.GOOS+"/"+runtime.GOARCH, clientPath)
	}
	return cs, nil
}

// sum returns the sha256 of the client binary, or "" if unavailable.
func (c *client) sum() string {
	if c.path == "" {
		return c.fixedHash
	}
	fi, err := os.Stat(c.path)
	if err != nil || fi.IsDir() {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hash != "" && c.size == fi.Size() && c.mod.Equal(fi.ModTime()) {
		return c.hash
	}
	f, err := os.Open(c.path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	c.size, c.mod, c.hash = fi.Size(), fi.ModTime(), hex.EncodeToString(h.Sum(nil))
	return c.hash
}

// ── bootstrapper ───────────────────────────────────────────────────────────

// shq single-quotes s for POSIX sh.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// psq single-quotes s for PowerShell.
func psq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

const noClientScript = "#!/bin/sh\necho 'tunn.sh: this server has no tunn client binary to hand out' >&2\nexit 1\n"

// clientLink is the POSIX sh fragment that puts the client on PATH by linking
// $HOME/.local/bin/tunn -> $cache/tunn. Both served installers use it
// (`ssh tunn.sh connect | sh` and `ssh tunn.sh install | sh`); `bin` (the
// client path under `cache`) must already be set.
//
// The link points at the stable cache path, so an in-place upgrade (the `mv -f`
// onto $cache/tunn) never dangles it — and the client still self-updates,
// because `tunn _sync` resolves os.Executable() through the link back to
// $cache/tunn. $cache/tunn itself stays a regular file: macOS keys folder
// access (TCC) on that path, and the updater refuses a symlinked $cache/tunn.
//
// It never clobbers what it did not create. A real dev/package-managed binary,
// or another tool's link, is left alone: only an absent name is created, and
// only a link that already points into the tunn cache (or dangles) is
// re-pointed. A missing client links nothing, so a failed install never lands a
// dangling `tunn` on PATH.
const clientLink = `# Put tunn on PATH: link ~/.local/bin/tunn at the stable cache path.
if [ -x "$bin" ]; then
  link=${HOME:-}/.local/bin/tunn
  if [ -L "$link" ]; then
    cur=$(readlink "$link" 2>/dev/null || :)
    case "$cur" in
      "$bin"|"$cache"/*|"") rm -f "$link"; ln -s "$bin" "$link" 2>/dev/null || : ;;
    esac
  elif [ ! -e "$link" ]; then
    mkdir -p "${link%/*}" 2>/dev/null || :
    ln -s "$bin" "$link" 2>/dev/null || :
  fi
fi
`

// unixCleanupOld drops the versioned tunn-<sha256> copies older tunn.sh left
// behind; each was a separate app to macOS, so they piled up in the privacy list.
const unixCleanupOld = `# Drop the versioned tunn-<sha256> copies older tunn.sh left behind; each was
# a separate app to macOS, so they piled up in the privacy list.
for old in "$cache"/tunn-*; do
  [ -f "$old" ] || continue
  name=${old##*/}
  suffix=${name#tunn-}
  if [ ${#suffix} -eq 64 ]; then rm -f "$old"; fi
done
`

// ps1PathSetup idempotently adds $cache to the Windows User PATH and the
// current PowerShell session PATH when $bin exists.
const ps1PathSetup = `if (Test-Path -LiteralPath $bin) {
  $normCache = $cache.TrimEnd('\', '/')
  $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  $userEntries = if ($userPath) { @($userPath -split ';' | Where-Object { $_ -ne '' }) } else { @() }
  $inUserPath = $false
  foreach ($e in $userEntries) {
    if ($e.TrimEnd('\', '/').Equals($normCache, [StringComparison]::OrdinalIgnoreCase)) { $inUserPath = $true; break }
  }
  if (-not $inUserPath) {
    $newUserPath = if ($userEntries.Count -gt 0) { ($userEntries -join ';') + ';' + $cache } else { $cache }
    [Environment]::SetEnvironmentVariable('Path', $newUserPath, 'User')
  }
  $sessEntries = if ($env:Path) { @($env:Path -split ';' | Where-Object { $_ -ne '' }) } else { @() }
  $inSessPath = $false
  foreach ($e in $sessEntries) {
    if ($e.TrimEnd('\', '/').Equals($normCache, [StringComparison]::OrdinalIgnoreCase)) { $inSessPath = $true; break }
  }
  if (-not $inSessPath) {
    $env:Path = if ($env:Path) { $env:Path.TrimEnd(';') + ';' + $cache } else { $cache }
  }
}
`

// clientInstallScript builds the POSIX sh block shared by both served
// installers: it detects the node's OS/arch, fetches the matching `tunn` client
// over ssh itself (no curl needed), verifies its checksum, installs it at the
// single stable path $cache/tunn, links it onto PATH (clientLink) and pre-warms
// the persistent signal stream (see clientLink for why the path is stable).
// Keeping it in one place means a fix (e.g. the _signal --warm relay) lands in
// both `connect | sh` and `install | sh` at once instead of drifting.
//
// strict selects the failure mode. The `connect` bootstrapper is strict: an
// unsupported platform, a platform no client is served for, or a download /
// checksum failure exits 1 — it goes on to exec the client. The `install`
// dial installer is best effort: it warns and falls back to writing a
// ProxyJump block. ok reports whether at least one platform is
// servable; the strict caller prints noClientScript when it is not.
//
// binExpr is the shell word naming the installed client in the warm line:
// `"$bin"` for the bootstrapper (which sets bin itself), `"$cache/tunn"` for
// the dial installer.
func clientInstallScript(pub Public, clients *clientSet, dlBaseURL string, strict bool, binExpr string) (string, bool) {
	var cases strings.Builder
	var available []string
	if clients != nil {
		for _, platform := range clients.platforms {
			if strings.HasPrefix(platform, "windows/") {
				continue
			}
			sum := clients.byPlatform[platform].sum()
			if sum == "" {
				continue
			}
			available = append(available, platform)
			fmt.Fprintf(&cases, "  %s) sum=%s ;;\n", shq(platform), sum)
		}
	}
	if len(available) == 0 && strict {
		return "", false
	}
	dlBaseURL = strings.TrimRight(dlBaseURL, "/")
	sshArgs := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + pub.Port + " " + pub.Host
	}
	relay := shq(pub.Jump())

	if !strict {
		var fetchBlock string
		if dlBaseURL != "" {
			fetchBlock = `    url=` + shq(dlBaseURL) + `"/tunn-$os-$arch"
    echo "tunn.sh: fetching tunn client ($platform)" >&2
    fetch_ok=0
    if command -v curl >/dev/null 2>&1; then
      if curl -fsSL "$url" -o "$tmp" 2>/dev/null; then fetch_ok=1; fi
    elif command -v wget >/dev/null 2>&1; then
      if wget -qO "$tmp" "$url" 2>/dev/null; then fetch_ok=1; fi
    else
      echo "tunn.sh: neither curl nor wget is installed" >&2
    fi
    if [ "$fetch_ok" = 1 ]; then
      got=$(sha256_of "$tmp")
      if [ -z "$got" ] || [ "$got" = "$sum" ]; then
        chmod 755 "$tmp"; mv -f "$tmp" "$bin"
      else
        echo "tunn.sh: checksum mismatch for tunn client; keeping the relay path" >&2
      fi
    else
      echo "tunn.sh: could not fetch the tunn client; the ssh config falls back to the relay" >&2
    fi`
		} else {
			fetchBlock = `    echo "tunn.sh: fetching tunn client ($platform)" >&2
    if $ssh_cmd ` + sshArgs + ` download "$platform" </dev/null > "$tmp" 2>/dev/null; then
      got=$(sha256_of "$tmp")
      if [ -z "$got" ] || [ "$got" = "$sum" ]; then
        chmod 755 "$tmp"; mv -f "$tmp" "$bin"
      else
        echo "tunn.sh: checksum mismatch for tunn client; keeping the relay path" >&2
      fi
    else
      echo "tunn.sh: could not fetch the tunn client; the ssh config falls back to the relay" >&2
    fi`
		}
		return `ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
os=$(uname -s | tr 'A-Z' 'a-z')
case $(uname -m) in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) arch= ;;
esac
platform="$os/$arch"
sum=
case "$platform" in
` + cases.String() + `esac
if [ -n "$sum" ]; then
  sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
    elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1
    fi
  }
  bin="$cache/tunn"
  if [ -x "$bin" ] && [ ! -L "$bin" ] && [ "$(sha256_of "$bin")" = "$sum" ]; then
    :
  else
    mkdir -p "$cache"
    tmp="$bin.tmp.$$"
    trap 'rm -f "$tmp"' EXIT
` + fetchBlock + `
    trap - EXIT
    rm -f "$tmp"
  fi
` + clientLink + `fi
# Warm the persistent signal stream (best effort, non-blocking) so the first
# caller resolve/punch is fast; a failure here is ignored.
if [ -x ` + binExpr + ` ]; then TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache ` + binExpr + ` _signal --relay ` + relay + ` --warm >/dev/null 2>&1 || true; fi
`, true
	}

	var strictFetch string
	if dlBaseURL != "" {
		strictFetch = `  url=` + shq(dlBaseURL) + `"/tunn-$os-$arch"
  echo "tunn.sh: fetching tunn client ($platform)" >&2
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$tmp"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$tmp" "$url"
  else
    echo "tunn.sh: neither curl nor wget is installed" >&2; exit 1
  fi`
	} else {
		strictFetch = `  echo "tunn.sh: fetching tunn client ($platform)" >&2
  $ssh_cmd ` + sshArgs + ` download "$platform" </dev/null > "$tmp"`
	}

	return `ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
os=$(uname -s | tr 'A-Z' 'a-z')
case $(uname -m) in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "tunn.sh: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
platform="$os/$arch"
case "$platform" in
` + cases.String() + `  *) echo "tunn.sh: no tunn client for $platform (available: ` + strings.Join(available, ", ") + `)" >&2; exit 1 ;;
esac
# Install to one stable path, not tunn-<sha256>: macOS ties folder access
# (TCC) to the executable path, so a versioned name read as a new app on every
# upgrade and it re-asked for Desktop/Documents/Downloads. A legacy install
# left $cache/tunn a symlink, so resolve it to a real file too.
sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1
  fi
}
bin="$cache/tunn"
need=1
if [ -x "$bin" ] && [ ! -L "$bin" ] && [ "$(sha256_of "$bin")" = "$sum" ]; then
  need=0
fi
if [ "$need" = 1 ]; then
  mkdir -p "$cache"
  tmp="$bin.tmp.$$"
  trap 'rm -f "$tmp"' EXIT
` + strictFetch + `
  got=$(sha256_of "$tmp")
  if [ -n "$got" ] && [ "$got" != "$sum" ]; then
    echo "tunn.sh: checksum mismatch for tunn client" >&2; exit 1
  fi
  chmod 755 "$tmp"
  mv -f "$tmp" "$bin"
  trap - EXIT
fi
` + unixCleanupOld + clientLink + `# Warm the persistent signal stream (best effort, non-blocking) so the first
# caller resolve/punch is fast; a failure here is ignored.
if [ -x ` + binExpr + ` ]; then TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache ` + binExpr + ` _signal --relay ` + relay + ` --warm >/dev/null 2>&1 || true; fi
`, true
}

// clientInstallScriptPS1 builds the Windows PowerShell (5.1 and 7+) bootstrap
// preamble that detects windows/amd64 or windows/arm64, fetches tunn.exe (over
// HTTPS when dlBaseURL is configured, else over SSH download for local dev/tests),
// verifies its SHA-256 digest, installs it at $cache\tunn.exe (moving a locked
// binary aside to .old), and idempotently adds $cache to the User PATH and
// current session PATH.
func clientInstallScriptPS1(pub Public, clients *clientSet, dlBaseURL string) string {
	if dlBaseURL != "" {
		return clientInstallScriptHTTPPS1(clients, dlBaseURL, "")
	}
	var sums strings.Builder
	if clients != nil {
		for _, platform := range clients.platforms {
			if !strings.HasPrefix(platform, "windows/") {
				continue
			}
			sum := clients.byPlatform[platform].sum()
			if sum == "" {
				continue
			}
			fmt.Fprintf(&sums, "  %s = %s\n", psq(platform), psq(sum))
		}
	}
	sshArgs := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + pub.Port + " " + pub.Host
	}
	return `$rawArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$rawArchUpper = if ($rawArch) { $rawArch.ToUpperInvariant() } else { '' }
$arch = switch ($rawArchUpper) {
  'AMD64' { 'amd64' }
  'ARM64' { 'arm64' }
  default { '' }
}
$platform = if ($arch) { "windows/$arch" } else { '' }
$cache = if ($env:TUNN_CACHE) { $env:TUNN_CACHE } else { Join-Path $env:USERPROFILE '.cache\tunn.sh' }
$cache = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($cache)
$bin = Join-Path $cache 'tunn.exe'
function Get-TunnSha256([string]$Path) {
  $sha = [System.Security.Cryptography.SHA256]::Create()
  try {
    $s = [IO.File]::OpenRead($Path)
    try {
      return ([BitConverter]::ToString($sha.ComputeHash($s)) -replace '-', '').ToLowerInvariant()
    } finally {
      $s.Dispose()
    }
  } finally {
    $sha.Dispose()
  }
}
$sums = @{
` + sums.String() + `}
$sum = if ($platform -and $sums.ContainsKey($platform)) { $sums[$platform] } else { '' }
$sshSpec = if ($env:TUNN_SSH -and $env:TUNN_SSH.Trim()) { $env:TUNN_SSH.Trim() } else { 'ssh' }
$sshParts = [regex]::Split($sshSpec, '\s+')
$sshExe = $sshParts[0]
$sshExtra = if ($sshParts.Length -gt 1) { ($sshParts[1..($sshParts.Length - 1)] -join ' ') + ' ' } else { '' }
$fallbackMsg = if (Test-Path -LiteralPath $bin) { 'keeping existing tunn.exe' } else { 'falling back to ProxyJump' }
if (-not $sum) {
  [Console]::Error.WriteLine("tunn.sh: no tunn client for $platform; $fallbackMsg")
} else {
  $need = $true
  if (Test-Path -LiteralPath $bin) {
    try {
      $cur = Get-TunnSha256 $bin
      if ($cur -eq $sum) { $need = $false }
    } catch {}
  }
  if ($need) {
    if (-not (Test-Path -LiteralPath $cache)) {
      New-Item -ItemType Directory -Path $cache -Force | Out-Null
    }
    $tmp = "$bin.tmp.$PID.exe"
    $proc = $null
    [Console]::Error.WriteLine("tunn.sh: fetching tunn client ($platform)")
    try {
      $psi = New-Object System.Diagnostics.ProcessStartInfo
      $psi.FileName = $sshExe
      $psi.Arguments = "${sshExtra}` + sshArgs + ` download $platform"
      $psi.UseShellExecute = $false
      $psi.RedirectStandardOutput = $true
      $psi.RedirectStandardError = $true
      $psi.RedirectStandardInput = $true
      $psi.CreateNoWindow = $true
      $proc = [System.Diagnostics.Process]::Start($psi)
      $proc.StandardInput.Close()
      $errTask = $proc.StandardError.ReadToEndAsync()
      $fs = [IO.File]::Create($tmp)
      try {
        $proc.StandardOutput.BaseStream.CopyTo($fs)
      } finally {
        $fs.Dispose()
      }
      $proc.WaitForExit()
      $null = $errTask.GetAwaiter().GetResult()
      if ($proc.ExitCode -eq 0) {
        $got = Get-TunnSha256 $tmp
        if ($got -eq $sum) {
          try {
            Move-Item -LiteralPath $tmp -Destination $bin -Force
          } catch {
            $bak = "$bin.old"
            if (Test-Path -LiteralPath $bak) { Remove-Item -LiteralPath $bak -Force -ErrorAction SilentlyContinue }
            Move-Item -LiteralPath $bin -Destination $bak -Force
            try {
              Move-Item -LiteralPath $tmp -Destination $bin -Force
            } catch {
              try { Move-Item -LiteralPath $bak -Destination $bin -Force } catch {}
              throw
            }
            Remove-Item -LiteralPath $bak -Force -ErrorAction SilentlyContinue
          }
        } else {
          [Console]::Error.WriteLine("tunn.sh: checksum mismatch for tunn client; $fallbackMsg")
        }
      } else {
        [Console]::Error.WriteLine("tunn.sh: could not fetch the tunn client; $fallbackMsg")
      }
    } catch {
      [Console]::Error.WriteLine("tunn.sh: could not fetch the tunn client ($($_.Exception.Message)); $fallbackMsg")
    } finally {
      if ($null -ne $proc) { $proc.Dispose() }
      if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
    }
  }
}
` + ps1PathSetup
}

// clientInstallScriptHTTP builds the best-effort POSIX sh fetch preamble for
// `GET /install.sh`: it detects OS/arch, downloads the binary from
// `<dlBaseURL>/tunn-$os-$arch` (or `<reqBaseURL>/dl/$os/$arch` when dlBaseURL
// is empty) via curl (falling back to wget) without needing ssh, verifies its
// SHA-256 checksum, installs it at $cache/tunn, cleans up old versioned copies,
// and links ~/.local/bin/tunn.
func clientInstallScriptHTTP(clients *clientSet, dlBaseURL, reqBaseURL string) string {
	var cases strings.Builder
	if clients != nil {
		for _, platform := range clients.platforms {
			if strings.HasPrefix(platform, "windows/") {
				continue
			}
			sum := clients.byPlatform[platform].sum()
			if sum == "" {
				continue
			}
			fmt.Fprintf(&cases, "  %s) sum=%s ;;\n", shq(platform), sum)
		}
	}
	dlBaseURL = strings.TrimRight(dlBaseURL, "/")
	reqBaseURL = strings.TrimRight(reqBaseURL, "/")
	urlExpr := shq(reqBaseURL) + `"/dl/$os/$arch"`
	if dlBaseURL != "" {
		urlExpr = shq(dlBaseURL) + `"/tunn-$os-$arch"`
	}
	return `ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
os=$(uname -s | tr 'A-Z' 'a-z')
case $(uname -m) in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) arch= ;;
esac
platform="$os/$arch"
sum=
case "$platform" in
` + cases.String() + `esac
if [ -n "$sum" ]; then
  sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
    elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1
    fi
  }
  bin="$cache/tunn"
  if [ -x "$bin" ] && [ ! -L "$bin" ] && [ "$(sha256_of "$bin")" = "$sum" ]; then
    :
  else
    mkdir -p "$cache"
    tmp="$bin.tmp.$$"
    trap 'rm -f "$tmp"' EXIT
    url=` + urlExpr + `
    echo "tunn.sh: fetching tunn client ($platform)" >&2
    fetch_ok=0
    if command -v curl >/dev/null 2>&1; then
      if curl -fsSL "$url" -o "$tmp" 2>/dev/null; then fetch_ok=1; fi
    elif command -v wget >/dev/null 2>&1; then
      if wget -qO "$tmp" "$url" 2>/dev/null; then fetch_ok=1; fi
    else
      echo "tunn.sh: neither curl nor wget is installed" >&2
    fi
    if [ "$fetch_ok" = 1 ]; then
      got=$(sha256_of "$tmp")
      if [ -z "$got" ] || [ "$got" = "$sum" ]; then
        chmod 755 "$tmp"; mv -f "$tmp" "$bin"
      else
        echo "tunn.sh: checksum mismatch for tunn client; keeping the relay path" >&2
      fi
    else
      echo "tunn.sh: could not fetch the tunn client; the ssh config falls back to the relay" >&2
    fi
    trap - EXIT
    rm -f "$tmp"
  fi
` + unixCleanupOld + clientLink + `fi
`
}

// clientInstallScriptHTTPPS1 builds the Windows PowerShell (5.1 and 7+) HTTPS
// fetch preamble for `GET /install.ps1` (and `ssh tunn.sh install --ps1` when
// dlBaseURL is configured): detects windows/amd64 or windows/arm64, downloads
// `<dlBaseURL>/tunn-windows-$arch.exe` (or `<reqBaseURL>/dl/windows/$arch`
// when dlBaseURL is empty) via Invoke-WebRequest -UseBasicParsing, verifies
// SHA-256, installs at $cache\tunn.exe (moving a locked binary aside to .old),
// and idempotently adds $cache to User PATH and session PATH.
func clientInstallScriptHTTPPS1(clients *clientSet, dlBaseURL, reqBaseURL string) string {
	var sums strings.Builder
	if clients != nil {
		for _, platform := range clients.platforms {
			if !strings.HasPrefix(platform, "windows/") {
				continue
			}
			sum := clients.byPlatform[platform].sum()
			if sum == "" {
				continue
			}
			fmt.Fprintf(&sums, "  %s = %s\n", psq(platform), psq(sum))
		}
	}
	dlBaseURL = strings.TrimRight(dlBaseURL, "/")
	reqBaseURL = strings.TrimRight(reqBaseURL, "/")
	urlExpr := psq(reqBaseURL) + ` + "/dl/windows/$arch"`
	if dlBaseURL != "" {
		urlExpr = psq(dlBaseURL) + ` + "/tunn-windows-$arch.exe"`
	}
	return `$rawArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$rawArchUpper = if ($rawArch) { $rawArch.ToUpperInvariant() } else { '' }
$arch = switch ($rawArchUpper) {
  'AMD64' { 'amd64' }
  'ARM64' { 'arm64' }
  default { '' }
}
$platform = if ($arch) { "windows/$arch" } else { '' }
$cache = if ($env:TUNN_CACHE) { $env:TUNN_CACHE } else { Join-Path $env:USERPROFILE '.cache\tunn.sh' }
$cache = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($cache)
$bin = Join-Path $cache 'tunn.exe'
function Get-TunnSha256([string]$Path) {
  $sha = [System.Security.Cryptography.SHA256]::Create()
  try {
    $s = [IO.File]::OpenRead($Path)
    try {
      return ([BitConverter]::ToString($sha.ComputeHash($s)) -replace '-', '').ToLowerInvariant()
    } finally {
      $s.Dispose()
    }
  } finally {
    $sha.Dispose()
  }
}
$sums = @{
` + sums.String() + `}
$sum = if ($platform -and $sums.ContainsKey($platform)) { $sums[$platform] } else { '' }
$sshSpec = if ($env:TUNN_SSH -and $env:TUNN_SSH.Trim()) { $env:TUNN_SSH.Trim() } else { 'ssh' }
$fallbackMsg = if (Test-Path -LiteralPath $bin) { 'keeping existing tunn.exe' } else { 'falling back to ProxyJump' }
if (-not $sum) {
  [Console]::Error.WriteLine("tunn.sh: no tunn client for $platform; $fallbackMsg")
} else {
  $need = $true
  if (Test-Path -LiteralPath $bin) {
    try {
      $cur = Get-TunnSha256 $bin
      if ($cur -eq $sum) { $need = $false }
    } catch {}
  }
  if ($need) {
    if (-not (Test-Path -LiteralPath $cache)) {
      New-Item -ItemType Directory -Path $cache -Force | Out-Null
    }
    $tmp = "$bin.tmp.$PID.exe"
    $url = ` + urlExpr + `
    [Console]::Error.WriteLine("tunn.sh: fetching tunn client ($platform)")
    try {
      try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
      } catch {}
      Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $tmp
      $got = Get-TunnSha256 $tmp
      if ($got -eq $sum) {
        try {
          Move-Item -LiteralPath $tmp -Destination $bin -Force
        } catch {
          $bak = "$bin.old"
          if (Test-Path -LiteralPath $bak) { Remove-Item -LiteralPath $bak -Force -ErrorAction SilentlyContinue }
          Move-Item -LiteralPath $bin -Destination $bak -Force
          try {
            Move-Item -LiteralPath $tmp -Destination $bin -Force
          } catch {
            try { Move-Item -LiteralPath $bak -Destination $bin -Force } catch {}
            throw
          }
          Remove-Item -LiteralPath $bak -Force -ErrorAction SilentlyContinue
        }
      } else {
        [Console]::Error.WriteLine("tunn.sh: checksum mismatch for tunn client; $fallbackMsg")
      }
    } catch {
      [Console]::Error.WriteLine("tunn.sh: could not fetch the tunn client ($($_.Exception.Message)); $fallbackMsg")
    } finally {
      if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
    }
  }
}
` + ps1PathSetup
}

// bootstrapScript is the POSIX sh printed by `ssh tunn.sh connect`. It
// detects the node's OS/arch, fetches the matching `tunn` client over ssh
// itself (no curl needed), verifies its checksum, and execs the client:
// `tunn connect` (onboard + install the autostart unit), or `tunn _daemon`
// (foreground loop) when the caller passed --foreground.
// The client lives at a single stable path, `$cache/tunn`, so an upgrade
// replaces it in place (see the install block for why).
//
// TUNN_SSH overrides the ssh command (default "ssh"), e.g.
// `ssh tunn.sh connect | TUNN_SSH='ssh -i ~/.ssh/node' sh`; TUNN_SHELL is
// the --shell default (the connect flag wins).
func bootstrapScript(pub Public, clients *clientSet, dlBaseURL string, opts connectOpts) string {
	fetch, ok := clientInstallScript(pub, clients, dlBaseURL, true, `"$bin"`)
	if !ok {
		return noClientScript
	}
	// The bootstrapper execs the foreground verb: `_daemon` when the caller asked
	// for --foreground (debug/CI), `connect` otherwise (onboard + install).
	verb := "connect"
	if opts.foreground {
		verb = "_daemon"
	}
	shell := ""
	if opts.shell != "" {
		shell = " --shell " + shq(opts.shell)
	}
	return `#!/bin/sh
# tunn.sh bootstrapper — pipe me to sh:  ` + pub.SSH() + ` connect | sh
set -eu
` + fetch + `TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache exec "$bin" ` + verb + ` --relay ` + shq(pub.Jump()) + shell + "\n"
}

// deniedScript tells an unauthorized machine how to get authorized.
func deniedScript(pub Public, key string) string {
	return `#!/bin/sh
cat >&2 <<'EOF'
tunn.sh: this machine's SSH key is not authorized as a node.
Authorize it from the room's TUI (a device key, ` + pub.SSH() + `, [1] nodes → a):

  ` + key + `

Or join with an invite code minted there ([1] nodes → i):

  ` + pub.SSH() + ` connect --code <code> | sh

EOF
exit 1
`
}

// inviteErrorScript tells a machine why its invite did not go through, and
// how to try again.
func inviteErrorScript(pub Public, reason string) string {
	return `#!/bin/sh
cat >&2 <<'EOF'
tunn.sh: ` + reason + `
Mint an invite code in the room's TUI (a device key, ` + pub.SSH() + `, [1] nodes → i), then run:

  ` + pub.SSH() + ` connect --code <code> | sh

EOF
exit 1
`
}

// alreadyNodeScript tells a machine that is already enrolled as a node why
// `connect --code` was refused without consuming the invite code.
func alreadyNodeScript(pub Public, roomID, nodeName string) string {
	nodeDesc := "a node"
	removeTarget := "this node"
	if nodeName != "" {
		nodeDesc = "node " + nodeName
		removeTarget = "node " + nodeName
	}
	return `#!/bin/sh
cat >&2 <<'EOF'
tunn.sh: this machine's SSH key is already enrolled as ` + nodeDesc + ` in room ` + roomID + `.
An SSH key can only belong to one room, so --code was not used.

To reinstall or reconnect it in room ` + roomID + `, run:

  ` + pub.SSH() + ` connect | sh

To move it to a different room, remove ` + removeTarget + ` (or close room ` + roomID + `) in room ` + roomID + `'s TUI first, then re-run the invite command.

EOF
exit 1
`
}
