package netcheck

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

// updateContractVectors rewrites testdata/contracts/netcheck_result.json;
// run `go test ./internal/netcheck -run TestNetcheckResultGolden -update`.
var updateContractVectors = flag.Bool("update", false, "rewrite testdata/contracts/netcheck_result.json")

const netcheckContractPath = "../../testdata/contracts/netcheck_result.json"

type netcheckContractDoc struct {
	Version   int                    `json:"version"`
	Contract  string                 `json:"contract"`
	Cases     []netcheckContractCase `json:"cases"`
	EdgeCases []netcheckEdgeCase     `json:"edge_cases"`
}

type netcheckContractCase struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Wire        Result `json:"wire"`
}

type netcheckEdgeCase struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Wire        map[string]any `json:"wire"`
}

func buildNetcheckContract() netcheckContractDoc {
	return netcheckContractDoc{
		Version:  1,
		Contract: "netcheck_result",
		Cases: []netcheckContractCase{
			{
				Name:        "full_healthy_cone",
				Description: "Healthy cone NAT with STUN primary/secondary, local host candidate, and reachable relay edge",
				Wire: Result{
					NAT:           stun.NATCone,
					STUNServer:    "tunn.sh:3478",
					STUNSecondary: "stun.cloudflare.com:3478",
					STUNRTTMs:     12,
					External:      "198.51.100.42:54321",
					Local: []Candidate{
						{Type: "host", Host: "192.0.2.10", Port: 54321},
					},
					Relay: Relay{
						Host:   "tunn.sh",
						RTTMs:  18,
						Region: "sjc",
					},
				},
			},
			{
				Name:        "port22_blocked_fallback443_with_notes",
				Description: "Symmetric NAT with TCP :22 blocked, HTTPS :443 fallback reachable, and diagnostic note",
				Wire: Result{
					NAT:           stun.NATSymmetric,
					STUNServer:    "tunn.sh:3478",
					STUNSecondary: "stun.cloudflare.com:3478",
					STUNRTTMs:     24,
					External:      "192.0.2.55:41000",
					Relay: Relay{
						Host:        "tunn.sh",
						Region:      "fra",
						Error:       "dial tcp 203.0.113.1:22: i/o timeout",
						Fallback443: true,
					},
					Notes: []string{
						"mapped address is not globally routable: 192.0.2.55:41000",
					},
				},
			},
			{
				Name:        "degraded_unclassified_offline",
				Description: "Unclassified network with unreachable relay and two diagnostic notes",
				Wire: Result{
					NAT: "",
					Relay: Relay{
						Host:  "tunn.sh",
						Error: "dial tcp: network is unreachable",
					},
					Notes: []string{
						"udp socket: operation not permitted",
						"stun: context deadline exceeded",
					},
				},
			},
			{
				Name:        "stun_disabled_and_zero_rtt",
				Description: "STUN disabled and sub-millisecond (0ms omitted) local relay RTT",
				Wire: Result{
					NAT:        stun.NATDisabled,
					STUNServer: "off",
					Relay: Relay{
						Host:   "127.0.0.1:2222",
						RTTMs:  0,
						Region: "local",
					},
				},
			},
			{
				Name:        "udp_blocked_min_positive_rtt",
				Description: "UDP egress blocked with minimum positive 1ms relay RTT and no region",
				Wire: Result{
					NAT:        stun.NATUDPBlocked,
					STUNServer: "tunn.sh:3478",
					Relay: Relay{
						Host:  "tunn.sh",
						RTTMs: 1,
					},
				},
			},
		},
		EdgeCases: []netcheckEdgeCase{
			{
				Name:        "bridge_error_object",
				Description: "Bridge error envelope rejected by NetcheckResult.fromJson and tryParse",
				Wire: map[string]any{
					"error": "the tunn dial bridge is unavailable",
				},
			},
			{
				Name:        "missing_relay_and_null_notes",
				Description: "Explicit null external, relay, and notes fields degrade to safe defaults",
				Wire: map[string]any{
					"nat":      stun.NATUnknown,
					"external": nil,
					"relay":    nil,
					"notes":    nil,
				},
			},
			{
				Name:        "zero_rtt_and_wrong_types",
				Description: "Zero rtt_ms parses as null Duration and wrong-typed external, region, and notes entries fall back safely without TypeError",
				Wire: map[string]any{
					"nat":      stun.NATCone,
					"external": 123,
					"relay": map[string]any{
						"host":   "tunn.sh",
						"rtt_ms": 0,
						"region": 99,
					},
					"notes": []any{"ok", 42, nil},
				},
			},
			{
				Name:        "future_unknown_nat_and_ipv6_external",
				Description: "Forward-compatible unknown NAT string, IPv6 bracketed external endpoint, and fractional rtt_ms rounded to nearest ms",
				Wire: map[string]any{
					"nat":      "carrier-grade-nat",
					"external": "[2001:db8::1]:44321",
					"relay": map[string]any{
						"host":   "tunn.sh",
						"rtt_ms": 25.6,
						"region": "nrt",
					},
				},
			},
		},
	}
}

func TestNetcheckResultGolden(t *testing.T) {
	t.Parallel()
	doc := buildNetcheckContract()
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal contract doc: %v", err)
	}
	got = append(got, '\n')

	if *updateContractVectors {
		if err := os.MkdirAll(filepath.Dir(netcheckContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(netcheckContractPath), err)
		}
		if err := os.WriteFile(netcheckContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", netcheckContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(netcheckContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./internal/netcheck -run TestNetcheckResultGolden -update`)", netcheckContractPath, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("contract vectors drifted from %s; if intended, run `go test ./internal/netcheck -run TestNetcheckResultGolden -update` and update Dart tests", netcheckContractPath)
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
	if parsed.Version != 1 || parsed.Contract != "netcheck_result" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", parsed.Version, parsed.Contract)
	}
	if len(parsed.Cases) != len(doc.Cases) {
		t.Fatalf("case count = %d, want %d", len(parsed.Cases), len(doc.Cases))
	}

	for i, c := range parsed.Cases {
		var decoded Result
		if err := json.Unmarshal(c.Wire, &decoded); err != nil {
			t.Fatalf("case %q: unmarshal Result: %v", c.Name, err)
		}
		if !reflect.DeepEqual(decoded, doc.Cases[i].Wire) {
			t.Errorf("case %q: decoded struct mismatch:\ngot:  %+v\nwant: %+v", c.Name, decoded, doc.Cases[i].Wire)
		}
		if decoded.NAT != "" && !stun.ValidNAT(decoded.NAT) {
			t.Errorf("case %q: invalid NAT %q", c.Name, decoded.NAT)
		}
		var buf bytes.Buffer
		if err := decoded.WriteJSON(&buf); err != nil {
			t.Fatalf("case %q: WriteJSON: %v", c.Name, err)
		}
		assertNetcheckJSONSemanticallyEqual(t, c.Name, buf.Bytes(), c.Wire)
	}
}

func assertNetcheckJSONSemanticallyEqual(t *testing.T, label string, got, want []byte) {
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
