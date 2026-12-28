package link

import (
	"net/netip"
	"testing"
)

func TestSplitRelayHostPort(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in       string
		wantHost string
		wantPort string
	}{
		{"tunn.sh", "tunn.sh", ""},
		{"tunn.sh:2222", "tunn.sh", "2222"},
		{"127.0.0.1:22", "127.0.0.1", "22"},
		{"127.0.0.1", "127.0.0.1", ""},
		{"[::1]:2222", "::1", "2222"},
		{"[::1]", "::1", ""},
		{"[2001:db8::1]", "2001:db8::1", ""},
		{"::1", "::1", ""},
		{"", "", ""},
	}
	for _, tc := range cases {
		h, p := SplitRelayHostPort(tc.in)
		if h != tc.wantHost || p != tc.wantPort {
			t.Errorf("SplitRelayHostPort(%q) = (%q, %q), want (%q, %q)", tc.in, h, p, tc.wantHost, tc.wantPort)
		}
	}
}

func TestLaunchedSet(t *testing.T) {
	t.Parallel()
	ls := NewLaunchedSet()
	ap := netip.MustParseAddrPort("192.0.2.1:4000")
	if !ls.Mark(ap) {
		t.Fatal("first Mark = false, want true")
	}
	if ls.Mark(ap) {
		t.Fatal("duplicate Mark = true, want false")
	}
	got := ls.Filter([]Candidate{
		{Type: "srflx", Host: "::ffff:192.0.2.1", Port: 4000}, // duplicate via Unmap
		{Type: "host", Host: "192.0.2.2", Port: 4001},
		{Type: "host", Host: "192.0.2.2", Port: 4001}, // duplicate in same slice
		{Type: "host", Host: "not-an-ip", Port: 4002}, // unparseable passes through
	})
	if len(got) != 2 || got[0].Host != "192.0.2.2" || got[1].Host != "not-an-ip" {
		t.Fatalf("Filter = %+v", got)
	}
}
