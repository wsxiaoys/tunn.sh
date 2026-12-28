package integration

import (
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Graceful drain on SIGTERM (M-edge-network Phase 4), on two real edges with
// real OpenSSH: the edge stops accepting, keeps its live streams (on the
// nodes it holds, and the caller streams it splices out) for up to the
// drain bound, and exits as soon as none is left.
const (
	// drainBound is the server's drainTimeout.
	drainBound = 8 * time.Second
	// killTimeout is the platform's kill_timeout: a drained edge must have
	// exited by then, or SIGKILL cuts it.
	killTimeout = 10 * time.Second
	// idleExitBound is the deploy-speed guarantee: with no live stream an
	// edge exits at once (measured in tens of ms), far under drainBound.
	idleExitBound = 1 * time.Second
	// nodeMoveBound bounds a node's move to the other edge once its edge
	// exited: the node's 1 s reconnect backoff plus a connect.
	nodeMoveBound = 15 * time.Second
)

// edgeExit is a SIGTERM'd edge process.
type edgeExit struct {
	sent time.Time
	done chan struct{}
	took time.Duration // SIGTERM → exit, once done
	code int
}

// terminate sends edge e SIGTERM and watches it exit.
func (h *spliceHarness) terminate(e int) *edgeExit {
	h.t.Helper()
	srv := h.srv[e]
	x := &edgeExit{sent: time.Now(), done: make(chan struct{})}
	if err := srv.Process.Signal(syscall.SIGTERM); err != nil {
		h.t.Fatal(err)
	}
	go func() {
		srv.Wait()
		x.took = time.Since(x.sent)
		x.code = srv.ProcessState.ExitCode()
		close(x.done)
	}()
	return x
}

func (x *edgeExit) exited() bool {
	select {
	case <-x.done:
		return true
	default:
		return false
	}
}

// wait waits until the edge exited, at most d after SIGTERM, and checks it
// exited cleanly.
func (x *edgeExit) wait(t *testing.T, d time.Duration) time.Duration {
	t.Helper()
	select {
	case <-x.done:
	case <-time.After(time.Until(x.sent.Add(d))):
		t.Fatalf("edge still running %v after SIGTERM", d)
	}
	if x.code != 0 {
		t.Fatalf("edge exited %d after SIGTERM; want 0", x.code)
	}
	return x.took
}

// echo writes a line to the live session and waits for it back.
func (l *liveSSH) echo(t *testing.T, line string) {
	t.Helper()
	fmt.Fprintln(l.stdin, line)
	waitLog(t, l.out, line+"\n", 5*time.Second)
}

// refusesNewWork checks a draining edge e takes no new connection: a new
// `ssh` to it fails at once, and, on A, its relay port is closed.
func (h *spliceHarness) refusesNewWork(e int) {
	h.t.Helper()
	alias := map[int]string{edgeA: "tunnsrv", edgeB: "tunnsrv-b"}[e]
	start := time.Now()
	r := h.run(nil, alias, "info")
	took := time.Since(start)
	if r.code == 0 || took > 5*time.Second {
		h.t.Fatalf("new ssh to the draining edge: code %d in %v (%q); want refused at once", r.code, took, r.stderr)
	}
	h.t.Logf("new ssh to the draining edge refused in %v", took.Round(time.Millisecond))
	if e == edgeA {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", h.web), 2*time.Second); err == nil {
			c.Close()
			h.t.Fatal("the draining edge's relay still accepts connections")
		}
	}
}

// moveNodeTo connects gpu to edge e and points its config at the other
// edge, so its next reconnect lands there (anycast, in production).
func (h *spliceHarness) moveNodeTo(e int) {
	h.t.Helper()
	h.stopNode()
	h.pointNodeAt(e, "")
	h.connectNode()
	h.pointNodeAt(1-e, "")
}

// reachableThroughB polls until gpu, its lease on B, answers `ssh -J` through
// B; it returns how long that took from since.
func (h *spliceHarness) reachableThroughB(since time.Time) time.Duration {
	h.t.Helper()
	pollUntil(h.t, "gpu reachable through B", nodeMoveBound, func() bool {
		r := h.run(nil, "-J", "tunnsrv-b", "gpu.tunn", "echo moved")
		return r.code == 0 && r.stdout == "moved\n"
	})
	return time.Since(since)
}

