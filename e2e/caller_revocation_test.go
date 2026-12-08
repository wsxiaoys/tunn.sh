package e2e

import (
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

// callerSweepInterval is the edges' sweep of live caller sessions
// (internal/server callerSweepInterval).
const callerSweepInterval = 5 * time.Second

// echoes types a fresh marker line into the live session and waits up to d
// for it to come back: output still flows.
func (l *liveSSH) echoes(t *testing.T, what string, d time.Duration) {
	t.Helper()
	line := randomMarker(t) + "\n"
	l.stdin.WriteString(line)
	pollUntil(t, what+": the live session to echo "+strings.TrimSpace(line), d,
		func() bool { return strings.Contains(l.out.String(), line) })
}

// fingerprintOf is the SHA256 fingerprint of member key k, as the edges log
// it.
func fingerprintOf(t *testing.T, k string) string {
	t.Helper()
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(k))
	if err != nil {
		t.Fatal(err)
	}
	return gossh.FingerprintSHA256(pk)
}

// callerHarness is the splice harness plus two non-admin callers of gpu:
// node peer, the caller revoked, and node watcher, an unrelated member whose
// session must survive.
type callerHarness struct {
	*spliceHarness
	peerKey, peerCfg   string
	watchKey, watchCfg string
}

func newCallerHarness(t *testing.T) *callerHarness {
	t.Helper()
	h := &callerHarness{spliceHarness: newSpliceHarness(t)}
	var peerFile, watchFile string
	peerFile, h.peerKey = h.keyFile("peer")
	watchFile, h.watchKey = h.keyFile("watcher")
	h.peerCfg = h.callerConfig("peer", peerFile)
	h.watchCfg = h.callerConfig("watcher", watchFile)
	if _, err := h.st.AddMember(h.room, h.watchKey, "watcher", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	h.waitCaller(h.watchCfg, "watcher")
	return h
}

// seedPeer (re)adds node peer to the room and waits until it reaches gpu.
func (h *callerHarness) seedPeer() {
	h.t.Helper()
	if _, err := h.st.AddMember(h.room, h.peerKey, "peer", store.Access{Node: true}); err != nil {
		h.t.Fatal(err)
	}
	h.waitCaller(h.peerCfg, "peer")
}

// waitCaller waits until the caller with ssh config cfg reaches gpu: the
// node learns a new caller key from its room.changed, asynchronously.
func (h *callerHarness) waitCaller(cfg, name string) {
	h.t.Helper()
	pollUntil(h.t, name+" to reach gpu", 20*time.Second, func() bool {
		r := h.runAs(cfg, nil, "-J", "tunnsrv-b", "gpu.tunn", "echo in")
		return r.code == 0 && r.stdout == "in\n"
	})
}

// Revoking a caller in the admin TUI ends its live `ssh -J` session within
// spliceTeardownBound, wherever the session and the revocation are: the
// session on A spliced to gpu on B and revoked on B (A learns it by
// room.changed), the session on B revoked on B, and the session on A
// revoked on A. The edge that granted the session closes it and logs why;
// an unrelated member's live session and the admin's are untouched; and a
// new connect by the revoked caller is refused.
func TestSpliceCallerRevocation(t *testing.T) {
	h := newCallerHarness(t)
	watcher := h.startLiveSSHAs(h.watchCfg, "tunnsrv")
	admin := h.startLiveSSH()
	fp := fingerprintOf(t, h.peerKey)
	revoked := `msg="ssh -J caller revoked" fp=` + fp

	for _, c := range []struct{ session, tui string }{
		{"tunnsrv", "tunnsrv-b"},
		{"tunnsrv-b", "tunnsrv-b"},
		{"tunnsrv", "tunnsrv"},
	} {
		what := "session on " + c.session + ", revoked on " + c.tui
		h.seedPeer()
		peer := h.startLiveSSHAs(h.peerCfg, c.session)
		peer.echoes(t, what, 5*time.Second)
		granting := h.logs[edgeA]
		if c.session == "tunnsrv-b" {
			granting = h.logs[edgeB]
		}
		logged := strings.Count(granting.String(), revoked)

		// Nodes tab, by name: gpu, peer, watcher.
		at := h.openTUI(c.tui).confirm("jd", "Revoke peer?")
		if _, ok := peer.ended(time.Until(at.Add(spliceTeardownBound))); !ok {
			t.Errorf("%s: the revoked caller's live session outlived %v:\n%s", what, spliceTeardownBound, peer.out)
			continue
		}
		t.Logf("%s: session ended %v after the key press; the caller saw %q", what,
			time.Since(at).Round(time.Millisecond), lastLine(strings.TrimSpace(peer.out.String()), ""))
		// The edge logs the close before it ends the session, and the session's
		// end is the observable waited for just above; so by the time the caller
		// sees the close the line is already on its way out of the granting
		// edge's stdout, and only the harness copying that output into the
		// buffer is left to wait for. Wait for the one more occurrence this
		// iteration means — the revoked key is reused, so a line from an earlier
		// iteration must not satisfy the wait — and a line that never arrives
		// still fails.
		waitLogCount(t, granting, revoked, logged+1, spliceTeardownBound)
		if n := strings.Count(granting.String(), revoked); n != logged+1 {
			t.Errorf("%s: the granting edge logged the close %d times; want 1", what, n-logged)
		}

		watcher.echoes(t, what+": unrelated member", 5*time.Second)
		admin.echoes(t, what+": admin", 5*time.Second)

		r := h.runAs(h.peerCfg, nil, "-J", c.session, "gpu.tunn", "echo again")
		if r.code == 0 || !strings.Contains(r.stderr, "administratively prohibited") {
			t.Fatalf("%s: a new connect by the revoked caller: %+v; want refused", what, r)
		}
	}
}

// Redis stopped mid-session must not close a live caller session: the edge
// cannot read the room, which is no answer about the caller.
// Callers on both edges keep echoing through an outage longer than two
// sweep intervals — each edge logs that a re-check could not read
// the store and kept its sessions — and after Redis returns.
func TestSpliceCallerOutageKeepsSessions(t *testing.T) {
	h := newCallerHarness(t)
	h.seedPeer()
	sessions := map[string]*liveSSH{
		"peer on A":    h.startLiveSSHAs(h.peerCfg, "tunnsrv"),
		"peer on B":    h.startLiveSSHAs(h.peerCfg, "tunnsrv-b"),
		"watcher on A": h.startLiveSSHAs(h.watchCfg, "tunnsrv"),
	}

	h.mr.Close()
	down := time.Now()
	for time.Since(down) < 2*callerSweepInterval+time.Second {
		for what, s := range sessions {
			s.echoes(t, what+" with Redis down", 5*time.Second)
		}
	}
	for i, l := range h.logs {
		if !strings.Contains(l.String(), `msg="ssh -J re-check failed"`) || !strings.Contains(l.String(), "kept=") {
			t.Fatalf("edge %d logged no sweep that kept its sessions over the outage:\n%s", i, l)
		}
		t.Logf("edge %d: %d re-check(s) could not read the store and kept the sessions over %v of outage",
			i, strings.Count(l.String(), `msg="ssh -J re-check failed"`), time.Since(down).Round(time.Millisecond))
	}

	if err := h.mr.Restart(); err != nil {
		t.Fatal(err)
	}
	h.waitCaller(h.peerCfg, "peer, Redis back,")
	// Past the edges' resubscribe and resync, which re-check every session.
	back := time.Now()
	for time.Since(back) < 3*time.Second {
		for what, s := range sessions {
			s.echoes(t, what+" after Redis returned", 5*time.Second)
		}
	}
	for i, l := range h.logs {
		if strings.Contains(l.String(), `msg="ssh -J caller revoked"`) {
			t.Fatalf("edge %d closed a session over the outage:\n%s", i, l)
		}
	}
}
