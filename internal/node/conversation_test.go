package node

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ── seams ──────────────────────────────────────────────────────────────────

// withProcs replaces the process snapshot for one test.
func withProcs(t *testing.T, list []procInfo) {
	t.Helper()
	old := procSnapshot
	procSnapshot = func(context.Context) []procInfo { return list }
	t.Cleanup(func() { procSnapshot = old })
}

// withHome points the resolver at a temporary home for one test.
func withHome(t *testing.T, home string) {
	t.Helper()
	old := convHome
	convHome = func() (string, error) { return home, nil }
	t.Cleanup(func() { convHome = old })
}

// withRunConv replaces the sqlite3 runner for one test.
func withRunConv(t *testing.T, fn func(ctx context.Context, name string, args ...string) ([]byte, error)) {
	t.Helper()
	old := convRun
	convRun = fn
	t.Cleanup(func() { convRun = old })
}

// withNow pins the clock the rollout scan dates its directories by.
func withNow(t *testing.T, at time.Time) {
	t.Helper()
	old := convNow
	convNow = func() time.Time { return at }
	t.Cleanup(func() { convNow = old })
}

// withOpenFiles replaces the per-PID open-file lookup for one test.
func withOpenFiles(t *testing.T, fn func(ctx context.Context, pid int) []string) {
	t.Helper()
	old := convOpenFiles
	convOpenFiles = fn
	t.Cleanup(func() { convOpenFiles = old })
}

// withProcStart replaces the per-PID start-time lookup for one test.
func withProcStart(t *testing.T, fn func(ctx context.Context, pid int) int64) {
	t.Helper()
	old := convProcStart
	convProcStart = fn
	t.Cleanup(func() { convProcStart = old })
}

func writeFile(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// ── XML magic-block stripping ──────────────────────────────────────────────

// TestStripMagicBlocks pins the whole magic-block list: every wrapper is
// removed with its content, and a message that was nothing but wrappers ends
// up empty so the caller can drop it.
func TestStripMagicBlocks(t *testing.T) {
	for _, tag := range magicTags {
		in := "before <" + tag + ">secret prompt</" + tag + "> after"
		if got := stripMagic(in); got != "before  after" && got != "before after" {
			t.Errorf("strip %s = %q", tag, got)
		}
		if got := stripMagic("<" + tag + "/>"); got != "" {
			t.Errorf("self-closing %s = %q, want empty", tag, got)
		}
	}
}

// TestStripMagicKeepsRealText: content around and between wrappers survives,
// and a tag whose name merely starts with a known one is not touched.
func TestStripMagicKeepsRealText(t *testing.T) {
	in := "<system-reminder>noise</system-reminder>\n\nReal question?"
	if got := stripMagic(in); got != "Real question?" {
		t.Errorf("strip = %q, want the real question", got)
	}
	in = "keep <command-name-x>this</command-name-x>"
	if got := stripMagic(in); got != in {
		t.Errorf("strip = %q, want %q (a longer tag name is not a match)", got, in)
	}
	in = "<task-notification>a</task-notification>middle<permissions instructions>b</permissions instructions>"
	if got := stripMagic(in); got != "middle" {
		t.Errorf("strip = %q, want %q", got, "middle")
	}
	// A wrapper with attributes still reads.
	if got := stripMagic(`<system-reminder priority="high">x</system-reminder>tail`); got != "tail" {
		t.Errorf("strip with attributes = %q", got)
	}
}

// ── Claude Code ────────────────────────────────────────────────────────────

const claudeFixture = `{"type":"user","uuid":"u1","timestamp":"2025-01-02T03:04:05Z","message":{"role":"user","content":"Fix the test"}}
{"type":"user","uuid":"u2","isMeta":true,"message":{"role":"user","content":"<system-reminder>meta noise</system-reminder>"}}
{"type":"user","uuid":"u3","message":{"role":"user","content":"<system-reminder>noise</system-reminder>\n\nRun the suite too"}}
{"type":"assistant","uuid":"a1","timestamp":"2025-01-02T03:04:12Z","message":{"role":"assistant","model":"claude-opus-4-6","content":[{"type":"thinking","thinking":"Checked line 42..."},{"type":"text","text":"Fixed in foo_test.go."},{"type":"tool_use","id":"t1","name":"Edit","input":{}}]}}
{"type":"user","uuid":"u4","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}
{"type":"assistant","uuid":"a2","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Bash","input":{}}]}}
{"type":"assistant","uuid":"a3","message":{"role":"assistant","content":[{"type":"text","text":"Then re-ran the suite."}]}}
{"type":"summary","summary":"a summary line"}
`

// TestParseClaude pins the Claude Code reader: meta messages vanish, wrappers
// are stripped, and a turn splits at its steps — text, tool calls, text read as
// two assistant messages, the tool-call-only record folding forward into the
// step it led to and counting there.
func TestParseClaude(t *testing.T) {
	msgs, model := parseTranscript(harnessClaude, []byte(claudeFixture))
	if model != "claude-opus-4-6" {
		t.Errorf("model = %q", model)
	}
	want := []convMessage{
		{ID: "u1", Role: "user", Text: "Fix the test", TS: 1735787045},
		{ID: "u3", Role: "user", Text: "Run the suite too"},
		{ID: "a1", Role: "assistant", Text: "Fixed in foo_test.go.", Thinking: "Checked line 42...", ToolCalls: 1, TS: 1735787052},
		{ID: "a2", Role: "assistant", Text: "Then re-ran the suite.", ToolCalls: 1},
	}
	assertMessages(t, msgs, want)
}

// assertMessages compares the client-visible fields of two message lists.
func assertMessages(t *testing.T, got, want []convMessage) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("messages = %+v, want %d", got, len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.ID != w.ID || g.Role != w.Role || g.Text != w.Text || g.Thinking != w.Thinking || g.TS != w.TS ||
			g.ToolCalls != w.ToolCalls {
			t.Errorf("message %d = %+v, want %+v", i, g, w)
		}
	}
}

// TestCoalesceSplitsAtToolBoundaries is the card's repro: "Let me check…",
// a tool call, then "Found it" is two messages, not one wall of text. The
// tool calls count on the step they led to, each call once however often the
// transcript writes it, and a tool_result-only user turn counts nothing.
func TestCoalesceSplitsAtToolBoundaries(t *testing.T) {
	fixture := `{"type":"user","uuid":"u1","message":{"role":"user","content":"Why does the parser loop?"}}
{"type":"assistant","uuid":"a1","message":{"role":"assistant","content":[{"type":"text","text":"Let me check the parser."},{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/secret/path.go"}}]}}
{"type":"user","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"package main // result body"}]}}
{"type":"assistant","uuid":"a2","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Read","input":{}},{"type":"tool_use","id":"t3","name":"Bash","input":{"command":"go test"}}]}}
{"type":"assistant","uuid":"a2b","message":{"role":"assistant","content":[{"type":"tool_use","id":"t3","name":"Bash","input":{}}]}}
{"type":"user","uuid":"r2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}
{"type":"assistant","uuid":"a3","message":{"role":"assistant","content":[{"type":"tool_use","id":"t4","name":"Read","input":{}},{"type":"text","text":"Found it: the cursor never rewinds."}]}}
`
	msgs, _ := parseTranscript(harnessClaude, []byte(fixture))
	assertMessages(t, msgs, []convMessage{
		{ID: "u1", Role: "user", Text: "Why does the parser loop?"},
		{ID: "a1", Role: "assistant", Text: "Let me check the parser.", ToolCalls: 1},
		{ID: "a2", Role: "assistant", Text: "Found it: the cursor never rewinds.", ToolCalls: 3},
	})
	// Tool detail never reaches the wire, names included: only a count.
	b, err := json.Marshal(msgs)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"secret", "result body", "go test", "t1", "toolIDs", "Read", "Bash", `"tools"`} {
		if strings.Contains(string(b), leak) {
			t.Errorf("wire carries %q: %s", leak, b)
		}
	}
	// toolCalls is the last field of each message on the wire, so it is
	// followed by the object's "}", never a ",".
	if !strings.Contains(string(b), `"toolCalls":1`) || !strings.Contains(string(b), `"toolCalls":3`) {
		t.Errorf("wire = %s, want toolCalls counts", b)
	}
}

// TestCoalesceBothTextSidesStaySeparate: two adjacent text-bearing fragments
// are two messages; a text-less run with nothing after it stands alone (the
// agent's tools are still running), and a user turn ends a pending run.
func TestCoalesceBothTextSidesStaySeparate(t *testing.T) {
	got := coalesce([]convMessage{
		{ID: "a", Role: "assistant", Text: "one"},
		{ID: "b", Role: "assistant", Text: "two"},
		{ID: "c", Role: "assistant", Thinking: "hmm", ToolCalls: 1, toolIDs: []string{""}},
		{ID: "u", Role: "user", Text: "stop"},
		{ID: "d", Role: "assistant", ToolCalls: 1, toolIDs: []string{"x"}},
		{ID: "e", Role: "assistant", ToolCalls: 1, toolIDs: []string{"x"}},
	})
	assertMessages(t, got, []convMessage{
		{ID: "a", Role: "assistant", Text: "one"},
		{ID: "b", Role: "assistant", Text: "two"},
		{ID: "c", Role: "assistant", Thinking: "hmm", ToolCalls: 1},
		{ID: "u", Role: "user", Text: "stop"},
		{ID: "d", Role: "assistant", ToolCalls: 1},
	})
}

// ── Codex CLI ──────────────────────────────────────────────────────────────

