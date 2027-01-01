package sysproxy

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// argValue returns the value following flag in args.
func argValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// called reports whether the recorded command sequence contains name with the
// given argument prefix.
func called(calls [][]string, name string, args ...string) bool {
	for _, c := range calls {
		if len(c) == 0 || c[0] != name {
			continue
		}
		if hasPrefix(c[1:], args) {
			return true
		}
	}
	return false
}

func hasPrefix(have, want []string) bool {
	if len(have) < len(want) {
		return false
	}
	for i := range want {
		if have[i] != want[i] {
			return false
		}
	}
	return true
}

// envMap returns an injected lookup backed by a map.
func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func lookPathFound(string) (string, error)  { return "/usr/bin/gsettings", nil }
func lookPathAbsent(string) (string, error) { return "", exec.ErrNotFound }

// mustState reads the persisted state, failing the test if it is absent.
func mustState(t *testing.T, path string) State {
	t.Helper()
	st, ok, err := loadState(path)
	if err != nil {
		t.Fatalf("loadState(%s): %v", path, err)
	}
	if !ok {
		t.Fatalf("expected state file at %s, found none", path)
	}
	return st
}

// --- macOS fixtures -------------------------------------------------------

type nsProxy struct {
	enabled bool
	host    string
	port    string
}

type nsService struct {
	disabled   bool
	web        nsProxy
	secure     nsProxy
	socks      nsProxy
	pacURL     string
	pacEnabled bool
}

// fakeNetworksetup simulates /usr/sbin/networksetup with mutable per-service
// state, so a test can apply and then read back exactly what changed.
type fakeNetworksetup struct {
	order    []string
	services map[string]*nsService
	calls    [][]string
}

func newFakeNetworksetup(order ...string) *fakeNetworksetup {
	f := &fakeNetworksetup{order: order, services: map[string]*nsService{}}
	for _, s := range order {
		f.services[s] = &nsService{}
	}
	return f
}

func (f *fakeNetworksetup) Run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if name != networksetupPath {
		return nil, fmt.Errorf("fakeNetworksetup: unexpected command %q", name)
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("fakeNetworksetup: no arguments")
	}
	switch args[0] {
	case "-listallnetworkservices":
		var b strings.Builder
		b.WriteString("An asterisk (*) denotes that a network service is disabled.\n")
		for _, s := range f.order {
			if f.services[s].disabled {
				b.WriteString("*" + s + "\n")
			} else {
				b.WriteString(s + "\n")
			}
		}
		return []byte(b.String()), nil
	case "-getwebproxy", "-getsecurewebproxy", "-getsocksfirewallproxy":
		svc, ok := f.services[args[1]]
		if !ok {
			return nil, fmt.Errorf("%s is not a recognized network service", args[1])
		}
		var p nsProxy
		switch args[0] {
		case "-getwebproxy":
			p = svc.web
		case "-getsecurewebproxy":
			p = svc.secure
		case "-getsocksfirewallproxy":
			p = svc.socks
		}
		return []byte(proxyDump(p)), nil
	case "-getautoproxyurl":
		svc, ok := f.services[args[1]]
		if !ok {
			return nil, fmt.Errorf("%s is not a recognized network service", args[1])
		}
		url := svc.pacURL
		if url == "" {
			url = "(null)"
		}
		return []byte(fmt.Sprintf("URL: %s\nEnabled: %s\n", url, yesNo(svc.pacEnabled))), nil
	case "-setautoproxyurl":
		svc, ok := f.services[args[1]]
		if !ok {
			return nil, fmt.Errorf("%s is not a recognized network service", args[1])
		}
		if args[2] == "" {
			return nil, fmt.Errorf("exit status 4: empty autoproxy url")
		}
		svc.pacURL = args[2]
		return nil, nil
	case "-setautoproxystate":
		svc, ok := f.services[args[1]]
		if !ok {
			return nil, fmt.Errorf("%s is not a recognized network service", args[1])
		}
		svc.pacEnabled = args[2] == "on"
		return nil, nil
	}
	return nil, fmt.Errorf("fakeNetworksetup: unhandled %v", args)
}

func proxyDump(p nsProxy) string {
	return fmt.Sprintf("Enabled: %s\nServer: %s\nPort: %s\nAuthenticated Proxy Enabled: 0\n", yesNo(p.enabled), p.host, p.port)
}

func yesNo(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}

// --- Linux fixtures -------------------------------------------------------

// fakeGSettings simulates `gsettings` for the GNOME proxy schema.
type fakeGSettings struct {
	mode  string
	url   string
	calls [][]string
}

func (f *fakeGSettings) Run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if name != "gsettings" {
		return nil, fmt.Errorf("fakeGSettings: unexpected command %q", name)
	}
	return f.gsettings(args)
}

func (f *fakeGSettings) gsettings(args []string) ([]byte, error) {
	switch args[0] {
	case "get":
		switch args[2] {
		case "mode":
			return []byte("'" + f.mode + "'\n"), nil
		case "autoconfig-url":
			return []byte("'" + f.url + "'\n"), nil
		}
	case "set":
		switch args[2] {
		case "mode":
			f.mode = unquoteGVariant(args[3])
		case "autoconfig-url":
			f.url = unquoteGVariant(args[3])
		}
		return nil, nil
	}
	return nil, fmt.Errorf("fakeGSettings: unhandled %v", args)
}

// fakeKDE simulates kreadconfig/kwriteconfig on kioslaverc plus the gsettings
// schema they are mirrored into.
type fakeKDE struct {
	ptype  string
	script string
	gmode  string
	gurl   string
	calls  [][]string
}

func (f *fakeKDE) Run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	switch name {
	case "kreadconfig5", "kreadconfig6":
		switch argValue(args, "--key") {
		case "ProxyType":
			return []byte(f.ptype + "\n"), nil
		case "Proxy Config Script":
			return []byte(f.script + "\n"), nil
		}
	case "kwriteconfig5", "kwriteconfig6":
		val := args[len(args)-1]
		switch argValue(args, "--key") {
		case "ProxyType":
			f.ptype = val
		case "Proxy Config Script":
			f.script = val
		}
		return nil, nil
	case "gsettings":
		switch args[0] {
		case "get":
			switch args[2] {
			case "mode":
				return []byte("'" + f.gmode + "'\n"), nil
			case "autoconfig-url":
				return []byte("'" + f.gurl + "'\n"), nil
			}
		case "set":
			switch args[2] {
			case "mode":
				f.gmode = unquoteGVariant(args[3])
			case "autoconfig-url":
				f.gurl = unquoteGVariant(args[3])
			}
			return nil, nil
		}
	}
	return nil, fmt.Errorf("fakeKDE: unexpected command %q %v", name, args)
}

// lastState returns the gsettings-synced mode by re-reading the fake, or "" if
// gsettings was never touched.
func (f *fakeKDE) gsettingsTouched() bool {
	for _, c := range f.calls {
		if c[0] == "gsettings" {
			return true
		}
	}
	return false
}

// writeStateFile is a small helper for tests that need a pre-existing state file.
func writeStateFile(t *testing.T, path string, s State) {
	t.Helper()
	if err := saveStateFile(path, s); err != nil {
		t.Fatalf("saveStateFile: %v", err)
	}
}
