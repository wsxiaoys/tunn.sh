package tunn_test

import (
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

var (
	hostDepsOnce sync.Once
	hostDepsMap  map[string][]string
	hostDepsErr  error
)

// deps lists the packages a command links on the host platform, cached from a
// single `go list` across `./...`.
func deps(t *testing.T, pkg string) []string {
	t.Helper()
	hostDepsOnce.Do(func() {
		out, err := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Deps " "}}`, "./...").Output()
		if err != nil {
			hostDepsErr = err
			return
		}
		hostDepsMap = make(map[string][]string)
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			hostDepsMap[fields[0]] = fields
		}
	})
	if hostDepsErr != nil {
		t.Fatal(hostDepsErr)
	}
	importPath := "tunn.sh/" + strings.TrimPrefix(pkg, "./")
	if pkg == "." {
		importPath = "tunn.sh"
	}
	got, ok := hostDepsMap[importPath]
	if !ok {
		t.Fatalf("package %q (%q) not found in go list ./...", pkg, importPath)
	}
	return got
}

// depsWithEnv lists the packages a target links under extra environment variables.
func depsWithEnv(t *testing.T, pkg string, extraEnv ...string) []string {
	t.Helper()
	cmd := exec.Command("go", "list", "-deps", pkg)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

func matchesBadDep(dep, bad string) bool {
	return dep == bad || strings.HasPrefix(dep, bad+"/") || (strings.HasSuffix(bad, "/") && strings.HasPrefix(dep, bad))
}

// The node client stays small and static: no server-side state. It does link
// the Charm stack for the install picker (`tunn connect`), and coder/websocket
// for the rex provider's local control/data streams to the rex server.
func TestClientDeps(t *testing.T) {
	t.Parallel()
	bad := []string{
		"tunn.sh/internal/mesh",
		"tunn.sh/internal/store",
		"tunn.sh/internal/server",
		"tunn.sh/internal/edgehttp",
		"tunn.sh/internal/interedge",
		"tunn.sh/internal/metrics",
		"tunn.sh/internal/tui",
		"tunn.sh/internal/pair",
		"tunn.sh/internal/push",
		"github.com/redis/go-redis",
		"github.com/prometheus/client_golang",
	}
	for _, d := range deps(t, "./cmd/tunn") {
		for _, b := range bad {
			if matchesBadDep(d, b) {
				t.Errorf("cmd/tunn links %s", d)
			}
		}
	}
}

// internal/node and internal/muxer must stay free of the TUI/Charm stack (the
// interactive install picker lives in cmd/tunn).
func TestNodeDeps(t *testing.T) {
	t.Parallel()
	bad := []string{
		"charm.land/",
		"github.com/charmbracelet/",
	}
	for _, pkg := range []string{"./internal/node", "./internal/muxer"} {
		for _, d := range deps(t, pkg) {
			for _, b := range bad {
				if matchesBadDep(d, b) {
					t.Errorf("%s links %s", pkg, d)
				}
			}
		}
	}
}

// The embedded mobile/desktop library stays lean: no server-side state, no
// node daemon/muxers, no self-updater/skill installer, no CLI os/exec stack,
// no TUI/Charm stack, and no Redis or WebSocket clients.
func TestLibtunnDeps(t *testing.T) {
	t.Parallel()
	bad := []string{
		"os/exec",
		"tunn.sh/internal/device/cli",
		"tunn.sh/internal/mesh",
		"tunn.sh/internal/store",
		"tunn.sh/internal/server",
		"tunn.sh/internal/edgehttp",
		"tunn.sh/internal/interedge",
		"tunn.sh/internal/metrics",
		"tunn.sh/internal/tui",
		"tunn.sh/internal/pair",
		"tunn.sh/internal/push",
		"tunn.sh/internal/node",
		"tunn.sh/internal/muxer",
		"tunn.sh/internal/selfupdate",
		"tunn.sh/internal/skill",
		"tunn.sh/internal/clientsync",
		"github.com/redis/go-redis",
		"github.com/prometheus/client_golang",
		"charm.land/",
		"github.com/charmbracelet/",
		"github.com/coder/websocket",
	}
	for _, d := range deps(t, "./cmd/libtunn") {
		for _, b := range bad {
			if matchesBadDep(d, b) {
				t.Errorf("cmd/libtunn links %s", d)
			}
		}
	}
}

// internal/x/link/dial is linked into the embedded mobile/desktop library and must not
// pull in CLI-only subprocesses (os/exec, device/cli), diagnostic protocol code
// (internal/diag), self-update, skill installation, or background client sync.
func TestDialDeps(t *testing.T) {
	t.Parallel()
	bad := []string{
		"os/exec",
		"golang.org/x/crypto/ssh",
		"tunn.sh/internal/diag",
		"tunn.sh/internal/device/cli",
		"tunn.sh/internal/selfupdate",
		"tunn.sh/internal/skill",
		"tunn.sh/internal/clientsync",
		"tunn.sh/internal/ssh443",
		"tunn.sh/internal/prefs",
		"tunn.sh/internal/httprewrite",
		"tunn.sh/internal/naming",
	}
	for _, d := range deps(t, "./internal/x/link/dial") {
		for _, b := range bad {
			if matchesBadDep(d, b) {
				t.Errorf("internal/x/link/dial links %s", d)
			}
		}
	}
}

// buildinfo, relayproto, resume, diag, usersvc, naming, env, skill, and
// redisretry are dependency-free (standard library only). netmon is stdlib-only
// except for the one OS-specific job it does (see modAllowed below), and
// additionally uses netiface (stdlib-only on Unix, golang.org/x/sys/windows on
// Windows for IP Helper route lookup). proto is stdlib-only except for the
// sealed room-agent snapshot (see modAllowed below).
func TestProtoStdlibOnly(t *testing.T) {
	t.Parallel()
	pkgs := []string{
		"./internal/buildinfo",
		"./internal/proto",
		"./internal/relayproto",
		"./internal/x/link/resume",
		"./internal/diag",
		"./internal/netmon",
		"./internal/usersvc",
		"./internal/naming",
		"./internal/env",
		"./internal/skill",
		"./internal/redisretry",
	}
	allowed := []string{
		"tunn.sh/internal/buildinfo",
		"tunn.sh/internal/proto",
		"tunn.sh/internal/relayproto",
		"tunn.sh/internal/x/link/resume",
		"tunn.sh/internal/diag",
		"tunn.sh/internal/netmon",
		"tunn.sh/internal/x/netiface",
		"tunn.sh/internal/usersvc",
		"tunn.sh/internal/naming",
		"tunn.sh/internal/env",
		"tunn.sh/internal/skill",
		"tunn.sh/internal/redisretry",
	}
	// netmon is the one package in this set whose job is OS-specific: it waits
	// on a route socket (AF_NETLINK on Linux, PF_ROUTE on Darwin), which the
	// standard library does not wrap — syscall has neither poll nor kqueue on
	// Darwin — so it links golang.org/x/sys/unix. Windows needs the same
	// treatment for the same reason (iphlpapi's NotifyIpInterfaceChange /
	// NotifyRouteChange2 callbacks, exposed by golang.org/x/sys/windows), hence
	// the module-wide allowance. Both are pure Go and already in cmd/tunn's and
	// cmd/libtunn's closure through internal/netwin and internal/node, so no
	// target grows a dependency it did not already have.
	// proto is stdlib-only except for the sealed room-agent snapshot: sealing
	// and unsealing a RoomAgentsBlob is NaCl box + secretbox, which the
	// standard library does not provide — syscall/crypto have no curve25519 or
	// XSalsa20-Poly1305 — so it links golang.org/x/crypto (blake2b,
	// curve25519, nacl/box, nacl/secretbox) and, transitively through
	// curve25519, golang.org/x/sys/cpu. Both modules are already in cmd/tunn's
	// and cmd/libtunn's closure, so no target grows a dependency it did not
	// already have. The rest of the package's dependencies stay enforced.
	modAllowed := map[string][]string{
		"./internal/netmon": {"golang.org/x/sys"},
		"./internal/proto":  {"golang.org/x/crypto", "golang.org/x/sys"},
	}
	for _, pkg := range pkgs {
		for _, d := range deps(t, pkg) {
			if !strings.Contains(strings.Split(d, "/")[0], ".") {
				continue // standard library
			}
			if hasAnyPrefix(d, allowed) || hasAnyPrefix(d, modAllowed[pkg]) {
				continue
			}
			t.Errorf("%s links %s", pkg, d)
		}
	}
}

// Server-side subsystems keep clean layering: lower layers (store, pair,
// interedge, push, mesh) do not pull in higher server/presentation layers or
// client-side packages (node, muxer, dial), and edgehttp/tui stay decoupled
// from server and from each other.
func TestServerBoundaryDeps(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pkg string
		bad []string
	}{
		{
			pkg: "./internal/store",
			bad: []string{
				"tunn.sh/internal/server",
				"tunn.sh/internal/mesh",
				"tunn.sh/internal/edgehttp",
				"tunn.sh/internal/interedge",
				"tunn.sh/internal/tui",
				"tunn.sh/internal/pair",
				"tunn.sh/internal/push",
				"tunn.sh/internal/metrics",
				"tunn.sh/internal/node",
				"tunn.sh/internal/muxer",
				"tunn.sh/internal/x/link/dial",
				"tunn.sh/web/site",
				"github.com/prometheus/client_golang",
				"github.com/coder/websocket",
				"charm.land/",
				"github.com/charmbracelet/",
			},
		},
		{
			pkg: "./internal/pair",
			bad: []string{
				"tunn.sh/internal/server",
				"tunn.sh/internal/mesh",
				"tunn.sh/internal/edgehttp",
				"tunn.sh/internal/interedge",
				"tunn.sh/internal/tui",
				"tunn.sh/internal/push",
				"tunn.sh/internal/metrics",
				"tunn.sh/internal/node",
				"tunn.sh/internal/muxer",
				"tunn.sh/internal/x/link/dial",
				"tunn.sh/web/site",
				"github.com/prometheus/client_golang",
				"github.com/coder/websocket",
				"charm.land/",
				"github.com/charmbracelet/",
			},
		},
		{
			pkg: "./internal/interedge",
			bad: []string{
				"tunn.sh/internal/server",
				"tunn.sh/internal/mesh",
				"tunn.sh/internal/store",
				"tunn.sh/internal/edgehttp",
				"tunn.sh/internal/tui",
				"tunn.sh/internal/push",
				"tunn.sh/internal/node",
				"tunn.sh/internal/muxer",
				"tunn.sh/internal/x/link/dial",
				"github.com/redis/go-redis",
			},
		},
		{
			pkg: "./internal/push",
			bad: []string{
				"tunn.sh/internal/mesh",
				"tunn.sh/internal/server",
				"tunn.sh/internal/edgehttp",
				"tunn.sh/internal/interedge",
				"tunn.sh/internal/tui",
				"tunn.sh/internal/node",
				"tunn.sh/internal/muxer",
				"tunn.sh/internal/x/link/dial",
			},
		},
		{
			pkg: "./internal/mesh",
			bad: []string{
				"tunn.sh/internal/server",
				"tunn.sh/internal/edgehttp",
				"tunn.sh/internal/tui",
				"tunn.sh/internal/node",
				"tunn.sh/internal/muxer",
				"tunn.sh/internal/x/link/dial",
			},
		},
		{
			pkg: "./internal/edgehttp",
			bad: []string{
				"os/exec",
				"tunn.sh/internal/server",
				"tunn.sh/internal/tui",
				"tunn.sh/internal/node",
				"tunn.sh/internal/muxer",
				"tunn.sh/internal/x/link/dial",
				"tunn.sh/internal/device/cli",
				"tunn.sh/internal/selfupdate",
				"tunn.sh/internal/skill",
				"tunn.sh/internal/clientsync",
				"charm.land/",
				"github.com/charmbracelet/",
			},
		},
		{
			pkg: "./internal/tui",
			bad: []string{
				"tunn.sh/internal/server",
				"tunn.sh/internal/edgehttp",
				"tunn.sh/internal/node",
				"tunn.sh/internal/muxer",
				"tunn.sh/internal/x/link/dial",
				"tunn.sh/internal/device/cli",
				"tunn.sh/internal/selfupdate",
				"tunn.sh/internal/skill",
				"tunn.sh/internal/clientsync",
				"tunn.sh/web/site",
				"github.com/coder/websocket",
			},
		},
	}
	for _, tc := range cases {
		for _, d := range deps(t, tc.pkg) {
			for _, b := range tc.bad {
				if matchesBadDep(d, b) {
					t.Errorf("%s links %s", tc.pkg, d)
				}
			}
		}
	}
}

// The Windows device-only build of cmd/tunn stays lean: no node daemon/muxers,
// no server-side state, no Redis, no TUI/Charm stack, and no stdlib testing.
func TestWindowsClientDeps(t *testing.T) {
	t.Parallel()
	bad := []string{
		"tunn.sh/internal/node",
		"tunn.sh/internal/muxer",
		"tunn.sh/internal/mesh",
		"tunn.sh/internal/store",
		"tunn.sh/internal/server",
		"tunn.sh/internal/edgehttp",
		"tunn.sh/internal/interedge",
		"tunn.sh/internal/metrics",
		"tunn.sh/internal/tui",
		"tunn.sh/internal/pair",
		"tunn.sh/internal/push",
		"github.com/redis/go-redis",
		"github.com/prometheus/client_golang",
		"charm.land/",
		"github.com/charmbracelet/",
		"testing",
	}
	for _, d := range depsWithEnv(t, "./cmd/tunn", "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0") {
		for _, b := range bad {
			if matchesBadDep(d, b) {
				t.Errorf("cmd/tunn (windows/amd64) links %s", d)
			}
		}
	}
}

// Production entrypoints must not link the standard-library testing package
// (which registers global -test.* flags on flag.CommandLine and bloats binaries).
func TestNoTestingDeps(t *testing.T) {
	t.Parallel()
	targets := []string{
		"./cmd/tunn",
		"./cmd/tunn.sh",
		"./cmd/libtunn",
	}
	for _, pkg := range targets {
		for _, d := range deps(t, pkg) {
			if matchesBadDep(d, "testing") {
				t.Errorf("%s links %s", pkg, d)
			}
		}
	}
}

// TestXBoundaryDeps guards the internal/x foundation zone: no package under
// tunn.sh/internal/x/... may import a tunn.sh/internal/... package outside
// tunn.sh/internal/x/..., except for a temporary allowlist that card 4a will
// remove once those dependencies are decoupled.
func TestXBoundaryDeps(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "./internal/x/...").Output()
	if err != nil {
		t.Fatal(err)
	}
	pkgs := strings.Fields(string(out))
	if len(pkgs) == 0 {
		t.Fatal("go list ./internal/x/... returned no packages")
	}
	// Temporary allowlist: removed by card 4a once internal/x is decoupled from
	// these packages.
	tempAllowed := []string{
		"tunn.sh/internal/proto",
		"tunn.sh/internal/env",
		"tunn.sh/internal/flock",
		"tunn.sh/internal/netmon",
		"tunn.sh/internal/netwin",
	}
	for _, pkg := range pkgs {
		relPkg := "./" + strings.TrimPrefix(pkg, "tunn.sh/")
		for _, d := range deps(t, relPkg) {
			if !strings.HasPrefix(d, "tunn.sh/internal/") {
				continue
			}
			if d == "tunn.sh/internal/x" || strings.HasPrefix(d, "tunn.sh/internal/x/") {
				continue
			}
			if hasAnyPrefix(d, tempAllowed) {
				continue
			}
			t.Errorf("%s links %s (outside tunn.sh/internal/x/)", pkg, d)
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
