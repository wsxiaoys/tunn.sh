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
// block below the kernel's ephemeral range
// (/proc/sys/net/ipv4/ip_local_port_range, 32768+ on Linux): the kernel never
// auto-assigns a port below that range, so neither an outbound socket nor
// another :0 bind can steal one of ours. A process claims its block by binding
// the block's first port and holding it for the process's lifetime — the kernel
// is the arbiter, so two concurrent test processes always land on different
// blocks — and hands out the rest only after a bind proves each one free now
// (so a stray host listener is skipped, not handed out).
//
// Get ports for tests, Release them when the server bound to them is gone.
package port

import (
	"fmt"
	"net"
	"sync"
)

const (
	// blockBase is the first port of block 0, chosen below the kernel's
	// ephemeral range (32768+ on this host) so the kernel never allocates one
	// of our ports to an outbound socket or a peer's :0 draw.
	blockBase  = 21000
	blockSize  = 256 // ports per test process (index 0 is the claim sentinel)
	blockCount = 40  // concurrent test processes supported: 21000 .. 31239
)

var (
	claimOnce sync.Once
	block     int
	sentinel  net.Listener // holds this process's block, for the process's life
	claimed   bool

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
	base := blockBase + block*blockSize
	for i := 1; i < blockSize; i++ { // index 0 is the claim sentinel
		p := base + i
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
	return 0, fmt.Errorf("port: block %d..%d exhausted", base+1, base+blockSize-1)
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

// claim binds the first port of the lowest block no other process holds and
// keeps it bound for the process's lifetime. The kernel refuses the bind if a
// concurrent test process already owns that block, so blocks are handed out
// without cooperation.
func claim() {
	for i := 0; i < blockCount; i++ {
		s := blockBase + i*blockSize
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s))
		if err != nil {
			continue // another process holds the block (or a stray listener)
		}
		block, sentinel, claimed = i, l, true
		return
	}
	// Every block is taken (more than blockCount concurrent test processes):
	// fall back to block 0 and accept that the class's collisions are possible.
}