const codexFixture = `{"timestamp":"2025-01-02T03:04:05Z","type":"session_meta","payload":{"id":"sess-1","cwd":"/home/dev/src","originator":"codex_cli_rs","source":"cli"}}
{"timestamp":"2025-01-02T03:04:06Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Run the tests"}]}}
{"timestamp":"2025-01-02T03:04:07Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"Need to check the go.mod"}]}}
{"timestamp":"2025-01-02T03:04:08Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{}"}}
{"timestamp":"2025-01-02T03:04:09Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"go test ok"}}
{"timestamp":"2025-01-02T03:04:10Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"All green."}]}}
{"timestamp":"2025-01-02T03:04:11Z","type":"turn_context","payload":{"model":"gpt-5-codex"}}
`

func TestParseCodex(t *testing.T) {
	msgs, model := parseTranscript(harnessCodex, []byte(codexFixture))
	if model != "gpt-5-codex" {
		t.Errorf("model = %q", model)
	}
	want := []convMessage{
		{ID: hashID(strings.Split(codexFixture, "\n")[1]), Role: "user", Text: "Run the tests", TS: 1735787046},
		{Role: "assistant", Text: "All green.", Thinking: "Need to check the go.mod", TS: 1735787047},
	}
	if len(msgs) != len(want) {
		t.Fatalf("messages = %+v, want %d", msgs, len(want))
	}
	for i := range want {
		if msgs[i].Role != want[i].Role || msgs[i].Text != want[i].Text || msgs[i].Thinking != want[i].Thinking || msgs[i].TS != want[i].TS {
			t.Errorf("message %d = %+v, want %+v", i, msgs[i], want[i])
		}
	}
	// The reasoning fragment coalesced into the assistant message, which
	// carries the earlier of the two timestamps and the tool call between.
	if msgs[1].TS != 1735787047 {
		t.Errorf("coalesced ts = %d, want the first fragment's", msgs[1].TS)
	}
	if msgs[1].ToolCalls != 1 {
		t.Errorf("toolCalls = %d, want 1", msgs[1].ToolCalls)
	}
}

// TestParseCodexStepsSplit: a codex turn with text, a tool call, then more
// text is two messages; each reasoning record merges into the message it
// precedes and never becomes an empty bubble of its own.
func TestParseCodexStepsSplit(t *testing.T) {
	fixture := `{"timestamp":"2025-01-02T03:04:06Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Why does it loop?"}]}}
{"timestamp":"2025-01-02T03:04:07Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"Look at the parser"}]}}
{"timestamp":"2025-01-02T03:04:08Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Let me check the parser."}]}}
{"timestamp":"2025-01-02T03:04:09Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"cmd\":\"rg cursor\"}","call_id":"c1"}}
{"timestamp":"2025-01-02T03:04:10Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"parser.go:12"}}
{"timestamp":"2025-01-02T03:04:11Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"c2","input":"*** Begin Patch"}}
{"timestamp":"2025-01-02T03:04:12Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"Found the rewind bug"}]}}
{"timestamp":"2025-01-02T03:04:13Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Found it: the cursor never rewinds."}]}}
`
	msgs, _ := parseTranscript(harnessCodex, []byte(fixture))
	lines := strings.Split(fixture, "\n")
	assertMessages(t, msgs, []convMessage{
		{ID: hashID(lines[0]), Role: "user", Text: "Why does it loop?", TS: 1735787046},
		{ID: hashID(lines[1]), Role: "assistant", Text: "Let me check the parser.", Thinking: "Look at the parser", TS: 1735787047},
		{ID: hashID(lines[3]), Role: "assistant", Text: "Found it: the cursor never rewinds.", Thinking: "Found the rewind bug", ToolCalls: 2, TS: 1735787049},
	})
	for _, m := range msgs {
		if m.Text == "" {
			t.Errorf("empty bubble: %+v", m)
		}
	}
}

// TestToolCallCount pins the count the tool row shows: a text / call / text
// turn counts its one call on the step the call led to, the same call written
// twice counts once, and a tool_result-only user turn contributes nothing.
func TestToolCallCount(t *testing.T) {
	fixture := `{"type":"user","uuid":"u1","message":{"role":"user","content":"Fix it"}}
{"type":"assistant","uuid":"a1","message":{"role":"assistant","content":[{"type":"text","text":"Looking."}]}}
{"type":"assistant","uuid":"a2","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}}
{"type":"assistant","uuid":"a2b","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}}
{"type":"user","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"tool_use","id":"bogus","name":"Bash","input":{}}]}}
{"type":"assistant","uuid":"a3","message":{"role":"assistant","content":[{"type":"text","text":"Fixed."}]}}
`
	msgs, _ := parseTranscript(harnessClaude, []byte(fixture))
	assertMessages(t, msgs, []convMessage{
		{ID: "u1", Role: "user", Text: "Fix it"},
		{ID: "a1", Role: "assistant", Text: "Looking."},
		{ID: "a2", Role: "assistant", Text: "Fixed.", ToolCalls: 1},
	})
	// A user turn's body never counts a call, even when it carries one.
	if n, ids := assistantTools("user", 2, []string{"a", "b"}); n != 0 || ids != nil {
		t.Errorf("assistantTools(user) = %d %v, want 0 nil", n, ids)
	}
}

// TestCodexToolCallMergesForward: a codex function_call (and a local shell
// call, which names no tool at all) is a call of its own that counts on the
// step it led to; a repeated call id counts once.
func TestCodexToolCallMergesForward(t *testing.T) {
	fixture := `{"timestamp":"2025-01-02T03:04:06Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Run it"}]}}
{"timestamp":"2025-01-02T03:04:07Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{}","call_id":"c1"}}
{"timestamp":"2025-01-02T03:04:08Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{}","call_id":"c1"}}
{"timestamp":"2025-01-02T03:04:09Z","type":"response_item","payload":{"type":"local_shell_call","call_id":"c2","action":{"command":["ls"]}}}
{"timestamp":"2025-01-02T03:04:10Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok"}}
{"timestamp":"2025-01-02T03:04:11Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done."}]}}
`
	msgs, _ := parseTranscript(harnessCodex, []byte(fixture))
	lines := strings.Split(fixture, "\n")
	assertMessages(t, msgs, []convMessage{
		{ID: hashID(lines[0]), Role: "user", Text: "Run it", TS: 1735787046},
		{ID: hashID(lines[1]), Role: "assistant", Text: "Done.", ToolCalls: 2, TS: 1735787047},
	})
}

// TestCodexSubagentFilter: a child rollout is never the pane's session, even
// when it is the newest file in the cwd.
func TestCodexSubagentFilter(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	at := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	withNow(t, at)
	day := filepath.Join(home, ".codex", "sessions", "2025", "01", "02")
	head := func(id, cwd, extra string) string {
		return `{"timestamp":"2025-01-02T03:04:00Z","type":"session_meta","payload":{"id":"` + id +
			`","cwd":"` + cwd + `"` + extra + `}}` + "\n" +
			`{"timestamp":"2025-01-02T03:04:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}` + "\n"
	}
	writeFile(t, filepath.Join(day, "rollout-2025-01-02T03-04-00-aaaa.jsonl"),
		head("aaaa", "/home/dev/src", ""))
	writeFile(t, filepath.Join(day, "rollout-2025-01-02T03-04-30-bbbb.jsonl"),
		head("bbbb", "/home/dev/src", `,"thread_source":"subagent","parent_thread_id":"aaaa"`))
	writeFile(t, filepath.Join(day, "rollout-2025-01-02T03-04-40-cccc.jsonl"),
		head("cccc", "/home/dev/src", `,"agent_role":"explorer"`))
	// A rollout from another folder is not this pane's either.
	writeFile(t, filepath.Join(day, "rollout-2025-01-02T03-04-50-dddd.jsonl"),
		head("dddd", "/home/dev/other", ""))

	path, id := codexNewestRollout(filepath.Join(home, ".codex"), paneProc{pid: 7, cwd: "/home/dev/src", start: at.Add(-time.Minute).Unix()})
	if id != "aaaa" {
		t.Fatalf("chose %q (%s), want the interactive rollout", id, path)
	}
}

// TestCodexResumeByID: `codex resume <id>` binds by proof, whatever the file's
// position in the tree.
func TestCodexResumeByID(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	withNow(t, time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC))
	day := filepath.Join(home, ".codex", "sessions", "2025", "01", "02")
	writeFile(t, filepath.Join(day, "rollout-2025-01-02T05-00-00-abc123.jsonl"),
		`{"type":"session_meta","payload":{"id":"abc123","cwd":"/home/dev/src"}}`+"\n")

	tr, out := resolveCodex(home, paneProc{pid: 7, cwd: "/home/dev/src", argv: []string{"codex", "resume", "abc123"}})
	if out != resolveFound || tr.sessionID != "abc123" || tr.harness != harnessCodex {
		t.Fatalf("resolveCodex = %+v, out %v", tr, out)
	}
}

// ── Claude resolver ────────────────────────────────────────────────────────

// TestResolveClaudePIDRegistry: the harness's own PID registry is the proof,
// and the transcript lives under the cwd's encoded project folder.
func TestResolveClaudePIDRegistry(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	cwd := "/home/dev/src"
	sid := "00000000-0000-4000-8000-000000000001"
	writeFile(t, filepath.Join(home, ".claude", "sessions", "1234.json"), `{"sessionId":"`+sid+`"}`)
	want := writeFile(t, filepath.Join(home, ".claude", "projects", "-home-dev-src", sid+".jsonl"), claudeFixture)

	tr, out := resolveClaude(home, paneProc{pid: 1234, cwd: cwd})
	if out != resolveFound || tr.path != want || tr.sessionID != sid {
		t.Fatalf("resolveClaude = %+v, out %v", tr, out)
	}
	// The registry names a session whose transcript is not there yet: pending
	// (a fresh session before its first turn), never a guess.
	empty := t.TempDir()
	writeFile(t, filepath.Join(empty, ".claude", "sessions", "9.json"), `{"sessionId":"nope"}`)
	if _, out := resolveClaude(empty, paneProc{pid: 9, cwd: cwd}); out != resolvePending {
		t.Fatalf("resolveClaude = %v, want pending for a not-yet-written transcript", out)
	}
}

