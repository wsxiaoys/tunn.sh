// Package testport provides collision-resilient loopback port allocation and
// bind-retry helpers for tests that must pass a port number to code under test
// (which cannot accept a pre-bound net.Listener or net.PacketConn).
package testport

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"
)

const (
	// maxUsablePort leaves room for port+1 derivations (e.g. panel port + exit proxy port).
	maxUsablePort = 65534

	// Default non-ephemeral probe window for platforms without
	// /proc/sys/net/ipv4/ip_local_port_range (macOS/Windows dynamic ports start at 49152).
	fallbackRangeLo = 20000
	fallbackRangeHi = 48000

	// Reserved default tunn panel/exit ports to avoid colliding with a running local instance.
	defaultPanelPort = 22879
	defaultExitPort  = 22880
)

type portRange struct {
	lo int
	hi int // inclusive
}

// candidateRanges returns port ranges outside the OS ephemeral port range so
// concurrent `net.Listen("tcp", "127.0.0.1:0")` calls or outbound connections
// will not steal a freshly probed port before the system under test binds it.
func candidateRanges() []portRange {
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range"); err == nil {
			var lo, hi int
			if _, err := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d %d", &lo, &hi); err == nil && lo > 0 && hi >= lo {
				var ranges []portRange
				if belowHi := min(lo-1, maxUsablePort); belowHi >= 1024 {
					ranges = append(ranges, portRange{lo: 1024, hi: belowHi})
				}
				if aboveLo := max(hi+1, 1024); aboveLo <= maxUsablePort {
					ranges = append(ranges, portRange{lo: aboveLo, hi: maxUsablePort})
				}
				if len(ranges) > 0 {
					return ranges
				}
			}
		}
	}
	return []portRange{{lo: fallbackRangeLo, hi: fallbackRangeHi}}
}

func randomPortFromRanges(ranges []portRange, pair bool) (int, bool) {
	total := 0
	for _, r := range ranges {
		hi := r.hi
		if pair && hi >= maxUsablePort {
			hi = maxUsablePort - 1
		}
		if hi >= r.lo {
			total += hi - r.lo + 1
		}
	}
	if total <= 0 {
		return 0, false
	}
	idx := rand.IntN(total)
	for _, r := range ranges {
		hi := r.hi
		if pair && hi >= maxUsablePort {
			hi = maxUsablePort - 1
		}
		if hi < r.lo {
			continue
		}
		span := hi - r.lo + 1
		if idx < span {
			return r.lo + idx, true
		}
		idx -= span
	}
	return 0, false
}

func isReservedDefault(port int, pair bool) bool {
	if port == defaultPanelPort || port == defaultExitPort {
		return true
	}
	if pair && (port+1 == defaultPanelPort || port+1 == defaultExitPort) {
		return true
	}
	return false
}

// FreeTCPPort returns an unused loopback TCP port in [1, 65534], preferring
// ports outside the OS ephemeral port range to minimize TOCTOU races.
func FreeTCPPort(t testing.TB) int {
	t.Helper()
	ranges := candidateRanges()
	for range 32 {
		port, ok := randomPortFromRanges(ranges, false)
		if !ok || port < 1 || port > maxUsablePort || isReservedDefault(port, false) {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			_ = ln.Close()
			return port
		}
	}
	for range 16 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("testport.FreeTCPPort: listen 127.0.0.1:0: %v", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		if port >= 1 && port <= maxUsablePort {
			return port
		}
	}
	t.Fatalf("testport.FreeTCPPort: failed to allocate loopback TCP port in [1, %d]", maxUsablePort)
	return 0
}

// FreeTCPPortPair returns a loopback TCP port p in [1, 65534] such that both
// 127.0.0.1:p and 127.0.0.1:(p+1) were simultaneously bindable.
func FreeTCPPortPair(t testing.TB) int {
	t.Helper()
	ranges := candidateRanges()
	for range 48 {
		port, ok := randomPortFromRanges(ranges, true)
		if !ok || port < 1 || port > maxUsablePort || isReservedDefault(port, true) {
			continue
		}
		ln1, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		ln2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port+1))
		if err != nil {
			_ = ln1.Close()
			continue
		}
		_ = ln2.Close()
		_ = ln1.Close()
		return port
	}
	for range 32 {
		ln1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("testport.FreeTCPPortPair: listen 127.0.0.1:0: %v", err)
		}
		port := ln1.Addr().(*net.TCPAddr).Port
		if port < 1 || port > maxUsablePort {
			_ = ln1.Close()
			continue
		}
		ln2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port+1))
		if err != nil {
			_ = ln1.Close()
			continue
		}
		_ = ln2.Close()
		_ = ln1.Close()
		return port
	}
	t.Fatalf("testport.FreeTCPPortPair: failed to allocate consecutive loopback TCP ports in [1, %d]", maxUsablePort)
	return 0
}

// FreeTCPAddr returns "127.0.0.1:<port>" using FreeTCPPort.
func FreeTCPAddr(t testing.TB) string {
	t.Helper()
	return fmt.Sprintf("127.0.0.1:%d", FreeTCPPort(t))
}

// FreeUDPPort returns an unused wildcard UDP port in [1, 65534], preferring
// ports outside the OS ephemeral port range to minimize TOCTOU races.
func FreeUDPPort(t testing.TB) int {
	t.Helper()
	ranges := candidateRanges()
	for range 32 {
		port, ok := randomPortFromRanges(ranges, false)
		if !ok || port < 1 || port > maxUsablePort || isReservedDefault(port, false) {
			continue
		}
		pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", port))
		if err == nil {
			_ = pc.Close()
			return port
		}
	}
	for range 16 {
		pc, err := net.ListenPacket("udp", ":0")
		if err != nil {
			t.Fatalf("testport.FreeUDPPort: listen udp :0: %v", err)
		}
		port := pc.LocalAddr().(*net.UDPAddr).Port
		_ = pc.Close()
		if port >= 1 && port <= maxUsablePort {
			return port
		}
	}
	t.Fatalf("testport.FreeUDPPort: failed to allocate UDP port in [1, %d]", maxUsablePort)
	return 0
}

// IsAddrInUse reports whether err indicates a port bind collision
// (POSIX EADDRINUSE or Windows WSAEADDRINUSE).
func IsAddrInUse(err error) bool {
	if err == nil {
		return false
	}
	return IsAddrInUseString(err.Error())
}

// IsAddrInUseString reports whether s contains a POSIX or Windows
// address-already-in-use bind error message.
func IsAddrInUseString(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "address already in use") ||
		strings.Contains(low, "only one usage of each socket address")
}

// RetryBind invokes fn up to attempts times (default 8 when attempts <= 0),
// retrying whenever fn returns an address-already-in-use error. Non-collision
// errors fail the test immediately.
func RetryBind[T any](t testing.TB, attempts int, fn func() (T, error)) T {
	t.Helper()
	if attempts <= 0 {
		attempts = 8
	}
	var lastErr error
	for range attempts {
		v, err := fn()
		if err == nil {
			return v
		}
		if !IsAddrInUse(err) {
			t.Fatalf("bind failed: %v", err)
		}
		lastErr = err
	}
	t.Fatalf("bind failed with address collision after %d attempts: %v", attempts, lastErr)
	var zero T
	return zero
}
