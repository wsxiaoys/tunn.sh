package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
)

// tuiosMuxer drives tuios (Terminal UI Operating System), an in-terminal window
// manager with a daemon, workspaces and an Inbox. Its unit is the window: one
// `tuios list-windows` row is one attach unit, whether or not a client is
// attached. tuios is itself an OSC 7501 mux — a program in a pane reports its
// state with `tuios status` (OSC 7501) and tuios turns it into the pane's agent
// state — so its agent status is read from tuios's own record, never guessed
// from screen text.
type tuiosMuxer struct{}

func (tuiosMuxer) Name() string { return "tuios" }

// AttachCmd returns tuios's attach-or-create form: `tuios attach` with no name
// lands the client in the session it last used, or creates one when there is
// none, so a reconnecting login comes back to the same session.
func (tuiosMuxer) AttachCmd() string { return "tuios attach" }

// ensureAttachUnit implements attachUnitEnsurer: when tuios reports zero
// windows, it creates one (`tuios new-window [-s <session>]`) so an interactive
// attach lands in a usable window. When windows already exist — or on any
// error — it does nothing. Always returns "" to keep AttachCmd unchanged.
func (t tuiosMuxer) ensureAttachUnit(ctx context.Context, q Query) (string, error) {
	tabs, _, err := t.Tabs(ctx, q)
	if err != nil || len(tabs) > 0 {
		return "", nil
	}
	args := []string{"new-window"}
	if sess := tuiosSessionFlag(q.Shell); sess != "" {
		args = append(args, "-s", sess)
	}
	_ = runMuxer(ctx, "tuios", args...)
	return "", nil
}

// retargetCmd implements attachRetargeter. tuios's `tuios attach` client paints
// the focused window's pane but does NOT repaint it when focus moves via an
// external `tuios focus-window` (its tab strip follows the change, its pane
// view does not), so a tab select cannot rely on the attached TUI to switch.
// The session instead restarts the child as a single-pane view of the newly
// focused window — `tuios pane-view -w <window>`, the CLI face of the daemon's
// `stream-pane` verb, which snapshots the pane and then streams it — so the
// client repaints to the selected unit while the SSH session and the tuios
// server stay up. Returns "" (leaving the existing child running) when the
// focused window cannot be resolved.
func (tuiosMuxer) RetargetCmd(ctx context.Context, q Query) string {
	win := tuiosFocusedWindowID(ctx, tuiosSessionFlag(q.Shell))
	return tuiosPaneViewCmd(q.Shell, win)
}

