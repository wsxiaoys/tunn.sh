// Package testport provides collision-resilient loopback TCP/UDP port
// allocation and bind-retry helpers for tests and e2e harnesses that must pass
// a port number to code or child processes under test (which cannot accept a
// pre-bound net.Listener or net.PacketConn).
//
// Why sentinel blocks instead of `net.Listen(":0")`?
// A `:0` draw → read port → Close() → hand out is a TOCTOU race: the kernel
// can immediately hand the same ephemeral port to another `:0` bind or
// outbound connection in a concurrent `go test` process, causing spurious
// "bind: address already in use" flakes.
//
// Instead, testport resolves a private span *outside* the OS ephemeral port
// range (/proc/sys/net/ipv4/ip_local_port_range on Linux; below 49152 on
// macOS/Windows), claims one exclusive 256-port block per process by holding a
// TCP sentinel listener on index 0 of that block for the process lifetime, and
// deduplicates active draws in-process via a handed set. If a process exhausts
// its block or all blocks are taken by concurrent processes, Free* helpers
// fall back to non-ephemeral random probes (avoiding the sentinel span when
// possible) and finally `:0`.
package testport

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// TB is the minimal subset of testing.TB used by testport helpers, avoiding a
// direct import of the standard-library testing package so CLI tools (e.g.
// loadtest, qaharness) can use testport without registering global -test.*
// flags on flag.CommandLine.
type TB interface {
	Helper()
	Fatalf(format string, args ...any)
	Cleanup(func())
}

const (
	// blockBase is the fallback first port of block 0 when the host ephemeral
	// range cannot be read (macOS/Windows dynamic ports start at 49152).
	blockBase = 21000
	// blockSize is the number of ports per process block (index 0 is the claim sentinel).
	blockSize = 256
	// blockCount is how many concurrent test processes can hold disjoint blocks.
	blockCount = 40
	// minPort is the lowest non-privileged port handed out.
	minPort = 1024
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

var (
	claimOnce sync.Once
	block     int
	sentinel  net.Listener // holds this process's block for the process lifetime
	claimed   bool

	baseOnce    sync.Once
	basePort    = blockBase
	baseOutside bool // true when the entire block span lies outside the OS ephemeral range

	mu      sync.Mutex
	handed  = map[int]bool{}
	blockAt int // rolling offset in [0, blockSize-1) for Free* helpers
)

type portRange struct {
	lo int
	hi int // inclusive
}

// Layout reports the resolved block geometry: the first port of block 0, the
// ports per block, the number of blocks, and whether the whole span lies
// outside the kernel's ephemeral range.
func Layout() (base, size, count int, outsideEphemeralRange bool) {
	baseOnce.Do(resolveLayout)
	return basePort, blockSize, blockCount, baseOutside
}

func resolveLayout() {
	low, high, err := ephemeralRange()
	if err != nil {
		return // unknown host: keep blockBase, baseOutside stays false
	}
	span := blockCount * blockSize
	if b := low - span; b >= minPort {
		basePort, baseOutside = b, true
		return
	}
	if b := high + 1; b+span-1 <= maxUsablePort {
		basePort, baseOutside = b, true
	}
}

// ephemeralRange reads the Linux kernel's ephemeral port range ("low high").
func ephemeralRange() (low, high int, err error) {
	if runtime.GOOS != "linux" {
		return 0, 0, fmt.Errorf("testport: ephemeral range probe unsupported on %s", runtime.GOOS)
	}
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("testport: ip_local_port_range = %q", strings.TrimSpace(string(b)))
	}
	if low, err = strconv.Atoi(f[0]); err != nil {
		return 0, 0, err
	}
	if high, err = strconv.Atoi(f[1]); err != nil {
		return 0, 0, err
	}
	if low <= 0 || high < low {
		return 0, 0, fmt.Errorf("testport: invalid ip_local_port_range = %d %d", low, high)
	}
	return low, high, nil
}

// claim binds the first port of the lowest block no other process holds and
// keeps it bound for the process's lifetime.
func claim() {
	base, size, count, _ := Layout()
	for i := 0; i < count; i++ {
		s := base + i*size
		if isReservedDefault(s, false) {
			continue
		}
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s))
		if err != nil {
			continue
		}
		block, sentinel, claimed = i, l, true
		return
	}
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

