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
			"tunn.sh/internal/web", "tunn.sh/internal/tui", "tunn.sh/internal/pair",
			"github.com/coder/websocket", "github.com/redis/go-redis"} {
			if d == bad || strings.HasPrefix(d, bad+"/") || (strings.HasSuffix(bad, "/") && strings.HasPrefix(d, bad)) {
				t.Errorf("cmd/tunn links %s", d)
			}
		}
	}
}

// The server must not link a Noise implementation: it relays web terminals
// but can't decrypt them, even by mistake.
func TestServerHasNoNoise(t *testing.T) {
	for _, d := range deps(t, "./cmd/tunn.sh") {
		if strings.HasPrefix(d, "github.com/flynn/noise") || d == "tunn.sh/internal/webnoise" || d == "tunn.sh/internal/webclient" {
			t.Errorf("cmd/tunn.sh links %s", d)
		}
	}
}

// webproto, proto, resume and diag are dependency-free (standard library only).
func TestProtoStdlibOnly(t *testing.T) {
	for _, pkg := range []string{"./internal/webproto", "./internal/proto", "./internal/resume", "./internal/diag"} {
		for _, d := range deps(t, pkg) {
			if strings.Contains(strings.Split(d, "/")[0], ".") && !strings.HasPrefix(d, "tunn.sh/internal/webproto") && !strings.HasPrefix(d, "tunn.sh/internal/proto") && !strings.HasPrefix(d, "tunn.sh/internal/resume") && !strings.HasPrefix(d, "tunn.sh/internal/diag") {
				t.Errorf("%s links %s", pkg, d)
			}
		}
	}
}
