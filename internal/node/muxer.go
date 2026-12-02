package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// A muxer is a terminal multiplexer the node may run. One entry collects
// everything tunn.sh knows about it:
//
//   - name: the program as the node runs it — the base of the --shell
//     command, or the executable the node started ("tmux", "herdr").
//   - attach: the invocation the install picker offers as --shell, an
//     attach-or-create that lands a reconnecting login back in the same
//     session. The bare name is not enough: `tmux` with no arguments runs
//     new-session (a fresh session on every login), and only herdr's bare
//     invocation is already attach-or-create. The picker's `value` is this
//     string, not name; programName reads its first word, so detection and
//     cwd are unaffected.
//   - attachable: whether the picker may offer it. False when the muxer has
//     no interactive terminal attach (rex: its CLI `attach` only prints
//     output; keys are not sent), so it is still detected for nestingEnv /
//     muxerCwd but never becomes a --shell choice.
//   - env: environment variables the muxer sets, which a child terminal must
//     not inherit. Otherwise a muxer run as the terminal's --shell would
//     attach to the daemon's own session instead of starting its own. A
//     trailing "*" matches any variable with that prefix.
//   - cwd: ask it for the focused pane's folder, or nil when it cannot answer
//     (the terminal's own process then answers; see procTermCwd).
//   - tabs: list the session's tabs and the focused tab's folder, for a
//     client's TermState poll; nil when the muxer has no structured tab query
//     (rex).
//   - selectTab / newTab / closeTab: drive the muxer's tabs from a client, or
//     nil when it has no structured tab control. newTab takes a workspace and
//     a harness: only herdr places a tab in a named workspace (the others
//     ignore it), and the harness names the coding agent to launch in the new
//     tab ("" leaves a plain shell).
//
// Add a muxer by adding one entry and, if it can be queried, a cwd / tabs
// function.
type muxer struct {
	name       string
	attach     string
	attachable bool
	env        []string
	cwd        func(context.Context, term) string
	tabs       func(context.Context, term) ([]Tab, string)
	selectTab  func(context.Context, term, string) error
	newTab     func(context.Context, term, string, string) error
	closeTab   func(context.Context, term, string) error
}

var muxers = []muxer{
	{
		name:       "tmux",
		attach:     "tmux new -A -s tunn",
		attachable: true,
		env:        []string{"TMUX", "TMUX_PANE"},
		cwd:        tmuxCwd,
		tabs:       tmuxTabs,
		selectTab:  tmuxSelectTab,
		newTab:     tmuxNewTab,
		closeTab:   tmuxCloseTab,
	},
	{
		name:       "herdr",
		attach:     "herdr",
		attachable: true,
		env:        []string{"HERDR_*"},
		cwd:        herdrCwd,
		tabs:       herdrTabs,
		selectTab:  herdrSelectTab,
		newTab:     herdrNewTab,
		closeTab:   herdrCloseTab,
	},
	{
		name:       "zellij",
		attach:     "zellij attach -c tunn",
		attachable: true,
		env:        []string{"ZELLIJ*"},
		cwd:        zellijCwd,
		tabs:       zellijTabs,
		selectTab:  zellijSelectTab,
		newTab:     zellijNewTab,
		closeTab:   zellijCloseTab,
	},
	{
		// Attach is print-only (keys are not sent), so rex is not a picker
		// choice; it stays here for nestingEnv / muxerCwd detection. It has
		// no structured tab query, so it reports the folder only.
		name: "rex",
		env:  []string{"REX_*"},
		cwd:  rexCwd,
	},
}

// sets reports whether k is one of the muxer's environment markers.
func (m muxer) sets(k string) bool {
	for _, v := range m.env {
		if prefix, ok := strings.CutSuffix(v, "*"); ok {
			if strings.HasPrefix(k, prefix) {
				return true
			}
		} else if k == v {
			return true
		}
	}
	return false
}