// Get returns a loopback TCP port from this process's claimed block that is
// free right now. Call Release when the listener using it has stopped.
func Get() (int, error) {
	claimOnce.Do(claim)
	mu.Lock()
	defer mu.Unlock()
	if !claimed {
		for range 64 {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return 0, err
			}
			p := l.Addr().(*net.TCPAddr).Port
			_ = l.Close()
			if p >= minPort && p <= maxUsablePort && !handed[p] && !isReservedDefault(p, false) {
				handed[p] = true
				return p, nil
			}
		}
		return 0, fmt.Errorf("testport: ephemeral fallback exhausted")
	}
	base, size, _, _ := Layout()
	start := base + block*size
	for i := 1; i < size; i++ { // index 0 is the claim sentinel
		p := start + i
		if handed[p] || isReservedDefault(p, false) {
			continue
		}
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			continue
		}
		_ = l.Close()
		handed[p] = true
		return p, nil
	}
	return 0, fmt.Errorf("testport: block %d..%d exhausted", start+1, start+size-1)
}

// Release returns p to this process's pool so a later draw may reuse it.
func Release(p int) {
	mu.Lock()
	delete(handed, p)
	mu.Unlock()
}

// InUse reports how many ports are currently handed out by this process.
func InUse() int {
	mu.Lock()
	defer mu.Unlock()
	return len(handed)
}

// candidateRanges returns non-ephemeral fallback port ranges, excluding the
// sentinel block span [base, base+count*size-1] when other non-ephemeral room
// exists so fallback draws avoid colliding with sibling processes' blocks.
func candidateRanges() []portRange {
	var raw []portRange
	if lo, hi, err := ephemeralRange(); err == nil {
		if belowHi := min(lo-1, maxUsablePort); belowHi >= minPort {
			raw = append(raw, portRange{lo: minPort, hi: belowHi})
		}
		if aboveLo := max(hi+1, minPort); aboveLo <= maxUsablePort {
			raw = append(raw, portRange{lo: aboveLo, hi: maxUsablePort})
		}
	}
	if len(raw) == 0 {
		raw = []portRange{{lo: fallbackRangeLo, hi: fallbackRangeHi}}
	}

	base, size, count, _ := Layout()
	spanLo, spanHi := base, base+count*size-1
	var trimmed []portRange
	for _, r := range raw {
		if r.hi < spanLo || r.lo > spanHi {
			trimmed = append(trimmed, r)
			continue
		}
		if r.lo < spanLo {
			trimmed = append(trimmed, portRange{lo: r.lo, hi: spanLo - 1})
		}
		if r.hi > spanHi {
			trimmed = append(trimmed, portRange{lo: spanHi + 1, hi: r.hi})
		}
	}
	if len(trimmed) > 0 {
		return trimmed
	}
	return raw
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

// FreeTCPPort returns an unused loopback TCP port in [1, 65534], drawing from
// this process's claimed non-ephemeral sentinel block with in-process
// deduplication and releasing it via t.Cleanup.
func FreeTCPPort(t TB) int {
	t.Helper()
	claimOnce.Do(claim)

	mu.Lock()
	if claimed {
		base, size, _, _ := Layout()
		start := base + block*size
		usable := size - 1
		for step := 0; step < usable; step++ {
			off := (blockAt + step) % usable
			p := start + 1 + off
			if handed[p] || isReservedDefault(p, false) {
				continue
			}
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if err != nil {
				continue
			}
			_ = ln.Close()
			handed[p] = true
			blockAt = (off + 1) % usable
			mu.Unlock()
			t.Cleanup(func() { Release(p) })
			return p
		}
	}
	ranges := candidateRanges()
	for range 32 {
		p, ok := randomPortFromRanges(ranges, false)
		if !ok || p < 1 || p > maxUsablePort || handed[p] || isReservedDefault(p, false) {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			_ = ln.Close()
			handed[p] = true
			mu.Unlock()
			t.Cleanup(func() { Release(p) })
			return p
		}
	}
	for range 16 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			mu.Unlock()
			t.Fatalf("testport.FreeTCPPort: listen 127.0.0.1:0: %v", err)
		}
		p := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		if p >= 1 && p <= maxUsablePort && !handed[p] && !isReservedDefault(p, false) {
			handed[p] = true
			mu.Unlock()
			t.Cleanup(func() { Release(p) })
			return p
		}
	}
	mu.Unlock()
	t.Fatalf("testport.FreeTCPPort: failed to allocate loopback TCP port in [1, %d]", maxUsablePort)
	return 0
}

