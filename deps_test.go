package tunn_test

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
		"tunn.sh/internal/expose",
		"tunn.sh/internal/push",
		"github.com/redis/go-redis",
		"github.com/prometheus/client_golang",
		"gvisor.dev/gvisor",
		"golang.zx2c4.com/wireguard",
		"tunn.sh/internal/tun",
		"tunn.sh/internal/muxer",
		"tunn.sh/cmd/tunn-app",
	}
	for _, d := range deps(t, "./cmd/tunn") {
		for _, b := range bad {
			if matchesBadDep(d, b) {
				t.Errorf("cmd/tunn links %s", d)
			}
		}
	}
}

// cmd/tunn and cmd/tunn.sh must never link the mobile TUN stack (gVisor /
// wireguard-go), and internal/tun must stay free of os/exec and CLI/server
// layers so cmd/libtunn can import it cleanly. internal/tun may link
// internal/httprewrite for Rewrite Host over the system VPN (TUN): it is a
// stdlib-only shared header-rewrite leaf (naming + stdlib), already linked by
// libtunn through internal/tnet, and its leaf-dependency property is guarded
// by TestProtoStdlibOnly.
func TestTunDeps(t *testing.T) {
	t.Parallel()
	noTun := []string{
		"gvisor.dev/gvisor",
		"golang.zx2c4.com/wireguard",
		"tunn.sh/internal/tun",
	}
	for _, pkg := range []string{"./cmd/tunn", "./cmd/tunn.sh"} {
		for _, d := range deps(t, pkg) {
			for _, b := range noTun {
				if matchesBadDep(d, b) {
					t.Errorf("%s links %s", pkg, d)
				}
			}
		}
	}

	tunBad := []string{
		"os/exec",
		"tunn.sh/internal/server",
		"tunn.sh/internal/device/cli",
		"charm.land/",
		"github.com/charmbracelet/",
	}
	for _, d := range deps(t, "./internal/tun") {
		for _, b := range tunBad {
			if matchesBadDep(d, b) {
				t.Errorf("internal/tun links %s", d)
			}
		}
	}
}

// internal/node must stay free of the TUI/Charm stack and free of all muxer
// and cmd/tunn-app extension packages.
func TestNodeDeps(t *testing.T) {
	t.Parallel()
	bad := []string{
		"charm.land/",
		"github.com/charmbracelet/",
		"tunn.sh/internal/muxer",
		"tunn.sh/cmd/tunn-app",
	}
	for _, d := range deps(t, "./internal/node") {
		for _, b := range bad {
			if matchesBadDep(d, b) {
				t.Errorf("./internal/node links %s", d)
			}
		}
		if strings.Contains(d, "muxer") {
			t.Errorf("./internal/node links muxer package %s", d)
		}
	}
}

// tunStackDeps are the mobile TUN stack packages that CLI binaries and
// embeddable non-TUN facades (internal/tnet) must never link.
var tunStackDeps = []string{
	"gvisor.dev/gvisor",
	"golang.zx2c4.com/wireguard",
	"tunn.sh/internal/tun",
}

// embedClientBadDeps are the host/CLI/server packages that embedded
// mobile/desktop client layers (cmd/libtunn and internal/tnet) must never link.
var embedClientBadDeps = []string{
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
	"tunn.sh/internal/expose",
	"tunn.sh/internal/push",
	"tunn.sh/internal/node",
	"tunn.sh/internal/muxer",
	"tunn.sh/internal/selfupdate",
	"tunn.sh/internal/skill",
	"tunn.sh/internal/clientsync",
	"tunn.sh/internal/webproxy",
	"tunn.sh/internal/sshconfig",
	"tunn.sh/internal/knownhosts",
	"tunn.sh/internal/winconsole",
	"tunn.sh/internal/winjob",
	"github.com/redis/go-redis",
	"github.com/prometheus/client_golang",
	"charm.land/",
	"github.com/charmbracelet/",
}