// tuiosFocusedWindowID returns the id of a session's focused window, or "" when
// it cannot be read.
func tuiosFocusedWindowID(ctx context.Context, session string) string {
	args := []string{"list-windows"}
	if session != "" {
		args = append(args, "-s", session)
	}
	args = append(args, "--json")
	out, err := runContext(ctx, "tuios", args...)
	if err != nil {
		return ""
	}
	var got struct {
		Windows []tuiosWindow `json:"windows"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	for _, win := range got.Windows {
		if win.Focused {
			return win.WindowID
		}
	}
	return ""
}

// tuiosPaneViewCmd builds a single-pane view command for window from a
// session's configured --shell command line: it keeps the leading global flags
// (e.g. --server) and the session name, and replaces an attach/new subcommand
// with `pane-view -w <window>`. Returns "" when shell is not a tuios
// invocation or window is empty.
func tuiosPaneViewCmd(shell, window string) string {
	window = strings.TrimSpace(window)
	fields := strings.Fields(shell)
	if window == "" || len(fields) == 0 || ProgramName(fields[0]) != "tuios" {
		return ""
	}
	args := fields[1:]
	// Keep only the leading global flags: stop at the first non-flag token, the
	// subcommand (attach/a/new) and any positional session it names.
	keep := args
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			keep = args[:i]
			break
		}
		if tuiosValueFlag(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		keep = args[:i]
		break
	}
	out := append([]string{fields[0]}, keep...)
	if sess := tuiosSessionFlag(shell); sess != "" && !tuiosKeepsSession(keep) {
		out = append(out, "-s", sess)
	}
	out = append(out, "pane-view", "-w", window)
	return strings.Join(out, " ")
}

// tuiosKeepsSession reports whether the retained leading flags already name a
// session (-s / --session), so tuiosPaneViewCmd does not repeat it.
func tuiosKeepsSession(args []string) bool {
	for _, a := range args {
		if a == "-s" || a == "--session" || strings.HasPrefix(a, "--session=") {
			return true
		}
	}
	return false
}

// StripEnv drops tuios's nesting markers (TUIOS_ENV, TUIOS_PANE_ID,
// TUIOS_SESSION, TUIOS_SOCKET, ...) so a child terminal started by a daemon
// running inside a tuios pane does not inherit the parent pane's identity.
func (tuiosMuxer) StripEnv(key string) bool {
	return strings.HasPrefix(key, "TUIOS_")
}

// ChildEnv re-exports the daemon socket a child tuios needs: buildEnv drops
// every TUIOS_* marker, so a `tuios attach` spawned by a daemon that itself
// runs inside a tuios pane would otherwise lose the daemon it must reach.
func (tuiosMuxer) ChildEnv() []string {
	if s := os.Getenv("TUIOS_SOCKET"); s != "" {
		return []string{"TUIOS_SOCKET=" + s}
	}
	return nil
}

// Cwd asks tuios for the focused window's folder via `tuios list-windows`.
func (tuiosMuxer) Cwd(ctx context.Context, q Query) string {
	return tuiosFocusedCwd(ctx, tuiosSessionFlag(q.Shell))
}

// tuiosWindow is one entry of `tuios list-windows --json`. `agent_state` is the
// collapsed pane state in tuios's own vocabulary (idle / working / done /
// needs_input / errored / none), not OSC 7501's; `agent_message` is its
// one-line message. Neither carries the blocked kind.
type tuiosWindow struct {
	WindowID     string `json:"window_id"`
	DisplayName  string `json:"display_name"`
	CustomName   string `json:"custom_name"`
	Title        string `json:"title"`
	Workspace    int    `json:"workspace"`
	Focused      bool   `json:"focused"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	Cwd          string `json:"cwd"`
	AgentState   string `json:"agent_state"`
	AgentMessage string `json:"agent_message"`
}

// Tabs lists tuios's windows as units (empty WorkspaceLabel). The session from
// --shell is targeted with -s; with none, tuios's most recently active session
// answers. Active and the focused cwd follow tuios's focused window directly
// (tuios moves focus natively via focus-window, so there is no client pick).
func (tuiosMuxer) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	sess := tuiosSessionFlag(q.Shell)
	args := []string{"list-windows"}
	if sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, "--json")
	out, err := runContext(ctx, "tuios", args...)
	if err != nil {
		return nil, "", err
	}
	var got struct {
		Shell   string        `json:"shell"`
		Windows []tuiosWindow `json:"windows"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, "", err
	}
	if len(got.Windows) == 0 {
		return nil, "", nil
	}

	tabs := make([]Tab, 0, len(got.Windows))
	cwd := ""
	for _, win := range got.Windows {
		st, agent, statusTitle := tuiosWindowStatusMeta(ctx, sess, win)
		labelIn := tuiosWindowLabelInput(win, got.Shell, agent, statusTitle)
		tabs = append(tabs, Tab{
			ID:        win.WindowID,
			Title:     resolveTabTitle(labelIn),
			App:       resolveTabApp(labelIn),
			Workspace: strconv.Itoa(win.Workspace),
			Active:    win.Focused,
			Status:    st,
			paneCwd:   dir(win.Cwd),
		})
		if q.NeedCwd && win.Focused {
			cwd = dir(win.Cwd)
		}
	}
	return tabs, cwd, nil
}

func tuiosWindowLabelInput(win tuiosWindow, shell, agent, statusTitle string) tabLabelInput {
	rawCwd := strings.TrimSpace(win.Cwd)
	shellName := strings.TrimPrefix(ProgramName(strings.TrimPrefix(strings.TrimSpace(shell), "-")), "-")
	return tabLabelInput{
		ExplicitName:  win.CustomName,
		StatusTitle:   statusTitle,
		TerminalTitle: firstNonEmpty(win.Title, win.DisplayName),
		Agent:         agent,
		Shell:         shellName,
		Cwd:           rawCwd,
		HomeDir:       homeDir(),
		Fallback:      win.WindowID,
	}
}

// tuiosWindowTitle names one tuios window through the shared label pipeline:
// explicit custom name first, then cleaned OSC 7501 status title, then cleaned
// meaningful terminal title, then canonical agent or shell name, and last the
// window ID.
func tuiosWindowTitle(win tuiosWindow, shell, agent string) string {
	return resolveTabTitle(tuiosWindowLabelInput(win, shell, agent, ""))
}

// tuiosWindowStatus reads one window's agent status. `list-windows` carries
// only the collapsed state and message, so the cheap path builds from those; a
// blocked window — the only state whose `kind` matters — forks
// `tuios get-agent-state --json`, whose program_status records are read
// through rawStatus so the kind (permission / question / auth) survives.
func tuiosWindowStatus(ctx context.Context, session string, win tuiosWindow) *AgentStatus {
	st, _, _ := tuiosWindowStatusMeta(ctx, session, win)
	return st
}

func tuiosWindowStatusMeta(ctx context.Context, session string, win tuiosWindow) (*AgentStatus, string, string) {
	state := tuiosState(win.AgentState)
	if state == "" {
		return nil, "", ""
	}
	kind, msg, agent, statusTitle := "", win.AgentMessage, "", ""
	var progress *uint8
	if state == "blocked" {
		full, a, stTitle := tuiosAgentStatusMeta(ctx, session, win.WindowID)
		agent = a
		statusTitle = stTitle
		if full != nil && full.State == "blocked" {
			kind = full.Kind
			if full.Msg != "" {
				msg = full.Msg
			}
			progress = normalizeProgress(full.Progress)
		}
	}
	st, ok := newAgentStatus(state, kind, msg)
	if !ok {
		return nil, agent, statusTitle
	}
	st.Progress = progress
	return &st, agent, statusTitle
}

type tuiosProgramStatus struct {
	rawStatus
	App      string `json:"app"`
	Title    string `json:"title"`
	Progress *uint8 `json:"progress"`
}

// tuiosAgentState is `tuios get-agent-state -w <window> --json`: the collapsed
// agent state in tuios's vocabulary, the blocked kind as `blocked_by`, and the
// OSC 7501 records themselves under `program_status`.
type tuiosAgentState struct {
	State         string               `json:"state"`
	BlockedBy     string               `json:"blocked_by"`
	Message       string               `json:"message"`
	HarnessID     string               `json:"harness_id"`
	ProgramStatus []tuiosProgramStatus `json:"program_status"`
}

// tuiosAgentStatus reads one window's full agent state. The program_status
// records (raw OSC 7501 reports) and the collapsed state/blocked_by (e.g.
// harness hook) are folded together by priority, so a blocked report from
// either source is never hidden behind a working one. Returns nil when nothing
// names a state on either path.
func tuiosAgentStatus(ctx context.Context, session, window string) *AgentStatus {
	st, _, _ := tuiosAgentStatusMeta(ctx, session, window)
	return st
}

func tuiosAgentStatusMeta(ctx context.Context, session, window string) (*AgentStatus, string, string) {
	args := []string{"get-agent-state", "-w", window}
	if session != "" {
		args = append(args, "-s", session)
	}
	args = append(args, "--json")
	out, err := runContext(ctx, "tuios", args...)
	if err != nil {
		return nil, "", ""
	}
	var resp tuiosAgentState
	if json.Unmarshal(out, &resp) != nil {
		return nil, "", ""
	}
	var acc *AgentStatus
	app := strings.TrimSpace(resp.HarnessID)
	statusTitle := ""
	for _, rec := range resp.ProgramStatus {
		recApp := strings.TrimSpace(rec.App)
		recTitle := strings.TrimSpace(rec.Title)
		if st := rec.status(); st != nil {
			st.Progress = normalizeProgress(rec.Progress)
			next := higherStatus(acc, st)
			if next != acc {
				if recApp != "" && app == "" {
					app = recApp
				}
				if recTitle != "" {
					statusTitle = recTitle
				}
			} else {
				if app == "" && recApp != "" {
					app = recApp
				}
				if statusTitle == "" && recTitle != "" {
					statusTitle = recTitle
				}
			}
			acc = next
		} else {
			if app == "" && recApp != "" {
				app = recApp
			}
			if statusTitle == "" && recTitle != "" {
				statusTitle = recTitle
			}
		}
	}
	if st, ok := newAgentStatus(tuiosState(resp.State), tuiosKind(resp.BlockedBy), resp.Message); ok {
		acc = higherStatus(acc, &st)
	}
	return acc, app, statusTitle
}

// tuiosState maps a tuios agent state to the OSC 7501 vocabulary the node
// carries in AgentStatus. tuios calls a blocked pane "needs_input" and an error
// "errored"; "none" (and anything unknown) names no state.
func tuiosState(agentState string) string {
	switch agentState {
	case "idle", "working", "done":
		return agentState
	case "needs_input":
		return "blocked"
	case "errored":
		return "error"
	}
	return ""
}

// tuiosKind maps tuios's `blocked_by` to the OSC 7501 kind: tuios calls a
// permission prompt "approval". An empty or unknown value carries no kind.
func tuiosKind(blockedBy string) string {
	switch blockedBy {
	case "approval":
		return "permission"
	case "question", "auth":
		return blockedBy
	}
	return ""
}

// tuiosFocusedCwd reads the focused window's folder from `tuios list-windows`.
func tuiosFocusedCwd(ctx context.Context, session string) string {
	args := []string{"list-windows"}
	if session != "" {
		args = append(args, "-s", session)
	}
	args = append(args, "--json")
	out, err := runContext(ctx, "tuios", args...)
	if err != nil {
		return ""
	}
	var got struct {
		Windows []tuiosWindow `json:"windows"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	for _, win := range got.Windows {
		if win.Focused {
			return dir(win.Cwd)
		}
	}
	return ""
}