// FreeTCPPortPair returns a loopback TCP port p in [1, 65534] such that both
// 127.0.0.1:p and 127.0.0.1:(p+1) were simultaneously bindable, reserving both
// in-process and releasing them via t.Cleanup.
func FreeTCPPortPair(t TB) int {
	t.Helper()
	claimOnce.Do(claim)

	mu.Lock()
	if claimed {
		base, size, _, _ := Layout()
		start := base + block*size
		usablePairs := size - 2 // i in [1, size-2] so i+1 <= size-1
		for step := 0; step < usablePairs; step++ {
			off := (blockAt + step) % usablePairs
			p := start + 1 + off
			if handed[p] || handed[p+1] || isReservedDefault(p, true) {
				continue
			}
			ln1, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if err != nil {
				continue
			}
			ln2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p+1))
			if err != nil {
				_ = ln1.Close()
				continue
			}
			_ = ln2.Close()
			_ = ln1.Close()
			handed[p] = true
			handed[p+1] = true
			blockAt = (off + 2) % (size - 1)
			mu.Unlock()
			t.Cleanup(func() {
				Release(p)
				Release(p + 1)
			})
			return p
		}
	}
	ranges := candidateRanges()
	for range 48 {
		p, ok := randomPortFromRanges(ranges, true)
		if !ok || p < 1 || p > maxUsablePort || handed[p] || handed[p+1] || isReservedDefault(p, true) {
			continue
		}
		ln1, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			continue
		}
		ln2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p+1))
		if err != nil {
			_ = ln1.Close()
			continue
		}
		_ = ln2.Close()
		_ = ln1.Close()
		handed[p] = true
		handed[p+1] = true
		mu.Unlock()
		t.Cleanup(func() {
			Release(p)
			Release(p + 1)
		})
		return p
	}
	for range 32 {
		ln1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			mu.Unlock()
			t.Fatalf("testport.FreeTCPPortPair: listen 127.0.0.1:0: %v", err)
		}
		p := ln1.Addr().(*net.TCPAddr).Port
		if p < 1 || p > maxUsablePort || handed[p] || handed[p+1] || isReservedDefault(p, true) {
			_ = ln1.Close()
			continue
		}
		ln2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p+1))
		if err != nil {
			_ = ln1.Close()
			continue
		}
		_ = ln2.Close()
		_ = ln1.Close()
		handed[p] = true
		handed[p+1] = true
		mu.Unlock()
		t.Cleanup(func() {
			Release(p)
			Release(p + 1)
		})
		return p
	}
	mu.Unlock()
	t.Fatalf("testport.FreeTCPPortPair: failed to allocate consecutive loopback TCP ports in [1, %d]", maxUsablePort)
	return 0
}

// FreeTCPAddr returns "127.0.0.1:<port>" using FreeTCPPort.
func FreeTCPAddr(t TB) string {
	t.Helper()
	return fmt.Sprintf("127.0.0.1:%d", FreeTCPPort(t))
}

// FreeUDPPort returns an unused wildcard UDP port in [1, 65534], drawing from
// this process's claimed non-ephemeral sentinel block with in-process
// deduplication and releasing it via t.Cleanup.
func FreeUDPPort(t TB) int {
	t.Helper()
	claimOnce.Do(claim)

	mu.Lock()
	if claimed {
		base, size, _, _ := Layout()
		start := base + block*size
		usable := size - 1
		for step := 0; step < usable; step++ {
			off := (blockAt + step) % usable
			p := start + 1 + off
			if handed[p] || isReservedDefault(p, false) {
				continue
			}
			pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", p))
			if err != nil {
				continue
			}
			_ = pc.Close()
			handed[p] = true
			blockAt = (off + 1) % usable
			mu.Unlock()
			t.Cleanup(func() { Release(p) })
			return p
		}
	}
	ranges := candidateRanges()
	for range 32 {
		p, ok := randomPortFromRanges(ranges, false)
		if !ok || p < 1 || p > maxUsablePort || handed[p] || isReservedDefault(p, false) {
			continue
		}
		pc, err := net.ListenPacket("udp", fmt.Sprintf(":%d", p))
		if err == nil {
			_ = pc.Close()
			handed[p] = true
			mu.Unlock()
			t.Cleanup(func() { Release(p) })
			return p
		}
	}
	for range 16 {
		pc, err := net.ListenPacket("udp", ":0")
		if err != nil {
			mu.Unlock()
			t.Fatalf("testport.FreeUDPPort: listen udp :0: %v", err)
		}
		p := pc.LocalAddr().(*net.UDPAddr).Port
		_ = pc.Close()
		if p >= 1 && p <= maxUsablePort && !handed[p] && !isReservedDefault(p, false) {
			handed[p] = true
			mu.Unlock()
			t.Cleanup(func() { Release(p) })
			return p
		}
	}
	mu.Unlock()
	t.Fatalf("testport.FreeUDPPort: failed to allocate UDP port in [1, %d]", maxUsablePort)
	return 0
}

// FreeUDPAddr returns "127.0.0.1:<port>" using FreeUDPPort.
func FreeUDPAddr(t TB) string {
	t.Helper()
	return fmt.Sprintf("127.0.0.1:%d", FreeUDPPort(t))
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
func RetryBind[T any](t TB, attempts int, fn func() (T, error)) T {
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
