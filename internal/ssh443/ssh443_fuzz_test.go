package ssh443

import (
	"net/url"
	"testing"
)

func FuzzProxyMatchesExcluded(f *testing.F) {
	for _, seed := range []struct {
		rawURL   string
		excluded string
	}{
		{"http://127.0.0.1:22880", "127.0.0.1:22880"},
		{"http://localhost:22880", "127.0.0.1:22880"},
		{"http://[::1]:22880", "127.0.0.1:22880"},
		{"https://proxy.example.com", "proxy.example.com:443"},
		{"http://proxy.example.com", "proxy.example.com:80"},
		{"http://127.0.0.1:3128", "127.0.0.1:22880"},
		{"socks5://127.0.0.1:1080", "127.0.0.1:1080"},
		{"://bad", "not-a-hostport"},
		{"", ""},
	} {
		f.Add(seed.rawURL, seed.excluded)
	}

	f.Fuzz(func(t *testing.T, rawURL, excluded string) {
		if len(rawURL) > 4096 {
			rawURL = rawURL[:4096]
		}
		if len(excluded) > 4096 {
			excluded = excluded[:4096]
		}
		u, err := url.Parse(rawURL)
		if err != nil {
			return
		}
		_, _, _ = proxyHostPort(u)
		_ = proxyMatchesExcluded(u, excluded)

		// Loopback aliases on the same port must always match.
		for _, alias := range []string{"http://localhost:22880", "http://127.0.0.1:22880", "http://[::1]:22880"} {
			au, _ := url.Parse(alias)
			if !proxyMatchesExcluded(au, "127.0.0.1:22880") {
				t.Fatalf("proxyMatchesExcluded(%q, 127.0.0.1:22880) = false, want true", alias)
			}
			if proxyMatchesExcluded(au, "127.0.0.1:22881") {
				t.Fatalf("proxyMatchesExcluded(%q, 127.0.0.1:22881) = true, want false", alias)
			}
		}
	})
}

func FuzzParseSSHGOutput(f *testing.F) {
	for _, seed := range []string{
		"",
		"identityfile ~/.ssh/id_ed25519\nidentityagent /tmp/agent.sock\nidentitiesonly yes\n",
		"identityfile \"/path/with spaces/id_ed25519\"\nidentityagent none\nidentitiesonly no\n",
		"user alice\nhostname tunn.sh\nport 22\n",
		"identityfile\nidentityagent\nidentitiesonly\n",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, out string) {
		if len(out) > 16<<10 {
			out = out[:16<<10]
		}
		cfg := ParseSSHGOutput(out)
		for _, id := range cfg.IdentityFiles {
			if id == "" {
				t.Fatalf("ParseSSHGOutput produced empty IdentityFile entry for %q", out)
			}
		}
	})
}
