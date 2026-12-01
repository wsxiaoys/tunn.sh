// Package port hands out loopback TCP ports for the e2e harness that no other
// test process can draw at the same time.
//
// A harness edge or relay runs as a separate process, so the harness chooses a
// port and the child binds it a moment later: a
// `net.Listen(":0")` → read the port → `Close()` → hand out the number is a
// TOCTOU that in-process bookkeeping cannot close, because the number is free
// for anyone the instant it closes and the kernel re-hands the same ephemeral
// port to the next :0 bind — including one in a concurrent `go test` (the
// release run, a dispatcher worker's own worktree). The duplicate draw reds the
// suite with "bind: address already in use" / "server did not start", a failure
// indistinguishable from a real regression.
//
// So the harness never draws from the ephemeral pool. Ports come from a private
// block placed *outside* the kernel's ephemeral range
// (/proc/sys/net/ipv4/ip_local_port_range), which Layout reads at first use: a
// port outside that range is never auto-assigned to an outbound socket or to
// another :0 draw, so one this package proved free stays free until the child
// binds it. A process claims its block by binding the block's first port and
// holding it for the process's lifetime — the kernel is the arbiter, so two
// concurrent test processes always land on different blocks — and hands out the
// rest only after a bind proves each one free now (so a stray host listener is
// skipped, not handed out).
//
// Where that range sits is a host property, not a constant: 32768+ on Linux, but
// a container or another kernel can set it differently, and a block that lands
// *inside* it silently loses the guarantee. So the range is read rather than
// assumed — the compiled-in default is only the fallback for a host where it
// cannot be read — and Layout reports whether the resolved block really sits
// outside it. The package's test asserts that, so the premise fails loudly
// instead of quietly degrading to the behaviour this package replaced.
//
// Get ports for tests, Release them when the server bound to them is gone.
package port

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
)

const (
	// blockBase is the first port of block 0 for a host whose ephemeral range
	// cannot be read (see resolveLayout); on a host that can, the block is
	// placed relative to that range instead.
	blockBase = 21000
	// blockSize is the ports per test process (index 0 is the claim sentinel).
	blockSize = 256
	// blockCount is how many concurrent test processes are supported.
	blockCount = 40
	// minPort is the lowest port handed out: below 1024 needs privileges the
	// harness does not have.
	minPort = 1024
)

var (
	claimOnce sync.Once
	block     int
	sentinel  net.Listener // holds this process's block, for the process's life
	claimed   bool

	baseOnce    sync.Once
	basePort    = blockBase
	baseOutside bool // the block span lies outside the kernel's ephemeral range

	mu     sync.Mutex
	handed = map[int]bool{}
)

// Get returns a loopback TCP port that only this process can draw and that is
// free right now.
func Get() (int, error) {
	claimOnce.Do(claim)
	mu.Lock()
	defer mu.Unlock()
	if !claimed {
		// More than blockCount concurrent test processes: fall back to the
		// pre-block ephemeral draw, which is no worse than the old harness.
		for {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return 0, err
			}
			p := l.Addr().(*net.TCPAddr).Port
			l.Close()
			if !handed[p] {
				handed[p] = true
				return p, nil
			}
		}
	}
	base, _, _, _ := Layout()
	start := base + block*blockSize
	for i := 1; i < blockSize; i++ { // index 0 is the claim sentinel
		p := start + i
		if handed[p] {
			continue
		}
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			continue // held right now (a stray listener): try the next one
		}
		l.Close()
		handed[p] = true
		return p, nil
	}
	return 0, fmt.Errorf("port: block %d..%d exhausted", start+1, start+blockSize-1)
}

// Release returns p to this process's block so a later Get may reuse it. Call
// it once the server bound to p has stopped, or a long run exhausts the block.
func Release(p int) {
	mu.Lock()
	delete(handed, p)
	mu.Unlock()
}

// InUse is how many of this process's block ports are handed out right now.
func InUse() int {
	mu.Lock()
	defer mu.Unlock()
	return len(handed)
}

// Layout reports the resolved block geometry: the first port of block 0, the
// ports per block, the number of blocks, and whether the whole span lies outside
// the kernel's ephemeral range. That last value is the premise this package
// rests on — a port inside the range can be auto-assigned to an outbound socket
// between the probe and the child's bind — so the test asserts it instead of
// trusting blockBase.
func Layout() (base, size, count int, outsideEphemeralRange bool) {
	baseOnce.Do(resolveLayout)
	return basePort, blockSize, blockCount, baseOutside
}

// resolveLayout places the block relative to the kernel's ephemeral range: below
// it when there is room, above it otherwise. Only a host whose range cannot be
// read keeps the compiled-in default, and then Layout reports that the premise
// does not hold. Runs once.
func resolveLayout() {
	low, high, err := ephemeralRange()
	if err != nil {
		return // unknown host: blockBase, baseOutside stays false
	}
	span := blockCount * blockSize
	if b := low - span; b >= minPort {
		basePort, baseOutside = b, true
		return
	}
	if b := high + 1; b+span-1 <= 65535 {
		basePort, baseOutside = b, true
	}
	// Neither side fits (a range covering most of the port space): keep the
	// default, and let Layout report that the premise does not hold here.
}

// ephemeralRange reads the kernel's ephemeral port range ("low high").
func ephemeralRange() (low, high int, err error) {
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("port: ip_local_port_range = %q", strings.TrimSpace(string(b)))
	}
	if low, err = strconv.Atoi(f[0]); err != nil {
		return 0, 0, err
	}
	if high, err = strconv.Atoi(f[1]); err != nil {
		return 0, 0, err
	}
	return low, high, nil
}

// claim binds the first port of the lowest block no other process holds and
// keeps it bound for the process's lifetime. The kernel refuses the bind if a
// concurrent test process already owns that block, so blocks are handed out
// without cooperation.
func claim() {
	base, _, count, _ := Layout()
	for i := 0; i < count; i++ {
		s := base + i*blockSize
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s))
		if err != nil {
			continue // another process holds the block (or a stray listener)
		}
		block, sentinel, claimed = i, l, true
		return
	}
	// Every block is taken (more than blockCount concurrent test processes):
	// leave claimed false, so Get falls back to the ephemeral draw — the
	// behaviour this package replaced, and no worse than it.
}
