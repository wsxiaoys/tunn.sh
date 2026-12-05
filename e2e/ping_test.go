// `tunn ping` end-to-end tests: the real `tunn` client binary runs the
// four-route diagnostic against a real target node over the in-process server,
// covering LAN direct (host), the in-room Peer Relay (via R) and the Relay,
// printing a --json comparison and a verdict.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/server"
	"tunn.sh/internal/stun"
)

// pingJSON mirrors dial.PingResult — the shape `tunn ping --json` prints.
type pingJSON struct {
	Target    string      `json:"target"`
	CallerNAT string      `json:"caller_nat"`
	NodeNAT   string      `json:"node_nat"`
	Region    string      `json:"region"`
	Routes    []pingRoute `json:"routes"`
	Verdict   string      `json:"verdict"`
}

type pingRoute struct {
	Route     string  `json:"route"`
	Status    string  `json:"status"`
	Detail    string  `json:"detail"`
	Count     int     `json:"count"`
	MinMs     float64 `json:"min_ms"`
	UpMbs     float64 `json:"up_mbs"`
	DownMbs   float64 `json:"down_mbs"`
	ConnectMs float64 `json:"connect_ms"`
}

// routeByName returns the route result with the given name.
func (p pingJSON) routeByName(name string) (pingRoute, bool) {
	for _, r := range p.Routes {
		if r.Route == name {
			return r, true
		}
	}
	return pingRoute{}, false
}

// measuredFastest returns the ok route with the lowest measured min RTT,
// replicating dial.verdict's ranking (status ok only; strict <, so on an exact
// tie the earlier route in the report wins).
func (p pingJSON) measuredFastest() (pingRoute, bool) {
	var best pingRoute
	found := false
	for _, r := range p.Routes {
		if r.Status != "ok" {
			continue
		}
		if !found || r.MinMs < best.MinMs {
			best, found = r, true
		}
	}
	return best, found
}

// ping runs `tunn ping ... gpu` as the caller (wrapper ssh on PATH) with STUN
// disabled and decodes the --json output.
func (m *directMesh) ping(home string, extra ...string) (pingJSON, result) {
	m.t.Helper()
	return m.pingEnv(home, []string{
		// The relay is a loopback edge: no STUN, so the WAN gather is skipped
		// (the LAN and relay routes are unaffected).
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
	}, extra...)
}

// pingEnv is ping with caller-supplied environment overrides (e.g. a pair of
// local fake STUN servers to drive NAT classification).
func (m *directMesh) pingEnv(home string, extraEnv []string, extra ...string) (pingJSON, result) {
	m.t.Helper()
	args := append([]string{"ping", "--relay", fmt.Sprintf("127.0.0.1:%d", m.callerPort), "--json"}, extra...)
	args = append(args, "gpu")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c := boundedCmd(ctx, clientBin, args...)
	env := []string{
		"HOME=" + home,
		"PATH=" + filepath.Join(home, "bin") + ":" + os.Getenv("PATH"),
		"TUNN_CACHE=",
	}
	env = append(env, extraEnv...)
	// A shim home fakes the per-call `ssh punch`, which the persistent signal
	// stream bypasses: force the legacy path there (see signalOffMark).
	env = append(env, signalEnv(home)...)
	c.Env = append(os.Environ(), env...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	res := finish(m.t, c, "tunn ping", args, &out, &errb)
	var pj pingJSON
	if res.code == 0 {
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &pj); err != nil {
			m.t.Fatalf("tunn ping --json: %v\n%s", err, res.stdout)
		}
	}
	return pj, res
}

// pingShimHome is a caller HOME whose `ssh` answers `punch` with a single
// unreachable (TEST-NET-1) candidate — the symmetric-NAT case, so no direct
// route can win — and delegates everything else (resolve, relay, diag) to the
// real ssh. It proves the Peer Relay and relay routes are measured
// independently of the direct ones.
func (m *directMesh) pingShimHome(t *testing.T) string {
	t.Helper()
	return m.pingShimHomeCands(t, `[{"type":"host","host":"192.0.2.1","port":9}]`)
}

