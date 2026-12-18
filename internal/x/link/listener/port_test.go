package listener

import (
	"errors"
	"io"
	"net"
	"testing"

	"tunn.sh/internal/x/link"
)

func TestNewFixedPort(t *testing.T) {
	probe, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("probe udp :0: %v", err)
	}
	freePort := probe.LocalAddr().(*net.UDPAddr).Port
	_ = probe.Close()

	l, err := New(Config{
		HostKey:     hostKey(t),
		Port:        freePort,
		StunPrimary: "off",
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil {
		t.Fatalf("New(port=%d): %v", freePort, err)
	}
	defer l.Close()

	if l.Port() != freePort {
		t.Fatalf("l.Port() = %d, want %d", l.Port(), freePort)
	}
	if got := l.pc.LocalAddr().(*net.UDPAddr).Port; got != freePort {
		t.Fatalf("bound UDP socket port = %d, want %d", got, freePort)
	}
	for _, c := range l.Candidates() {
		if c.Type == "host" && c.Port != freePort {
			t.Errorf("host candidate port = %d, want %d (candidate %+v)", c.Port, freePort, c)
		}
	}
}

func TestNewFixedPortOccupiedFails(t *testing.T) {
	holder, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("holder udp :0: %v", err)
	}
	defer holder.Close()
	busyPort := holder.LocalAddr().(*net.UDPAddr).Port

	l, err := New(Config{
		HostKey:     hostKey(t),
		Port:        busyPort,
		StunPrimary: "off",
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err == nil {
		if l != nil {
			_ = l.Close()
		}
		t.Fatalf("New(occupied port=%d) succeeded, want error", busyPort)
	}
	if l != nil {
		_ = l.Close()
		t.Fatalf("New(occupied port=%d) returned non-nil Listener alongside error %v", busyPort, err)
	}
}

func TestNewDefaultPortRandom(t *testing.T) {
	l, err := New(Config{
		HostKey:     hostKey(t),
		StunPrimary: "off",
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil {
		t.Fatalf("New(port=0): %v", err)
	}
	if l == nil {
		t.Fatal("New(port=0) returned nil")
	}
	defer l.Close()

	if l.Port() <= 0 || l.Port() > 65535 {
		t.Fatalf("ephemeral l.Port() = %d, want 1..65535", l.Port())
	}
}

func TestNewInvalidPort(t *testing.T) {
	for _, bad := range []int{-1, 65536} {
		l, err := New(Config{
			HostKey:     hostKey(t),
			Port:        bad,
			StunPrimary: "off",
			DisableMDNS: true,
			Log:         io.Discard,
		})
		if err == nil {
			if l != nil {
				_ = l.Close()
			}
			t.Errorf("New(port=%d) succeeded, want error", bad)
		}
		if l != nil {
			_ = l.Close()
			t.Errorf("New(port=%d) returned non-nil Listener", bad)
		}
	}
}

// When Port == 0 and UDP bind fails (e.g. UDP-restricted host), New returns a
// non-nil relay-only Listener (Port() == 0, Candidates() == nil) whose resume
// manager and revocation still operate.
func TestNewPortZeroBindFailureReturnsRelayOnlyListener(t *testing.T) {
	l, err := New(Config{
		HostKey:     hostKey(t),
		Port:        0,
		StunPrimary: "off",
		DisableMDNS: true,
		ListenUDP: func(string, string) (net.PacketConn, error) {
			return nil, errors.New("udp restricted")
		},
		OnStream: echoStream,
		Log:      io.Discard,
	})
	if err != nil {
		t.Fatalf("New(port=0, bind failure) returned err = %v, want nil", err)
	}
	if l == nil {
		t.Fatal("New(port=0, bind failure) returned nil Listener, want relay-only Listener")
	}
	defer l.Close()

	if l.Port() != 0 {
		t.Fatalf("l.Port() = %d, want 0", l.Port())
	}
	if cands := l.Candidates(); cands != nil {
		t.Fatalf("l.Candidates() = %v, want nil", cands)
	}
	if !l.ResumeEnabled() {
		t.Fatal("l.ResumeEnabled() = false, want true in relay-only mode")
	}
	// Control-plane calls are safe and report direct links unavailable.
	if resp := l.HandlePunch(t.Context(), link.PunchReq{Token: "tok"}); resp.OK {
		t.Fatalf("HandlePunch on relay-only listener returned OK=true")
	}
	if resp, _, _ := l.HandleRelay(t.Context(), link.RelayControl{Role: "relay"}); resp.OK {
		t.Fatalf("HandleRelay on relay-only listener returned OK=true")
	}
	l.RotateTicketKey()
	l.CloseResumeByOwner("ssh:test")
}