// nestingEnv reports whether k belongs to tunn.sh itself or to a terminal
// multiplexer the daemon may have been started inside. A child must not
// inherit these, or a muxer run as the terminal's --shell would attach to
// the daemon's session instead of starting its own. TERM is dropped so the
// caller's pty-req terminal type wins (buildEnv appends it last).
func nestingEnv(k string) bool {
	if strings.HasPrefix(k, "TUNN_") || k == "TERM" {
		return true
	}
	for _, m := range muxers {
		if m.sets(k) {
			return true
		}
	}
	return false
}

// runContext runs a muxer's query; a test replaces it.
var runContext = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// activeMuxer names the muxer this terminal runs: the program its --shell
// command names, or — when the node ran that command through a login shell —
// the program the node started, which may have exec'd into a muxer. nil for a
// plain shell.
func activeMuxer(ctx context.Context, t term) *muxer {
	shell := programName(t.shell)
	head := ""
	haveHead := false
	for i := range muxers {
		m := &muxers[i]
		if shell != m.name {
			if !haveHead {
				head, haveHead = headName(ctx, t.pid), true
			}
			if head != m.name {
				continue
			}
		}
		return m
	}
	return nil
}

// muxerCwd asks the muxer this terminal runs, if any, for its focused pane.
func muxerCwd(ctx context.Context, t term) string {
	if m := activeMuxer(ctx, t); m != nil && m.cwd != nil {
		return m.cwd(ctx, t)
	}
	return ""
}

// muxerTabAction runs one tab action ("select", "new", "close") on the muxer
// this terminal runs. It fails when the terminal has no muxer, the muxer has
// no structured tab control (rex), the action needs an id that is missing, or
// a "new" action names an unknown harness.
func muxerTabAction(ctx context.Context, t term, action, id, workspace, harness string) error {
	m := activeMuxer(ctx, t)
	if m == nil {
		return errors.New("no muxer")
	}
	switch action {
	case "select":
		if m.selectTab == nil {
			return fmt.Errorf("%s: tab actions unsupported", m.name)
		}
		if id == "" {
			return errors.New("tab id required")
		}
		return m.selectTab(ctx, t, id)
	case "new":
		if m.newTab == nil {
			return fmt.Errorf("%s: tab actions unsupported", m.name)
		}
		// Fail before any tab is created: an unknown harness must not
		// leave a dead tab behind.
		if _, err := harnessCommand(harness); err != nil {
			return err
		}
		return m.newTab(ctx, t, workspace, harness)
	case "close":
		if m.closeTab == nil {
			return fmt.Errorf("%s: tab actions unsupported", m.name)
		}
		if id == "" {
			return errors.New("tab id required")
		}
		return m.closeTab(ctx, t, id)
	}
	return fmt.Errorf("unknown tab action %q", action)
}

// harnessCommand is the shell command a harness name launches in a new tab.
// The list is fixed — "claude", "codex", "opencode", "pi" each run the
// program of that name — and an empty harness launches nothing (a plain
// shell). Any other name is an error, so a tab is never left silently dead.
func harnessCommand(harness string) (string, error) {
	switch harness {
	case "", harnessClaude, harnessCodex, harnessOpencode, harnessPi:
		return harness, nil
	}
	return "", fmt.Errorf("unknown harness %q", harness)
}

// runMuxer runs one muxer action, discarding its output; the error reaches the
// client, so a failed action is not silent.
func runMuxer(ctx context.Context, name string, args ...string) error {
	_, err := runContext(ctx, name, args...)
	return err
}

// programName is a command line's program as run: its first word without its
// folder ("/usr/bin/tmux", "tmux new -A -s main" both name "tmux").
func programName(cmd string) string {
	word := strings.TrimSpace(cmd)
	if i := strings.IndexAny(word, " \t"); i >= 0 {
		word = word[:i]
	}
	if word == "" {
		return ""
	}
	return filepath.Base(word)
}

