package server

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPairLink(t *testing.T) {
	t.Parallel()
	t.Run("hosted default omits relay", func(t *testing.T) {
		s, err := New(Config{
			HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
			Public:      "tunn.sh",
		})
		if err != nil {
			t.Fatal(err)
		}
		got := s.PairLink("s3cret")
		const want = "https://app.tunn.sh/#t=s3cret"
		if got != want {
			t.Fatalf("PairLink = %q, want %q", got, want)
		}
		if strings.Contains(got, "/pair#") {
			t.Fatalf("PairLink %q should not use /pair#", got)
		}
		if strings.Contains(got, "relay=") {
			t.Fatalf("PairLink %q should not contain relay=", got)
		}
	})

	t.Run("non-default relay rides in fragment", func(t *testing.T) {
		s, err := New(Config{
			HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
			Public:      "tunn.sh",
			RelayURL:    "wss://relay.example",
		})
		if err != nil {
			t.Fatal(err)
		}
		got := s.PairLink("s3cret")
		if !strings.HasPrefix(got, "https://app.tunn.sh/#") {
			t.Fatalf("PairLink = %q, want prefix %q", got, "https://app.tunn.sh/#")
		}
		const wantFrag = "relay=wss%3A%2F%2Frelay.example"
		if !strings.Contains(got, wantFrag) {
			t.Fatalf("PairLink = %q, want substring %q", got, wantFrag)
		}
	})
}
