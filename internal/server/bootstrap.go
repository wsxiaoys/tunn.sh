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

	"tunn.sh/internal/updatesig"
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

// client is one `tunn` binary served to nodes.
type client struct {
	path     string
	platform string             // "darwin/arm64"
	sig      *updatesig.SigFile // optional <binary>.sig sidecar; nil when unsigned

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

func (cs *clientSet) add(platform, path string, sig *updatesig.SigFile) {
	if cs.byPlatform == nil {
		cs.byPlatform = map[string]*client{}
	}
	if _, ok := cs.byPlatform[platform]; !ok {
		cs.platforms = append(cs.platforms, platform)
		sort.Strings(cs.platforms)
	}
	cs.byPlatform[platform] = &client{path: path, platform: platform, sig: sig}
}

func (cs *clientSet) get(platform string) (*client, bool) {
	c, ok := cs.byPlatform[platform]
	return c, ok
}

// version is the monotonic release version of the client's signed sidecar, or
// 0 when the binary is unsigned.
func (c *client) version() uint64 {
	if c.sig == nil {
		return 0
	}
	return c.sig.Version
}

// signature is the base64 Ed25519 signature of the client's sidecar, or "" when
// the binary is unsigned.
func (c *client) signature() string {
	if c.sig == nil {
		return ""
	}
	return c.sig.Sig
}

func (cs *clientSet) empty() bool { return len(cs.byPlatform) == 0 }

func (cs *clientSet) list() string { return strings.Join(cs.platforms, ", ") }

// parseClientName recognizes the release artifact names tunn-<os>-<arch>.
func parseClientName(name string) (platform string, ok bool) {
	return updatesig.PlatformForBinary(name)
}

// loadClientSet builds the set from a directory of tunn-<os>-<arch> files,
// or from a single client binary for the server's own platform. An optional
// <binary>.sig sidecar next to a binary (its offline Ed25519 signature) is
// parsed and attached; a malformed sidecar is a startup error rather than a
// silently unsigned build.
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
			path := filepath.Join(clientsDir, e.Name())
			sig, err := loadSidecar(path)
			if err != nil {
				return nil, err
			}
			cs.add(platform, path, sig)
		}
		if cs.empty() {
			return nil, fmt.Errorf("clients: no tunn-<os>-<arch> binaries in %s", clientsDir)
		}
		return cs, nil
	}
	if clientPath != "" {
		sig, err := loadSidecar(clientPath)
		if err != nil {
			return nil, err
		}
		cs.add(runtime.GOOS+"/"+runtime.GOARCH, clientPath, sig)
	}
	return cs, nil
}

// loadSidecar parses the optional <path>.sig file. It returns (nil, nil) when
// the sidecar is absent (an unsigned build, e.g. a dev/local run), and an error
// when it exists but cannot be parsed.
func loadSidecar(path string) (*updatesig.SigFile, error) {
	b, err := os.ReadFile(path + ".sig")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("clients: %s: %w", path+".sig", err)
	}
	sig, err := updatesig.Parse(b)
	if err != nil {
		return nil, fmt.Errorf("clients: %s: %w", path+".sig", err)
	}
	return &sig, nil
}

// sum returns the sha256 of the client binary, or "" if unavailable.
func (c *client) sum() string {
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

const noClientScript = "#!/bin/sh\necho 'tunn.sh: this server has no tunn client binary to hand out' >&2\nexit 1\n"

// clientLink is the POSIX sh fragment that puts the client on PATH by linking
// $HOME/.local/bin/tunn -> $cache/tunn. Both served installers use it
// (`ssh tunn.sh connect | sh` and `ssh tunn.sh ssh-config | sh`); `bin` (the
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

// bootstrapScript is the POSIX sh printed by `ssh tunn.sh connect`. It
// detects the node's OS/arch, fetches the matching `tunn` client over ssh
// itself (no curl needed), verifies its checksum, and execs the client:
// `tunn connect` (onboard + install the autostart unit), or `tunn daemon`
// (foreground loop) when the caller passed --foreground.
// The client lives at a single stable path, `$cache/tunn`, so an upgrade
// replaces it in place (see the install block for why).
//
// TUNN_SSH overrides the ssh command (default "ssh"), e.g.
// `ssh tunn.sh connect | TUNN_SSH='ssh -i ~/.ssh/node' sh`; TUNN_SHELL is
// the --shell default (the connect flag wins).
func bootstrapScript(pub Public, clients *clientSet, opts connectOpts) string {
	if clients == nil || clients.empty() {
		return noClientScript
	}
	var cases strings.Builder
	var available []string
	for _, platform := range clients.platforms {
		sum := clients.byPlatform[platform].sum()
		if sum == "" {
			continue
		}
		available = append(available, platform)
		fmt.Fprintf(&cases, "  %s) sum=%s ;;\n", shq(platform), sum)
	}
	if cases.Len() == 0 {
		return noClientScript
	}
	server := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		server = net.JoinHostPort(pub.Host, pub.Port)
	}
	sshArgs := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + pub.Port + " " + pub.Host
	}
	// The bootstrapper execs the foreground verb: `daemon` when the caller asked
	// for --foreground (debug/CI), `connect` otherwise (onboard + install).
	verb := "connect"
	if opts.foreground {
		verb = "daemon"
	}
	shell := ""
	if opts.shell != "" {
		shell = " --shell " + shq(opts.shell)
	}

	return `#!/bin/sh
# tunn.sh bootstrapper — pipe me to sh:  ` + pub.SSH() + ` connect | sh
set -eu
ssh_cmd=${TUNN_SSH:-ssh}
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
  echo "tunn.sh: fetching tunn client ($platform)" >&2
  $ssh_cmd ` + sshArgs + ` download "$platform" </dev/null > "$tmp"
  got=$(sha256_of "$tmp")
  if [ -n "$got" ] && [ "$got" != "$sum" ]; then
    echo "tunn.sh: checksum mismatch for tunn client" >&2; exit 1
  fi
  chmod 755 "$tmp"
  mv -f "$tmp" "$bin"
  trap - EXIT
fi
# Drop the versioned tunn-<sha256> copies older tunn.sh left behind; each was
# a separate app to macOS, so they piled up in the privacy list.
for old in "$cache"/tunn-*; do
  [ -f "$old" ] || continue
  name=${old##*/}
  suffix=${name#tunn-}
  if [ ${#suffix} -eq 64 ]; then rm -f "$old"; fi
done
` + clientLink + `# Warm the persistent signal stream (best effort, non-blocking) so the first
# caller resolve/punch is fast; a failure here is ignored.
if [ -x "$bin" ]; then "$bin" _signal --relay ` + shq(pub.Host) + ` --warm >/dev/null 2>&1 || true; fi
TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache exec "$bin" ` + verb + ` --relay ` + shq(server) + shell + `
`
}

// deniedScript tells an unauthorized machine how to get authorized.
func deniedScript(pub Public, key string) string {
	return `#!/bin/sh
cat >&2 <<'EOF'
tunn.sh: this machine's SSH key is not authorized as a node.
Ask a room admin to authorize it in "` + pub.SSH() + `" ([1] nodes → a):

  ` + key + `

Or join with an invite code the admin minted there ([1] nodes → i):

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
Ask a room admin to mint an invite code in "` + pub.SSH() + `" ([1] nodes → i), then run:

  ` + pub.SSH() + ` connect --code <code> | sh

EOF
exit 1
`
}