// headName is the program the node started, by name: the shell that exec'd a
// muxer, or the muxer itself.
func headName(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		return filepath.Base(exe)
	}
	out, err := runContext(ctx, "ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	if err != nil {
		return ""
	}
	return filepath.Base(strings.TrimSpace(string(out)))
}

// ttyOf is the terminal a process is attached to (/dev/ttys003, /dev/pts/3),
// so a query can name the client that terminal runs. "" when unknown.
func ttyOf(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	out, err := runContext(ctx, "ps", "-o", "tty=", "-p", strconv.Itoa(pid))
	if err != nil {
		return ""
	}
	tty := strings.TrimSpace(string(out))
	if tty == "" || tty == "?" || tty == "-" {
		return ""
	}
	if !strings.HasPrefix(tty, "/") {
		tty = "/dev/" + tty
	}
	return tty
}

// dir is a path only when it names a folder there; "" otherwise.
func dir(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return path
	}
	return ""
}

// ── tmux ───────────────────────────────────────────────────────────────────

// tmuxTabFormat is one window per line: its id, its name, whether it is the
// active one, and its active pane's folder.
const tmuxTabFormat = "#{window_id}\t#{window_name}\t#{window_active}\t#{pane_current_path}"

// tmuxCwd asks tmux. Each client has its own active pane, so the query
// names the client on this terminal's tty; without one, tmux's current
// client answers.
func tmuxCwd(ctx context.Context, t term) string {
	args := []string{"display-message", "-p"}
	if tty := ttyOf(ctx, t.pid); tty != "" {
		args = append(args, "-c", tty)
	}
	out, err := runContext(ctx, "tmux", append(args, "#{pane_current_path}")...)
	if err != nil {
		return ""
	}
	return dir(strings.TrimSpace(string(out)))
}

// tmuxTabs lists the windows of the session this terminal's client is
// attached to, plus that session's active window folder. The session is named
// through the client's tty when there is one, so a second tmux session on the
// node does not answer instead.
func tmuxTabs(ctx context.Context, t term) ([]Tab, string) {
	args := []string{"list-windows", "-F", tmuxTabFormat}
	if tty := ttyOf(ctx, t.pid); tty != "" {
		if sid := tmuxSessionID(ctx, tty); sid != "" {
			args = append(args, "-t", sid)
		}
	}
	out, err := runContext(ctx, "tmux", args...)
	if err != nil {
		return nil, ""
	}
	return tmuxTabsParse(out)
}