// The embedded mobile/desktop library stays lean: no server-side state, no
// node daemon/muxers, no self-updater/skill installer, no CLI os/exec stack,
// no TUI/Charm stack, and no Redis. (github.com/coder/websocket is linked
// through internal/tnet for Phase 2 /v1/pair WebSocket pairing.)
func TestLibtunnDeps(t *testing.T) {
	t.Parallel()
	for _, d := range deps(t, "./cmd/libtunn") {
		for _, b := range embedClientBadDeps {
			if matchesBadDep(d, b) {
				t.Errorf("cmd/libtunn links %s", d)
			}
		}
	}
}

// internal/tnet is the embeddable client facade: it shares libtunn's lean
// boundary (including github.com/coder/websocket for Phase 2 /v1/pair
// WebSocket pairing) and additionally must never link the mobile TUN stack
// (gVisor / wireguard-go / internal/tun).
func TestTnetDeps(t *testing.T) {
	t.Parallel()
	bad := slices.Concat(embedClientBadDeps, tunStackDeps)
	for _, d := range deps(t, "./internal/tnet") {
		for _, b := range bad {
			if matchesBadDep(d, b) {
				t.Errorf("internal/tnet links %s", d)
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

// buildinfo, relayproto, resume, diag, usersvc, naming, httprewrite, env, skill,
// redisretry, atomicfile, and netwin are dependency-free (standard library only;
// httprewrite may also use naming). netmon, flock, sysproxy, and winconsole are
// stdlib-only except for OS-specific golang.org/x/sys syscalls (see modAllowed
// below); netmon additionally uses netiface (stdlib-only on Unix,
// golang.org/x/sys/windows on Windows for IP Helper route lookup). proto is
// stdlib-only except for the sealed room-agent snapshot (see modAllowed below).
func TestProtoStdlibOnly(t *testing.T) {
	t.Parallel()
	pkgs := []string{
		"./internal/buildinfo",
		"./internal/proto",
		"./internal/relayproto",
		"./internal/x/link",
		"./internal/x/link/internal/resume",
		"./internal/diag",
		"./internal/netmon",
		"./internal/usersvc",
		"./internal/naming",
		"./internal/httprewrite",
		"./internal/proxyutil",
		"./internal/env",
		"./internal/skill",
		"./internal/redisretry",
		"./internal/atomicfile",
		"./internal/flock",
		"./internal/netwin",
		"./internal/sysproxy",
		"./internal/winconsole",
		"./internal/winjob",
	}
	allowed := []string{
		"tunn.sh/internal/buildinfo",
		"tunn.sh/internal/proto",
		"tunn.sh/internal/relayproto",
		"tunn.sh/internal/x/link",
		"tunn.sh/internal/x/link/internal/resume",
		"tunn.sh/internal/diag",
		"tunn.sh/internal/netmon",
		"tunn.sh/internal/x/netiface",
		"tunn.sh/internal/usersvc",
		"tunn.sh/internal/naming",
		"tunn.sh/internal/httprewrite",
		"tunn.sh/internal/proxyutil",
		"tunn.sh/internal/env",
		"tunn.sh/internal/skill",
		"tunn.sh/internal/redisretry",
		"tunn.sh/internal/atomicfile",
		"tunn.sh/internal/flock",
		"tunn.sh/internal/netwin",
		"tunn.sh/internal/sysproxy",
		"tunn.sh/internal/winconsole",
		"tunn.sh/internal/winjob",
	}
	// netmon is the one package in this set whose job is OS-specific: it waits
	// on a route socket (AF_NETLINK on Linux, PF_ROUTE on Darwin), which the
	// standard library does not wrap — syscall has neither poll nor kqueue on
	// Darwin — so it links golang.org/x/sys/unix. Windows needs the same
	// treatment for the same reason (iphlpapi's NotifyIpInterfaceChange /
	// NotifyRouteChange2 callbacks, exposed by golang.org/x/sys/windows), hence
	// the module-wide allowance. flock, sysproxy, and winconsole are similarly
	// stdlib-only on Unix and use golang.org/x/sys/windows for Win32/registry
	// calls on Windows. All are pure Go and already in cmd/tunn's and cmd/libtunn's
	// closure, so no target grows a dependency it did not already have.
	// proto is stdlib-only except for the sealed room-agent snapshot: sealing
	// and unsealing a PresenceBlob is NaCl box + secretbox, which the
	// standard library does not provide — syscall/crypto have no curve25519 or
	// XSalsa20-Poly1305 — so it links golang.org/x/crypto (blake2b,
	// curve25519, nacl/box, nacl/secretbox) and, transitively through
	// curve25519, golang.org/x/sys/cpu. Both modules are already in cmd/tunn's
	// and cmd/libtunn's closure, so no target grows a dependency it did not
	// already have. The rest of the package's dependencies stay enforced.
	modAllowed := map[string][]string{
		"./internal/atomicfile": {"golang.org/x/sys"},
		"./internal/skill":      {"golang.org/x/sys"},
		"./internal/netmon":     {"golang.org/x/sys"},
		"./internal/proto":      {"golang.org/x/crypto", "golang.org/x/sys"},
		"./internal/flock":      {"golang.org/x/sys"},
		"./internal/sysproxy":   {"golang.org/x/sys"},
		"./internal/winconsole": {"golang.org/x/sys"},
		"./internal/winjob":     {"golang.org/x/sys"},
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
				"tunn.sh/internal/expose",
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
			pkg: "./internal/expose",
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
			pkg: "./internal/mesh",
			bad: []string{
				"tunn.sh/internal/server",
				"tunn.sh/internal/expose",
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

// The Windows build of cmd/tunn supports both device and node modes while
// staying free of server-side state, Redis, the TUI/Charm stack, the mobile
// TUN stack, and stdlib testing.
func TestWindowsClientDeps(t *testing.T) {
	t.Parallel()
	bad := slices.Concat([]string{
		"tunn.sh/internal/mesh",
		"tunn.sh/internal/store",
		"tunn.sh/internal/server",
		"tunn.sh/internal/edgehttp",
		"tunn.sh/internal/interedge",
		"tunn.sh/internal/metrics",
		"tunn.sh/internal/tui",
		"tunn.sh/internal/pair",
		"tunn.sh/internal/expose",
		"tunn.sh/internal/push",
		"tunn.sh/internal/muxer",
		"tunn.sh/cmd/tunn-app",
		"github.com/redis/go-redis",
		"github.com/prometheus/client_golang",
		"charm.land/",
		"github.com/charmbracelet/",
		"testing",
	}, tunStackDeps)
	for _, d := range depsWithEnv(t, "./cmd/tunn", "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0") {
		for _, b := range bad {
			if matchesBadDep(d, b) {
				t.Errorf("cmd/tunn (windows/amd64) links %s", d)
			}
		}
	}
}

// Production entrypoints and embeddable libraries must not link the
// standard-library testing package (which registers global -test.* flags on
// flag.CommandLine and bloats binaries) or internal/x/testing test helpers.
func TestNoTestingDeps(t *testing.T) {
	t.Parallel()
	targets := []string{
		"./cmd/tunn",
		"./cmd/tunn-app",
		"./cmd/tunn.sh",
		"./cmd/libtunn",
		"./internal/tnet",
		"./pkg/ext",
	}
	bad := []string{
		"testing",
		"tunn.sh/internal/x/testing",
	}
	for _, pkg := range targets {
		for _, d := range deps(t, pkg) {
			for _, b := range bad {
				if matchesBadDep(d, b) {
					t.Errorf("%s links %s", pkg, d)
				}
			}
		}
	}
}

// TestXBoundaryDeps guards the internal/x foundation zone:
//   - zero tunn.sh/internal/* imports outside tunn.sh/internal/x/;
//   - direct third-party imports limited to github.com/quic-go/quic-go
//     (x/link/dial, x/link/listener) and golang.org/x/sys (x/netiface);
//   - transitive .Deps forbid golang.org/x/crypto/{ssh,nacl,curve25519,hkdf}
//     and golang.org/x/time/rate;
//   - zero os.Getenv / env reads and zero user-filesystem I/O in non-test files
//     under internal/x/... (only os.Open("/proc/net/...") in x/netiface).
func TestXBoundaryDeps(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-json", "./internal/x/...").Output()
	if err != nil {
		t.Fatal(err)
	}
	type pkgInfo struct {
		ImportPath string
		Dir        string
		GoFiles    []string
		Imports    []string
		Deps       []string
	}
	var pkgs []pkgInfo
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p pkgInfo
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, p)
	}
	if len(pkgs) == 0 {
		t.Fatal("go list ./internal/x/... returned no packages")
	}

	forbiddenDeps := []string{
		"golang.org/x/crypto/ssh",
		"golang.org/x/crypto/nacl",
		"golang.org/x/crypto/curve25519",
		"golang.org/x/crypto/hkdf",
		"golang.org/x/time/rate",
	}
	directThirdPartyAllowed := map[string][]string{
		"tunn.sh/internal/x/link/dial":     {"github.com/quic-go/quic-go"},
		"tunn.sh/internal/x/link/listener": {"github.com/quic-go/quic-go"},
		"tunn.sh/internal/x/link/linktest": {"github.com/quic-go/quic-go"},
		"tunn.sh/internal/x/netiface":      {"golang.org/x/sys"},
	}
	forbiddenOSCalls := map[string]bool{
		"Getenv":        true,
		"LookupEnv":     true,
		"Setenv":        true,
		"Unsetenv":      true,
		"Environ":       true,
		"UserHomeDir":   true,
		"UserCacheDir":  true,
		"UserConfigDir": true,
		"ReadFile":      true,
		"WriteFile":     true,
		"Create":        true,
		"CreateTemp":    true,
		"Mkdir":         true,
		"MkdirAll":      true,
		"Remove":        true,
		"RemoveAll":     true,
		"Rename":        true,
		"OpenFile":      true,
		"Stat":          true,
		"Lstat":         true,
		"ReadDir":       true,
		"Chmod":         true,
	}

	fset := token.NewFileSet()
	for _, p := range pkgs {
		for _, imp := range p.Imports {
			if strings.HasPrefix(imp, "tunn.sh/internal/") &&
				imp != "tunn.sh/internal/x" && !strings.HasPrefix(imp, "tunn.sh/internal/x/") {
				t.Errorf("%s directly imports %s (outside tunn.sh/internal/x/)", p.ImportPath, imp)
			}
			first := strings.Split(imp, "/")[0]
			if strings.Contains(first, ".") && !strings.HasPrefix(imp, "tunn.sh/") {
				if !hasAnyPrefix(imp, directThirdPartyAllowed[p.ImportPath]) {
					t.Errorf("%s has disallowed direct third-party import %s", p.ImportPath, imp)
				}
			}
		}
		for _, d := range p.Deps {
			if strings.HasPrefix(d, "tunn.sh/internal/") &&
				d != "tunn.sh/internal/x" && !strings.HasPrefix(d, "tunn.sh/internal/x/") {
				t.Errorf("%s links %s (outside tunn.sh/internal/x/)", p.ImportPath, d)
			}
			for _, bad := range forbiddenDeps {
				if matchesBadDep(d, bad) {
					t.Errorf("%s links forbidden dep %s", p.ImportPath, d)
				}
			}
		}

		// Scan all non-test .go files in the package directory (across all OS
		// build tags) for forbidden os.* env/filesystem calls.
		entries, err := os.ReadDir(p.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			full := filepath.Join(p.Dir, name)
			f, err := parser.ParseFile(fset, full, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", full, err)
			}
			osNames := map[string]bool{}
			for _, imp := range f.Imports {
				val, err := strconv.Unquote(imp.Path.Value)
				if err != nil || val != "os" {
					continue
				}
				if imp.Name != nil {
					osNames[imp.Name.Name] = true
				} else {
					osNames["os"] = true
				}
			}
			if len(osNames) == 0 {
				continue
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok || !osNames[ident.Name] {
					return true
				}
				fn := sel.Sel.Name
				if forbiddenOSCalls[fn] {
					t.Errorf("%s: forbidden call %s.%s", fset.Position(call.Pos()), ident.Name, fn)
					return true
				}
				if fn == "Open" {
					allowed := false
					if p.ImportPath == "tunn.sh/internal/x/netiface" && len(call.Args) == 1 {
						if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if s, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(s, "/proc/net/") {
								allowed = true
							}
						}
					}
					if !allowed {
						t.Errorf("%s: forbidden call %s.Open (only /proc/net/* in internal/x/netiface is allowed)", fset.Position(call.Pos()), ident.Name)
					}
				}
				return true
			})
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

// TestPkgExtDeps enforces that the public extension SDK pkg/ext has zero
// tunn.sh/internal/* dependencies (direct or transitive) and only links stdlib,
// github.com/hashicorp/yamux, and (on Windows) golang.org/x/sys/windows.
func TestPkgExtDeps(t *testing.T) {
	t.Parallel()
	allowedThirdParty := []string{
		"tunn.sh/pkg/ext",
		"github.com/hashicorp/yamux",
		"golang.org/x/sys",
	}
	for _, d := range deps(t, "./pkg/ext") {
		if strings.HasPrefix(d, "tunn.sh/internal/") {
			t.Errorf("pkg/ext links internal package %s", d)
		}
		if !strings.Contains(strings.Split(d, "/")[0], ".") {
			continue // stdlib
		}
		if !hasAnyPrefix(d, allowedThirdParty) {
			t.Errorf("pkg/ext links disallowed dependency %s", d)
		}
	}
}

// TestTunnAppDeps enforces the strict reverse boundary on cmd/tunn-app:
// packages under ./cmd/tunn-app/... may ONLY import tunn.sh/pkg/ext and
// tunn.sh/cmd/tunn-app/... among tunn.sh/* packages (zero tunn.sh/internal/*
// direct or transitive), and ./cmd/tunn must link zero muxer packages.
func TestTunnAppDeps(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-json", "./cmd/tunn-app/...").Output()
	if err != nil {
		t.Fatal(err)
	}
	type pkgInfo struct {
		ImportPath string
		Imports    []string
		Deps       []string
	}
	var pkgs []pkgInfo
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p pkgInfo
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, p)
	}
	if len(pkgs) == 0 {
		t.Fatal("go list ./cmd/tunn-app/... returned no packages")
	}

	isAllowedTunnPkg := func(dep string) bool {
		return dep == "tunn.sh/pkg/ext" ||
			dep == "tunn.sh/cmd/tunn-app" ||
			strings.HasPrefix(dep, "tunn.sh/cmd/tunn-app/")
	}

	for _, p := range pkgs {
		for _, imp := range p.Imports {
			if strings.HasPrefix(imp, "tunn.sh/") && !isAllowedTunnPkg(imp) {
				t.Errorf("%s directly imports disallowed tunn.sh package %s", p.ImportPath, imp)
			}
		}
		for _, d := range p.Deps {
			if strings.HasPrefix(d, "tunn.sh/") && !isAllowedTunnPkg(d) {
				t.Errorf("%s transitively links disallowed tunn.sh package %s", p.ImportPath, d)
			}
		}
	}

	for _, d := range depsWithEnv(t, "./cmd/tunn-app", "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0") {
		if strings.HasPrefix(d, "tunn.sh/") && !isAllowedTunnPkg(d) {
			t.Errorf("cmd/tunn-app (windows/amd64) links disallowed tunn.sh package %s", d)
		}
		if matchesBadDep(d, "testing") {
			t.Errorf("cmd/tunn-app (windows/amd64) links %s", d)
		}
	}

	for _, d := range deps(t, "./cmd/tunn") {
		if strings.Contains(d, "muxer") || matchesBadDep(d, "tunn.sh/cmd/tunn-app") {
			t.Errorf("cmd/tunn links disallowed package %s", d)
		}
	}
}
