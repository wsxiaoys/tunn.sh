package server

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"os"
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

// ── client binary ──────────────────────────────────────────────────────────

// client serves the `tunn` binary to nodes. For now it is a single binary
// built alongside the server, so only nodes with the server's OS/arch can
// connect; multi-platform builds will come from CI.
type client struct {
	path     string
	platform string // "darwin/arm64"

	mu   sync.Mutex
	size int64
	mod  time.Time
	hash string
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

// bootstrapScript is the POSIX sh printed by `ssh tunn.sh connect`. It
// caches the `tunn` client binary (fetched over ssh itself: no curl needed)
// under ~/.cache/tunn.sh/ and execs `tunn connect`.
//
// TUNN_SSH overrides the ssh command (default "ssh"), e.g.
// `ssh tunn.sh connect | TUNN_SSH='ssh -i ~/.ssh/node' sh`.
func bootstrapScript(pub Public, c *client, daemon bool) string {
	sum := c.sum()
	if sum == "" {
		return "#!/bin/sh\necho 'tunn.sh: this server has no tunn client binary to hand out' >&2\nexit 1\n"
	}
	server := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		server = net.JoinHostPort(pub.Host, pub.Port)
	}
	sshArgs := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + pub.Port + " " + pub.Host
	}
	extra := ""
	if daemon {
		extra = " --daemon"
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
if [ "$os/$arch" != ` + shq(c.platform) + ` ]; then
  echo "tunn.sh: no tunn client for $os/$arch yet (this server has ` + c.platform + ` only)" >&2; exit 1
fi
sum=` + sum + `
bin="$cache/tunn-$sum"
if [ ! -x "$bin" ]; then
  mkdir -p "$cache"
  tmp="$bin.tmp.$$"
  trap 'rm -f "$tmp"' EXIT
  echo "tunn.sh: fetching tunn client ($os/$arch)" >&2
  $ssh_cmd ` + sshArgs + ` download </dev/null > "$tmp"
  got=
  if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum "$tmp" | cut -d' ' -f1)
  elif command -v shasum >/dev/null 2>&1; then got=$(shasum -a 256 "$tmp" | cut -d' ' -f1); fi
  if [ -n "$got" ] && [ "$got" != "$sum" ]; then
    echo "tunn.sh: checksum mismatch for tunn client" >&2; exit 1
  fi
  chmod 755 "$tmp"
  mv "$tmp" "$bin"
  trap - EXIT
fi
ln -sf "tunn-$sum" "$cache/tunn"
TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache exec "$bin" connect --server ` + shq(server) + extra + `
`
}

// deniedScript tells an unauthorized machine how to get authorized.
func deniedScript(pub Public, key string) string {
	return `#!/bin/sh
cat >&2 <<'EOF'
tunn.sh: this machine's SSH key is not authorized as an agent or box.
Ask a room admin to authorize it in "` + pub.SSH() + `" ([1] machines → a):

  ` + key + `

EOF
exit 1
`
}