// tmuxSessionID is the session a tmux client on tty is attached to.
func tmuxSessionID(ctx context.Context, tty string) string {
	out, err := runContext(ctx, "tmux", "display-message", "-p", "-c", tty, "#{session_id}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// tmuxTabsParse reads tmuxTabs's listing. A line without all four fields is
// skipped; the active window's pane folder is the focused tab's folder.
func tmuxTabsParse(out []byte) ([]Tab, string) {
	var tabs []Tab
	cwd := ""
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 4 {
			continue
		}
		active := f[2] == "1"
		tabs = append(tabs, Tab{ID: f[0], Title: f[1], Active: active})
		if active {
			cwd = dir(f[3])
		}
	}
	return tabs, cwd
}

func tmuxSelectTab(ctx context.Context, _ term, id string) error {
	return runMuxer(ctx, "tmux", "select-window", "-t", id)
}

func tmuxNewTab(ctx context.Context, t term, _, harness string) error {
	args := []string{"new-window"}
	scope := ""
	if tty := ttyOf(ctx, t.pid); tty != "" {
		if sid := tmuxSessionID(ctx, tty); sid != "" {
			scope = sid
		}
	}
	if scope != "" {
		args = append(args, "-t", scope)
	}
	if err := runMuxer(ctx, "tmux", args...); err != nil {
		return err
	}
	return harnessRunTmux(ctx, scope, harness)
}

// harnessRunTmux sends a harness command, plus Enter, into the tmux window
// the client's session just opened. Empty harness sends nothing.
func harnessRunTmux(ctx context.Context, scope, harness string) error {
	cmd, err := harnessCommand(harness)
	if err != nil || cmd == "" {
		return err
	}
	args := []string{"send-keys"}
	if scope != "" {
		args = append(args, "-t", scope)
	}
	return runMuxer(ctx, "tmux", append(args, cmd, "Enter")...)
}

func tmuxCloseTab(ctx context.Context, _ term, id string) error {
	return runMuxer(ctx, "tmux", "kill-window", "-t", id)
}

// ── herdr ──────────────────────────────────────────────────────────────────

// herdrCwd asks herdr, whose `pane current` reports the focused pane's
// live folder.
func herdrCwd(ctx context.Context, _ term) string {
	out, err := runContext(ctx, "herdr", "pane", "current")
	if err != nil {
		return ""
	}
	return herdrPaneCwd(out)
}

// herdrPaneCwd is `herdr pane current`'s answer: the focused pane's live
// folder (foreground_cwd), else where its shell started (cwd).
func herdrPaneCwd(out []byte) string {
	var got struct {
		Result struct {
			Pane struct {
				ForegroundCwd string `json:"foreground_cwd"`
				Cwd           string `json:"cwd"`
			} `json:"pane"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	if d := dir(got.Result.Pane.ForegroundCwd); d != "" {
		return d
	}
	return dir(got.Result.Pane.Cwd)
}

// rawStatus is one record's OSC 7501 status as a muxer prints it, in any of
// the shapes seen in the wild: a nested "status" object (state / kind / msg),
// flat fields of the same names, or a single "agent_status" state string. It
// is embedded in each muxer's tab and pane records, so one decoder reads them
// all. A record that names no state we know reports nothing.
type rawStatus struct {
	Status      *rawStatusDetail `json:"status"`
	State       string           `json:"state"`
	Kind        string           `json:"kind"`
	Msg         string           `json:"msg"`
	AgentStatus string           `json:"agent_status"`
}

type rawStatusDetail struct {
	State string `json:"state"`
	Kind  string `json:"kind"`
	Msg   string `json:"msg"`
}

// status reads the record's status, tolerating each shape (nested object
// first, then the flat fields, then agent_status). nil when none is present.
func (r rawStatus) status() *AgentStatus {
	if r.Status != nil {
		if st, ok := newAgentStatus(r.Status.State, r.Status.Kind, r.Status.Msg); ok {
			return &st
		}
	}
	if st, ok := newAgentStatus(r.State, r.Kind, r.Msg); ok {
		return &st
	}
	if r.AgentStatus != "" {
		if st, ok := newAgentStatus(r.AgentStatus, "", ""); ok {
			return &st
		}
	}
	return nil
}

// herdrTab is one entry of `herdr tab list`: the tab's opaque id, its
// workspace, its label, whether it is focused, its own status, and whatever
// per-pane records the listing carries.
type herdrTab struct {
	ID        string `json:"tab_id"`
	Workspace string `json:"workspace_id"`
	Label     string `json:"label"`
	Focused   bool   `json:"focused"`
	rawStatus
	Panes []rawPaneStatus `json:"panes"`
}

// herdrAgentSession is the read-only native session reference herdr reports
// on `pane list` when an integration has recorded the pane's transcript path
// (e.g. {"agent":"pi","kind":"path","value":"/Users/.../.jsonl"}).
type herdrAgentSession struct {
	Agent string `json:"agent"`
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// rawPaneStatus is one pane record, from either `herdr tab list` (nested in
// its tab) or `herdr pane list` (where tab_id names the owning tab). It also
// carries the pane's process id, herdr's detected agent name, and any native
// agent_session reference.
type rawPaneStatus struct {
	PaneID        string             `json:"pane_id"`
	TabID         string             `json:"tab_id"`
	Focused       bool               `json:"focused"`
	PID           int                `json:"pid"`
	PanePID       int                `json:"pane_pid"`
	Agent         string             `json:"agent"`
	AgentSession  *herdrAgentSession `json:"agent_session"`
	ForegroundCwd string             `json:"foreground_cwd"`
	Cwd           string             `json:"cwd"`
	rawStatus
}

// normalizeHarness maps a muxer-reported agent label to our canonical harness
// vocabulary ("claude", "codex", "opencode", "pi"), or "" when unknown.
func normalizeHarness(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude", "claude-code", "claudecode":
		return harnessClaude
	case "codex", "codex-cli":
		return harnessCodex
	case "opencode", "open-code":
		return harnessOpencode
	case "pi", "pi-coding-agent":
		return harnessPi
	default:
		return ""
	}
}

// herdrPaneHarness returns the canonical harness name herdr reported on this
// pane (from `agent` or `agent_session.agent`), or "" when none.
func (p rawPaneStatus) herdrPaneHarness() string {
	if h := normalizeHarness(p.Agent); h != "" {
		return h
	}
	if p.AgentSession != nil {
		return normalizeHarness(p.AgentSession.Agent)
	}
	return ""
}

// herdrSessionPath returns the direct transcript file path when herdr's
// `agent_session` carries one (kind == "path").
func (p rawPaneStatus) herdrSessionPath() string {
	if p.AgentSession != nil && p.AgentSession.Kind == "path" && p.AgentSession.Value != "" {
		return p.AgentSession.Value
	}
	return ""
}

// procID is the pane's process id, in whichever field the listing names it.
func (p rawPaneStatus) procID() int {
	if p.PID > 0 {
		return p.PID
	}
	return p.PanePID
}

// herdrTabs lists herdr's tabs and the focused pane's folder. The folder
// comes from `pane current`, which names the focused pane's live folder
// rather than the tab's launch folder. Each tab carries its workspace's human
// label (from `herdr workspace list`) and its rolled-up OSC 7501 status,
// reading `herdr pane list` too when the tab listing reports status only per
// pane.
func herdrTabs(ctx context.Context, t term) ([]Tab, string) {
	cwd := herdrCwd(ctx, t)
	out, err := runContext(ctx, "herdr", "tab", "list")
	if err != nil {
		return nil, cwd
	}
	tabs := herdrTabsParse(out)
	if len(tabs) > 0 {
		if wout, werr := runContext(ctx, "herdr", "workspace", "list"); werr == nil {
			herdrMergeWorkspaceLabels(tabs, herdrWorkspacesParse(wout))
		}
		if pout, perr := runContext(ctx, "herdr", "pane", "list"); perr == nil {
			herdrMergePanes(tabs, herdrPanesParse(pout))
		}
	}
	return tabs, cwd
}

// herdrTabsParse reads `herdr tab list`: result.tabs, each with the tab's
// opaque id, its workspace, its label, whether it is focused, and its OSC 7501
// status — its own, folded together with any pane status it carries.
func herdrTabsParse(out []byte) []Tab {
	var got struct {
		Result struct {
			Tabs []herdrTab `json:"tabs"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return nil
	}
	var tabs []Tab
	for _, tb := range got.Result.Tabs {
		tab := Tab{ID: tb.ID, Title: tb.Label, Workspace: tb.Workspace, Active: tb.Focused}
		stat := tb.status()
		for _, p := range tb.Panes {
			stat = higherStatus(stat, p.status())
			tab.panes = appendPanePID(tab.panes, p.procID())
		}
		tab.Status = stat
		tabs = append(tabs, tab)
	}
	return tabs
}

// herdrPanesParse reads `herdr pane list`: result.panes, each naming the tab
// it belongs to and its OSC 7501 status.
func herdrPanesParse(out []byte) []rawPaneStatus {
	var got struct {
		Result struct {
			Panes []rawPaneStatus `json:"panes"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return nil
	}
	return got.Result.Panes
}

// herdrMergePanes folds per-pane status, process ids, and herdr's native
// agent / agent_session metadata into the tabs the panes belong to.
func herdrMergePanes(tabs []Tab, panes []rawPaneStatus) {
	at := make(map[string]int, len(tabs))
	for i := range tabs {
		at[tabs[i].ID] = i
	}
	for _, p := range panes {
		i, ok := at[p.TabID]
		if !ok {
			continue
		}
		tabs[i].Status = higherStatus(tabs[i].Status, p.status())
		tabs[i].panes = appendPanePID(tabs[i].panes, p.procID())
		if p.Focused || tabs[i].paneID == "" {
			if p.PaneID != "" {
				tabs[i].paneID = p.PaneID
			}
			if d := dir(p.ForegroundCwd); d != "" {
				tabs[i].paneCwd = d
			} else if d := dir(p.Cwd); d != "" {
				tabs[i].paneCwd = d
			}
		}
		if h := p.herdrPaneHarness(); h != "" {
			if p.Focused || tabs[i].Harness == "" {
				tabs[i].Harness = h
			}
		}
		if sp := p.herdrSessionPath(); sp != "" {
			if p.Focused || tabs[i].sessionPath == "" {
				tabs[i].sessionPath = sp
			}
		}
	}
}

// herdrWorkspacesParse reads `herdr workspace list`: result.workspaces, each
// with its opaque id and its human label. It returns the id → label map,
// skipping entries herdr reports without a label.
func herdrWorkspacesParse(out []byte) map[string]string {
	var got struct {
		Result struct {
			Workspaces []struct {
				ID    string `json:"workspace_id"`
				Label string `json:"label"`
			} `json:"workspaces"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return nil
	}
	labels := make(map[string]string, len(got.Result.Workspaces))
	for _, w := range got.Result.Workspaces {
		if w.ID != "" && w.Label != "" {
			labels[w.ID] = w.Label
		}
	}
	return labels
}

// herdrMergeWorkspaceLabels stamps each tab with its workspace's human label.
// A tab whose workspace the map does not name keeps an empty label.
func herdrMergeWorkspaceLabels(tabs []Tab, labels map[string]string) {
	for i := range tabs {
		if l := labels[tabs[i].Workspace]; l != "" {
			tabs[i].WorkspaceLabel = l
		}
	}
}

// herdrPaneProcessInfo queries `herdr pane process-info --pane <id>` for a
// pane's shell pid and foreground processes when herdr did not already attach
// a direct agent_session path.
func herdrPaneProcessInfo(ctx context.Context, paneID string) (shellPID int, fg []procInfo) {
	if paneID == "" {
		return 0, nil
	}
	out, err := runContext(ctx, "herdr", "pane", "process-info", "--pane", paneID)
	if err != nil {
		return 0, nil
	}
	var got struct {
		Result struct {
			ProcessInfo struct {
				ShellPID            int `json:"shell_pid"`
				ForegroundProcesses []struct {
					PID   int    `json:"pid"`
					Name  string `json:"name"`
					Argv0 string `json:"argv0"`
					Cwd   string `json:"cwd"`
				} `json:"foreground_processes"`
			} `json:"process_info"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return 0, nil
	}
	pi := got.Result.ProcessInfo
	for _, fp := range pi.ForegroundProcesses {
		var argv []string
		if fp.Argv0 != "" {
			argv = append(argv, fp.Argv0)
		}
		fg = append(fg, procInfo{PID: fp.PID, Exe: fp.Name, Argv: argv, Cwd: fp.Cwd})
	}
	return pi.ShellPID, fg
}

// appendPanePID records a pane's process id once, skipping the unknown ones a
// listing may carry.
func appendPanePID(pids []int, pid int) []int {
	if pid <= 0 {
		return pids
	}
	for _, p := range pids {
		if p == pid {
			return pids
		}
	}
	return append(pids, pid)
}

func herdrSelectTab(ctx context.Context, _ term, id string) error {
	return runMuxer(ctx, "herdr", "tab", "focus", id)
}

// herdrNewTab creates a tab and focuses it, in the given workspace when one is
// named (else herdr's active workspace). A non-empty harness runs that coding
// agent in the new tab's root pane.
func herdrNewTab(ctx context.Context, _ term, workspace, harness string) error {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return err
	}
	args := []string{"tab", "create", "--focus"}
	if workspace != "" {
		args = append(args, "--workspace", workspace)
	}
	out, err := runContext(ctx, "herdr", args...)
	if err != nil {
		return err
	}
	if cmd == "" {
		return nil
	}
	pane := herdrTabPaneID(out)
	if pane == "" {
		return errors.New("herdr: tab create reported no pane id")
	}
	return runMuxer(ctx, "herdr", "pane", "run", pane, cmd)
}

// herdrTabPaneID is the root pane id a `herdr tab create` reply names
// (result.root_pane.pane_id), or "" when the reply carries none.
func herdrTabPaneID(out []byte) string {
	var got struct {
		Result struct {
			RootPane struct {
				PaneID string `json:"pane_id"`
			} `json:"root_pane"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	return got.Result.RootPane.PaneID
}

func herdrCloseTab(ctx context.Context, _ term, id string) error {
	return runMuxer(ctx, "herdr", "tab", "close", id)
}

// ── zellij ─────────────────────────────────────────────────────────────────

// zellijCwd asks zellij. The pane fields differ by version, so both
// spellings are read; anything else leaves the process to answer.
func zellijCwd(ctx context.Context, _ term) string {
	out, err := runContext(ctx, "zellij", "action", "list-panes", "--json")
	if err != nil {
		return ""
	}
	return zellijPaneCwd(out)
}

func zellijPaneCwd(out []byte) string {
	for _, p := range zellijPanes(out) {
		if !p.Focused {
			continue
		}
		if d := dir(p.Cwd); d != "" {
			return d
		}
		return dir(p.CwdAlt)
	}
	return ""
}

// zellijPane is one entry of `zellij action list-panes --json`.
type zellijPane struct {
	TabID   int    `json:"tab_id"`
	TabName string `json:"tab_name"`
	Focused bool   `json:"is_focused"`
	Cwd     string `json:"pane_cwd"`
	CwdAlt  string `json:"cwd"`
	PID     int    `json:"pid"`
	PanePID int    `json:"pane_pid"`
	rawStatus
}

// procID is the pane's process id, in whichever field the listing names it.
func (p zellijPane) procID() int {
	if p.PID > 0 {
		return p.PID
	}
	return p.PanePID
}

// zellijPanes reads `zellij action list-panes --json`. Recent zellij prints a
// bare array; older builds wrap it in {"panes":[…]}.
func zellijPanes(out []byte) []zellijPane {
	var arr []zellijPane
	if err := json.Unmarshal(out, &arr); err == nil && len(arr) > 0 {
		return arr
	}
	var wrapped struct {
		Panes []zellijPane `json:"panes"`
	}
	if json.Unmarshal(out, &wrapped) == nil {
		return wrapped.Panes
	}
	return nil
}

// zellijTabs lists zellij's tabs — one per tab_id, in first-seen order — and
// the focused pane's folder. Zellij tabs have no workspace, so that field
// stays empty.
func zellijTabs(ctx context.Context, _ term) ([]Tab, string) {
	out, err := runContext(ctx, "zellij", "action", "list-panes", "--json")
	if err != nil {
		return nil, ""
	}
	return zellijTabsParse(zellijPanes(out))
}

// zellijTabsParse folds zellij's panes into tabs — one per tab_id, in
// first-seen order — with each tab's OSC 7501 status rolled up from its panes
// (blocked > error > working > done > idle), and returns the focused pane's
// folder. Zellij tabs have no workspace, so that field stays empty. A zellij
// version that reports no status leaves every tab's status nil, never guessed.
func zellijTabsParse(panes []zellijPane) ([]Tab, string) {
	var tabs []Tab
	at := map[int]int{}
	cwd := ""
	for _, p := range panes {
		i, ok := at[p.TabID]
		if !ok {
			tabs = append(tabs, Tab{ID: strconv.Itoa(p.TabID), Title: p.TabName})
			i = len(tabs) - 1
			at[p.TabID] = i
		}
		if st := p.status(); st != nil {
			tabs[i].Status = higherStatus(tabs[i].Status, st)
		}
		tabs[i].panes = appendPanePID(tabs[i].panes, p.procID())
		if !p.Focused {
			continue
		}
		tabs[i].Active = true
		if d := dir(p.Cwd); d != "" {
			cwd = d
		} else if d := dir(p.CwdAlt); d != "" {
			cwd = d
		}
	}
	return tabs, cwd
}

func zellijSelectTab(ctx context.Context, _ term, id string) error {
	return runMuxer(ctx, "zellij", "action", "go-to-tab-by-id", id)
}

func zellijNewTab(ctx context.Context, _ term, _, harness string) error {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return err
	}
	args := []string{"action", "new-tab"}
	if cmd != "" {
		args = append(args, "--", cmd)
	}
	return runMuxer(ctx, "zellij", args...)
}

func zellijCloseTab(ctx context.Context, _ term, id string) error {
	return runMuxer(ctx, "zellij", "action", "close-tab-by-id", id)
}

// ── rex ────────────────────────────────────────────────────────────────────

// rexCwd asks rex, whose `block call process` describes the terminal's child
// and foreground processes. The foreground process's folder is the live one;
// `block call pwd` is the folder the terminal last reported, for a shell set
// up to report it. With no -b, both act on the terminal's own block when
// REX_BLOCK names a live one, else on the focused block of the default
// window.
func rexCwd(ctx context.Context, _ term) string {
	if out, err := runContext(ctx, "rex", "block", "call", "process"); err == nil {
		if d := rexPaneCwd(out); d != "" {
			return d
		}
	}
	out, err := runContext(ctx, "rex", "block", "call", "pwd")
	if err != nil {
		return ""
	}
	return rexPaneCwd(out)
}

// rexPaneCwd is a rex reply naming a folder: the terminal's foreground
// process (foreground.cwd), else the folder the terminal reports for itself
// (cwd), or the one it last reported (pwd). Rex's documentation does not pin
// these shapes, so every spelling is read and a reply that is a bare JSON
// string is accepted too; dir() rejects whatever is not a folder here.
func rexPaneCwd(out []byte) string {
	var s string
	if json.Unmarshal(out, &s) == nil {
		return rexPath(s)
	}
	var got struct {
		Foreground struct {
			Cwd string `json:"cwd"`
		} `json:"foreground"`
		Cwd    string `json:"cwd"`
		Pwd    string `json:"pwd"`
		Result struct {
			Foreground struct {
				Cwd string `json:"cwd"`
			} `json:"foreground"`
			Cwd string `json:"cwd"`
			Pwd string `json:"pwd"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	for _, c := range []string{
		got.Foreground.Cwd, got.Result.Foreground.Cwd,
		got.Cwd, got.Result.Cwd, got.Pwd, got.Result.Pwd,
	} {
		if d := rexPath(c); d != "" {
			return d
		}
	}
	return ""
}

// rexPath is a folder a rex reply names: a plain path, or a file:// URL such
// as file://hostname/Users/you/src, which is how the events reference
// reports pwd. The scheme and authority are dropped to leave the path.
func rexPath(v string) string {
	if strings.HasPrefix(v, "file://") {
		if u, err := url.Parse(v); err == nil {
			v = u.Path
		}
	}
	return dir(v)
}