// pingShimHomeCands is pingShimHome with an explicit punch candidate list, so a
// test can hand the caller several unreachable private host candidates ahead of
// a working relay (the false-failure and stall this route used to have).
func (m *directMesh) pingShimHomeCands(t *testing.T, candsJSON string) string {
	t.Helper()
	home := m.callerHome("")
	cfgPath := filepath.Join(home, ".ssh", "config")
	real, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	impostorPub, err := os.ReadFile(m.newKey("impostor") + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	resp := fmt.Sprintf(`{"ok":true,"host_key":%q,"candidates":%s}`,
		strings.TrimSpace(string(impostorPub)), candsJSON)
	shim := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = punch ]; then cat >/dev/null; printf '%s\\n' " + shQuote(resp) + "; exit 0; fi\n" +
		"done\n" +
		"exec " + shQuote(real) + " -F " + shQuote(cfgPath) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "ssh"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	// A shim home fakes the per-call `ssh punch`, which the signal stream
	// bypasses: keep this home on the legacy path (see signalOffMark).
	markSignalOff(t, home)
	return home
}

// TestPingLANAndRelay runs `tunn ping --json` on a LAN where the target is
// directly reachable: LAN direct and the relay both answer, all four
// routes are reported, and the verdict names the fastest *measured* route.
//
// It deliberately does not require direct-lan to win: in this harness both the
// LAN candidate (the host's own address) and the relay (a loopback edge) are
// host-local, so their min RTTs sit tens of microseconds apart and the absolute
// winner is a sub-millisecond coin flip under CPU load (measured: relay ~0.2ms
// vs direct-lan 0.35-6ms on a loaded 4-CPU host). Pinning "direct-lan is
// fastest" here would be asserting the machine's scheduler, not the product. So
// this asserts the deterministic, meaningful property instead — the verdict
// agrees with the measurements it just took. The fixed-ranking cases (direct-lan
// wins, relay wins, relay down) are covered deterministically by TestVerdict*
// in internal/dial with synthetic RTTs.
func TestPingLANAndRelay(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	home := m.callerHome("")
	pj, res := m.ping(home)
	if res.code != 0 {
		t.Fatalf("tunn ping: %+v\n%s", res, res.stderr)
	}
	if len(pj.Routes) != 4 {
		t.Fatalf("routes = %d, want 4: %+v", len(pj.Routes), pj.Routes)
	}
	lan, ok := pj.routeByName("direct-lan")
	if !ok || lan.Status != "ok" {
		t.Fatalf("direct-lan = %+v; want ok (stderr: %s)", lan, res.stderr)
	}
	relay, ok := pj.routeByName("relay")
	if !ok || relay.Status != "ok" {
		t.Fatalf("relay = %+v; want ok (stderr: %s)", relay, res.stderr)
	}
	// The verdict must name the fastest route the report actually measured (see
	// the doc comment: which route wins here is not pinnable, but the verdict
	// agreeing with the measurements is).
	want, ok := pj.measuredFastest()
	if !ok {
		t.Fatalf("no route reported ok: %+v", pj.Routes)
	}
	if !strings.Contains(pj.Verdict, "fastest: "+want.Route) {
		t.Fatalf("verdict = %q; want it to name %s, the fastest measured route (direct-lan %vms, relay %vms)",
			pj.Verdict, want.Route, lan.MinMs, relay.MinMs)
	}
}

// TestPingBwJSON measures throughput with --bw: the relay route (always
// reachable here) reports non-zero upload and download MB/s.
func TestPingBwJSON(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	home := m.callerHome("")
	pj, res := m.ping(home, "--count", "2", "--bw")
	if res.code != 0 {
		t.Fatalf("tunn ping --bw: %+v\n%s", res, res.stderr)
	}
	relay, ok := pj.routeByName("relay")
	if !ok || relay.Status != "ok" {
		t.Fatalf("relay = %+v; want ok", relay)
	}
	if relay.UpMbs <= 0 || relay.DownMbs <= 0 {
		t.Fatalf("relay --bw up=%v down=%v; want both > 0", relay.UpMbs, relay.DownMbs)
	}
}

