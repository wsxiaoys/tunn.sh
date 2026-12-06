package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestTermStateGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "proto", "testdata", "term_state.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}

	var got TermState
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal golden fixture: %v", err)
	}

	if got.Cwd != "/home/dev/workspace/app" {
		t.Errorf("Cwd = %q, want /home/dev/workspace/app", got.Cwd)
	}
	if got.Stats != (sysStats{CPU: 24, Mem: 61, Disk: 48}) {
		t.Errorf("Stats = %+v, want {CPU:24 Mem:61 Disk:48}", got.Stats)
	}
	if got.Muxer != "herdr" {
		t.Errorf("Muxer = %q, want herdr", got.Muxer)
	}

	if len(got.Tabs) != 2 {
		t.Fatalf("len(Tabs) = %d, want 2", len(got.Tabs))
	}
	t0 := got.Tabs[0]
	if t0.ID != "pane-1" || t0.Title != "Review PR" || t0.App != "claude" ||
		t0.Workspace != "ws-1" || t0.WorkspaceLabel != "backend" ||
		t0.Cwd != "~/workspace/app" || t0.CwdLabel != "app" || !t0.Active {
		t.Errorf("Tabs[0] = %+v, unexpected fields", t0)
	}
	if t0.Status == nil {
		t.Fatal("Tabs[0].Status is nil, want populated status")
	}
	if t0.Status.State != "blocked" || t0.Status.Kind != "permission" ||
		t0.Status.Msg != "Waiting for approval" || !t0.Status.PrevMsg ||
		t0.Status.Progress == nil || *t0.Status.Progress != 60 ||
		t0.Status.Since != "2026-12-06T10:00:00Z" {
		t.Errorf("Tabs[0].Status = %+v, unexpected fields", t0.Status)
	}

	t1 := got.Tabs[1]
	if t1.ID != "pane-2" || t1.Title != "zsh" || t1.App != "" ||
		t1.Workspace != "" || t1.WorkspaceLabel != "" || t1.Cwd != "" || t1.CwdLabel != "" ||
		t1.Active || t1.Status != nil {
		t.Errorf("Tabs[1] = %+v, want minimal inactive shell tab", t1)
	}

	wantHarnesses := []HarnessInfo{
		{ID: "claude", Label: "Claude Code"},
		{ID: "codex", Label: "Codex"},
	}
	if !reflect.DeepEqual(got.Harnesses, wantHarnesses) {
		t.Errorf("Harnesses = %+v, want %+v", got.Harnesses, wantHarnesses)
	}

	marshaled, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal TermState: %v", err)
	}
	var wantDoc, gotDoc any
	if err := json.Unmarshal(raw, &wantDoc); err != nil {
		t.Fatalf("unmarshal fixture as generic JSON: %v", err)
	}
	if err := json.Unmarshal(marshaled, &gotDoc); err != nil {
		t.Fatalf("unmarshal marshaled TermState as generic JSON: %v", err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("round-trip JSON mismatch:\ngot:  %s\nwant: %s", marshaled, raw)
	}
}