// TestResolveClaudeResumeFlag: with no registry entry, a --resume id on the
// command line names the session.
func TestResolveClaudeResumeFlag(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	sid := "abcd-1234"
	writeFile(t, filepath.Join(home, ".claude", "projects", "-home-dev-src", sid+".jsonl"), claudeFixture)
	tr, out := resolveClaude(home, paneProc{pid: 3, cwd: "/home/dev/src", argv: []string{"claude", "--resume", sid}})
	if out != resolveFound || tr.sessionID != sid {
		t.Fatalf("resolveClaude(--resume) = %+v, out %v", tr, out)
	}
	// A session whose transcript is nowhere under projects/ is pending, not
	// bound to a wrong file.
	if _, out := resolveClaude(home, paneProc{pid: 3, cwd: "/home/dev/src", argv: []string{"claude", "--resume", "missing"}}); out != resolvePending {
		t.Fatalf("resolveClaude = %v, want pending for a --resume id with no transcript", out)
	}
}

// ── Pi resolver ────────────────────────────────────────────────────────────

// TestResolvePiUniqueAndAmbiguous: one matching session is the pane's; two
// that match equally are ambiguity, and ambiguity is unavailable.
func TestResolvePiUniqueAndAmbiguous(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	claimedSessions.m = map[string]claimedSession{}
	slug := "-home-dev-src"
	dir := filepath.Join(home, ".pi", "agent", "sessions", slug)
	old := writeFile(t, filepath.Join(dir, "one.jsonl"), `{"role":"user","content":"hi"}`+"\n")

	tr, out := resolvePi(home, paneProc{pid: 11, cwd: "/home/dev/src", start: 0})
	if out != resolveFound || tr.path != old || tr.sessionID != "one" {
		t.Fatalf("resolvePi = %+v, out %v", tr, out)
	}
	// A second session that appeared at the same moment is ambiguity.
	writeFile(t, filepath.Join(dir, "two.jsonl"), `{"role":"user","content":"hi"}`+"\n")
	claimedSessions.m = map[string]claimedSession{}
	if _, out := resolvePi(home, paneProc{pid: 12, cwd: "/home/dev/src", start: 0}); out != resolveAmbiguous {
		t.Fatalf("resolvePi = %v, want ambiguous between two equally plausible sessions", out)
	}
	// A directory with no session file yet is pending, not ambiguous.
	withHome(t, t.TempDir())
	if _, out := resolvePi(t.TempDir(), paneProc{pid: 13, cwd: "/home/dev/src", start: 0}); out != resolvePending {
		t.Fatalf("resolvePi = %v, want pending with no session file", out)
	}
}

// ── OpenCode ───────────────────────────────────────────────────────────────

// TestResolveOpencodeReadsSQLite: the sqlite3 CLI is the only dependency, and
// a missing one makes the conversation unavailable rather than wrong.
func TestResolveOpencodeReadsSQLite(t *testing.T) {
	home := t.TempDir()
	rows := `[{"id":"m1","session_id":"ses_1","role":"user","content":"Fix it","time_created":1735787045000}]`
	var gotDB string
	withRunConv(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "sqlite3" {
			t.Fatalf("ran %q", name)
		}
		gotDB = args[len(args)-2]
		return []byte(rows), nil
	})
	tr, out := resolveOpencode(context.Background(), home, paneProc{pid: 5})
	if out != resolveFound || tr.sessionID != "ses_1" || tr.harness != harnessOpencode {
		t.Fatalf("resolveOpencode = %+v, out %v", tr, out)
	}
	if want := filepath.Join(home, ".local", "share", "opencode", "opencode.db"); gotDB != want {
		t.Errorf("db = %q, want %q", gotDB, want)
	}

	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		return nil, os.ErrNotExist
	})
	if _, out := resolveOpencode(context.Background(), home, paneProc{pid: 5}); out != resolveAmbiguous {
		t.Fatalf("resolveOpencode = %v without sqlite3, want ambiguous", out)
	}
}

// TestResolveOpencodePending: a fresh OpenCode pane with no message rows (and
// no -s flag) is pending, not ambiguous: the client may open an empty Chat
// view. With an explicit -s the session id is the proof even before any row.
func TestResolveOpencodePending(t *testing.T) {
	home := t.TempDir()
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		return []byte(""), nil // sqlite3 -json prints nothing for zero rows
	})
	if _, out := resolveOpencode(context.Background(), home, paneProc{pid: 5}); out != resolvePending {
		t.Fatalf("resolveOpencode(no rows) = %v, want pending", out)
	}
	tr, out := resolveOpencode(context.Background(), home, paneProc{pid: 5, argv: []string{"opencode", "-s", "ses_new"}})
	if out != resolveFound || tr.sessionID != "ses_new" {
		t.Fatalf("resolveOpencode(-s, no rows) = %+v out=%v, want the named session", tr, out)
	}
}

// TestOpencodeRows: rows are read into messages without tool-call noise.
func TestOpencodeRows(t *testing.T) {
	rows := []byte(`[{"id":"m1","role":"user","content":"Fix it","time_created":1735787045000},` +
		`{"id":"m2","role":"assistant","content":[{"type":"text","text":"Done."}],"model":"gpt-5","time_created":1735787046000},` +
		`{"id":"m3","role":"tool","content":"x"}]`)
	msgs, model := opencodeRows(rows)
	if model != "gpt-5" {
		t.Errorf("model = %q", model)
	}
	if len(msgs) != 2 || msgs[0].Role != "user" || msgs[0].Text != "Fix it" || msgs[0].TS != 1735787045 {
		t.Fatalf("messages = %+v", msgs)
	}
	if msgs[1].Text != "Done." {
		t.Errorf("assistant = %+v", msgs[1])
	}
}

// TestReadOpencode pins the SQL row cursor: the first read resets and returns
// the session's rows, and the next poll asks only for rows past the cursor.
func TestReadOpencode(t *testing.T) {
	first := `[{"id":"m1","session_id":"ses_1","role":"user","content":"Fix it","time_created":1735787045000}]`
	var sql string
	withRunConv(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		sql = args[len(args)-1]
		if strings.Contains(sql, "time_created >") {
			return []byte("[]"), nil
		}
		return []byte(first), nil
	})
	tr := transcript{harness: harnessOpencode, db: "/tmp/opencode.db", sessionID: "ses_1"}
	msgs, _, cursor, reset, ok := readTranscript(context.Background(), tr, "", "")
	if !ok || !reset || len(msgs) != 1 || msgs[0].Text != "Fix it" {
		t.Fatalf("first read = %+v reset=%v ok=%v", msgs, reset, ok)
	}
	if cursor != "1735787045000" {
		t.Fatalf("cursor = %q, want the row time in the database's own units", cursor)
	}
	if !strings.Contains(sql, "session_id = 'ses_1'") {
		t.Errorf("first query = %q", sql)
	}
	msgs, _, _, reset, ok = readTranscript(context.Background(), tr, cursor, "ses_1")
	if !ok || reset || len(msgs) != 0 {
		t.Fatalf("poll = %+v reset=%v ok=%v", msgs, reset, ok)
	}
	if !strings.Contains(sql, "time_created > 1735787045000") {
		t.Errorf("poll query = %q", sql)
	}
	// A different session id resets, and the query goes back to the start.
	if _, _, _, reset, _ = readTranscript(context.Background(), tr, cursor, "other"); !reset {
		t.Error("a session switch did not reset")
	}
	if strings.Contains(sql, "time_created >") {
		t.Errorf("reset query = %q", sql)
	}
}

// TestResolveOpencodeAmbiguous: rows spanning two sessions with no -s/--session
// on the command line are ambiguity, and ambiguity is unavailable.
func TestResolveOpencodeAmbiguous(t *testing.T) {
	home := t.TempDir()
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`[{"id":"m1","session_id":"a","role":"user","content":"x","time_created":1},` +
			`{"id":"m2","session_id":"b","role":"user","content":"y","time_created":2}]`), nil
	})
	if _, out := resolveOpencode(context.Background(), home, paneProc{pid: 5}); out != resolveAmbiguous {
		t.Fatalf("resolveOpencode = %v for two sessions, want ambiguous", out)
	}
	// An explicit -s settles it.
	tr, out := resolveOpencode(context.Background(), home, paneProc{pid: 5, argv: []string{"opencode", "-s", "b"}})
	if out != resolveFound || tr.sessionID != "b" {
		t.Fatalf("resolveOpencode(-s) = %+v out=%v", tr, out)
	}
}

// ── Pi parser ──────────────────────────────────────────────────────────────

func TestParsePi(t *testing.T) {
	fixture := `{"type":"message","role":"user","timestamp":"2025-01-02T03:04:05Z","content":"Ship it"}
{"type":"message","role":"assistant","timestamp":"2025-01-02T03:04:06Z","model":"pi-1","content":[{"type":"thinking","thinking":"weighing options"},{"type":"text","text":"Shipped."}]}
`
	msgs, model := parseTranscript(harnessPi, []byte(fixture))
	if model != "pi-1" {
		t.Errorf("model = %q", model)
	}
	if len(msgs) != 2 || msgs[0].Text != "Ship it" || msgs[1].Text != "Shipped." || msgs[1].Thinking != "weighing options" {
		t.Fatalf("messages = %+v", msgs)
	}
}

