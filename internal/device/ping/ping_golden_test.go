package ping

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"tunn.sh/internal/x/stun"
)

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
		{
			Route:     RouteLAN,
			Status:    StatusOK,
			Detail:    "192.0.2.10:42420",
			Count:     5,
			MinMs:     1.2,
			AvgMs:     1.5,
			P95Ms:     1.9,
			UpMbs:     142.5,
			DownMbs:   188.2,
			ConnectMs: 8.4,
		},
		{
			Route:  RouteWAN,
			Status: StatusSkipped,
			Detail: "node behind symmetric NAT",
		},
		{
			Route:     RoutePeer,
			Status:    StatusFailed,
			Detail:    "via build-box: timeout",
			ConnectMs: 600.5,
			Error:     "dial timeout",
		},
		{
			Route:     RouteRelay,
			Status:    StatusOK,
			Detail:    "tunn.sh",
			Count:     4,
			Lost:      1,
			MinMs:     28.4,
			AvgMs:     31.2,
			P95Ms:     36.8,
			ConnectMs: 42.5,
		},
	}

	oldRoutes := oldNodeRoutes()

	relayIntRoutes := []RouteResult{
		{
			Route:     RouteLAN,
			Status:    "degraded",
			Detail:    "high jitter",
			ConnectMs: 12,
		},
		{
			Route:     RouteRelay,
			Status:    StatusOK,
			Detail:    "tunn.sh",
			Count:     5,
			MinMs:     30,
			AvgMs:     35.5,
			P95Ms:     40,
			ConnectMs: 50,
		},
	}

	return pingResultContractDoc{
		Version:  1,
		Contract: "ping_result",
		Cases: []pingResultContractCase{
			{
				Name:        "full_four_routes_with_bw",
				Description: "All four routes measured with bandwidth, skipped WAN, failed peer-relay, and packet loss on relay",
				Wire: PingResult{
					Target:    "workstation-a.tunn",
					CallerNAT: stun.NATCone,
					NodeNAT:   stun.NATSymmetric,
					Region:    "sjc",
					Routes:    fullRoutes,
					Verdict:   verdict(fullRoutes),
				},
			},
			{
				Name:        "old_node_all_skipped",
				Description: "Old node without diagnostic stream marks all four routes skipped with omitted NAT and region",
				Wire: PingResult{
					Target:  "workstation-a.tunn",
					Routes:  oldRoutes,
					Verdict: verdict(oldRoutes),
				},
			},
			{
				Name:        "empty_routes_no_answer",
				Description: "Empty routes slice with no-answer verdict",
				Wire: PingResult{
					Target:  "workstation-a.tunn",
					Routes:  []RouteResult{},
					Verdict: verdict(nil),
				},
			},
			{
				Name:        "relay_only_with_integer_rtts_and_unknown_status",
				Description: "Integer-valued float RTTs and an unknown future route status alongside an ok relay route",
				Wire: PingResult{
					Target:  "workstation-a.tunn",
					Region:  "fra",
					Routes:  relayIntRoutes,
					Verdict: verdict(relayIntRoutes),
				},
			},
		},
		EdgeCases: []pingResultEdgeCase{
			{
				Name:        "bridge_error_object",
				Description: "Bridge error envelope rejected by PingResult.fromJson/tryParse and surfaced by errorOf",
				Wire: map[string]any{
					"error": "tunn.sh: ping needs a target node",
				},
			},
			{
				Name:        "null_routes_rejected",
				Description: "Null routes field is rejected as malformed",
				Wire: map[string]any{
					"target":  "workstation-a.tunn",
					"routes":  nil,
					"verdict": "no route: nothing answered",
				},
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
							"route":  "relay",
							"status": "ok",
							"detail": "tunn.sh",
							"count":  "five",
							"min_ms": "bad",
							"avg_ms": 25,
							"p95_ms": 30.5,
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
	if parsed.Version != 1 || parsed.Contract != "ping_result" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", parsed.Version, parsed.Contract)
	}
	if len(parsed.Cases) != len(doc.Cases) {
		t.Fatalf("case count = %d, want %d", len(parsed.Cases), len(doc.Cases))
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

	// Verify old_node_all_skipped matches oldNodeRoutes() directly.
	if !reflect.DeepEqual(doc.Cases[1].Wire.Routes, oldNodeRoutes()) {
		t.Errorf("old_node_all_skipped routes mismatch oldNodeRoutes()")
	}
	// Verify empty_routes_no_answer encodes explicit [] rather than null.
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
