package muxer

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func TestHarnessRegistryMatchesTunnCtrlContract(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../testdata/contracts/tunn_ctrl.json")
	if err != nil {
		t.Fatalf("read tunn_ctrl.json: %v", err)
	}
	var doc struct {
		Version   int           `json:"version"`
		Contract  string        `json:"contract"`
		Harnesses []HarnessInfo `json:"harnesses"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal tunn_ctrl.json: %v", err)
	}
	if doc.Version != 1 || doc.Contract != "tunn_ctrl" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", doc.Version, doc.Contract)
	}
	got := CanonicalHarnesses()
	if !reflect.DeepEqual(got, doc.Harnesses) {
		t.Fatalf("CanonicalHarnesses() = %+v, want %+v", got, doc.Harnesses)
	}
	if len(got) != 5 {
		t.Fatalf("expected 5 canonical harnesses, got %d", len(got))
	}
	for _, h := range got {
		if label := harnessDisplayLabel(h.ID); label != h.Label {
			t.Errorf("harnessDisplayLabel(%q) = %q, want %q", h.ID, label, h.Label)
		}
		argv, err := harnessCommand(h.ID, "")
		if err != nil || len(argv) != 1 {
			t.Errorf("harnessCommand(%q, %q) = (%v, %v), want 1-arg command", h.ID, "", argv, err)
		}
	}
}
