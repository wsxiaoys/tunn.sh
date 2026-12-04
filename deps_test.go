package tunn_test

import (
	"os/exec"
	"strings"
	"testing"
)

// deps lists the packages a command links.
func deps(t *testing.T, pkg string) []string {
	t.Helper()
	out, err := exec.Command("go", "list", "-deps", pkg).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

// The node client stays small and static: no server-side state. It does link
// the Charm stack for the install picker (`tunn connect`).
func TestClientDeps(t *testing.T) {
	for _, d := range deps(t, "./cmd/tunn") {
		for _, bad := range []string{"tunn.sh/internal/mesh", "tunn.sh/internal/store", "tunn.sh/internal/server",
			"tunn.sh/internal/web", "tunn.sh/internal/tui", "tunn.sh/internal/pair", "tunn.sh/internal/apns",
			"github.com/coder/websocket", "github.com/redis/go-redis"} {
			if d == bad || strings.HasPrefix(d, bad+"/") || (strings.HasSuffix(bad, "/") && strings.HasPrefix(d, bad)) {
				t.Errorf("cmd/tunn links %s", d)
			}
		}
	}
}

// The server must not link a Noise implementation or the push sealed-box
// codec: it relays web terminals and offline pushes but can't decrypt either,
// even by mistake.
func TestServerHasNoNoise(t *testing.T) {
	for _, d := range deps(t, "./cmd/tunn.sh") {
		if strings.HasPrefix(d, "github.com/flynn/noise") ||
			d == "tunn.sh/internal/webnoise" ||
			d == "tunn.sh/internal/webclient" ||
			d == "tunn.sh/internal/pushbox" ||
			d == "golang.org/x/crypto/nacl/box" {
			t.Errorf("cmd/tunn.sh links %s", d)
		}
	}
}

// webproto, proto, resume, diag, netmon and usersvc are dependency-free
// (standard library only); netmon additionally uses netiface, itself
// stdlib-only.
func TestProtoStdlibOnly(t *testing.T) {
	pkgs := []string{"./internal/webproto", "./internal/proto", "./internal/resume", "./internal/diag", "./internal/netmon", "./internal/usersvc"}
	allowed := []string{
		"tunn.sh/internal/webproto", "tunn.sh/internal/proto", "tunn.sh/internal/resume",
		"tunn.sh/internal/diag", "tunn.sh/internal/netmon", "tunn.sh/internal/netiface",
		"tunn.sh/internal/usersvc",
	}
	for _, pkg := range pkgs {
		for _, d := range deps(t, pkg) {
			if !strings.Contains(strings.Split(d, "/")[0], ".") {
				continue // standard library
			}
			if hasAnyPrefix(d, allowed) {
				continue
			}
			t.Errorf("%s links %s", pkg, d)
		}
	}
}

// hasAnyPrefix reports whether s equals one of prefixes or lives under it.
func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if s == p || strings.HasPrefix(s, p+"/") {
			return true
		}
	}
	return false
}