// An idle edge (a node tunnel, no live stream) exits at once on SIGTERM:
// deploys stay as fast as without a drain. Its node reconnects to the other
// edge.
func TestDrainIdleEdgeExitsAtOnce(t *testing.T) {
	t.Parallel()
	h := newSpliceHarness(t)
	h.moveNodeTo(edgeA)

	x := h.terminate(edgeA)
	took := x.wait(t, idleExitBound)
	t.Logf("idle edge exited %v after SIGTERM", took.Round(time.Millisecond))
	if !strings.Contains(h.logs[edgeA].String(), `msg="drain started" live_streams=0 local_streams=0 spliced_out=0 held_nodes=1 timeout=8s`) {
		t.Fatalf("A did not log its drain:\n%s", h.logs[edgeA])
	}
	t.Logf("node reachable through B %v after A exited", h.reachableThroughB(x.sent.Add(took)).Round(time.Millisecond))
}

// A live `ssh -J` session to a node the edge holds survives the edge's
// SIGTERM while the edge refuses new work; once the session ends the edge
// exits, well before the bound, and the node moves to the other edge.
func TestDrainWaitsForLocalSession(t *testing.T) {
	t.Parallel()
	h := newSpliceHarness(t)
	h.moveNodeTo(edgeA)
	live := h.startLiveSSHAs(h.adminCfg, "tunnsrv")

	x := h.terminate(edgeA)
	waitLog(t, h.logs[edgeA], `msg="drain started" live_streams=1 local_streams=1 spliced_out=0 held_nodes=1`, 5*time.Second)
	h.refusesNewWork(edgeA)
	time.Sleep(time.Until(x.sent.Add(1500 * time.Millisecond)))
	live.echo(t, "still-up")
	if x.exited() {
		t.Fatal("A exited with a live session")
	}
	h.waitLease(edgeA) // the node stays on A while it carries the session

	live.stdin.Close() // the session ends: cat exits
	ended := time.Now()
	if _, ok := live.ended(10 * time.Second); !ok {
		t.Fatal("the session did not end")
	}
	took := x.wait(t, drainBound-2*time.Second) // early, not at the bound
	t.Logf("drained edge exited %v after SIGTERM, %v after its last session ended",
		took.Round(time.Millisecond), x.sent.Add(took).Sub(ended).Round(time.Millisecond))
	t.Logf("node reachable through B %v after A exited", h.reachableThroughB(x.sent.Add(took)).Round(time.Millisecond))
}

// A caller on A whose node B holds is spliced out of A: that stream holds
// A's drain too, and keeps working until the bound, where A closes it and
// exits in time.
func TestDrainHoldsSplicedOutSessionToBound(t *testing.T) {
	t.Parallel()
	h := newSpliceHarness(t) // gpu on B
	live := h.startLiveSSHAs(h.adminCfg, "tunnsrv")

	x := h.terminate(edgeA)
	waitLog(t, h.logs[edgeA], `msg="drain started" live_streams=1 local_streams=0 spliced_out=1 held_nodes=0`, 5*time.Second)
	h.refusesNewWork(edgeA)
	for _, at := range []time.Duration{1500 * time.Millisecond, drainBound - 2*time.Second} {
		time.Sleep(time.Until(x.sent.Add(at)))
		live.echo(t, fmt.Sprintf("up-at-%v", at))
		if x.exited() {
			t.Fatalf("A exited before the bound, at %v", x.took)
		}
	}
	took := x.wait(t, killTimeout)
	if took < drainBound-500*time.Millisecond {
		t.Fatalf("A exited %v after SIGTERM; want at the %v bound", took, drainBound)
	}
	if !strings.Contains(h.logs[edgeA].String(), `msg="drain timeout reached" timeout=8s live_streams=1`) {
		t.Fatalf("A did not log the bound:\n%s", h.logs[edgeA])
	}
	if _, ok := live.ended(5 * time.Second); !ok {
		t.Fatal("the session outlived A")
	}
	t.Logf("edge with a spliced-out session exited %v after SIGTERM", took.Round(time.Millisecond))
	// B, and the node on it, are untouched.
	if r := h.run(nil, "-J", "tunnsrv-b", "gpu.tunn", "echo moved"); r.code != 0 || r.stdout != "moved\n" {
		t.Fatalf("gpu through B after A exited: %+v", r)
	}
}