// TestParsePiToolCallMergesForward: pi writes a step's thinking and tool calls
// as a record with no text; it merges forward into the next text-bearing
// message, and a toolResult record (its own role) never surfaces.
func TestParsePiToolCallMergesForward(t *testing.T) {
	fixture := `{"type":"message","timestamp":"2026-12-02T04:28:05Z","message":{"role":"user","content":[{"type":"text","text":"Why does it loop?"}]}}
{"type":"message","timestamp":"2026-12-02T04:28:06Z","message":{"role":"assistant","content":[{"type":"text","text":"Let me check the parser."},{"type":"toolCall","id":"call_1","name":"read","arguments":{"path":"parser.go"}}]}}
{"type":"message","timestamp":"2026-12-02T04:28:07Z","message":{"role":"toolResult","toolCallId":"call_1","content":[{"type":"text","text":"package parser"}]}}
{"type":"message","timestamp":"2026-12-02T04:28:08Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"the cursor"},{"type":"toolCall","id":"call_2","name":"bash","arguments":{"command":"go test"}},{"type":"toolCall","id":"call_3","name":"read","arguments":{}}]}}
{"type":"message","timestamp":"2026-12-02T04:28:09Z","message":{"role":"toolResult","toolCallId":"call_2","content":[{"type":"text","text":"FAIL"}]}}
{"type":"message","timestamp":"2026-12-02T04:28:10Z","message":{"role":"assistant","content":[{"type":"text","text":"Found it."}]}}
`
	msgs, _ := parseTranscript(harnessPi, []byte(fixture))
	lines := strings.Split(fixture, "\n")
	assertMessages(t, msgs, []convMessage{
		{ID: hashID(lines[0]), Role: "user", Text: "Why does it loop?", TS: 1796185685},
		{ID: hashID(lines[1]), Role: "assistant", Text: "Let me check the parser.", ToolCalls: 1, TS: 1796185686},
		{ID: hashID(lines[3]), Role: "assistant", Text: "Found it.", Thinking: "the cursor", ToolCalls: 2, TS: 1796185688},
	})
}

// TestOpencodeToolParts: an OpenCode assistant row's tool parts count as
// calls, and a tool-only row folds into the next text-bearing row.
func TestOpencodeToolParts(t *testing.T) {
	rows := []byte(`[{"id":"m1","role":"user","content":"Fix it","time_created":1735787045000},` +
		`{"id":"m2","role":"assistant","content":[{"type":"tool","tool":"read","callID":"c1","state":{"input":{"path":"x"}}}],"time_created":1735787046000},` +
		`{"id":"m3","role":"assistant","content":[{"type":"text","text":"Done."}],"time_created":1735787047000}]`)
	msgs, _ := opencodeRows(rows)
	assertMessages(t, msgs, []convMessage{
		{ID: "m1", Role: "user", Text: "Fix it", TS: 1735787045},
		{ID: "m2", Role: "assistant", Text: "Done.", ToolCalls: 1, TS: 1735787046},
	})
}

// ── harness classification & subtree walk ──────────────────────────────────

