package node

import (
	"testing"
	"time"
)

// TUNN_RESUME_GRACE_TTL is parsed by the node (os.Getenv is forbidden under
// internal/x), so the env parsing — valid, trimmed, invalid, zero and negative
// values — is pinned here. Zero means "use listener/resume defaults".
func TestParseResumeGraceTTL(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{"unset", "", 0},
		{"valid_short", "2s", 2 * time.Second},
		{"valid_very_short", "100ms", 100 * time.Millisecond},
		{"valid_large", "10m", 10 * time.Minute},
		{"trimmed", " 2s ", 2 * time.Second},
		{"invalid_not-a-duration", "not-a-duration", 0},
		{"invalid_0s", "0s", 0},
		{"invalid_negative", "-2s", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TUNN_RESUME_GRACE_TTL", tc.raw)
			if got := parseResumeGraceTTL(); got != tc.want {
				t.Fatalf("parseResumeGraceTTL(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
