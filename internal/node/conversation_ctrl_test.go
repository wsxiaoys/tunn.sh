package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// ── harness on TermState ───────────────────────────────────────────────────

// TestTermStateHarnessContract pins where a harness does and does not appear:
// on the muxer's tabs for herdr and zellij, on the state itself for a plain
// shell, and nowhere for tmux.
func TestTermStateHarnessContract(t *testing.T) {
	work := t.TempDir()

	// herdr: the pane listing names each pane's process id.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "herdr" && args[0] == "pane" && args[1] == "current":
			return []byte(`{"result":{"pane":{"foreground_cwd":` + jsonQuote(work) + `}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[` +
				`{"tab_id":"w1:t1","workspace_id":"w1","label":"agents","focused":true},` +
				`{"tab_id":"w1:t2","workspace_id":"w1","label":"logs","focused":false}]}}`), nil
		case name == "herdr" && args[0] == "pane" && args[1] == "list":
			return []byte(`{"result":{"panes":[` +
				`{"pane_id":"w1:p1","tab_id":"w1:t1","pid":500},` +
				`{"pane_id":"w1:p2","tab_id":"w1:t2","pane_pid":600}]}}`), nil
		}
		return nil, fmt.Errorf("unexpected %s", name)
	})
	withProcs(t, []procInfo{
		{PID: 500, PPID: 1, Exe: "/usr/local/bin/claude"},
		{PID: 600, PPID: 1, Exe: "/usr/local/bin/codex"},
	})
	st := termState(context.Background(), term{shell: "herdr"})
	if len(st.Tabs) != 2 {
		t.Fatalf("tabs = %+v", st.Tabs)
	}
	if st.Tabs[0].Harness != harnessClaude || st.Tabs[1].Harness != harnessCodex {
		t.Fatalf("tab harness = %q/%q, want claude/codex", st.Tabs[0].Harness, st.Tabs[1].Harness)
	}
	if st.Harness != "" {
		t.Errorf("a muxer's terminal carried a top-level harness: %q", st.Harness)
	}

	// zellij: same rule, tabs off the pane listing.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "zellij" {
			return nil, fmt.Errorf("unexpected %s", name)
		}
		return []byte(`[{"tab_id":0,"tab_name":"agents","is_focused":true,"pane_cwd":` + jsonQuote(work) + `,"pane_pid":500}]`), nil
	})
	st = termState(context.Background(), term{shell: "zellij attach -c tunn"})
	if len(st.Tabs) != 1 || st.Tabs[0].Harness != harnessClaude {
		t.Fatalf("zellij tabs = %+v", st.Tabs)
	}

	// tmux is excluded from the agent layer: nothing, even with an agent
	// process in the tree.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "ps":
			return []byte("ttys003\n"), nil
		case name == "tmux" && args[0] == "display-message":
			return []byte("$0\n"), nil
		case name == "tmux" && args[0] == "list-windows":
			return []byte("@0\tagents\t1\t" + work + "\n"), nil
		}
		return nil, fmt.Errorf("unexpected %s", name)
	})
	st = termState(context.Background(), term{pid: 42, shell: "tmux new -A -s tunn"})
	if len(st.Tabs) != 1 || st.Tabs[0].Harness != "" {
		t.Fatalf("tmux tabs = %+v, want no harness", st.Tabs)
	}

	// A plain shell carries the harness on the state itself.
	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return nil, fmt.Errorf("ran unexpectedly")
	})
	withProcs(t, []procInfo{{PID: 50, PPID: 42, Exe: "/usr/local/bin/opencode"}})
	st = termState(context.Background(), term{pid: 42})
	if st.Harness != harnessOpencode {
		t.Fatalf("plain-shell harness = %q", st.Harness)
	}
}

