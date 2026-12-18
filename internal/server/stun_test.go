package server

import (
	"net"
	"net/netip"
	"path/filepath"
	"testing"

	"tunn.sh/internal/x/stun"
)

// newStunTestServer builds a server with a STUN listener on an ephemeral
// loopback port and returns it with the resolved STUN address.
func newStunTestServer(t *testing.T, stunAddr string) *Server {
	t.Helper()
	dir := t.TempDir()
	s, err := New(Config{
		Addr:        "127.0.0.1:0",
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    dir,
		STUNAddr:    stunAddr,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func localAddrPort(t *testing.T, pc net.PacketConn) netip.AddrPort {
	t.Helper()
	ua, ok := pc.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("local addr %T, want *net.UDPAddr", pc.LocalAddr())
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok {
		t.Fatalf("bad local IP %v", ua.IP)
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port))
}

// TestSTUNServerLifecycle: with STUNAddr set the server binds a UDP socket at
// startup, serves real Binding requests, and shuts the listener down on Drain
// without hanging.
func TestSTUNServerLifecycle(t *testing.T) {
	t.Parallel()
	s := newStunTestServer(t, "127.0.0.1:0")
	if s.StunAddr == "" {
		t.Fatal("StunAddr is empty, want the bound UDP address")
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
	if want := localAddrPort(t, pc); mapped != want {
		t.Errorf("mapped = %s, want %s", mapped, want)
	}

	s.Drain()
}

// TestSTUNServerDisabled: with STUNAddr empty no socket is bound and Serve is
// not started.
func TestSTUNServerDisabled(t *testing.T) {
	t.Parallel()
	s := newStunTestServer(t, "")
	if s.StunAddr != "" {
		t.Errorf("StunAddr = %q, want empty when disabled", s.StunAddr)
	}
	s.Drain()
}

// TestSTUNServerBadAddr: a bad STUN address fails startup rather than being
// discovered at first use.
func TestSTUNServerBadAddr(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, err := New(Config{
		Addr:        "127.0.0.1:0",
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    dir,
		STUNAddr:    "127.0.0.1:99999",
	})
	if err == nil {
		t.Fatal("New with a bad STUNAddr: err = nil, want error")
	}
}
