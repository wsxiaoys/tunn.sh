package ping

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"tunn.sh/internal/x/stun"
)

// ── Verdict & human/JSON formatting ──────────────────────────────────────────

func TestVerdict(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		routes       []RouteResult
		wantExact    string
		wantContains []string
	}{
		{
			name: "fastest_direct",
			routes: []RouteResult{
				{Route: RouteLAN, Status: StatusOK, MinMs: 2},
				{Route: RoutePeer, Status: StatusSkipped, Detail: "no peer relay available"},
				{Route: RouteRelay, Status: StatusOK, MinMs: 40},
			},
			wantContains: []string{"direct-lan", "20.0x faster"},
		},
		{
			name: "relay_fastest",
			routes: []RouteResult{
				{Route: RoutePeer, Status: StatusOK, MinMs: 60},
				{Route: RouteRelay, Status: StatusOK, MinMs: 20},
			},
			wantExact: "fastest: relay (20.0ms)",
		},
		{
			name: "relay_down",
			routes: []RouteResult{
				{Route: RouteLAN, Status: StatusOK, MinMs: 1},
				{Route: RouteRelay, Status: StatusFailed, Detail: "unreachable"},
			},
			wantContains: []string{"direct-lan", "unreachable"},
		},
		{
			name:         "nothing_answered",
			routes:       []RouteResult{{Route: RouteLAN, Status: StatusFailed, Detail: "unreachable"}},
			wantContains: []string{"no route"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := verdict(tc.routes)
			if tc.wantExact != "" && got != tc.wantExact {
				t.Fatalf("verdict = %q; want %q", got, tc.wantExact)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(got, sub) {
					t.Fatalf("verdict = %q; want substring %q", got, sub)
				}
			}
		})
	}
}

func sampleResult() PingResult {
	return PingResult{
		Target: "gpu", CallerNAT: "cone", NodeNAT: "cone", Region: "fra",
		Routes: []RouteResult{
			{Route: RouteLAN, Status: StatusOK, Detail: "10.0.0.5:53412", Count: 5, MinMs: 0.4, AvgMs: 0.6, P95Ms: 1.1, ConnectMs: 3.2},
			{Route: RouteWAN, Status: StatusSkipped, Detail: "node symmetric NAT"},
			{Route: RoutePeer, Status: StatusOK, Detail: "via mac", Count: 5, MinMs: 12.3, AvgMs: 15.1, P95Ms: 22.0, UpMbs: 3.2, DownMbs: 9.9, ConnectMs: 145.5},
			{Route: RouteRelay, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 41.0, AvgMs: 44.2, P95Ms: 60.5, ConnectMs: 210.0},
		},
		Verdict: "fastest: direct-lan (0.4ms vs relay 41.0ms, 102.5x faster)",
	}
}

