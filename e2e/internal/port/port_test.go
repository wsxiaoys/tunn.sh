package port

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// blockStart is the first port of this process's block under the resolved
// layout, so the tests follow the host's geometry rather than the compiled-in
// default.
func blockStart(t *testing.T) int {
	t.Helper()
	claimOnce.Do(claim) // `block` is only set once claimed
	base, _, _, _ := Layout()
	return base + block*blockSize
}

// TestGetUniqueWithinBlock draws every usable port in the process's block and
// checks they are all distinct and all inside the block (never the sentinel).
func TestGetUniqueWithinBlock(t *testing.T) {
	base := blockStart(t)
	seen := map[int]bool{}
	for i := 0; i < blockSize-1; i++ {
		p, err := Get()
		if err != nil {
			t.Fatalf("Get #%d: %v", i, err)
		}
		if p <= base || p >= base+blockSize {
			t.Fatalf("Get returned %d, outside block %d..%d", p, base+1, base+blockSize-1)
		}
		if seen[p] {
			t.Fatalf("Get returned %d twice", p)
		}
		seen[p] = true
		t.Cleanup(func() { Release(p) })
	}
	if _, err := Get(); err == nil {
		t.Fatal("Get succeeded with an exhausted block")
	}
}

// TestReleaseReuses checks a released port is handed out again, so a long run
// does not exhaust the block.
func TestReleaseReuses(t *testing.T) {
	p, err := Get()
	if err != nil {
		t.Fatal(err)
	}
	Release(p)
	q, err := Get()
	if err != nil {
		t.Fatal(err)
	}
	if q != p {
		t.Fatalf("after Release(%d) the next Get returned %d, want %d", p, q, p)
	}
	t.Cleanup(func() { Release(q) })
}

// TestBlockOutsideEphemeralRange pins the premise the whole design rests on: the
// block must not overlap the kernel's ephemeral range, because a port inside it
// can be auto-assigned to an outbound socket between the probe in Get and the
// child's bind — i.e. exactly the TOCTOU this package exists to close. A host
// whose range moves under the block (a container, another kernel) must fail here
// rather than silently degrade.
func TestBlockOutsideEphemeralRange(t *testing.T) {
	low, high, err := ephemeralRange()
	if err != nil {
		t.Skipf("no readable ephemeral range on this host (%v): the block keeps its default", err)
	}
	base, size, count, outside := Layout()
	if !outside {
		t.Fatalf("Layout places the block inside/undetermined against the ephemeral range %d..%d (base %d)", low, high, base)
	}
	lo, hi := base, base+count*size-1
	if lo < minPort {
		t.Fatalf("block starts at %d, below minPort %d: binding it needs privileges", lo, minPort)
	}
	if lo <= high && hi >= low {
		t.Fatalf("block %d..%d overlaps the ephemeral range %d..%d", lo, hi, low, high)
	}
}

// TestBlocksProcessDisjoint is the class's regression test: a second test
// process must never draw from this process's block, which is exactly the
// cross-process duplicate draw that reds a concurrent `go test` run.
func TestBlocksProcessDisjoint(t *testing.T) {
	if os.Getenv("TUNN_PORT_CHILD") == "1" {
		p, err := Get()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("TUNN_PORT_CHILD_PORT=%d\n", p)
		return
	}
	first, err := Get() // make sure this process has claimed a block
	if err != nil {
		t.Fatal(err)
	}
	Release(first)
	base, _, count, _ := Layout()
	mine := base + block*blockSize
	cmd := exec.Command(os.Args[0], "-test.run=TestBlocksProcessDisjoint")
	cmd.Env = append(os.Environ(), "TUNN_PORT_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child test process: %v\n%s", err, out)
	}
	var childPort int
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "TUNN_PORT_CHILD_PORT="); ok {
			childPort, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	if childPort == 0 {
		t.Fatalf("child printed no port:\n%s", out)
	}
	childBlock := base + ((childPort-base)/blockSize)*blockSize
	if childPort < base || childPort >= base+count*blockSize {
		t.Fatalf("child drew port %d, outside the private range %d..%d",
			childPort, base, base+count*blockSize-1)
	}
	if childBlock == mine {
		t.Fatalf("child drew port %d from this process's block %d..%d (the cross-process collision)",
			childPort, mine+1, mine+blockSize-1)
	}
}