// tuiosSessionFlag extracts a target session from a --shell command line
// (`tuios attach <sess>`, `tuios -s <sess>`, `--session=<sess>`), or "" when
// none is specified.
func tuiosSessionFlag(shell string) string {
	fields := strings.Fields(shell)
	if len(fields) < 2 || ProgramName(fields[0]) != "tuios" {
		return ""
	}
	args := fields[1:]
	// An explicit -s / --session wins wherever it appears before --.
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		switch {
		case args[i] == "-s" || args[i] == "--session":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				return args[i+1]
			}
			return ""
		case strings.HasPrefix(args[i], "--session="):
			return strings.TrimPrefix(args[i], "--session=")
		}
	}
	// Otherwise find the subcommand (skipping leading global flags) and read
	// the positional session that follows attach / a / new.
	subIdx := -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return ""
		}
		if tuiosValueFlag(a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		subIdx = i
		break
	}
	if subIdx < 0 {
		return ""
	}
	switch args[subIdx] {
	case "attach", "a", "new":
		for i := subIdx + 1; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 < len(args) {
					return args[i+1]
				}
				return ""
			}
			if tuiosValueFlag(a) {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			return a
		}
	}
	return ""
}

// tuiosValueFlag reports whether flag takes a separate following argument on
// `tuios attach` / `tuios new`, so the positional session scan skips its value.
func tuiosValueFlag(flag string) bool {
	switch flag {
	case "-s",
		"--session",
		"--border-style",
		"--cpuprofile",
		"--cwd",
		"--dockbar-position",
		"--host",
		"--pprof",
		"--scrollback-lines",
		"--server",
		"--socket",
		"--space",
		"--theme",
		"--window-button-position",
		"--window-button-style",
		"--window-title-position",
		"--zoom-max-width":
		return true
	}
	return false
}