// TestPingPeerRelay proves the in-room Peer Relay route is measured on its own:
// the direct punch is shimmed to an unreachable candidate (no LAN/WAN win), yet
// the peer-relay route answers via the relay node R, and the relay is
// still measured.
func TestPingPeerRelay(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	rn := m.addRoomNode(t, "relay1")
	m.startNode()
	m.startRoomNode(t, rn)

	home := m.pingShimHome(t)
	pj, res := m.ping(home, "--count", "2")
	if res.code != 0 {
		t.Fatalf("tunn ping: %+v\n%s", res, res.stderr)
	}
	peer, ok := pj.routeByName("peer-relay")
	if !ok || peer.Status != "ok" {
		t.Fatalf("peer-relay = %+v; want ok (stderr: %s)", peer, res.stderr)
	}
	if !strings.HasPrefix(peer.Detail, "via ") {
		t.Fatalf("peer-relay detail = %q; want \"via <R>\"", peer.Detail)
	}
	relay, _ := pj.routeByName("relay")
	if relay.Status != "ok" {
		t.Fatalf("relay = %+v; want ok", relay)
	}
}

// TestPingRacesUnreachableCandidates is the timing regression for the stall this
// route used to have: three unreachable private host candidates ahead of a
// working peer relay R and the relay. The four routes still report, the
// peer-relay and relay routes answer, connect_ms is populated for every route
// that attempted a session, and the whole run finishes far below the serial
// 3 x 4s a one-candidate-at-a-time LAN loop would cost.
func TestPingRacesUnreachableCandidates(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	rn := m.addRoomNode(t, "relay1")
	m.startNode()
	m.startRoomNode(t, rn)

	home := m.pingShimHomeCands(t, `[`+
		`{"type":"host","host":"192.0.2.1","port":9},`+
		`{"type":"host","host":"192.0.2.2","port":9},`+
		`{"type":"host","host":"192.0.2.3","port":9}]`)

	start := time.Now()
	pj, res := m.ping(home, "--count", "2")
	elapsed := time.Since(start)
	if res.code != 0 {
		t.Fatalf("tunn ping: %+v\n%s", res, res.stderr)
	}
	if len(pj.Routes) != 4 {
		t.Fatalf("routes = %d, want 4: %+v", len(pj.Routes), pj.Routes)
	}

	peer, ok := pj.routeByName("peer-relay")
	if !ok || peer.Status != "ok" {
		t.Fatalf("peer-relay = %+v; want ok (stderr: %s)", peer, res.stderr)
	}
	relay, _ := pj.routeByName("relay")
	if relay.Status != "ok" {
		t.Fatalf("relay = %+v; want ok", relay)
	}
	// direct-lan dials the three unreachable hosts and fails, but must record
	// how long that took; peer-relay and relay, which connected, must record
	// their handshake time too.
	lan, _ := pj.routeByName("direct-lan")
	if lan.Status != "failed" || lan.ConnectMs <= 0 {
		t.Fatalf("direct-lan = %+v; want failed with connect_ms > 0", lan)
	}
	if peer.ConnectMs <= 0 || relay.ConnectMs <= 0 {
		t.Fatalf("peer/relay connect_ms = %v/%v; want both > 0", peer.ConnectMs, relay.ConnectMs)
	}
	if elapsed >= 9*time.Second {
		t.Fatalf("tunn ping took %s; want well below the serial 3 x 4s candidate stall", elapsed)
	}
}

