package testport

import (
	"errors"
	"fmt"
	"net"
	"testing"
)

func TestFreePorts(t *testing.T) {
	t.Parallel()

	p := FreeTCPPort(t)
	if p < 1 || p > maxUsablePort {
		t.Fatalf("FreeTCPPort = %d, want [1, %d]", p, maxUsablePort)
	}

	pair := FreeTCPPortPair(t)
	if pair < 1 || pair > maxUsablePort {
		t.Fatalf("FreeTCPPortPair = %d, want [1, %d]", pair, maxUsablePort)
	}

	addr := FreeTCPAddr(t)
	if _, _, err := net.SplitHostPort(addr); err != nil {
		t.Fatalf("FreeTCPAddr(%q): %v", addr, err)
	}

	up := FreeUDPPort(t)
	if up < 1 || up > maxUsablePort {
		t.Fatalf("FreeUDPPort = %d, want [1, %d]", up, maxUsablePort)
	}
}

func TestIsAddrInUse(t *testing.T) {
	t.Parallel()
	if IsAddrInUse(nil) {
		t.Fatal("IsAddrInUse(nil) = true")
	}
	for _, msg := range []string{
		"listen tcp 127.0.0.1:1234: bind: address already in use",
		"listen udp :1234: bind: Only one usage of each socket address (protocol/network address/port) is normally permitted.",
	} {
		if !IsAddrInUse(errors.New(msg)) {
			t.Errorf("IsAddrInUse(%q) = false, want true", msg)
		}
	}
	if IsAddrInUse(errors.New("permission denied")) {
		t.Error("IsAddrInUse(permission denied) = true, want false")
	}
}

func TestRetryBind(t *testing.T) {
	t.Parallel()
	holder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()

	calls := 0
	ln := RetryBind(t, 5, func() (net.Listener, error) {
		calls++
		if calls < 3 {
			return net.Listen("tcp", holder.Addr().String())
		}
		return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", FreeTCPPort(t)))
	})
	defer ln.Close()
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}
