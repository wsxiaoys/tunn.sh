package node

import "testing"

// uploadsRoot is the absolute uploads root a node advertises in its hello:
// <dataDir>/uploads, or "" (omitted) when no data dir resolved.
func TestUploadsRoot(t *testing.T) {
	if got := uploadsRoot(Config{}); got != "" {
		t.Errorf("uploadsRoot(no data dir) = %q, want \"\"", got)
	}
	if got, want := uploadsRoot(Config{DataDir: "/x"}), "/x/uploads"; got != want {
		t.Errorf("uploadsRoot(/x) = %q, want %q", got, want)
	}
}