// TestTermStateHarnessAmbiguous: two different agents under one pane is not a
// proof, so the unit stays unlabelled. (A unit is one pane, so the ambiguity
// lives in that pane's process subtree, not across a tab's panes.)
func TestTermStateHarnessAmbiguous(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "herdr" && args[0] == "pane" && args[1] == "current":
			return []byte(`{"result":{"pane":{"foreground_cwd":` + jsonQuote(work) + `}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","label":"agents","focused":true}]}}`), nil
		case name == "herdr" && args[0] == "pane" && args[1] == "list":
			return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","pid":500,"focused":true}]}}`), nil
		}
		return nil, fmt.Errorf("unexpected %s", name)
	})
	withProcs(t, []procInfo{
		{PID: 500, PPID: 1, Exe: "/usr/local/bin/claude"},
		{PID: 501, PPID: 500, Exe: "/usr/local/bin/codex"},
	})
	st := termState(context.Background(), term{shell: "herdr"})
	if len(st.Tabs) != 1 || st.Tabs[0].Harness != "" {
		t.Fatalf("ambiguous unit = %+v, want no harness", st.Tabs)
	}
}

// TestConvTargetRefusesTmux and TestConvTargetHerdr pin the fetch's pane
// resolution: tmux is never agent-capable, and a muxer's tab resolves through
// the pane process the listing names.
func TestConvTargetRefusesTmux(t *testing.T) {
	withRun(t, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "ps" {
			return []byte("ttys003\n"), nil
		}
		return nil, fmt.Errorf("unexpected %s", name)
	})
	withProcs(t, []procInfo{{PID: 500, PPID: 1, Exe: "/usr/local/bin/claude"}})
	if _, ok := convTargetOf(context.Background(), term{pid: 42, shell: "tmux"}, ""); ok {
		t.Fatal("tmux resolved to an agent terminal")
	}
}

func TestConvTargetHerdr(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "herdr" && args[0] == "pane" && args[1] == "current":
			return []byte(`{"result":{"pane":{"foreground_cwd":` + jsonQuote(work) + `}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[` +
				`{"tab_id":"w1:t1","label":"agents","focused":true},` +
				`{"tab_id":"w1:t2","label":"logs","focused":false}]}}`), nil
		case name == "herdr" && args[0] == "pane" && args[1] == "list":
			return []byte(`{"result":{"panes":[` +
				`{"pane_id":"w1:p1","tab_id":"w1:t1","pid":500},` +
				`{"pane_id":"w1:p2","tab_id":"w1:t2","pid":600}]}}`), nil
		}
		return nil, fmt.Errorf("unexpected %s", name)
	})
	withProcs(t, []procInfo{
		{PID: 500, PPID: 1, Exe: "/usr/local/bin/claude"},
		{PID: 600, PPID: 1, Exe: "/usr/local/bin/codex", Cwd: "/home/dev/other"},
	})
	tgt, ok := convTargetOf(context.Background(), term{shell: "herdr"}, "")
	if !ok || tgt.tabID != "w1:p1" || tgt.harness != harnessClaude {
		t.Fatalf("active target = %+v ok=%v", tgt, ok)
	}
	tgt, ok = convTargetOf(context.Background(), term{shell: "herdr"}, "w1:p2")
	if !ok || tgt.tabID != "w1:p2" || tgt.harness != harnessCodex || tgt.agent.cwd != "/home/dev/other" {
		t.Fatalf("named target = %+v ok=%v", tgt, ok)
	}
	if _, ok := convTargetOf(context.Background(), term{shell: "herdr"}, "w9:t9"); ok {
		t.Fatal("an unknown unit resolved")
	}
}

// ── ctrl: conversation ─────────────────────────────────────────────────────

// tunn.ctrl:0 answers a conversation fetch with nothing to bind, and refuses a
// send with no shell to write to.
func TestCtrlConversationNoShell(t *testing.T) {
	cc := openCtrl(t, newCtrlServer(t))
	if got := cc.send(t, `{"op":"conversation","action":"fetch"}`); got != `{"available":false}` {
		t.Fatalf("fetch with no shell = %q", got)
	}
	var send struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(cc.send(t, `{"op":"conversation","action":"send","text":"hi"}`)), &send); err != nil {
		t.Fatal(err)
	}
	if send.OK || send.Error == "" {
		t.Fatalf("send with no shell = %+v", send)
	}
}

