package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSanitizeStartupProxyEnv(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("TUNN_STATE", stateDir)

	// Record a custom panel port in up.json so its panel port (24000) and
	// paired exit port (24001) are included alongside the default ports.
	if err := saveUpState(filepath.Join(stateDir, "up.json"), upState{Port: 24000}); err != nil {
		t.Fatalf("saveUpState: %v", err)
	}

	// Clear all proxy vars first, then set a mix of self-pointing and external proxies.
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:22880")
	t.Setenv("http_proxy", "http://127.0.0.1:24001")
	t.Setenv("HTTPS_PROXY", "socks5h://localhost:24000")
	t.Setenv("https_proxy", "http://corp-proxy.internal:8080")
	t.Setenv("ALL_PROXY", "http://[::1]:22879")
	t.Setenv("all_proxy", "http://127.0.0.1:7890")

	unset := sanitizeStartupProxyEnv()
	if len(unset) != 4 {
		t.Fatalf("sanitizeStartupProxyEnv() unset %v, want 4 vars", unset)
	}
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "ALL_PROXY"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("%s still set to %q after sanitizeStartupProxyEnv", k, v)
		}
	}
	if got := os.Getenv("https_proxy"); got != "http://corp-proxy.internal:8080" {
		t.Errorf("https_proxy = %q, want preserved corporate proxy", got)
	}
	if got := os.Getenv("all_proxy"); got != "http://127.0.0.1:7890" {
		t.Errorf("all_proxy = %q, want preserved unrelated local proxy", got)
	}
}

func TestRelayHostForPAC(t *testing.T) {
	t.Parallel()
	cases := []struct {
		relay string
		want  string
	}{
		{"", upDefaultRelay},
		{"   ", upDefaultRelay},
		{"tunn.sh", "tunn.sh"},
		{"tunn.sh:22", "tunn.sh"},
		{"relay.example.com:2222", "relay.example.com"},
		{"[2001:db8::1]:2222", "2001:db8::1"},
		{"[2001:db8::1]", "2001:db8::1"},
	}
	for _, tc := range cases {
		if got := relayHostForPAC(tc.relay); got != tc.want {
			t.Errorf("relayHostForPAC(%q) = %q, want %q", tc.relay, got, tc.want)
		}
	}
}
