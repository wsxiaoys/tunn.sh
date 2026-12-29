package tnet

import (
	"net/url"
	"testing"
)

func TestParsePairingLink(t *testing.T) {
	t.Parallel()

	valid := []struct {
		name      string
		raw       string
		secret    string
		origin    string
		pairURL   string
		relayHost string
	}{
		{
			name:      "default relay",
			raw:       "https://app.tunn.sh/#t=abc123",
			secret:    "abc123",
			origin:    "https://app.tunn.sh",
			pairURL:   "wss://tunn.sh/v1/pair",
			relayHost: "tunn.sh",
		},
		{
			name:      "no slash path and whitespace",
			raw:       "  https://APP.TUNN.SH#t=tok-1  ",
			secret:    "tok-1",
			origin:    "https://app.tunn.sh",
			pairURL:   "wss://tunn.sh/v1/pair",
			relayHost: "tunn.sh",
		},
		{
			name:      "default 443 port stripped from origin",
			raw:       "https://app.tunn.sh:443/#t=tok-2",
			secret:    "tok-2",
			origin:    "https://app.tunn.sh",
			pairURL:   "wss://tunn.sh/v1/pair",
			relayHost: "tunn.sh",
		},
		{
			name:      "custom origin port",
			raw:       "https://app.tunn.sh:8443/#t=tok-3",
			secret:    "tok-3",
			origin:    "https://app.tunn.sh:8443",
			pairURL:   "wss://tunn.sh/v1/pair",
			relayHost: "tunn.sh",
		},
		{
			name:      "custom ws relay with port and trailing slash",
			raw:       "https://app.tunn.sh/#t=tok-4&relay=ws%3A%2F%2F127.0.0.1%3A9090%2F",
			secret:    "tok-4",
			origin:    "https://app.tunn.sh",
			pairURL:   "ws://127.0.0.1:9090/v1/pair",
			relayHost: "127.0.0.1:9090",
		},
		{
			name:      "custom ws relay default port 80 omitted from host header and url",
			raw:       "https://app.tunn.sh/#t=tok-5&relay=ws://relay.local:80",
			secret:    "tok-5",
			origin:    "https://app.tunn.sh",
			pairURL:   "ws://relay.local/v1/pair",
			relayHost: "relay.local",
		},
		{
			name:      "custom wss relay default port 443 omitted from host header and url",
			raw:       "https://app.tunn.sh/#t=tok-6&relay=wss://relay.example:443///",
			secret:    "tok-6",
			origin:    "https://app.tunn.sh",
			pairURL:   "wss://relay.example/v1/pair",
			relayHost: "relay.example",
		},
		{
			name:      "ipv6 relay with custom port",
			raw:       "https://app.tunn.sh/#t=tok-7&relay=ws://[::1]:8080",
			secret:    "tok-7",
			origin:    "https://app.tunn.sh",
			pairURL:   "ws://[::1]:8080/v1/pair",
			relayHost: "[::1]:8080",
		},
		{
			name:      "ipv6 relay with default wss port",
			raw:       "https://app.tunn.sh/#t=tok-8&relay=wss://[2001:db8::1]:443",
			secret:    "tok-8",
			origin:    "https://app.tunn.sh",
			pairURL:   "wss://[2001:db8::1]/v1/pair",
			relayHost: "[2001:db8::1]",
		},
	}

	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parsePairingLink(tc.raw)
			if err != nil {
				t.Fatalf("parsePairingLink(%q): %v", tc.raw, err)
			}
			if got.secret != tc.secret || got.origin != tc.origin || got.pairURL != tc.pairURL || got.relayHost != tc.relayHost {
				t.Fatalf("got %+v, want {secret:%q origin:%q pairURL:%q relayHost:%q}",
					got, tc.secret, tc.origin, tc.pairURL, tc.relayHost)
			}
			pu, err := url.Parse(got.pairURL)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", got.pairURL, err)
			}
			if pu.Host != got.relayHost {
				t.Fatalf("pairURL host %q != relayHost %q", pu.Host, got.relayHost)
			}
		})
	}

	invalid := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"http scheme", "http://app.tunn.sh/#t=abc"},
		{"wrong host", "https://evil.tunn.sh/#t=abc"},
		{"non-root path", "https://app.tunn.sh/pair#t=abc"},
		{"missing fragment", "https://app.tunn.sh/"},
		{"missing token", "https://app.tunn.sh/#relay=wss://tunn.sh"},
		{"empty token", "https://app.tunn.sh/#t="},
		{"bad fragment encoding", "https://app.tunn.sh/#t=%ZZ"},
		{"http relay scheme", "https://app.tunn.sh/#t=abc&relay=https://tunn.sh"},
		{"empty relay host", "https://app.tunn.sh/#t=abc&relay=wss://"},
		{"garbage relay", "https://app.tunn.sh/#t=abc&relay=not-a-url"},
	}

	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if got, err := parsePairingLink(tc.raw); err == nil {
				t.Fatalf("parsePairingLink(%q) = %+v, want error", tc.raw, got)
			}
		})
	}
}

func TestPairErrorFormatting(t *testing.T) {
	t.Parallel()
	if got := (&PairError{Code: "denied", Message: "nope"}).Error(); got != "tnet: pair denied: nope" {
		t.Fatalf("got %q", got)
	}
	if got := (&PairError{Message: "nope"}).Error(); got != "tnet: pair: nope" {
		t.Fatalf("got %q", got)
	}
	if got := (&PairError{Code: "pairing"}).Error(); got != "tnet: pair pairing" {
		t.Fatalf("got %q", got)
	}
	if got := (&PairError{}).Error(); got != "tnet: pair failed" {
		t.Fatalf("got %q", got)
	}
}

func TestParsePairingLinkExplicitRelayHost(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		raw      string
		wantHost string
	}{
		{"implicit default relay", "https://app.tunn.sh/#t=tok", ""},
		{"explicit custom wss", "https://app.tunn.sh/#t=tok&relay=wss://selfhosted.example", "selfhosted.example"},
		{"explicit custom wss with port", "https://app.tunn.sh/#t=tok&relay=wss://selfhosted.example:8443", "selfhosted.example"},
		{"explicit custom ws ipv4 with port", "https://app.tunn.sh/#t=tok&relay=ws://127.0.0.1:9090/", "127.0.0.1"},
		{"explicit ipv6 with port", "https://app.tunn.sh/#t=tok&relay=wss://[2001:db8::1]:443", "2001:db8::1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parsePairingLink(tc.raw)
			if err != nil {
				t.Fatalf("parsePairingLink(%q): %v", tc.raw, err)
			}
			if got.explicitRelayHost != tc.wantHost {
				t.Fatalf("explicitRelayHost = %q, want %q", got.explicitRelayHost, tc.wantHost)
			}
		})
	}
}