// streamCapture drains a session's output in the background, so a test can
// wait for a marker and still read what comes after it.
type streamCapture struct {
	mu sync.Mutex
	b  strings.Builder
}

func capture(r io.Reader) *streamCapture {
	c := &streamCapture{}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				c.mu.Lock()
				c.b.Write(buf[:n])
				c.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	return c
}

func (c *streamCapture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}

func (c *streamCapture) wait(t *testing.T, marker string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(c.text(), marker) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %q; output so far: %q", marker, c.text())
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// ctrlShell starts an interactive /bin/sh on the control server's connection
// and returns the client, its stdin and the captured output. The shell prints
// READY (spelled so the pty's own echo of the command line cannot match it).
func ctrlShell(t *testing.T) (*ssh.Client, *ctrlClient, io.Writer, *streamCapture) {
	t.Helper()
	t.Setenv("SHELL", "/bin/sh")
	cl := newCtrlServer(t)
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	pw, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	cap := capture(out)
	if _, err := io.WriteString(pw, "printf '%s%s\\n' RE ADY\n"); err != nil {
		t.Fatal(err)
	}
	cap.wait(t, "READY", 10*time.Second)
	return cl, openCtrl(t, cl), pw, cap
}

// waitCtrlState polls the state op until its reply contains want.
func waitCtrlState(t *testing.T, cc *ctrlClient, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		last = cc.send(t, `{"op":"state"}`)
		if strings.Contains(last, want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("state never reported %q; last: %s", want, last)
}

// startFakeAgent runs a process named "claude" as a child of the shell, so the
// harness is provable from process metadata alone. extraArgs are appended to
// the agent's command line, so a test can hand it a --resume session id.
func startFakeAgent(t *testing.T, pw io.Writer, extraArgs ...string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	// A shebang script: the interpreter's command line carries the script
	// path (so the argv scan classifies it as an agent) and any flags, and it
	// stays alive. It must not exec, or the argv that names it disappears.
	script := "#!/bin/sh\nsleep 300\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := "'" + bin + "'"
	for _, a := range extraArgs {
		cmd += " '" + a + "'"
	}
	if _, err := io.WriteString(pw, cmd+" &\n"); err != nil {
		t.Fatal(err)
	}
}

// sendRec is the send reply.
type sendRec struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

func sendOp(t *testing.T, cc *ctrlClient, body string) sendRec {
	t.Helper()
	var rec sendRec
	if err := json.Unmarshal([]byte(cc.send(t, `{"op":"conversation","action":"send",`+body+`}`)), &rec); err != nil {
		t.Fatalf("send reply not JSON: %v", err)
	}
	return rec
}

// TestCtrlConversationSend drives the prompt write end to end: a proven agent
// under the active plain shell accepts a prompt (bracketed-pasted, then
// submitted), while an empty prompt, a foreign tab and a blocked agent are
// refused.
func TestCtrlConversationSend(t *testing.T) {
	_, cc, pw, cap := ctrlShell(t)
	startFakeAgent(t, pw)
	waitCtrlState(t, cc, `"harness":"claude"`)

	if got := cc.send(t, `{"op":"conversation","action":"send","text":"PASTECHECK"}`); got != `{"ok":true}` {
		t.Fatalf("send = %q", got)
	}
	cap.wait(t, "PASTECHECK", 5*time.Second)

	if rec := sendOp(t, cc, `"text":"   "`); rec.OK || rec.Error != "empty prompt" {
		t.Errorf("empty prompt = %+v", rec)
	}
	if rec := sendOp(t, cc, `"tab_id":"w1:t1","text":"hi"`); rec.OK || rec.Error != "tab is not active" {
		t.Errorf("foreign tab = %+v", rec)
	}

	// A blocked agent must be answered in the real terminal, not from chat.
	if _, err := io.WriteString(pw, "printf '\\033]7501;state=blocked:kind=permission\\033\\\\'\n"); err != nil {
		t.Fatal(err)
	}
	waitCtrlState(t, cc, `"state":"blocked"`)
	if rec := sendOp(t, cc, `"text":"hi"`); rec.OK || rec.Error != "agent is waiting in terminal" {
		t.Errorf("blocked send = %+v", rec)
	}

	// The prompt was pasted in bracketed-paste form: the terminator reaches
	// the pty, and the pty's own echo of it proves the bytes arrived.
	if !strings.Contains(cap.text(), "\x1b[201~") && !strings.Contains(cap.text(), "^[[201~") {
		t.Errorf("no bracketed-paste terminator reached the pty: %q", cap.text())
	}
}

// TestCtrlConversationFetch: a proven agent with no transcript on disk yet
// still opens an empty conversation (so the client can send the first prompt),
// and the transcript binds on a later fetch once the agent writes it.
func TestCtrlConversationFetch(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	sid := "00000000-0000-4000-8000-00000000000a"
	_, cc, pw, _ := ctrlShell(t)

	startFakeAgent(t, pw, "--resume", sid)
	waitCtrlState(t, cc, `"harness":"claude"`)

	reply := cc.send(t, `{"op":"conversation","action":"fetch"}`)
	var got convFetch
	if err := json.Unmarshal([]byte(reply), &got); err != nil {
		t.Fatalf("fetch reply not JSON: %v (%s)", err, reply)
	}
	if !got.Available || got.Harness != harnessClaude || !got.Reset {
		t.Fatalf("empty fetch = %+v, want an available empty snapshot", got)
	}
	if len(got.Messages) != 0 || got.Cursor != "" {
		t.Fatalf("empty fetch = %+v, want no messages and no cursor", got)
	}

	// The agent writes its transcript: the next fetch binds it and returns it.
	writeFile(t, filepath.Join(home, ".claude", "projects", "anywhere", sid+".jsonl"), claudeFixture)
	reply = cc.send(t, `{"op":"conversation","action":"fetch"}`)
	var next convFetch
	if err := json.Unmarshal([]byte(reply), &next); err != nil {
		t.Fatal(err)
	}
	if !next.Available || !next.Reset || next.SessionID != sid || len(next.Messages) == 0 {
		t.Fatalf("fetch after the transcript appeared = %+v", next)
	}
	if next.Messages[0].Text != "Fix the test" {
		t.Errorf("first message = %+v", next.Messages[0])
	}
}

// TestCtrlConversationFetchClaude drives a real fetch: the agent's command
// line carries --resume, which names the session whose transcript is then
// tailed from a cursor.
func TestCtrlConversationFetchClaude(t *testing.T) {
	home := t.TempDir()
	withHome(t, home)
	sid := "00000000-0000-4000-8000-000000000001"
	writeFile(t, filepath.Join(home, ".claude", "projects", "anywhere", sid+".jsonl"), claudeFixture)

	_, cc, pw, _ := ctrlShell(t)
	startFakeAgent(t, pw, "--resume", sid)
	waitCtrlState(t, cc, `"harness":"claude"`)

	reply := cc.send(t, `{"op":"conversation","action":"fetch"}`)
	var got convFetch
	if err := json.Unmarshal([]byte(reply), &got); err != nil {
		t.Fatalf("fetch reply not JSON: %v (%s)", err, reply)
	}
	if !got.Available || got.Harness != harnessClaude || got.SessionID != sid {
		t.Fatalf("fetch = %+v", got)
	}
	if !got.Reset || got.Cursor == "" || len(got.Messages) == 0 {
		t.Fatalf("first fetch = %+v, want a reset with messages", got)
	}
	if got.Messages[0].Text != "Fix the test" {
		t.Errorf("first message = %+v", got.Messages[0])
	}

	// A poll from the returned cursor carries no new messages and no reset.
	reply = cc.send(t, fmt.Sprintf(`{"op":"conversation","action":"fetch","cursor":%s,"session_id":%s}`,
		jsonQuote(got.Cursor), jsonQuote(got.SessionID)))
	var poll convFetch
	if err := json.Unmarshal([]byte(reply), &poll); err != nil {
		t.Fatal(err)
	}
	if !poll.Available || poll.Reset || len(poll.Messages) != 0 {
		t.Fatalf("incremental fetch = %+v", poll)
	}
}
