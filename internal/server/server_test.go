package server

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/stun"
)

// TestHealthzRegionWiring: the edge's --edge-region reaches the relay's
// /healthz, which is what `tunn netcheck` reads to report the landing region.
func TestHealthzRegionWiring(t *testing.T) {
	t.Parallel()
	for _, region := range []string{"", "sin"} {
		dir := t.TempDir()
		s := newSSHTestServer(t, Config{
			Addr:       "127.0.0.1:0",
			RoomsDir:   dir,
			WebAddr:    "127.0.0.1:0",
			EdgeRegion: region,
		})
		if s.Web == nil {
			t.Fatalf("region %q: WebAddr set but no web server", region)
		}
		w := httptest.NewRecorder()
		s.Web.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusOK || w.Body.String() != "ok\n" {
			t.Fatalf("region %q: %d %q", region, w.Code, w.Body.String())
		}
		if got := w.Header().Get(proto.RegionHeader); got != region {
			t.Errorf("region %q: %s = %q, want %q", region, proto.RegionHeader, got, region)
		}
	}
}

func TestWebServerBounds(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{
		Addr:     "127.0.0.1:0",
		RoomsDir: t.TempDir(),
		WebAddr:  "127.0.0.1:0",
	})
	if s.Web == nil {
		t.Fatal("WebAddr set but s.Web is nil")
	}
	if s.Web.ReadHeaderTimeout != 10*time.Second || s.Web.IdleTimeout != 60*time.Second || s.Web.MaxHeaderBytes != 64<<10 {
		t.Errorf("Web bounds = (ReadHeader=%v Idle=%v MaxHeader=%d), want (10s, 60s, 65536)",
			s.Web.ReadHeaderTimeout, s.Web.IdleTimeout, s.Web.MaxHeaderBytes)
	}
}

// An inline host key (TUNN_HOST_KEY) must boot a server with no key file on
// disk, presenting exactly the supplied key; setting both path and PEM fails.
func TestHostKeyConfig(t *testing.T) {
	t.Parallel()
	hostKeyPEM, want := mintHostKeyPEM(t)
	dir := t.TempDir()
	s := newSSHTestServer(t, Config{RoomsDir: dir, HostKeyPEM: hostKeyPEM})
	if len(s.SSH.HostSigners) != 1 {
		t.Fatalf("HostSigners = %d; want 1", len(s.SSH.HostSigners))
	}
	got := s.SSH.HostSigners[0].PublicKey()
	if !bytes.Equal(got.Marshal(), want.PublicKey().Marshal()) {
		t.Fatalf("host key = %s; want %s", gossh.FingerprintSHA256(got), gossh.FingerprintSHA256(want.PublicKey()))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), "host_ed25519") {
			t.Fatalf("inline key wrote a key file: %s", e.Name())
		}
	}

	_, err = New(Config{
		RoomsDir:    t.TempDir(),
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		HostKeyPEM:  []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n"),
		Public:      "tunn.sh",
	})
	if err == nil || !strings.Contains(err.Error(), "HostKeyPath") {
		t.Fatalf("HostKeyPath + HostKeyPEM: err = %v; want conflict error", err)
	}
}

func TestSTUNServerLifecycleAndConfig(t *testing.T) {
	t.Parallel()
	t.Run("lifecycle", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{Addr: "127.0.0.1:0", RoomsDir: t.TempDir(), STUNAddr: "127.0.0.1:0"})
		if s.StunAddr == "" {
			t.Fatal("StunAddr is empty, want bound UDP address")
		}
		srvAddr, err := net.ResolveUDPAddr("udp", s.StunAddr)
		if err != nil {
			t.Fatalf("resolve %q: %v", s.StunAddr, err)
		}
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer pc.Close()

		mapped, err := stun.Bind(t.Context(), pc, srvAddr)
		if err != nil {
			t.Fatalf("Bind: %v", err)
		}
		ua := pc.LocalAddr().(*net.UDPAddr)
		ip, _ := netip.AddrFromSlice(ua.IP)
		want := netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port))
		if mapped != want {
			t.Errorf("mapped = %s, want %s", mapped, want)
		}
		s.Drain()
	})

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{Addr: "127.0.0.1:0", RoomsDir: t.TempDir()})
		if s.StunAddr != "" {
			t.Errorf("StunAddr = %q, want empty when disabled", s.StunAddr)
		}
		s.Drain()
	})

	t.Run("bad_addr", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		_, err := New(Config{
			Addr:        "127.0.0.1:0",
			HostKeyPath: filepath.Join(dir, "host_ed25519"),
			RoomsDir:    dir,
			STUNAddr:    "127.0.0.1:99999",
		})
		if err == nil {
			t.Fatal("New with bad STUNAddr: err = nil, want error")
		}
	})
}