func TestClassifyProc(t *testing.T) {
	cases := []struct {
		exe  string
		argv []string
		want string
	}{
		{"/usr/local/bin/claude", nil, harnessClaude},
		{"codex", []string{"codex", "resume", "x"}, harnessCodex},
		{"/opt/opencode", nil, harnessOpencode},
		{"pi", nil, harnessPi},
		// Node-wrapped installs: the package path names the harness.
		{"node", []string{"node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}, harnessClaude},
		{"node", []string{"node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"}, harnessCodex},
		// Antigravity ships as one compiled binary (agy), not an npm
		// package, so the launcher itself is the only marker: the argv scan
		// catches it invoked by path, the exe switch catches it directly.
		{"agy", nil, harnessAntigravity},
		{"node", []string{"node", "/usr/local/bin/agy"}, harnessAntigravity},
		{"bash", []string{"bash", "-l"}, ""},
		{"vim", []string{"vim", "notes.txt"}, ""},
		{"node", []string{"node", "server.js"}, ""},
	}
	for _, c := range cases {
		if got := classifyProc(c.exe, c.argv); got != c.want {
			t.Errorf("classifyProc(%q, %v) = %q, want %q", c.exe, c.argv, got, c.want)
		}
	}
}

func TestFindAgent(t *testing.T) {
	list := []procInfo{
		{PID: 10, PPID: 1, Exe: "/bin/bash"},
		{PID: 20, PPID: 10, Exe: "/usr/local/bin/claude"},
		{PID: 21, PPID: 20, Exe: "/bin/bash"},
	}
	if h, p, ok := findAgent(list, 10); !ok || h != harnessClaude || p.PID != 20 {
		t.Fatalf("findAgent = %q %+v %v", h, p, ok)
	}
	// Nothing under a plain shell.
	plain := []procInfo{{PID: 10, PPID: 1, Exe: "/bin/bash"}}
	if _, _, ok := findAgent(plain, 10); ok {
		t.Fatal("found an agent under a plain shell")
	}
	// Two distinct agents under one root is ambiguity: refuse to guess.
	two := []procInfo{
		{PID: 10, PPID: 1, Exe: "/bin/bash"},
		{PID: 20, PPID: 10, Exe: "/usr/local/bin/claude"},
		{PID: 30, PPID: 10, Exe: "/usr/local/bin/codex"},
	}
	if h, _, ok := findAgent(two, 10); ok {
		t.Fatalf("findAgent chose %q among two agents", h)
	}
	// The same agent twice (a wrapper and its child) is not ambiguity.
	same := []procInfo{
		{PID: 10, PPID: 1, Exe: "/bin/bash"},
		{PID: 20, PPID: 10, Exe: "node", Argv: []string{"node", "/usr/lib/@anthropic-ai/claude-code/cli.js"}},
		{PID: 21, PPID: 20, Exe: "/usr/local/bin/claude"},
	}
	if h, _, ok := findAgent(same, 10); !ok || h != harnessClaude {
		t.Fatalf("findAgent(same agent twice) = %q ok=%v", h, ok)
	}
	// An Antigravity launcher is classified from its binary name (agy), the
	// same way as any other agent.
	agy := []procInfo{
		{PID: 10, PPID: 1, Exe: "/bin/bash"},
		{PID: 20, PPID: 10, Exe: "/usr/local/bin/agy"},
	}
	if h := detectHarness(agy, 10); h != harnessAntigravity {
		t.Fatalf("detectHarness(agy) = %q, want %q", h, harnessAntigravity)
	}
}

// ── cursor & reset ─────────────────────────────────────────────────────────

func TestReadTranscriptIncrementalAndReset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	line := func(uuid, text string) string {
		return `{"type":"user","uuid":"` + uuid + `","timestamp":"2025-01-02T03:04:05Z","message":{"role":"user","content":"` + text + `"}}` + "\n"
	}
	writeFile(t, path, line("u1", "one"))
	tr := transcript{harness: harnessClaude, path: path, sessionID: "s1"}

	msgs, _, cursor, reset, ok := readTranscript(context.Background(), tr, "", "")
	if !ok || !reset || len(msgs) != 1 || msgs[0].Text != "one" {
		t.Fatalf("initial read = %+v reset=%v ok=%v", msgs, reset, ok)
	}
	// Appending a line: the next read carries only the new message.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line("u2", "two")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	msgs, _, cursor2, reset, ok := readTranscript(context.Background(), tr, cursor, "s1")
	if !ok || reset || len(msgs) != 1 || msgs[0].Text != "two" {
		t.Fatalf("incremental read = %+v reset=%v ok=%v", msgs, reset, ok)
	}
	if cursor2 == cursor {
		t.Fatal("cursor did not advance")
	}
	// A partial trailing line is left for the next read.
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"user","uuid":"u3","mess`)
	f.Close()
	msgs, _, cursor3, reset, _ := readTranscript(context.Background(), tr, cursor2, "s1")
	if reset || len(msgs) != 0 || cursor3 != cursor2 {
		t.Fatalf("partial line: msgs=%+v reset=%v cursor moved %q->%q", msgs, reset, cursor2, cursor3)
	}
	// A truncated file resets the client's list.
	writeFile(t, path, line("u9", "after truncation"))
	msgs, _, _, reset, ok = readTranscript(context.Background(), tr, cursor3, "s1")
	if !ok || !reset || len(msgs) != 1 || msgs[0].Text != "after truncation" {
		t.Fatalf("after truncation = %+v reset=%v", msgs, reset)
	}
	// A different session id resets too, even at the same offset.
	msgs, _, _, reset, _ = readTranscript(context.Background(), tr, "0", "other-session")
	if !reset || len(msgs) == 0 {
		t.Fatalf("session switch: reset=%v msgs=%+v", reset, msgs)
	}
}

// TestBoundMessages pins the cap: the most recent messages survive, oldest
// first out.
func TestBoundMessages(t *testing.T) {
	var msgs []convMessage
	for i := 0; i < convMessageLimit+25; i++ {
		msgs = append(msgs, convMessage{ID: string(rune('a' + i%26)), Role: "user", Text: "x"})
	}
	got := boundMessages(msgs)
	if len(got) != convMessageLimit {
		t.Fatalf("bound = %d messages, want %d", len(got), convMessageLimit)
	}
	if got[len(got)-1].Text != msgs[len(msgs)-1].Text {
		t.Error("the newest message was dropped")
	}
}

// ── wire contract ──────────────────────────────────────────────────────────

// TestConvFetchContract pins the JSON the client reads, key by key.
func TestConvFetchContract(t *testing.T) {
	b, err := json.Marshal(convFetch{
		Available: true,
		TabID:     "w1:t1",
		Harness:   harnessClaude,
		SessionID: "sid",
		Model:     "claude-opus-4-6",
		Status:    &AgentStatus{State: "idle"},
		Cursor:    "18432",
		Reset:     true,
		Messages: []convMessage{
			{ID: "m1", Role: "user", Text: "Fix the test", TS: 1733100000},
			{ID: "m2", Role: "assistant", Text: "Found it.", ToolCalls: 2, toolIDs: []string{"t1", "t2"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"available":true,"tab_id":"w1:t1","harness":"claude","session_id":"sid",` +
		`"model":"claude-opus-4-6","status":{"state":"idle"},"cursor":"18432","reset":true,` +
		`"messages":[{"id":"m1","role":"user","text":"Fix the test","ts":1733100000},` +
		`{"id":"m2","role":"assistant","text":"Found it.","toolCalls":2}]}`
	if string(b) != want {
		t.Errorf("fetch = %s\nwant %s", b, want)
	}
	// An unbound conversation is one key: available false.
	b, _ = json.Marshal(convFetch{})
	if string(b) != `{"available":false}` {
		t.Errorf("unavailable = %s", b)
	}
	b, _ = json.Marshal(convSend{OK: true})
	if string(b) != `{"ok":true}` {
		t.Errorf("send ok = %s", b)
	}
	tb, _ := json.Marshal(convSend{Error: "tab is not active"})
	if string(tb) != `{"ok":false,"error":"tab is not active"}` {
		t.Errorf("send refused = %s", tb)
	}
}

// TestHerdrNativeAgentSession verifies herdr's real `pane list` payload
// (`agent` + `agent_session` with kind="path") populates Tab.Harness and binds
// directly to the transcript path even when two Pi tabs share one directory.
func TestHerdrNativeAgentSession(t *testing.T) {
	work := t.TempDir()
	path1 := filepath.Join(work, "2026-12-02T04-28-05-843Z_sess1.jsonl")
	path2 := filepath.Join(work, "2026-12-01T23-56-46-125Z_sess2.jsonl")
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "current" {
			return []byte(`{"result":{"pane":{"foreground_cwd":` + strconv.Quote(work) + `}}}`), nil
		}
		if name == "herdr" && len(args) >= 2 && args[0] == "tab" && args[1] == "list" {
			return []byte(`{"result":{"tabs":[` +
				`{"agent_status":"idle","focused":true,"label":"1","tab_id":"w1F:t39","workspace_id":"w1F"},` +
				`{"agent_status":"idle","focused":false,"label":"2","tab_id":"w1F:t3N","workspace_id":"w1F"}]}}`), nil
		}
		if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "list" {
			return []byte(`{"result":{"panes":[` +
				`{"agent":"pi","agent_session":{"agent":"pi","kind":"path","value":` + strconv.Quote(path1) + `},"agent_status":"idle","focused":true,"foreground_cwd":` + strconv.Quote(work) + `,"pane_id":"w1F:p4N","tab_id":"w1F:t39"},` +
				`{"agent":"pi","agent_session":{"agent":"pi","kind":"path","value":` + strconv.Quote(path2) + `},"agent_status":"idle","focused":false,"foreground_cwd":` + strconv.Quote(work) + `,"pane_id":"w1F:p5E","tab_id":"w1F:t3N"}]}}`), nil
		}
		return nil, os.ErrNotExist
	})
	st := termState(context.Background(), term{shell: "herdr"})
	if len(st.Tabs) != 2 || st.Tabs[0].Harness != harnessPi || st.Tabs[1].Harness != harnessPi {
		t.Fatalf("tabs = %+v, want both harness=pi", st.Tabs)
	}
	tgt, ok := convTargetOf(context.Background(), term{shell: "herdr"}, "")
	if !ok || tgt.harness != harnessPi || tgt.sessionPath != path1 {
		t.Fatalf("convTargetOf(active) = %+v, ok=%v; want path=%s", tgt, ok, path1)
	}
	tgt2, ok := convTargetOf(context.Background(), term{shell: "herdr"}, "w1F:p5E")
	if !ok || tgt2.sessionPath != path2 {
		t.Fatalf("convTargetOf(p5E) = %+v, ok=%v; want path=%s", tgt2, ok, path2)
	}
}

func TestHerdrPaneProcessInfoFallback(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "current" {
			return []byte(`{"result":{"pane":{"foreground_cwd":` + strconv.Quote(work) + `}}}`), nil
		}
		if name == "herdr" && len(args) >= 2 && args[0] == "tab" && args[1] == "list" {
			return []byte(`{"result":{"tabs":[{"focused":true,"label":"1","tab_id":"w1F:t39","workspace_id":"w1F"}]}}`), nil
		}
		if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "list" {
			return []byte(`{"result":{"panes":[{"focused":true,"foreground_cwd":` + strconv.Quote(work) + `,"pane_id":"w1F:p4N","tab_id":"w1F:t39"}]}}`), nil
		}
		if name == "herdr" && len(args) >= 4 && args[0] == "pane" && args[1] == "process-info" && args[3] == "w1F:p4N" {
			return []byte(`{"result":{"process_info":{"shell_pid":83762,"foreground_processes":[{"argv0":"pi","cwd":` + strconv.Quote(work) + `,"name":"node","pid":50325}]}}}`), nil
		}
		return nil, os.ErrNotExist
	})
	tgt, ok := convTargetOf(context.Background(), term{shell: "herdr"}, "")
	if !ok || tgt.harness != harnessPi || tgt.agent.pid != 50325 || tgt.agent.cwd != work {
		t.Fatalf("convTargetOf(fallback) = %+v, ok=%v", tgt, ok)
	}
}

func TestClassifyPiPackageAndModel(t *testing.T) {
	if got := classifyProc("node", []string{"node", "/opt/lib/node_modules/@mariozechner/pi-coding-agent/dist/cli.js"}); got != harnessPi {
		t.Errorf("classifyProc(pi-coding-agent) = %q, want %q", got, harnessPi)
	}
	line := `{"type":"message","timestamp":"2026-12-02T04:28:10Z","message":{"role":"assistant","model":"deepseek-4.1-flash","content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"done"}]}}`
	msg, model, ok := parsePiLine(line)
	if !ok || model != "deepseek-4.1-flash" || msg.Text != "done" || msg.Thinking != "plan" {
		t.Errorf("parsePiLine = (%+v, %q, %v)", msg, model, ok)
	}
}

// ── empty-session fetch ─────────────────────────────────────────────────────

// fetchSession is a *session wired for a fetch test through a muxer tab: the
// node's --shell names herdr (its tab listing is faked per test), and cmd
// carries pid so term() reports it. The agent layer is muxer-only: a terminal
// with no muxer resolves no agent at all.
func fetchSession(pid int) *session {
	return &session{
		srv: &innerServer{shell: "herdr"},
		cmd: &exec.Cmd{Process: &os.Process{Pid: pid}},
	}
}

// TestFetchConversationEmptyAgentSession: a proven agent whose transcript has
// not been written yet answers an available empty snapshot (so the client can
// open Chat view and send the first prompt), and binds the transcript on a
// later fetch once the file appears.
func TestFetchConversationEmptyAgentSession(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, "2026-12-02T04-28-05-843Z_sess1.jsonl")
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "herdr" && args[0] == "pane" && args[1] == "current":
			return []byte(`{"result":{"pane":{"foreground_cwd":` + strconv.Quote(work) + `}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[{"focused":true,"label":"1","tab_id":"w1:t1","workspace_id":"w1"}]}}`), nil
		case name == "herdr" && args[0] == "pane" && args[1] == "list":
			return []byte(`{"result":{"panes":[{"agent":"pi","agent_session":{"agent":"pi","kind":"path","value":` + strconv.Quote(path) +
				`},"agent_status":"idle","focused":true,"foreground_cwd":` + strconv.Quote(work) + `,"pane_id":"w1:p1","tab_id":"w1:t1"}]}}`), nil
		}
		return nil, os.ErrNotExist
	})
	s := &session{srv: &innerServer{shell: "herdr"}}

	got := s.fetchConversation(context.Background(), convReq{})
	if !got.Available || got.TabID != "w1:p1" || got.Harness != harnessPi || !got.Reset {
		t.Fatalf("empty fetch = %+v, want an available empty snapshot", got)
	}
	if len(got.Messages) != 0 || got.Cursor != "" {
		t.Fatalf("empty fetch carried messages/cursor: %+v", got)
	}
	if want := "2026-12-02T04-28-05-843Z_sess1"; got.SessionID != want {
		t.Fatalf("empty fetch session id = %q, want %q", got.SessionID, want)
	}

	// The agent writes its first turn: the next fetch binds and returns it.
	writeFile(t, path, `{"type":"message","role":"user","timestamp":"2025-01-02T03:04:05Z","content":"Ship it"}`+"\n")
	got = s.fetchConversation(context.Background(), convReq{SessionID: got.SessionID})
	if !got.Available || len(got.Messages) != 1 || got.Messages[0].Text != "Ship it" {
		t.Fatalf("fetch after the transcript appeared = %+v", got)
	}
	if !got.Reset || got.Cursor == "" {
		t.Fatalf("fetch after the transcript appeared = %+v, want a reset with a cursor", got)
	}
}

// TestFetchConversationFreshAgentSession: a freshly started agent of any
// harness — proven as the muxer tab's single agent, but with no transcript
// written yet — opens the conversation empty rather than unavailable.
func TestFetchConversationFreshAgentSession(t *testing.T) {
	for _, h := range []struct{ name, exe string }{
		{harnessClaude, "/usr/local/bin/claude"},
		{harnessCodex, "/usr/local/bin/codex"},
		{harnessPi, "/usr/local/bin/pi"},
		{harnessOpencode, "/usr/local/bin/opencode"},
		{harnessAntigravity, "/usr/local/bin/agy"},
	} {
		t.Run(h.name, func(t *testing.T) {
			withHome(t, t.TempDir())
			// One herdr tab whose pane names pid 42, under which the agent
			// runs; the pane names no transcript path, so the tab resolves
			// through the pane's process subtree.
			withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
				switch {
				case name == "herdr" && args[0] == "pane" && args[1] == "current":
					return []byte(`{"result":{"pane":{"foreground_cwd":"/tmp"}}}`), nil
				case name == "herdr" && args[0] == "tab":
					return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","label":"agents","focused":true}]}}`), nil
				case name == "herdr" && args[0] == "pane" && args[1] == "list":
					return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","focused":true,"pid":42}]}}`), nil
				}
				return nil, os.ErrNotExist
			})
			// OpenCode's transcript lives in the message table: no rows yet.
			withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
				return []byte("[]"), nil
			})
			withProcs(t, []procInfo{
				{PID: 42, PPID: 1, Exe: "/bin/sh"},
				{PID: 50, PPID: 42, Exe: h.exe, Cwd: t.TempDir()},
			})
			got := fetchSession(42).fetchConversation(context.Background(), convReq{})
			if !got.Available || got.Harness != h.name || !got.Reset || len(got.Messages) != 0 {
				t.Fatalf("fresh %s fetch = %+v, want an available empty snapshot", h.name, got)
			}
		})
	}
}

