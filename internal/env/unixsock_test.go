package env

import (
	"strings"
	"testing"
)

func TestCheckUnixSocketPathFor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		goos   string
		limit  int
		envVar string
	}{
		{"linux", 107, "TUNN_RUNTIME"},
		{"windows", 107, "TUNN_RUNTIME"},
		{"darwin", 103, "TUNN_STATE"},
		{"freebsd", 103, "TUNN_STATE"},
		{"openbsd", 103, "TUNN_STATE"},
		{"netbsd", 103, "TUNN_STATE"},
	}
	for _, tc := range cases {
		t.Run(tc.goos, func(t *testing.T) {
			if got := unixSocketPathLimitFor(tc.goos); got != tc.limit {
				t.Fatalf("unixSocketPathLimitFor(%q) = %d, want %d", tc.goos, got, tc.limit)
			}
			atLimit := strings.Repeat("a", tc.limit)
			if err := checkUnixSocketPathFor(tc.goos, atLimit, tc.envVar); err != nil {
				t.Fatalf("path at exact limit (%d bytes) unexpectedly failed: %v", tc.limit, err)
			}
			over := strings.Repeat("a", tc.limit+1)
			err := checkUnixSocketPathFor(tc.goos, over, tc.envVar)
			if err == nil {
				t.Fatalf("path over limit (%d bytes) unexpectedly succeeded", tc.limit+1)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.envVar) || !strings.Contains(msg, "sun_path") {
				t.Fatalf("error %q missing %q or sun_path guidance", msg, tc.envVar)
			}
		})
	}
}
