package testport

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

func blockStart(t *testing.T) int {
	t.Helper()
	claimOnce.Do(claim)
	base, _, _, _ := Layout()
	return base + block*blockSize
}

func TestFreePorts(t *testing.T) {
	seen := map[int]bool{}
	record := func(p int, label string) {
		t.Helper()
		if p < 1 || p > maxUsablePort {
			t.Fatalf("%s = %d, want [1, %d]", label, p, maxUsablePort)
		}
		if isReservedDefault(p, false) {
			t.Fatalf("%s = %d, collided with reserved default port", label, p)
		}
		if seen[p] {
			t.Fatalf("%s returned duplicate port %d", label, p)
		}
		seen[p] = true
	}

	record(FreeTCPPort(t), "FreeTCPPort")

	pair := FreeTCPPortPair(t)
	record(pair, "FreeTCPPortPair[0]")
	record(pair+1, "FreeTCPPortPair[1]")

	addr := FreeTCPAddr(t)
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("FreeTCPAddr(%q): %v", addr, err)
	}
	ap, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("FreeTCPAddr port %q: %v", portStr, err)
	}
	record(ap, "FreeTCPAddr")

	record(FreeUDPPort(t), "FreeUDPPort")

	uaddr := FreeUDPAddr(t)
	_, uportStr, err := net.SplitHostPort(uaddr)
	if err != nil {
		t.Fatalf("FreeUDPAddr(%q): %v", uaddr, err)
	}
	up, err := strconv.Atoi(uportStr)
	if err != nil {
		t.Fatalf("FreeUDPAddr port %q: %v", uportStr, err)
	}
	record(up, "FreeUDPAddr")

	if got := InUse(); got < len(seen) {
		t.Fatalf("InUse() = %d, want >= %d", got, len(seen))
	}
}

func TestGetUniqueWithinBlock(t *testing.T) {
	base := blockStart(t)
	if !claimed {
		t.Skip("all blocks claimed by concurrent processes")
	}
	wantCount := 0
	for i := 1; i < blockSize; i++ {
		if !isReservedDefault(base+i, false) {
			wantCount++
		}
	}

	seen := map[int]bool{}
	for i := 0; i < wantCount; i++ {
		p, err := Get()
		if err != nil {
			t.Fatalf("Get #%d: %v", i, err)
		}
		if p <= base || p >= base+blockSize {
			t.Fatalf("Get returned %d, outside block %d..%d", p, base+1, base+blockSize-1)
		}
		if isReservedDefault(p, false) {
			t.Fatalf("Get returned reserved default port %d", p)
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

func TestBlockOutsideEphemeralRange(t *testing.T) {
	t.Parallel()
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

func TestBlocksProcessDisjoint(t *testing.T) {
	if os.Getenv("TUNN_PORT_CHILD") == "1" {
		p, err := Get()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("TUNN_PORT_CHILD_PORT=%d\n", p)
		return
	}
	first, err := Get()
	if err != nil {
		t.Fatal(err)
	}
	Release(first)
	if !claimed {
		t.Skip("all blocks claimed by concurrent processes")
	}
	base, _, count, _ := Layout()
	mine := base + block*blockSize
	cmd := exec.Command(os.Args[0], "-test.run=^TestBlocksProcessDisjoint$")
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
