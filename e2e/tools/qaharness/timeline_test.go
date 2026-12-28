package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildTimelinePreservesMuxerState(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// TestWriteReportNoKnownGaps guards the harness's requirement that a FAIL
// report names the failed result plainly and never carries a "## Known gaps"
// section: the tracked-known-FAIL annotation was removed once the tuios
// switch-tab-replay repaint was fixed on the node side, so a red run is always
// an untriaged regression. It also covers that the annotation stays absent on
// other muxers and on a PASS.
func TestWriteReportNoKnownGaps(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		muxer string
		pass  bool
	}{
		{"tuios fail", "tuios", false},
		{"tuios pass", "tuios", true},
		{"hc fail", "hc", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := writeReport(EnvManifest{Muxer: tc.muxer, NetProfile: "clean", OutDir: dir}, tc.pass); err != nil {
				t.Fatalf("writeReport: %v", err)
			}
			report, err := os.ReadFile(filepath.Join(dir, "report.md"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(report), "## Known gaps") ||
				strings.Contains(string(report), "tracked known-FAIL") {
				t.Fatalf("%s report must not carry a known-gaps annotation:\n%s", tc.name, string(report))
			}
		})
	}
}

func TestScanNodeLogForFatalAndTimelinePreservation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cleanPath := filepath.Join(dir, "clean.log")
	if err := os.WriteFile(cleanPath, []byte("connected as qa-node\n[harness] node process pid=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := scanNodeLogForFatal(cleanPath); len(got) != 0 {
		t.Fatalf("clean log should have 0 fatals, got %v", got)
	}

	nodeLog := strings.Join([]string{
		"==================",
		"WARNING: DATA RACE",
		"Read at 0x00c000123456 by goroutine 42:",
		"panic: runtime error: invalid memory address",
		"[harness] FATAL in node.log: WARNING: DATA RACE",
		"[harness] node process pid=1 alive_before_teardown=true",
		"[harness] session-log note: client_result=FAIL (exit=1)",
	}, "\n") + "\n"
	nodeLogPath := filepath.Join(dir, "node.log")
	if err := os.WriteFile(nodeLogPath, []byte(nodeLog), 0o644); err != nil {
		t.Fatal(err)
	}
	fatals := scanNodeLogForFatal(nodeLogPath)
	if len(fatals) != 2 {
		t.Fatalf("expected 2 fatal matches (DATA RACE + panic), got %d: %v", len(fatals), fatals)
	}

	tl := strings.Join(buildTimeline(dir, 10), "\n")
	if !strings.Contains(tl, "WARNING: DATA RACE") || !strings.Contains(tl, "panic: runtime error") {
		t.Fatalf("timeline must preserve race/panic lines, got:\n%s", tl)
	}
}
