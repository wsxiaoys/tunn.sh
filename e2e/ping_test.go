// `tunn ping` end-to-end tests: the real `tunn` client binary runs the
// four-route diagnostic against a real target node over the in-process server,
// covering LAN direct (host), the in-room Peer Relay (via R) and the Central
// Relay, printing a --json comparison and a verdict.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/server"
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

// ping runs `tunn ping ... gpu` as the caller (wrapper ssh on PATH) and decodes
// the --json output.
func (m *directMesh) ping(home string, extra ...string) (pingJSON, result) {
	m.t.Helper()
	args := append([]string{"ping", "--relay", fmt.Sprintf("127.0.0.1:%d", m.callerPort), "--json"}, extra...)
	args = append(args, "gpu")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c := boundedCmd(ctx, clientBin, args...)
	c.Env = append(os.Environ(),
		"HOME="+home,
		"PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"),
		"TUNN_CACHE=",
		// The relay is a loopback edge: no STUN, so the WAN gather is skipped
		// (the LAN and central routes are unaffected).
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
	)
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
// real ssh. It proves the Peer Relay and Central Relay routes are measured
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
	return home
}

// TestPingLANAndCentral runs `tunn ping --json` on a LAN where the target is
// directly reachable: LAN direct and the Central Relay both answer, all four
// routes are reported, and the verdict names the direct route as fastest.
func TestPingLANAndCentral(t *testing.T) {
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
	central, ok := pj.routeByName("central")
	if !ok || central.Status != "ok" {
		t.Fatalf("central = %+v; want ok (stderr: %s)", central, res.stderr)
	}
	if !strings.Contains(pj.Verdict, "fastest:") || !strings.Contains(pj.Verdict, "direct-lan") {
		t.Fatalf("verdict = %q; want it to name direct-lan as fastest", pj.Verdict)
	}
}

// TestPingBwJSON measures throughput with --bw: the Central Relay route (always
// reachable here) reports non-zero upload and download MB/s.
func TestPingBwJSON(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	home := m.callerHome("")
	pj, res := m.ping(home, "--count", "2", "--bw")
	if res.code != 0 {
		t.Fatalf("tunn ping --bw: %+v\n%s", res, res.stderr)
	}
	central, ok := pj.routeByName("central")
	if !ok || central.Status != "ok" {
		t.Fatalf("central = %+v; want ok", central)
	}
	if central.UpMbs <= 0 || central.DownMbs <= 0 {
		t.Fatalf("central --bw up=%v down=%v; want both > 0", central.UpMbs, central.DownMbs)
	}
}

// TestPingPeerRelay proves the in-room Peer Relay route is measured on its own:
// the direct punch is shimmed to an unreachable candidate (no LAN/WAN win), yet
// the peer-relay route answers via the relay node R, and the central relay is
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
	central, _ := pj.routeByName("central")
	if central.Status != "ok" {
		t.Fatalf("central = %+v; want ok", central)
	}
}

// TestPingRacesUnreachableCandidates is the timing regression for the stall this
// route used to have: three unreachable private host candidates ahead of a
// working peer relay R and the central relay. The four routes still report, the
// peer-relay and central routes answer, connect_ms is populated for every route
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
	central, _ := pj.routeByName("central")
	if central.Status != "ok" {
		t.Fatalf("central = %+v; want ok", central)
	}
	// direct-lan dials the three unreachable hosts and fails, but must record
	// how long that took; peer-relay and central, which connected, must record
	// their handshake time too.
	lan, _ := pj.routeByName("direct-lan")
	if lan.Status != "failed" || lan.ConnectMs <= 0 {
		t.Fatalf("direct-lan = %+v; want failed with connect_ms > 0", lan)
	}
	if peer.ConnectMs <= 0 || central.ConnectMs <= 0 {
		t.Fatalf("peer/central connect_ms = %v/%v; want both > 0", peer.ConnectMs, central.ConnectMs)
	}
	if elapsed >= 9*time.Second {
		t.Fatalf("tunn ping took %s; want well below the serial 3 x 4s candidate stall", elapsed)
	}
}