// SelectTab moves tuios's focus to the picked window (`tuios focus-window`).
// tuios tracks focus natively, so q.Unit is left untouched.
func (tuiosMuxer) SelectTab(ctx context.Context, q Query, id string) (string, error) {
	args := []string{"focus-window"}
	if sess := tuiosSessionFlag(q.Shell); sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, id)
	return q.Unit, runMuxer(ctx, "tuios", args...)
}

// NewTab opens a new window in the session from --shell (`tuios new-window`),
// in opts.Cwd when it names an existing absolute directory. A non-empty harness
// runs that coding agent in the new window. Clears any remembered unit pick so
// tuios's own focus leads again.
func (tuiosMuxer) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.Unit, err
	}
	args := []string{"new-window"}
	if sess := tuiosSessionFlag(q.Shell); sess != "" {
		args = append(args, "-s", sess)
	}
	if ws := strings.TrimSpace(opts.Workspace); ws != "" {
		args = append(args, "--workspace", ws)
	}
	if d := dir(strings.TrimSpace(opts.Cwd)); d != "" {
		args = append(args, "--cwd", d)
	}
	if len(argv) > 0 {
		args = append(args, opts.Harness, "--")
		args = append(args, argv...)
	}
	if err := runMuxer(ctx, "tuios", args...); err != nil {
		return q.Unit, err
	}
	return "", nil
}