func TestWriteHuman(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	sampleResult().WriteHuman(&b)
	out := b.String()
	for _, want := range []string{"tunn ping gpu", "you cone", "node cone",
		"direct-lan", "10.0.0.5:53412", "0.4 / 0.6 / 1.1", "direct-wan", "node symmetric NAT",
		"peer-relay", "via mac", "up/down MB/s", "3.2 / 9.9", "relay",
		"fastest: direct-lan"} {
		if !strings.Contains(out, want) {
			t.Fatalf("human output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "region") {
		t.Errorf("human output must not name a region:\n%s", out)
	}
	if strings.Contains(out, "connect") {
		t.Errorf("human output must not add a connect_ms column:\n%s", out)
	}
}

func TestWriteHumanNoBwOmitsColumn(t *testing.T) {
	t.Parallel()
	res := PingResult{
		Target: "gpu",
		Routes: []RouteResult{
			{Route: RouteLAN, Status: StatusOK, Detail: "10.0.0.5:53412", Count: 5, MinMs: 0.4, AvgMs: 0.6, P95Ms: 1.1},
			{Route: RouteRelay, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 41, AvgMs: 44, P95Ms: 60},
		},
		Verdict: "fastest: direct-lan (0.4ms vs relay 41.0ms, 102.5x faster)",
	}
	var b strings.Builder
	res.WriteHuman(&b)
	if strings.Contains(b.String(), "up/down MB/s") {
		t.Fatalf("human output should omit the bw column when no --bw ran:\n%s", b.String())
	}
}

func TestWriteJSONRoundTrips(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	if err := sampleResult().WriteJSON(&b); err != nil {
		t.Fatal(err)
	}
	var got PingResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(b.String())), &got); err != nil {
		t.Fatalf("json: %v\n%s", err, b.String())
	}
	if got.Target != "gpu" || got.CallerNAT != "cone" || len(got.Routes) != 4 {
		t.Fatalf("round-tripped = %+v", got)
	}
	if got.Routes[0].MinMs != 0.4 || got.Routes[2].DownMbs != 9.9 {
		t.Fatalf("round-tripped routes = %+v", got.Routes)
	}
	if got.Routes[0].ConnectMs != 3.2 || got.Routes[2].ConnectMs != 145.5 {
		t.Fatalf("round-tripped connect_ms = %+v", got.Routes)
	}
	if n := strings.Count(b.String(), "connect_ms"); n != 3 {
		t.Fatalf("connect_ms appeared %d times; want 3 (skipped route omits it):\n%s", n, b.String())
	}
}

func TestAmpPeerRelayFormattingAndVerdict(t *testing.T) {
	t.Parallel()
	ampRoutes := []RouteResult{
		{Route: RouteLAN, Status: StatusSkipped, Detail: "no host candidates"},
		{Route: RouteWAN, Status: StatusSkipped, Detail: "node symmetric NAT"},
		{Route: RoutePeer, Amp: true, Status: StatusOK, Detail: "via amp-fra-1", Count: 5, MinMs: 12.0, AvgMs: 14.0, P95Ms: 18.0},
		{Route: RouteRelay, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 48.0, AvgMs: 50.0, P95Ms: 55.0},
	}
	gotVerdict := verdict(ampRoutes)
	if !strings.HasPrefix(gotVerdict, "fastest: amp (12.0ms vs relay 48.0ms") {
		t.Fatalf("amp verdict = %q", gotVerdict)
	}
	res := PingResult{Target: "gpu", Routes: ampRoutes, Verdict: gotVerdict}
	var human, js strings.Builder
	res.WriteHuman(&human)
	if !strings.Contains(human.String(), "\namp ") || strings.Contains(human.String(), "peer-relay") {
		t.Fatalf("human output mismatch for amp:\n%s", human.String())
	}
	if err := res.WriteJSON(&js); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(js.String(), `"route":"peer-relay","amp":true`) {
		t.Fatalf("JSON output missing route=peer-relay + amp=true:\n%s", js.String())
	}

	inRoomRoutes := []RouteResult{
		{Route: RoutePeer, Amp: false, Status: StatusOK, Detail: "via mac", Count: 5, MinMs: 10.0, AvgMs: 11.0, P95Ms: 12.0},
		{Route: RouteRelay, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 40.0, AvgMs: 42.0, P95Ms: 45.0},
	}
	inRoomVerdict := verdict(inRoomRoutes)
	if !strings.HasPrefix(inRoomVerdict, "fastest: peer-relay (10.0ms") {
		t.Fatalf("in-room verdict = %q", inRoomVerdict)
	}
	var inRoomJS strings.Builder
	if err := (PingResult{Target: "gpu", Routes: inRoomRoutes, Verdict: inRoomVerdict}).WriteJSON(&inRoomJS); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(inRoomJS.String(), `"amp"`) {
		t.Fatalf("non-amp JSON must omit amp field:\n%s", inRoomJS.String())
	}
}

// ── Cross-language golden contract ───────────────────────────────────────────

// updateContractVectors rewrites testdata/contracts/ping_result.json;
// run `go test ./internal/device/ping -run TestPingResultGolden -update`.
var updateContractVectors = flag.Bool("update", false, "rewrite testdata/contracts/ping_result.json")