// TestFetchConversationPendingHoldsBoundSession: when a client already holds a
// bound session (SessionID + Cursor) and a later poll transiently resolves to
// resolvePending (e.g. sqlite3 busy or an lsof miss while agy is blocked),
// fetchConversation must NOT reset the client's messages to empty; it holds the
// session and cursor while still delivering the live blocked status.
func TestFetchConversationPendingHoldsBoundSession(t *testing.T) {
	withHome(t, t.TempDir())
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "herdr" && args[0] == "pane" && args[1] == "current":
			return []byte(`{"result":{"pane":{"foreground_cwd":"/tmp"}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","label":"agents","focused":true}]}}`), nil
		case name == "herdr" && args[0] == "pane" && args[1] == "list":
			return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","focused":true,"pid":42,"status":{"state":"blocked","kind":"permission","msg":"Allow command?"}}]}}`), nil
		}
		return nil, os.ErrNotExist
	})
	withOpenFiles(t, func(context.Context, int) []string { return nil })
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		return nil, os.ErrPermission
	})
	withProcs(t, []procInfo{
		{PID: 42, PPID: 1, Exe: "/bin/sh"},
		{PID: 50, PPID: 42, Exe: "/usr/local/bin/agy", Cwd: t.TempDir()},
	})
	got := fetchSession(42).fetchConversation(context.Background(), convReq{
		TabID:     "w1:p1",
		SessionID: "sess-1",
		Cursor:    "1234",
	})
	if !got.Available || got.Reset {
		t.Fatalf("fetch = %+v, want available with reset=false", got)
	}
	if got.SessionID != "sess-1" || got.Cursor != "1234" {
		t.Fatalf("session/cursor = %q/%q, want sess-1/1234", got.SessionID, got.Cursor)
	}
	if got.Status == nil || got.Status.State != "blocked" {
		t.Fatalf("status = %+v, want blocked", got.Status)
	}
	if len(got.Messages) != 0 {
		t.Fatalf("messages = %+v, want empty increment", got.Messages)
	}
}

// ── Antigravity (agy) ──────────────────────────────────────────────────────

// agyFixture is the checked-in antigravity session the reader is pinned to: a
// user prompt, two model steps that reason and call tools, and the answer.
func agyFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "antigravity", "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestParseAntigravity: the step log parses into the same message model as the
// other harnesses — the prompt as a user turn, the model's reason/tool steps
// folded onto its answer, and tool output never surfaced.
func TestParseAntigravity(t *testing.T) {
	msgs, model := parseTranscript(harnessAntigravity, agyFixture(t))
	if model != "gemini-example-medium" {
		t.Errorf("model = %q", model)
	}
	if len(msgs) != 2 {
		t.Fatalf("messages = %+v, want the prompt and the answer", msgs)
	}
	if msgs[0].Role != "user" || msgs[0].Text != "Add a bounded retry to the uploader and tell me what you changed." || msgs[0].Thinking != "" || msgs[0].ToolCalls != 0 {
		t.Fatalf("user turn = %+v", msgs[0])
	}
	got := msgs[1]
	if got.Role != "assistant" {
		t.Fatalf("answer role = %q", got.Role)
	}
	if got.Text != "Done: the uploader now retries three times with backoff before it fails." {
		t.Errorf("answer text = %q", got.Text)
	}
	want := "The uploader needs a bounded retry loop; read the current send path first.\n\nWrap the send in a three-attempt loop with backoff."
	if got.Thinking != want {
		t.Errorf("answer thinking = %q, want %q", got.Thinking, want)
	}
	if got.ToolCalls != 2 {
		t.Errorf("answer tool calls = %d, want 2", got.ToolCalls)
	}
}

// TestParseAntigravitySkipsUnknown: a system note, a bare tool-output step and
// a malformed line are all skipped without failing the read.
func TestParseAntigravitySkipsUnknown(t *testing.T) {
	data := strings.Join([]string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-01-02T03:04:05Z","content":"note"}`,
		`{"step_index":1,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-01-02T03:04:06Z","content":"Command exited with code 0."}`,
		`not json`,
	}, "\n")
	if msgs, _ := parseTranscript(harnessAntigravity, []byte(data)); len(msgs) != 0 {
		t.Fatalf("messages = %+v, want none", msgs)
	}
}

// TestResolveAntigravityUnique: the one summary row whose workspace holds the
// pane's cwd and that was written no earlier than the pane process binds the
// session, and its step log reads back as messages.
func TestResolveAntigravityUnique(t *testing.T) {
	home := t.TempDir()
	id := "11111111-2222-4333-8444-555555555555"
	writeFile(t, filepath.Join(agyRoot(home), "conversation_summaries.db"), "")
	tr0 := writeFile(t, filepath.Join(agyRoot(home), "brain", id, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	withRunConv(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "sqlite3" {
			t.Fatalf("ran %q", name)
		}
		return []byte(`[{"conversation_id":"` + id + `","last_modified_time":"2026-01-02 03:04:10.46348691+00:00",` +
			`"workspace_uris":"[\"file:///opt/data\",\"file:///opt/data/tunn.sh\"]"}]`), nil
	})
	start := int64(1767323000) // 2026-01-02T03:03:20Z, before the row
	tr, out := resolveAntigravity(context.Background(), home, paneProc{pid: 7, cwd: "/opt/data/tunn.sh", start: start})
	if out != resolveFound || tr.path != tr0 || tr.sessionID != id || tr.harness != harnessAntigravity {
		t.Fatalf("resolveAntigravity = %+v, out %v", tr, out)
	}
	msgs, _, _, reset, ok := readTranscript(context.Background(), tr, "", "")
	if !ok || !reset || len(msgs) != 2 || msgs[1].Text == "" {
		t.Fatalf("readTranscript = %+v reset=%v ok=%v", msgs, reset, ok)
	}
}

// TestResolveAntigravityIgnoresCascadeChildren: Antigravity records a
// conversation TREE — the pane's own session is the ROOT row and every
// subagent it launches is a child row (parent_conversation_id set) that
// inherits the same workspace_uris. The reported live shape is one root plus
// several children, all exact-workspace matches and all newer than the pane:
// the children are that session's OWN subagent runs, never the session, so the
// resolver binds the root instead of tying on the whole set.
func TestResolveAntigravityIgnoresCascadeChildren(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(agyRoot(home), "conversation_summaries.db"), "")
	root := "302a389d-2175-4449-b655-ba01f1aa9960"
	children := []string{
		"003a9793-1ffb-41c0-9449-718c53c8b8ba",
		"ccdb4771-26f1-47ba-a65c-a2dee047136a",
		"d1f06e2c-fb98-4689-ba9a-581fef7436e3",
		"0ef06fc8-3b36-45e6-b91b-6a1b08f7a0e3",
	}
	for _, id := range append([]string{root}, children...) {
		writeFile(t, filepath.Join(agyRoot(home), "brain", id, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	}
	// Every row carries the workspace CHAIN the pane was handed; the cwd is the
	// exact last element, so all five are exact matches.
	ws := `[\"file:///Users/meng/Projects\",\"file:///Users/meng/Projects/tunn.sh\"]`
	var b strings.Builder
	b.WriteString(`[`)
	first := true
	add := func(id, parent, mod string) {
		if !first {
			b.WriteString(",")
		}
		first = false
		b.WriteString(`{"conversation_id":"` + id + `","last_modified_time":"` + mod + `",` +
			`"workspace_uris":"` + ws + `","parent_conversation_id":"` + parent + `"}`)
	}
	// Newest first, as the index returns them: four children, then the root.
	add(children[0], root, "2026-01-02 03:04:20+00:00")
	add(children[1], root, "2026-01-02 03:04:19+00:00")
	add(children[2], root, "2026-01-02 03:04:18+00:00")
	add(children[3], root, "2026-01-02 03:04:17+00:00")
	add(root, "", "2026-01-02 03:04:10+00:00")
	b.WriteString(`]`)
	rows := b.String()
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(rows), nil })
	start := int64(1767323000) // before every row
	tr, out := resolveAntigravity(context.Background(), home, paneProc{pid: 7, cwd: "/Users/meng/Projects/tunn.sh", start: start})
	if out != resolveFound || tr.sessionID != root {
		t.Fatalf("resolveAntigravity(root + 4 children) = %+v, out %v; want the root %s", tr, out, root)
	}
	want := filepath.Join(agyRoot(home), "brain", root, ".system_generated", "logs", "transcript.jsonl")
	if tr.path != want {
		t.Fatalf("transcript path = %q, want the root's %q", tr.path, want)
	}
	if tr.harness != harnessAntigravity {
		t.Fatalf("harness = %q, want %q", tr.harness, harnessAntigravity)
	}
	for _, id := range children {
		if tr.sessionID == id {
			t.Fatalf("resolved to child %s; a cascade child is never the session", id)
		}
	}
}