// TestPingTicketPersistsAcrossConsecutiveRuns verifies end-to-end that the
// TLS session ticket minted on a direct ping is preserved across consecutive
// `tunn ping` invocations (never wiped by Go crypto/tls's optimistic Put(nil)
// eviction on subsequent runs or racing unreachable candidates).
func TestPingTicketPersistsAcrossConsecutiveRuns(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "")
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	home := m.callerHome("")
	ticketPath := filepath.Join(home, ".cache", "tunn.sh", "ticket.json")

	readCount := func(run int) int {
		b, err := os.ReadFile(ticketPath)
		if err != nil {
			t.Fatalf("run %d: read %s: %v", run, ticketPath, err)
		}
		var f struct {
			Entries map[string]json.RawMessage `json:"entries"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatalf("run %d: parse %s: %v", run, ticketPath, err)
		}
		return len(f.Entries)
	}

	for run := 1; run <= 3; run++ {
		pj, res := m.ping(home, "--count", "2")
		if res.code != 0 {
			t.Fatalf("run %d: tunn ping: %+v\n%s", run, res, res.stderr)
		}
		lan, ok := pj.routeByName("direct-lan")
		if !ok || lan.Status != "ok" {
			t.Fatalf("run %d: direct-lan = %+v; want ok (stderr: %s)", run, lan, res.stderr)
		}
		if n := readCount(run); n == 0 {
			t.Fatalf("run %d: %s has 0 entries; ticket was evicted", run, ticketPath)
		}
	}
}

// fixedSTUNServer answers STUN Binding Requests on loopback with a fixed
// XOR-MAPPED-ADDRESS. Running two with differing ports makes stun.DetectNAT
// classify the caller as symmetric.
func fixedSTUNServer(t *testing.T, mapped netip.AddrPort) string {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			msg, err := stun.Decode(buf[:n])
			if err != nil || msg.Type != stun.BindingRequest {
				continue
			}
			_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), addr)
		}
	}()
	return pc.LocalAddr().String()
}

// pingCallerSymmetricShimHome returns a caller HOME whose ssh shim forwards
// resolve and punch to the real server+node, rewriting:
//   - resolve: node NAT -> "cone" and node's host candidates -> "srflx"
//   - punch:   caller's candidates -> an unusable TEST-NET-1 host candidate
//     (so the node's own servePunch spray cannot reach the caller), and the
//     node's returned host candidates -> "srflx".
//
// Together with a dual-STUN pair reporting differing mapped ports, this forces
// direct-wan to succeed solely via the symmetric caller's spray at the cone
// node's srflx plus the node's handleProbe pong to the observed source.
func (m *directMesh) pingCallerSymmetricShimHome(t *testing.T) string {
	t.Helper()
	home := m.callerHome("")
	cfgPath := filepath.Join(home, ".ssh", "config")
	real, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	realSSH := shQuote(real) + " -F " + shQuote(cfgPath)
	shim := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = resolve ]; then\n" +
		"    " + realSSH + " \"$@\" | sed -e 's/\"nat\":\"[^\"]*\",//g' -e 's/^{/{\"nat\":\"cone\",/' -e 's/\"type\":\"host\"/\"type\":\"srflx\"/g'\n" +
		"    exit $?\n" +
		"  fi\n" +
		"  if [ \"$a\" = punch ]; then\n" +
		"    sed 's/\"candidates\":\\[[^]]*\\]/\"candidates\":[{\"type\":\"host\",\"host\":\"192.0.2.1\",\"port\":9}]/' | " + realSSH + " \"$@\" | sed 's/\"type\":\"host\"/\"type\":\"srflx\"/g'\n" +
		"    exit $?\n" +
		"  fi\n" +
		"done\n" +
		"exec " + realSSH + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "ssh"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	markSignalOff(t, home)
	return home
}

// TestPingWANCallerSymmetricNodeCone proves end-to-end that a caller behind a
// symmetric NAT (no advertised srflx, unusable caller candidates) connects over
// direct-wan to a cone node: the caller sprays probes at the node's srflx, the
// node's handleProbe pongs the observed source, and the QUIC diag leg settles
// ok instead of being skipped as "caller symmetric NAT". The node here is
// loopback with no NAT filter, so this proves the permissive (unfiltered) case
// only — a port-restricted-cone node would still drop the caller's first punch.
func TestPingWANCallerSymmetricNodeCone(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	stun1 := fixedSTUNServer(t, netip.AddrPortFrom(netip.MustParseAddr("198.51.100.1"), 40001))
	stun2 := fixedSTUNServer(t, netip.AddrPortFrom(netip.MustParseAddr("198.51.100.1"), 40002))

	home := m.pingCallerSymmetricShimHome(t)
	pj, res := m.pingEnv(home, []string{
		"TUNN_STUN=" + stun1,
		"TUNN_STUN_SECONDARY=" + stun2,
	}, "--count", "2")
	if res.code != 0 {
		t.Fatalf("tunn ping: %+v\n%s", res, res.stderr)
	}
	if pj.CallerNAT != "symmetric" {
		t.Fatalf("caller_nat = %q; want symmetric (stderr: %s)", pj.CallerNAT, res.stderr)
	}
	if pj.NodeNAT != "cone" {
		t.Fatalf("node_nat = %q; want cone (stderr: %s)", pj.NodeNAT, res.stderr)
	}
	wan, ok := pj.routeByName("direct-wan")
	if !ok || wan.Status != "ok" || wan.Count < 1 {
		t.Fatalf("direct-wan = %+v; want ok with count >= 1 (stderr: %s)", wan, res.stderr)
	}
	lan, ok := pj.routeByName("direct-lan")
	if !ok || lan.Status != "skipped" {
		t.Fatalf("direct-lan = %+v; want skipped (only srflx candidates advertised)", lan)
	}
}
