package env

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// TestBool pins the semantics every client toggle relies on: the recognized
// true/false words (any case, surrounding whitespace ignored), and the default
// for an unset, empty or unrecognized value.
func TestBool(t *testing.T) {
	// neverSet is deliberately absent from the environment.
	const neverSet = "TUNN_ENVBOOL_NEVER_SET"
	const testVar = "TUNN_ENVBOOL_TEST"

	cases := []struct {
		name string
		val  string
		set  bool
		def  bool
		want bool
	}{
		// unset → default
		{neverSet, "", false, true, true},
		{neverSet, "", false, false, false},
		// empty and whitespace-only → default
		{testVar, "", true, true, true},
		{testVar, "", true, false, false},
		{testVar, "   ", true, true, true},
		{testVar, "\t\n ", true, false, false},
		// true words, case-insensitive, whitespace tolerated
		{testVar, "1", true, false, true},
		{testVar, "true", true, false, true},
		{testVar, "yes", true, false, true},
		{testVar, "on", true, false, true},
		{testVar, "TRUE", true, false, true},
		{testVar, "Yes", true, false, true},
		{testVar, " On ", true, false, true},
		// false words, case-insensitive, whitespace tolerated
		{testVar, "0", true, true, false},
		{testVar, "false", true, true, false},
		{testVar, "no", true, true, false},
		{testVar, "off", true, true, false},
		{testVar, "FALSE", true, true, false},
		{testVar, "OFF", true, true, false},
		{testVar, "\tNo\n", true, true, false},
		// unrecognized → default
		{testVar, "maybe", true, true, true},
		{testVar, "maybe", true, false, false},
		{testVar, "2", true, true, true},
	}

	for _, c := range cases {
		if c.set {
			t.Setenv(c.name, c.val)
		}
		if got := Bool(c.name, c.def); got != c.want {
			t.Errorf("Bool(%s=%q, def=%v) = %v, want %v", c.name, c.val, c.def, got, c.want)
		}
	}
}

func TestCleanSubprocessEnv(t *testing.T) {
	t.Parallel()
	in := []string{
		"PATH=/usr/bin:/bin",
		"SSH_AUTH_SOCK=/tmp/agent.sock",
		"1234567890ABCDEF_POSIX_FD_STATE=00000001",
		"deadbeef_posix_fd_state=00000002",
		"MixedCase_Posix_Fd_State=00000003",
		"_POSIX_FD_STATE=bare",
		"POSIX_FD_STATE_EXTRA=keep-me",
		"OTHER=value_with_POSIX_FD_STATE_in_value",
		"HOME=/tmp/home",
	}
	want := []string{
		"PATH=/usr/bin:/bin",
		"SSH_AUTH_SOCK=/tmp/agent.sock",
		"POSIX_FD_STATE_EXTRA=keep-me",
		"OTHER=value_with_POSIX_FD_STATE_in_value",
		"HOME=/tmp/home",
	}
	got := CleanSubprocessEnv(in)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CleanSubprocessEnv =\n%#v\nwant:\n%#v", got, want)
	}
	if empty := CleanSubprocessEnv(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("CleanSubprocessEnv(nil) = %#v, want non-nil empty slice", empty)
	}
}

func TestSubprocessEnvStripsFDState(t *testing.T) {
	const fdKey = "A1B2C3D4_POSIX_FD_STATE"
	const keepKey = "TUNN_TEST_KEEP_ENV"
	t.Setenv(fdKey, "01020304")
	t.Setenv(keepKey, "present")

	env := SubprocessEnv()
	var sawKeep bool
	for _, entry := range env {
		k, v, _ := strings.Cut(entry, "=")
		if strings.EqualFold(k, fdKey) {
			t.Fatalf("SubprocessEnv leaked %q", entry)
		}
		if k == keepKey && v == "present" {
			sawKeep = true
		}
	}
	if !sawKeep {
		t.Fatalf("SubprocessEnv dropped unrelated %s", keepKey)
	}
}

func TestIsSelfProxyURL(t *testing.T) {
	t.Parallel()
	ports := []int{22879, 22880, 0, -1}
	cases := []struct {
		raw  string
		want bool
	}{
		// Matching loopback addresses on self ports
		{"http://127.0.0.1:22880", true},
		{"https://127.0.0.1:22879", true},
		{"socks5h://127.0.0.1:22880", true},
		{"socks5://127.1.2.3:22880/", true},
		{"http://localhost:22880", true},
		{"http://LOCALHOST.:22880", true},
		{"http://[::1]:22880", true},
		{"socks5h://[::1]:22879", true},
		{"http://user:pass@127.0.0.1:22880", true},
		{"127.0.0.1:22880", true},
		{"localhost:22879", true},
		{"[::1]:22880", true},
		{"  http://127.0.0.1:22880  ", true},

		// Non-matching: unrelated local ports
		{"http://127.0.0.1:7890", false},
		{"socks5h://127.0.0.1:1080", false},
		{"http://localhost:8080", false},
		{"http://[::1]:3128", false},

		// Non-matching: external hosts (even on same port)
		{"http://proxy.corp.example:22880", false},
		{"http://10.0.0.1:22880", false},
		{"http://192.168.1.1:22880", false},
		{"http://0.0.0.0:22880", false},
		{"http://[::]:22880", false},

		// Non-matching: missing port, empty, invalid
		{"", false},
		{"   ", false},
		{"http://127.0.0.1", false},
		{"http://localhost", false},
		{"http://127.0.0.1:0", false},
		{"not a url :::://", false},
	}

	for _, tc := range cases {
		if got := IsSelfProxyURL(tc.raw, ports); got != tc.want {
			t.Errorf("IsSelfProxyURL(%q, %v) = %v, want %v", tc.raw, ports, got, tc.want)
		}
	}

	if IsSelfProxyURL("http://127.0.0.1:22880", nil) {
		t.Error("IsSelfProxyURL with nil ports = true, want false")
	}
	if IsSelfProxyURL("http://127.0.0.1:22880", []int{0, -22880}) {
		t.Error("IsSelfProxyURL with non-positive ports = true, want false")
	}
}

func TestSanitizeSelfProxyEnv(t *testing.T) {
	// Ensure clean baseline for all 6 vars.
	for _, k := range proxyEnvVars {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:22880")
	t.Setenv("http_proxy", "http://corp-proxy.internal:8080")
	t.Setenv("HTTPS_PROXY", "socks5h://[::1]:22879")
	t.Setenv("https_proxy", "http://127.0.0.1:7890")
	t.Setenv("ALL_PROXY", "LOCALHOST.:22880")
	t.Setenv("all_proxy", "socks5://127.0.0.1:1080")

	unset := SanitizeSelfProxyEnv(22879, 22880)
	wantUnset := []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"}
	if !reflect.DeepEqual(unset, wantUnset) {
		t.Fatalf("SanitizeSelfProxyEnv = %v, want %v", unset, wantUnset)
	}

	for _, k := range wantUnset {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("%s still set to %q after sanitize", k, v)
		}
	}
	wantKept := map[string]string{
		"http_proxy":  "http://corp-proxy.internal:8080",
		"https_proxy": "http://127.0.0.1:7890",
		"all_proxy":   "socks5://127.0.0.1:1080",
	}
	for k, want := range wantKept {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want preserved %q", k, got, want)
		}
	}
}
