package webproxy

import (
	"maps"
	"net/http"
	"strconv"
	"testing"
)

func TestRecentOriginsLRU(t *testing.T) {
	t.Parallel()

	h, err := NewHandler(Config{Addr: "127.0.0.1:22879", spawn: (&fakeSpawner{}).spawn}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	for i := 1; i <= 25; i++ {
		h.RecordRecentOrigin("node"+strconv.Itoa(i)+".tunn:3000", 200)
	}
	got := h.RecentOrigins()
	if len(got) != maxRecentOrigins {
		t.Fatalf("len(RecentOrigins) = %d, want %d", len(got), maxRecentOrigins)
	}
	if got[0].Origin != "node25.tunn:3000" {
		t.Fatalf("most recent = %q, want node25.tunn:3000", got[0].Origin)
	}
	if got[len(got)-1].Origin != "node6.tunn:3000" {
		t.Fatalf("oldest kept = %q, want node6.tunn:3000", got[len(got)-1].Origin)
	}

	// Re-visiting an existing origin promotes it to the front and updates status.
	h.RecordRecentOrigin("node10.tunn:3000", 403)
	got = h.RecentOrigins()
	if got[0].Origin != "node10.tunn:3000" || got[0].LastStatus != 403 {
		t.Fatalf("promoted entry = %+v, want node10.tunn:3000 status 403", got[0])
	}
}

func TestShouldRewriteHost(t *testing.T) {
	t.Parallel()

	h, err := NewHandler(Config{
		RewriteRules: map[string]bool{
			"*":              true,
			"hel1.tunn:6420": false,
		},
	}, http.NotFoundHandler())
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()

	cases := []struct {
		host string
		port int
		want bool
	}{
		{"gpu.tunn", 5173, true},
		{" GPU.TUNN. ", 5173, true},
		{"hel1.tunn", 6420, false},
		{" HEL1.TUNN. ", 6420, false},
		{"hel1.tunn", 3000, true},
		{"example.com", 80, false},
		{"a.b.tunn", 80, false},
		{"gpu.tunn", 0, false},
		{"gpu.tunn", 65536, false},
	}
	for _, tc := range cases {
		if got := h.ShouldRewriteHost(tc.host, tc.port); got != tc.want {
			t.Errorf("ShouldRewriteHost(%q, %d) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}
}

func TestHandleHostRejectionAndRewriteRules(t *testing.T) {
	t.Parallel()

	var seen []HostRejection
	h, err := NewHandler(Config{
		Addr:  "127.0.0.1:22879",
		spawn: (&fakeSpawner{}).spawn,
		OnHostRejected: func(hr HostRejection) string {
			seen = append(seen, hr)
			return "http://127.0.0.1:22879/?rewrite_prompt=abc123"
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// Default off invokes OnHostRejected.
	hr := HostRejection{Origin: "laptop.tunn:5173", URL: "http://laptop.tunn:5173/app", Status: http.StatusForbidden}
	if got := h.HandleHostRejection(hr); got != "http://127.0.0.1:22879/?rewrite_prompt=abc123" {
		t.Fatalf("HandleHostRejection(default off) = %q", got)
	}
	if len(seen) != 1 || seen[0] != hr {
		t.Fatalf("seen = %+v, want [%+v]", seen, hr)
	}

	// Malformed/non-.tunn/invalid-port origins are ignored.
	for _, bad := range []string{"", "no-port", "laptop.tunn:0", "laptop.tunn:70000", "example.com:80", "a.b.tunn:80"} {
		if got := h.HandleHostRejection(HostRejection{Origin: bad}); got != "" {
			t.Errorf("HandleHostRejection(%q) = %q, want empty", bad, got)
		}
	}

	// Explicit per-origin false suppresses prompt.
	h.SetRewriteRules(map[string]bool{"laptop.tunn:5173": false})
	if got := h.HandleHostRejection(hr); got != "" {
		t.Fatalf("explicit false override returned %q, want empty", got)
	}
	if want := map[string]bool{"laptop.tunn:5173": false}; !maps.Equal(h.RewriteRules(), want) {
		t.Fatalf("RewriteRules() = %v, want %v", h.RewriteRules(), want)
	}

	// Wildcard true also suppresses prompt.
	h.SetRewriteRules(map[string]bool{"*": true})
	if got := h.HandleHostRejection(hr); got != "" {
		t.Fatalf("wildcard true returned %q, want empty", got)
	}

	// Nil handler and nil hook are no-ops.
	var nilH *Handler
	if got := nilH.HandleHostRejection(hr); got != "" {
		t.Fatalf("nil handler returned %q", got)
	}
	noHookH, err := NewHandler(Config{Addr: "127.0.0.1:22879", spawn: (&fakeSpawner{}).spawn}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer noHookH.Close()
	if got := noHookH.HandleHostRejection(hr); got != "" {
		t.Fatalf("nil hook handler returned %q, want empty", got)
	}
}