// CloseTab closes the picked window (`tuios close-window`) and clears any
// remembered unit pick so tuios's own focus leads again.
func (tuiosMuxer) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	args := []string{"close-window"}
	if sess := tuiosSessionFlag(q.Shell); sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, id)
	if err := runMuxer(ctx, "tuios", args...); err != nil {
		return q.Unit, err
	}
	return "", nil
}

// CaptureScreen implements ScreenCapturer via `tuios capture-pane` with
// `--trim --unwrap` so soft-wrapped lines rejoin cleanly without resizing.
func (tuiosMuxer) CaptureScreen(ctx context.Context, q Query, id string) (string, error) {
	if id == "" {
		return "", errors.New("tuios: window id required")
	}
	args := []string{"capture-pane"}
	if sess := tuiosSessionFlag(q.Shell); sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, "-w", id, "--trim", "--unwrap")
	out, err := runContext(ctx, "tuios", args...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// CurrentSize implements SizeQuerier by reading the target (q.Unit) or focused
// window's width x height from `tuios list-windows --json`.
func (tuiosMuxer) CurrentSize(ctx context.Context, q Query) (int, int) {
	args := []string{"list-windows"}
	if sess := tuiosSessionFlag(q.Shell); sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, "--json")
	out, err := runContext(ctx, "tuios", args...)
	if err != nil {
		return 0, 0
	}
	var got struct {
		Windows []tuiosWindow `json:"windows"`
	}
	if json.Unmarshal(out, &got) != nil {
		return 0, 0
	}
	if q.Unit != "" {
		for _, w := range got.Windows {
			if w.WindowID == q.Unit && w.Width > 0 && w.Height > 0 {
				return w.Width, w.Height
			}
		}
	}
	for _, w := range got.Windows {
		if w.Focused && w.Width > 0 && w.Height > 0 {
			return w.Width, w.Height
		}
	}
	for _, w := range got.Windows {
		if w.Width > 0 && w.Height > 0 {
			return w.Width, w.Height
		}
	}
	return 0, 0
}