// TestResolveAntigravityAmbiguousAndStale: two rows that match one cwd are
// ambiguity (pending, never a guess), and a row older than the pane process is
// not a candidate at all.
func TestResolveAntigravityAmbiguousAndStale(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(agyRoot(home), "conversation_summaries.db"), "")
	// Both candidates have a step log on disk, so the only thing that keeps
	// this pending is the tie itself — not a missing transcript.
	for _, id := range []string{"a", "b"} {
		writeFile(t, filepath.Join(agyRoot(home), "brain", id, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	}
	rows := `[{"conversation_id":"a","last_modified_time":"2026-01-02 03:04:10+00:00","workspace_uris":"[\"file:///opt/data\"]"},` +
		`{"conversation_id":"b","last_modified_time":"2026-01-02 03:04:11+00:00","workspace_uris":"[\"file:///opt/data\"]"}]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(rows), nil })
	if _, out := resolveAntigravity(context.Background(), home, paneProc{cwd: "/opt/data", start: 1767323000}); out != resolvePending {
		t.Fatalf("resolveAntigravity(two rows) = %v, want pending", out)
	}

	// One row matches the cwd but predates the pane: no candidate -> pending.
	stale := `[{"conversation_id":"a","last_modified_time":"2026-01-02 03:00:00+00:00","workspace_uris":"[\"file:///opt/data\"]"}]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(stale), nil })
	if _, out := resolveAntigravity(context.Background(), home, paneProc{cwd: "/opt/data", start: 1767323000}); out != resolvePending {
		t.Fatalf("resolveAntigravity(stale row) = %v, want pending", out)
	}

	// A row whose workspace does not hold the cwd is not this pane's.
	other := `[{"conversation_id":"a","last_modified_time":"2026-01-02 03:04:10+00:00","workspace_uris":"[\"file:///home/dev/src\"]"}]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(other), nil })
	if _, out := resolveAntigravity(context.Background(), home, paneProc{cwd: "/opt/data", start: 1767323000}); out != resolvePending {
		t.Fatalf("resolveAntigravity(other cwd) = %v, want pending", out)
	}
}

// TestResolveAntigravityPrefersExactWorkspace: Antigravity records the workspace
// CHAIN (a run in /opt/data/tunn.sh is recorded as
// ["file:///opt/data","file:///opt/data/tunn.sh"]), so an unrelated session —
// another agy pane, or a worker started in the parent — shares that ancestor
// row. A row naming the cwd EXACTLY is the pane's own session even while an
// ancestor-only row is live; the ancestor rule is a fallback only, and two
// ancestors are a tie again.
func TestResolveAntigravityPrefersExactWorkspace(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(agyRoot(home), "conversation_summaries.db"), "")
	for _, id := range []string{"mine", "theirs"} {
		writeFile(t, filepath.Join(agyRoot(home), "brain", id, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	}
	pane := paneProc{cwd: "/opt/data/tunn.sh", start: 1767323000}

	// Both rows are newer than the pane: "theirs" was started in the parent
	// directory, so it only ever matches as an ancestor.
	both := `[{"conversation_id":"theirs","last_modified_time":"2026-01-02 03:04:11+00:00","workspace_uris":"[\"file:///opt/data\"]"},` +
		`{"conversation_id":"mine","last_modified_time":"2026-01-02 03:04:12+00:00","workspace_uris":"[\"file:///opt/data\",\"file:///opt/data/tunn.sh\"]"}]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(both), nil })
	if tr, out := resolveAntigravity(context.Background(), home, pane); out != resolveFound || tr.sessionID != "mine" {
		t.Fatalf("resolveAntigravity(exact + ancestor) = %+v, out %v; want the exact-workspace row", tr, out)
	}

	// With nothing naming the cwd, a single ancestor row still binds.
	only := `[{"conversation_id":"theirs","last_modified_time":"2026-01-02 03:04:11+00:00","workspace_uris":"[\"file:///opt/data\"]"}]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(only), nil })
	if tr, out := resolveAntigravity(context.Background(), home, pane); out != resolveFound || tr.sessionID != "theirs" {
		t.Fatalf("resolveAntigravity(ancestor only) = %+v, out %v; want the ancestor fallback", tr, out)
	}

	// Two ancestor rows are a tie: pending, never a guess.
	two := `[{"conversation_id":"theirs","last_modified_time":"2026-01-02 03:04:11+00:00","workspace_uris":"[\"file:///opt/data\"]"},` +
		`{"conversation_id":"mine","last_modified_time":"2026-01-02 03:04:12+00:00","workspace_uris":"[\"file:///opt/data\"]"}]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(two), nil })
	if _, out := resolveAntigravity(context.Background(), home, pane); out != resolvePending {
		t.Fatalf("resolveAntigravity(two ancestor rows) = %v, want pending", out)
	}
}

// TestResolveAntigravityAbsentAndFailed: an absent database is pending without
// ever asking sqlite3, and a query that fails stays pending too — never a
// crash, never a wrong session.
func TestResolveAntigravityAbsentAndFailed(t *testing.T) {
	home := t.TempDir()
	ran := false
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		ran = true
		return nil, os.ErrNotExist
	})
	if _, out := resolveAntigravity(context.Background(), home, paneProc{cwd: "/opt/data"}); out != resolvePending {
		t.Fatalf("resolveAntigravity(no db) = %v, want pending", out)
	}
	if ran {
		t.Error("sqlite3 was invoked with no database on disk")
	}

	writeFile(t, filepath.Join(agyRoot(home), "conversation_summaries.db"), "")
	if _, out := resolveAntigravity(context.Background(), home, paneProc{cwd: "/opt/data"}); out != resolvePending {
		t.Fatalf("resolveAntigravity(sqlite failed) = %v, want pending", out)
	}
}

// TestAgyWorkspaceHas: the workspace list is matched against the pane's cwd
// both exactly and as an ancestor directory.
func TestAgyWorkspaceHas(t *testing.T) {
	uris := `["file:///opt/data","file:///opt/data/tunn.sh"]`
	for _, cwd := range []string{"/opt/data", "/opt/data/tunn.sh", "/opt/data/tunn.sh/internal"} {
		if !agyWorkspaceHas(uris, cwd) {
			t.Errorf("agyWorkspaceHas(%q) = false, want true", cwd)
		}
	}
	for _, cwd := range []string{"/opt/other", "/opt", ""} {
		if agyWorkspaceHas(uris, cwd) {
			t.Errorf("agyWorkspaceHas(%q) = true, want false", cwd)
		}
	}
}

// TestResolveAntigravityCLIFlag: an explicit --conversation / --resume / -r
// flag binds directly without touching sqlite3 or open file descriptors.
func TestResolveAntigravityCLIFlag(t *testing.T) {
	home := t.TempDir()
	id := "conv-flag-1"
	tr0 := writeFile(t, filepath.Join(agyRoot(home), "brain", id, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("sqlite3 should not run when CLI flag names the conversation")
		return nil, nil
	})
	withOpenFiles(t, func(context.Context, int) []string {
		t.Fatal("openFiles should not run when CLI flag names the conversation")
		return nil
	})
	for _, argv := range [][]string{
		{"agy", "--conversation", id},
		{"agy", "--resume=" + id},
		{"agy", "-r", id},
	} {
		tr, out := resolveAntigravity(context.Background(), home, paneProc{pid: 7, argv: argv, cwd: "/opt/data/tunn.sh"})
		if out != resolveFound || tr.path != tr0 || tr.sessionID != id {
			t.Fatalf("argv=%v: got %+v out=%v, want %s", argv, tr, out, id)
		}
	}
}

