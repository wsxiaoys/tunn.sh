package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildTimelinePreservesMuxerState(t *testing.T) {
	dir := t.TempDir()
	nodeLog := strings.Join([]string{
		"[muxer-state] herdr tabs: tab-1, tab-2",
		"session opened for client",
		"session retargeted to tab-2",
		"[harness] node process pid=123 alive_before_teardown=true",
		"[harness] session-log note: client_result=PASS (exit=0)",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "node.log"), []byte(nodeLog), 0o644); err != nil {
		t.Fatal(err)
	}

	got := buildTimeline(dir, 10)
	var foundMuxerState bool
	var otherNodeCount int
	for _, line := range got {
		if strings.Contains(line, "[muxer-state] herdr tabs: tab-1, tab-2") {
			foundMuxerState = true
		} else if strings.HasPrefix(line, "[node.log]") {
			otherNodeCount++
		}
	}
	if !foundMuxerState {
		t.Fatalf("expected [muxer-state] line to be preserved, got:\n%s", strings.Join(got, "\n"))
	}
	if otherNodeCount != 2 {
		t.Fatalf("expected non-[muxer-state] node.log lines capped at 2, got %d:\n%s", otherNodeCount, strings.Join(got, "\n"))
	}
}

func TestBuildTimelineDeduplicatesAssertFail(t *testing.T) {
	dir := t.TempDir()
	events := strings.Join([]string{
		`{"ts":"2026-12-06T06:00:01Z","event":"step","detail":"start"}`,
		`{"ts":"2026-12-06T06:00:02Z","event":"assert_fail","detail":"expected 2 tabs, got 1"}`,
		`{"ts":"2026-12-06T06:00:03Z","event":"assert_fail","detail":"expected 2 tabs, got 1"}`,
		`{"ts":"2026-12-06T06:00:04Z","event":"assert_fail","detail":"expected 2 tabs, got 1"}`,
		`{"ts":"2026-12-06T06:00:05Z","event":"assert_fail","detail":"prompt timed out"}`,
		`{"ts":"2026-12-06T06:00:06Z","event":"summary","detail":"done"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "client_events.jsonl"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}

	got := buildTimeline(dir, 10)
	dupCount := 0
	otherFailCount := 0
	for _, line := range got {
		if strings.Contains(line, "expected 2 tabs, got 1") {
			dupCount++
		}
		if strings.Contains(line, "prompt timed out") {
			otherFailCount++
		}
	}
	if dupCount != 1 {
		t.Fatalf("expected duplicate assert_fail to appear once, got %d:\n%s", dupCount, strings.Join(got, "\n"))
	}
	if otherFailCount != 1 {
		t.Fatalf("expected distinct assert_fail to be kept, got %d:\n%s", otherFailCount, strings.Join(got, "\n"))
	}
}

func TestBuildTimelineRendersLegacyAndStructuredEvents(t *testing.T) {
	dir := t.TempDir()
	events := strings.Join([]string{
		`{"ts":"2026-12-06T06:01:00.123Z","event":"step","detail":"connect"}`,
		`{"ts":"2026-12-06T06:01:01.456Z","kind":"status","fields":{"from":"connecting","to":"connected"}}`,
		`{"ts":"2026-12-06T06:01:02.000Z","kind":"link","fields":{"state":"up","rtt_ms":42}}`,
		`{"ts":"2026-12-06T06:01:03.000Z","kind":"ctrl_open","fields":{"ok":true,"error":null}}`,
		`{"ts":"2026-12-06T06:01:04.000Z","kind":"ctrl_degraded","fields":{"backoff_ms":1000}}`,
		`{"ts":"2026-12-06T06:01:05.000Z","kind":"ctrl_recovered","fields":{"attempts":2}}`,
		`{"ts":"2026-12-06T06:01:06.000Z","kind":"tab_action","fields":{"action":"new","ok":true}}`,
		`{"ts":"2026-12-06T06:01:07.000Z","kind":"state_applied","fields":{"tabs":2,"source":"ctrl"}}`,
		`{"ts":"2026-12-06T06:01:08.000Z","kind":"debug_noise","fields":{"ignored":true}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "client_events.jsonl"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}

	got := buildTimeline(dir, 20)
	joined := strings.Join(got, "\n")

	wantSubstrings := []string{
		"`06:01:00` [step] connect",
		"`06:01:01` [status] from=connecting to=connected",
		"`06:01:02` [link] rtt_ms=42 state=up",
		"`06:01:03` [ctrl_open] ok=true",
		"`06:01:04` [ctrl_degraded] backoff_ms=1000",
		"`06:01:05` [ctrl_recovered] attempts=2",
		"`06:01:06` [tab_action] action=new ok=true",
		"`06:01:07` [state_applied] source=ctrl tabs=2",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("timeline missing %q\ngot:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "debug_noise") {
		t.Errorf("timeline should omit non-key structured kinds:\n%s", joined)
	}
}

func TestRunMainSkipsUnknownMuxer(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "skip-out")
	code := runMain([]string{"--muxer", "nonexistent-muxer", "--net", "clean", "--out", outDir})
	if code != 0 {
		t.Fatalf("expected exit code 0 for unknown muxer SKIP, got %d", code)
	}
	reportBytes, err := os.ReadFile(filepath.Join(outDir, "report.md"))
	if err != nil {
		t.Fatalf("expected report.md to be written on SKIP: %v", err)
	}
	report := string(reportBytes)
	if !strings.Contains(report, "- **Result**: SKIP (binary not found)") {
		t.Fatalf("report.md missing SKIP result line:\n%s", report)
	}
	if strings.Contains(report, "PASS") {
		t.Fatalf("SKIP report must never say PASS:\n%s", report)
	}
	nodeLogBytes, err := os.ReadFile(filepath.Join(outDir, "node.log"))
	if err != nil {
		t.Fatalf("expected node.log to be written on SKIP: %v", err)
	}
	if !strings.Contains(string(nodeLogBytes), "[harness] SKIP:") {
		t.Fatalf("node.log missing [harness] SKIP note:\n%s", string(nodeLogBytes))
	}
}

// TestWriteReportNamesTrackedKnownFail guards the card's requirement that a
// red tuios run names switch-tab-replay as an accepted, tracked known gap
// (not a new regression), while a red run on any other muxer never carries
// that annotation.
func TestWriteReportNamesTrackedKnownFail(t *testing.T) {
	tuiosDir := t.TempDir()
	if err := writeReport(EnvManifest{Muxer: "tuios", NetProfile: "clean", OutDir: tuiosDir}, false); err != nil {
		t.Fatalf("writeReport(tuios): %v", err)
	}
	tuiosReport, err := os.ReadFile(filepath.Join(tuiosDir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tuiosReport), "## Known gaps") ||
		!strings.Contains(string(tuiosReport), "tracked known-FAIL") ||
		!strings.Contains(string(tuiosReport), "switch-tab-replay") {
		t.Fatalf("tuios FAIL report must name the tracked known-fail:\n%s", string(tuiosReport))
	}

	hcDir := t.TempDir()
	if err := writeReport(EnvManifest{Muxer: "hc", NetProfile: "clean", OutDir: hcDir}, false); err != nil {
		t.Fatalf("writeReport(hc): %v", err)
	}
	hcReport, err := os.ReadFile(filepath.Join(hcDir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(hcReport), "## Known gaps") || strings.Contains(string(hcReport), "tracked known-FAIL") {
		t.Fatalf("hc FAIL report must NOT carry the tuios known-fail annotation:\n%s", string(hcReport))
	}

	// A PASS on tuios carries no failure annotation either.
	passDir := t.TempDir()
	if err := writeReport(EnvManifest{Muxer: "tuios", NetProfile: "clean", OutDir: passDir}, true); err != nil {
		t.Fatalf("writeReport(tuios pass): %v", err)
	}
	passReport, err := os.ReadFile(filepath.Join(passDir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(passReport), "## Known gaps") {
		t.Fatalf("PASS report must not carry a known-fail section:\n%s", string(passReport))
	}
}
