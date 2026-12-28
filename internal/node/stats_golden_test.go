package node

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const nodeStatsContractPath = "../../testdata/contracts/node_stats.json"

type nodeStatsContractDoc struct {
	Version   int                     `json:"version"`
	Contract  string                  `json:"contract"`
	Cases     []nodeStatsContractCase `json:"cases"`
	EdgeCases []nodeStatsEdgeCase     `json:"edge_cases"`
}

type nodeStatsContractCase struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Wire        sysStats `json:"wire"`
}

type nodeStatsEdgeCase struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Wire        map[string]any `json:"wire"`
}

func buildNodeStatsContract() nodeStatsContractDoc {
	return nodeStatsContractDoc{
		Version:  1,
		Contract: "node_stats",
		Cases: []nodeStatsContractCase{
			{
				Name:        "typical_sample",
				Description: "Typical healthy node resource percentages",
				Wire:        sysStats{CPU: 24, Mem: 61, Disk: 48},
			},
			{
				Name:        "all_unavailable",
				Description: "All metrics unavailable (-1 sentinel)",
				Wire:        sysStats{CPU: -1, Mem: -1, Disk: -1},
			},
			{
				Name:        "partial_metrics",
				Description: "Only memory reported while cpu and disk are unavailable",
				Wire:        sysStats{CPU: -1, Mem: 42, Disk: -1},
			},
			{
				Name:        "zero_boundaries",
				Description: "Lower boundary 0% for all metrics (hasAny is still true)",
				Wire:        sysStats{CPU: 0, Mem: 0, Disk: 0},
			},
			{
				Name:        "max_boundaries",
				Description: "Upper boundary 100% for all metrics",
				Wire:        sysStats{CPU: 100, Mem: 100, Disk: 100},
			},
		},
		EdgeCases: []nodeStatsEdgeCase{
			{
				Name:        "missing_all_fields",
				Description: "Empty object defaults all metrics to -1",
				Wire:        map[string]any{},
			},
			{
				Name:        "null_and_wrong_types",
				Description: "Null, string, and floating-point values fall back to -1",
				Wire: map[string]any{
					"cpu":  nil,
					"mem":  "61",
					"disk": 48.5,
				},
			},
			{
				Name:        "partial_missing_fields",
				Description: "Valid zero cpu kept while null mem and missing disk default to -1",
				Wire: map[string]any{
					"cpu": 0,
					"mem": nil,
				},
			},
		},
	}
}

func TestNodeStatsGolden(t *testing.T) {
	t.Parallel()
	doc := buildNodeStatsContract()
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal contract doc: %v", err)
	}
	got = append(got, '\n')

	if *updateContractVectors {
		if err := os.MkdirAll(filepath.Dir(nodeStatsContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(nodeStatsContractPath), err)
		}
		if err := os.WriteFile(nodeStatsContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", nodeStatsContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(nodeStatsContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./internal/node -run TestNodeStatsGolden -update`)", nodeStatsContractPath, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("contract vectors drifted from %s; if intended, run `go test ./internal/node -run TestNodeStatsGolden -update` and update Dart tests", nodeStatsContractPath)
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
	if parsed.Version != 1 || parsed.Contract != "node_stats" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", parsed.Version, parsed.Contract)
	}
	if len(parsed.Cases) != len(doc.Cases) {
		t.Fatalf("case count = %d, want %d", len(parsed.Cases), len(doc.Cases))
	}

	for i, c := range parsed.Cases {
		var decoded sysStats
		if err := json.Unmarshal(c.Wire, &decoded); err != nil {
			t.Fatalf("case %q: unmarshal sysStats: %v", c.Name, err)
		}
		if !reflect.DeepEqual(decoded, doc.Cases[i].Wire) {
			t.Errorf("case %q: decoded struct mismatch:\ngot:  %+v\nwant: %+v", c.Name, decoded, doc.Cases[i].Wire)
		}
		for metric, v := range map[string]int{"cpu": decoded.CPU, "mem": decoded.Mem, "disk": decoded.Disk} {
			if v != -1 && (v < 0 || v > 100) {
				t.Errorf("case %q: %s = %d out of range (-1 or 0..100)", c.Name, metric, v)
			}
		}
		remarshaled, err := json.Marshal(decoded)
		if err != nil {
			t.Fatalf("case %q: remarshal: %v", c.Name, err)
		}
		assertNodeJSONSemanticallyEqual(t, c.Name, remarshaled, c.Wire)
	}
}