// TestResolveAntigravityOpenDB: multiple agy panes in the same workspace each
// open their own conversations/<id>.db (+ -wal/-shm), binding 1-to-1 without
// querying conversation_summaries.db and even while subagent brain/ dirs are
// open in the same process.
func TestResolveAntigravityOpenDB(t *testing.T) {
	home := t.TempDir()
	root := agyRoot(home)
	idA := "conv-pane-a"
	idB := "conv-pane-b"
	child := "conv-child-1"
	trA := writeFile(t, filepath.Join(root, "brain", idA, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	trB := writeFile(t, filepath.Join(root, "brain", idB, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	writeFile(t, filepath.Join(root, "brain", child, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))

	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("sqlite3 should not run when a single conversations/<id>.db is open")
		return nil, nil
	})
	withOpenFiles(t, func(_ context.Context, pid int) []string {
		switch pid {
		case 101:
			return []string{
				filepath.Join(root, "conversation_summaries.db"),
				filepath.Join(root, "conversations", idA+".db"),
				filepath.Join(root, "conversations", idA+".db-wal"),
				filepath.Join(root, "conversations", idA+".db-shm"),
				filepath.Join(root, "brain", idA),
				filepath.Join(root, "brain", child, ".system_generated"),
			}
		case 102:
			return []string{
				filepath.Join(root, "conversations", idB+".db-shm"),
				filepath.Join(root, "conversations", idB+".db"),
			}
		}
		return nil
	})

	tr, out := resolveAntigravity(context.Background(), home, paneProc{pid: 101, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != trA || tr.sessionID != idA {
		t.Fatalf("pane 101 = %+v out=%v, want %s", tr, out, idA)
	}
	tr, out = resolveAntigravity(context.Background(), home, paneProc{pid: 102, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != trB || tr.sessionID != idB {
		t.Fatalf("pane 102 = %+v out=%v, want %s", tr, out, idB)
	}
}

// TestResolveAntigravityOpenDBMultiple: when one agy PID has multiple
// conversations/*.db handles open, cascade children are ignored and the newest
// root among that PID's own handles wins.
func TestResolveAntigravityOpenDBMultiple(t *testing.T) {
	home := t.TempDir()
	root := agyRoot(home)
	oldRoot := "conv-old-root"
	newRoot := "conv-new-root"
	child := "conv-child"
	trNew := writeFile(t, filepath.Join(root, "brain", newRoot, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	writeFile(t, filepath.Join(root, "brain", oldRoot, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	writeFile(t, filepath.Join(root, "brain", child, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	writeFile(t, filepath.Join(root, "conversation_summaries.db"), "")

	withOpenFiles(t, func(context.Context, int) []string {
		return []string{
			filepath.Join(root, "conversations", oldRoot+".db"),
			filepath.Join(root, "conversations", newRoot+".db"),
			filepath.Join(root, "conversations", child+".db"),
		}
	})
	rows := `[` +
		`{"conversation_id":"` + child + `","last_modified_time":"2026-01-02 03:05:00+00:00","parent_conversation_id":"` + newRoot + `"},` +
		`{"conversation_id":"` + newRoot + `","last_modified_time":"2026-01-02 03:04:20+00:00","parent_conversation_id":""},` +
		`{"conversation_id":"` + oldRoot + `","last_modified_time":"2026-01-02 03:04:10+00:00","parent_conversation_id":""}` +
		`]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(rows), nil })

	tr, out := resolveAntigravity(context.Background(), home, paneProc{pid: 201, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != trNew || tr.sessionID != newRoot {
		t.Fatalf("got %+v out=%v, want %s", tr, out, newRoot)
	}
}

// TestResolveAntigravityOpenBrainFallback: when no conversations/*.db is open
// yet, a single open brain/<id> directory (or a single root after filtering
// cascade children) binds the pane.
func TestResolveAntigravityOpenBrainFallback(t *testing.T) {
	home := t.TempDir()
	root := agyRoot(home)
	id := "conv-brain-only"
	child := "conv-brain-child"
	tr0 := writeFile(t, filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	writeFile(t, filepath.Join(root, "brain", child, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))

	// Single brain/<id>: binds without touching sqlite3.
	withOpenFiles(t, func(context.Context, int) []string {
		return []string{
			filepath.Join(root, "brain", id),
			filepath.Join(root, "brain", id, "scratch"),
		}
	})
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("sqlite3 should not run for a single brain/<id>")
		return nil, nil
	})
	tr, out := resolveAntigravity(context.Background(), home, paneProc{pid: 301, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != tr0 || tr.sessionID != id {
		t.Fatalf("single brain = %+v out=%v, want %s", tr, out, id)
	}

	// Root + child brain dirs: filters out the child via conversation_summaries.db.
	writeFile(t, filepath.Join(root, "conversation_summaries.db"), "")
	withOpenFiles(t, func(context.Context, int) []string {
		return []string{
			filepath.Join(root, "brain", id),
			filepath.Join(root, "brain", child),
		}
	})
	rows := `[` +
		`{"conversation_id":"` + child + `","last_modified_time":"2026-01-02 03:05:00+00:00","parent_conversation_id":"` + id + `"},` +
		`{"conversation_id":"` + id + `","last_modified_time":"2026-01-02 03:04:10+00:00","parent_conversation_id":""}` +
		`]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(rows), nil })
	tr, out = resolveAntigravity(context.Background(), home, paneProc{pid: 301, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != tr0 || tr.sessionID != id {
		t.Fatalf("root+child brain = %+v out=%v, want %s", tr, out, id)
	}
}

// TestResolveSessionPopulatesStart: when a caller (macOS ps or herdr
// process-info) supplies start=0, resolveSession lazily looks up the process
// start time so stale conversations in the same workspace are filtered out.
func TestResolveSessionPopulatesStart(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	withOpenFiles(t, func(context.Context, int) []string { return nil })
	withProcStart(t, func(context.Context, int) int64 { return 1767323000 }) // 2026-01-02T03:03:20Z

	oldID := "conv-stale"
	newID := "conv-fresh"
	writeFile(t, filepath.Join(agyRoot(home), "conversation_summaries.db"), "")
	writeFile(t, filepath.Join(agyRoot(home), "brain", oldID, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	trNew := writeFile(t, filepath.Join(agyRoot(home), "brain", newID, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))

	rows := `[` +
		`{"conversation_id":"` + newID + `","last_modified_time":"2026-01-02 03:04:10+00:00","workspace_uris":"[\"file:///opt/data/tunn.sh\"]"},` +
		`{"conversation_id":"` + oldID + `","last_modified_time":"2026-01-02 02:00:00+00:00","workspace_uris":"[\"file:///opt/data/tunn.sh\"]"}` +
		`]`
	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) { return []byte(rows), nil })

	tr, out := resolveSession(context.Background(), harnessAntigravity, paneProc{pid: 42, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != trNew || tr.sessionID != newID {
		t.Fatalf("resolveSession = %+v out=%v, want %s", tr, out, newID)
	}
}

func TestParseLsofNamesAndLstart(t *testing.T) {
	lsof := "p123\nfcwd\nn/opt/data/tunn.sh\nf14\nn/home/dev/.gemini/antigravity-cli/conversations/abc.db\nf15\nnlocalhost:8080\n"
	got := parseLsofNames([]byte(lsof))
	if len(got) != 2 || got[0] != "/opt/data/tunn.sh" || got[1] != "/home/dev/.gemini/antigravity-cli/conversations/abc.db" {
		t.Fatalf("parseLsofNames = %q", got)
	}
	ts := parseLstart("Fri Jan  2 03:04:05 2026\n", time.UTC)
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Unix()
	if ts != want {
		t.Fatalf("parseLstart = %d, want %d", ts, want)
	}
	if parseLstart("not a date", time.UTC) != 0 {
		t.Fatal("parseLstart accepted garbage")
	}
}

// TestAgyTranscriptPrefersFull: when both transcript.jsonl (compact, truncates
// long PLANNER_RESPONSE bodies) and transcript_full.jsonl exist, agyTranscript
// prefers transcript_full.jsonl and falls back to transcript.jsonl when absent.
func TestAgyTranscriptPrefersFull(t *testing.T) {
	home := t.TempDir()
	root := agyRoot(home)
	id := "conv-full-pref"
	dir := filepath.Join(root, "brain", id, ".system_generated", "logs")

	compact := writeFile(t, filepath.Join(dir, "transcript.jsonl"), string(agyFixture(t)))
	if got := agyTranscript(root, id); got != compact {
		t.Fatalf("compact only: agyTranscript = %q, want %q", got, compact)
	}

	full := writeFile(t, filepath.Join(dir, "transcript_full.jsonl"), string(agyFixture(t)))
	if got := agyTranscript(root, id); got != full {
		t.Fatalf("both present: agyTranscript = %q, want %q", got, full)
	}
}

// TestResolveAntigravityPresenceLock: an idle agy process closes
// conversations/<id>.db and can keep several older brain/<id> directories open
// across conversation switches and subagents, while holding a single
// presence/<id>.lock for its active conversation. That lock binds 1-to-1
// without querying sqlite3 and takes precedence over stale db handles.
func TestResolveAntigravityPresenceLock(t *testing.T) {
	home := t.TempDir()
	root := agyRoot(home)
	active := "conv-active"
	older := "conv-older-root"
	child := "conv-subagent"
	trActive := writeFile(t, filepath.Join(root, "brain", active, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	writeFile(t, filepath.Join(root, "brain", older, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	writeFile(t, filepath.Join(root, "brain", child, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))

	withRunConv(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("sqlite3 should not run when a single presence/<id>.lock is open")
		return nil, nil
	})

	// Idle agy: no conversations/*.db, multiple brain/ dirs, one presence/*.lock.
	withOpenFiles(t, func(context.Context, int) []string {
		return []string{
			filepath.Join(root, "conversation_summaries.db"),
			filepath.Join(root, "presence", active+".lock"),
			filepath.Join(root, "brain", older),
			filepath.Join(root, "brain", active),
			filepath.Join(root, "brain", child, ".system_generated"),
		}
	})
	tr, out := resolveAntigravity(context.Background(), home, paneProc{pid: 401, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != trActive || tr.sessionID != active {
		t.Fatalf("idle presence lock = %+v out=%v, want %s", tr, out, active)
	}

	// Presence lock takes precedence over a stale conversations/<older>.db.
	withOpenFiles(t, func(context.Context, int) []string {
		return []string{
			filepath.Join(root, "presence", active+".lock"),
			filepath.Join(root, "conversations", older+".db"),
			filepath.Join(root, "brain", older),
			filepath.Join(root, "brain", active),
		}
	})
	tr, out = resolveAntigravity(context.Background(), home, paneProc{pid: 402, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != trActive || tr.sessionID != active {
		t.Fatalf("presence lock over stale db = %+v out=%v, want %s", tr, out, active)
	}
}

// TestResolveAntigravitySummariesWAL: conversation_summaries.db uses SQLite WAL
// mode. After agy checkpoints and removes -wal/-shm, sqlite3 -readonly fails
// with SQLITE_CANTOPEN (14); PRAGMA query_only = ON reads it cleanly.
func TestResolveAntigravitySummariesWAL(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not in PATH")
	}
	home := t.TempDir()
	root := agyRoot(home)
	id := "conv-wal-1"
	tr0 := writeFile(t, filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript.jsonl"), string(agyFixture(t)))
	db := filepath.Join(root, "conversation_summaries.db")
	sql := `PRAGMA journal_mode=WAL;
CREATE TABLE conversation_summaries (
  conversation_id TEXT,
  last_modified_time TEXT,
  workspace_uris TEXT,
  parent_conversation_id TEXT
);
INSERT INTO conversation_summaries VALUES ('` + id + `', '2026-01-02 03:04:10+00:00', '["file:///opt/data/tunn.sh"]', '');`
	if out, err := exec.Command("sqlite3", db, sql).CombinedOutput(); err != nil {
		t.Fatalf("seed WAL db: %v: %s", err, out)
	}
	// Ensure no -wal/-shm sidecars remain, matching an idle checkpointed DB.
	_ = os.Remove(db + "-wal")
	_ = os.Remove(db + "-shm")

	withOpenFiles(t, func(context.Context, int) []string { return nil })
	tr, out := resolveAntigravity(context.Background(), home, paneProc{pid: 501, cwd: "/opt/data/tunn.sh"})
	if out != resolveFound || tr.path != tr0 || tr.sessionID != id {
		t.Fatalf("WAL summaries resolve = %+v out=%v, want %s", tr, out, id)
	}
}