const pingResultContractPath = "../../../testdata/contracts/ping_result.json"

type pingResultContractDoc struct {
	Version   int                      `json:"version"`
	Contract  string                   `json:"contract"`
	Cases     []pingResultContractCase `json:"cases"`
	EdgeCases []pingResultEdgeCase     `json:"edge_cases"`
}

type pingResultContractCase struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Wire        PingResult `json:"wire"`
}

type pingResultEdgeCase struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Wire        map[string]any `json:"wire"`
}

func buildPingResultContract() pingResultContractDoc {
	fullRoutes := []RouteResult{
		{Route: RouteLAN, Status: StatusOK, Detail: "192.0.2.10:42420", Count: 5, MinMs: 1.2, AvgMs: 1.5, P95Ms: 1.9, UpMbs: 142.5, DownMbs: 188.2, ConnectMs: 8.4},
		{Route: RouteWAN, Status: StatusSkipped, Detail: "node behind symmetric NAT"},
		{Route: RoutePeer, Status: StatusFailed, Detail: "via build-box: timeout", ConnectMs: 600.5, Error: "dial timeout"},
		{Route: RouteRelay, Status: StatusOK, Detail: "tunn.sh", Count: 4, Lost: 1, MinMs: 28.4, AvgMs: 31.2, P95Ms: 36.8, ConnectMs: 42.5},
	}
	oldRoutes := oldNodeRoutes()
	relayIntRoutes := []RouteResult{
		{Route: RouteLAN, Status: "degraded", Detail: "high jitter", ConnectMs: 12},
		{Route: RouteRelay, Status: StatusOK, Detail: "tunn.sh", Count: 5, MinMs: 30, AvgMs: 35.5, P95Ms: 40, ConnectMs: 50},
	}

	return pingResultContractDoc{
		Version:  1,
		Contract: "ping_result",
		Cases: []pingResultContractCase{
			{
				Name:        "full_four_routes_with_bw",
				Description: "All four routes measured with bandwidth, skipped WAN, failed peer-relay, and packet loss on relay",
				Wire: PingResult{
					Target: "workstation-a.tunn", CallerNAT: stun.NATCone, NodeNAT: stun.NATSymmetric, Region: "sjc",
					Routes: fullRoutes, Verdict: verdict(fullRoutes),
				},
			},
			{
				Name:        "old_node_all_skipped",
				Description: "Old node without diagnostic stream marks all four routes skipped with omitted NAT and region",
				Wire:        PingResult{Target: "workstation-a.tunn", Routes: oldRoutes, Verdict: verdict(oldRoutes)},
			},
			{
				Name:        "empty_routes_no_answer",
				Description: "Empty routes slice with no-answer verdict",
				Wire:        PingResult{Target: "workstation-a.tunn", Routes: []RouteResult{}, Verdict: verdict(nil)},
			},
			{
				Name:        "relay_only_with_integer_rtts_and_unknown_status",
				Description: "Integer-valued float RTTs and an unknown future route status alongside an ok relay route",
				Wire:        PingResult{Target: "workstation-a.tunn", Region: "fra", Routes: relayIntRoutes, Verdict: verdict(relayIntRoutes)},
			},
		},
		EdgeCases: []pingResultEdgeCase{
			{
				Name:        "bridge_error_object",
				Description: "Bridge error envelope rejected by PingResult.fromJson/tryParse and surfaced by errorOf",
				Wire:        map[string]any{"error": "tunn.sh: ping needs a target node"},
			},
			{
				Name:        "null_routes_rejected",
				Description: "Null routes field is rejected as malformed",
				Wire:        map[string]any{"target": "workstation-a.tunn", "routes": nil, "verdict": "no route: nothing answered"},
			},
			{
				Name:        "malformed_route_entries_dropped",
				Description: "Malformed route entries are dropped, non-numeric metrics default to 0, and non-string verdict defaults to empty",
				Wire: map[string]any{
					"target": "workstation-a.tunn",
					"routes": []any{
						"not-a-map",
						map[string]any{"status": "ok"},
						map[string]any{
							"route": "relay", "status": "ok", "detail": "tunn.sh",
							"count": "five", "min_ms": "bad", "avg_ms": 25, "p95_ms": 30.5,
						},
					},
					"verdict": 7,
				},
			},
		},
	}
}

func TestPingResultGolden(t *testing.T) {
	t.Parallel()
	doc := buildPingResultContract()
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal contract doc: %v", err)
	}
	got = append(got, '\n')

	if *updateContractVectors {
		if err := os.MkdirAll(filepath.Dir(pingResultContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(pingResultContractPath), err)
		}
		if err := os.WriteFile(pingResultContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", pingResultContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(pingResultContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./internal/device/ping -run TestPingResultGolden -update`)", pingResultContractPath, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("contract vectors drifted from %s; if intended, run `go test ./internal/device/ping -run TestPingResultGolden -update` and update Dart tests", pingResultContractPath)
	}

	var parsed struct {
		Version  int    `json:"version"`
		Contract string `json:"contract"`
		Cases    []struct {
			Name string          `json:"name"`
			Wire json.RawMessage `json:"wire"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(want, &parsed); err != nil {
		t.Fatalf("unmarshal committed contract doc: %v", err)
	}
	if parsed.Version != 1 || parsed.Contract != "ping_result" || len(parsed.Cases) != len(doc.Cases) {
		t.Fatalf("unexpected contract header/count: %+v", parsed)
	}

	for i, c := range parsed.Cases {
		var decoded PingResult
		if err := json.Unmarshal(c.Wire, &decoded); err != nil {
			t.Fatalf("case %q: unmarshal PingResult: %v", c.Name, err)
		}
		if !reflect.DeepEqual(decoded, doc.Cases[i].Wire) {
			t.Errorf("case %q: decoded struct mismatch:\ngot:  %+v\nwant: %+v", c.Name, decoded, doc.Cases[i].Wire)
		}
		if decoded.CallerNAT != "" && !stun.ValidNAT(decoded.CallerNAT) {
			t.Errorf("case %q: invalid CallerNAT %q", c.Name, decoded.CallerNAT)
		}
		if decoded.NodeNAT != "" && !stun.ValidNAT(decoded.NodeNAT) {
			t.Errorf("case %q: invalid NodeNAT %q", c.Name, decoded.NodeNAT)
		}
		if wantVerdict := verdict(decoded.Routes); decoded.Verdict != wantVerdict {
			t.Errorf("case %q: Verdict = %q, want %q", c.Name, decoded.Verdict, wantVerdict)
		}
		var buf bytes.Buffer
		if err := decoded.WriteJSON(&buf); err != nil {
			t.Fatalf("case %q: WriteJSON: %v", c.Name, err)
		}
		assertDialJSONSemanticallyEqual(t, c.Name, buf.Bytes(), c.Wire)
	}
	if !reflect.DeepEqual(doc.Cases[1].Wire.Routes, oldNodeRoutes()) {
		t.Errorf("old_node_all_skipped routes mismatch oldNodeRoutes()")
	}
	if !bytes.Contains(parsed.Cases[2].Wire, []byte(`"routes": []`)) {
		t.Errorf("empty_routes_no_answer must serialize empty array []: %s", parsed.Cases[2].Wire)
	}
}

func assertDialJSONSemanticallyEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	var gotDoc, wantDoc any
	if err := json.Unmarshal(got, &gotDoc); err != nil {
		t.Fatalf("%s: unmarshal got JSON: %v", label, err)
	}
	if err := json.Unmarshal(want, &wantDoc); err != nil {
		t.Fatalf("%s: unmarshal want JSON: %v", label, err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("%s: JSON mismatch:\ngot:  %s\nwant: %s", label, got, want)
	}
}
