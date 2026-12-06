package node

import (
	"context"
	"encoding/json"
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
func (t tuiosMuxer) ensureAttachUnit(ctx context.Context, q muxQuery) (string, error) {
	tabs, _, err := t.Tabs(ctx, q)
	if err != nil || len(tabs) > 0 {
		return "", nil
	}
	args := []string{"new-window"}
	if sess := tuiosSessionFlag(q.shell); sess != "" {
		args = append(args, "-s", sess)
	}
	_ = runMuxer(ctx, "tuios", args...)
	return "", nil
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
func (tuiosMuxer) Cwd(ctx context.Context, q muxQuery) string {
	return tuiosFocusedCwd(ctx, tuiosSessionFlag(q.shell))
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
	Cwd          string `json:"cwd"`
	AgentState   string `json:"agent_state"`
	AgentMessage string `json:"agent_message"`
}

// Tabs lists tuios's windows as units (empty WorkspaceLabel). The session from
// --shell is targeted with -s; with none, tuios's most recently active session
// answers. Active and the focused cwd follow tuios's focused window directly
// (tuios moves focus natively via focus-window, so there is no client pick).
func (tuiosMuxer) Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error) {
	sess := tuiosSessionFlag(q.shell)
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
		st, agent := tuiosWindowStatusAndAgent(ctx, sess, win)
		tabs = append(tabs, Tab{
			ID:        win.WindowID,
			Title:     tuiosWindowTitle(win, got.Shell, agent),
			Workspace: strconv.Itoa(win.Workspace),
			Active:    win.Focused,
			Status:    st,
			paneCwd:   dir(win.Cwd),
		})
		if q.needCwd && win.Focused {
			cwd = dir(win.Cwd)
		}
	}
	return tabs, cwd, nil
}

// tuiosWindowTitle names one tuios window through the shared label pipeline:
// explicit custom name first, then cleaned meaningful terminal title, then
// canonical agent or shell name, and last the window ID.
func tuiosWindowTitle(win tuiosWindow, shell, agent string) string {
	rawCwd := strings.TrimSpace(win.Cwd)
	shellName := strings.TrimPrefix(programName(strings.TrimPrefix(strings.TrimSpace(shell), "-")), "-")
	return resolveTabTitle(tabLabelInput{
		ExplicitName:  win.CustomName,
		TerminalTitle: firstNonEmpty(win.Title, win.DisplayName),
		Agent:         agent,
		Shell:         shellName,
		Cwd:           rawCwd,
		HomeDir:       homeDir(),
		Fallback:      win.WindowID,
	})
}

// tuiosWindowStatus reads one window's agent status. `list-windows` carries
// only the collapsed state and message, so the cheap path builds from those; a
// blocked window — the only state whose `kind` matters — forks
// `tuios get-agent-state --json`, whose program_status records are read
// through rawStatus so the kind (permission / question / auth) survives.
func tuiosWindowStatus(ctx context.Context, session string, win tuiosWindow) *AgentStatus {
	st, _ := tuiosWindowStatusAndAgent(ctx, session, win)
	return st
}

func tuiosWindowStatusAndAgent(ctx context.Context, session string, win tuiosWindow) (*AgentStatus, string) {
	state := tuiosState(win.AgentState)
	if state == "" {
		return nil, ""
	}
	kind, msg, agent := "", win.AgentMessage, ""
	if state == "blocked" {
		full, a := tuiosAgentStatusAndApp(ctx, session, win.WindowID)
		agent = a
		if full != nil && full.State == "blocked" {
			kind = full.Kind
			if full.Msg != "" {
				msg = full.Msg
			}
		}
	}
	st, ok := newAgentStatus(state, kind, msg)
	if !ok {
		return nil, agent
	}
	return &st, agent
}

type tuiosProgramStatus struct {
	rawStatus
	App string `json:"app"`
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
	st, _ := tuiosAgentStatusAndApp(ctx, session, window)
	return st
}

func tuiosAgentStatusAndApp(ctx context.Context, session, window string) (*AgentStatus, string) {
	args := []string{"get-agent-state", "-w", window}
	if session != "" {
		args = append(args, "-s", session)
	}
	args = append(args, "--json")
	out, err := runContext(ctx, "tuios", args...)
	if err != nil {
		return nil, ""
	}
	var resp tuiosAgentState
	if json.Unmarshal(out, &resp) != nil {
		return nil, ""
	}
	var acc *AgentStatus
	app := strings.TrimSpace(resp.HarnessID)
	for _, rec := range resp.ProgramStatus {
		recApp := strings.TrimSpace(rec.App)
		if st := rec.status(); st != nil {
			next := higherStatus(acc, st)
			if next != acc && recApp != "" && app == "" {
				app = recApp
			} else if app == "" && recApp != "" {
				app = recApp
			}
			acc = next
		} else if app == "" && recApp != "" {
			app = recApp
		}
	}
	if st, ok := newAgentStatus(tuiosState(resp.State), tuiosKind(resp.BlockedBy), resp.Message); ok {
		acc = higherStatus(acc, &st)
	}
	return acc, app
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
	if len(fields) < 2 || programName(fields[0]) != "tuios" {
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
	case "--border-style",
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
// tuios tracks focus natively, so q.unit is left untouched.
func (tuiosMuxer) SelectTab(ctx context.Context, q muxQuery, id string) (string, error) {
	args := []string{"focus-window"}
	if sess := tuiosSessionFlag(q.shell); sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, id)
	return q.unit, runMuxer(ctx, "tuios", args...)
}

// NewTab opens a new window in the session from --shell (`tuios new-window`),
// in the named workspace when one is given (tuios numbers its workspaces) and
// in opts.Cwd when it names an existing absolute directory. A non-empty harness
// runs that coding agent in the new window. Clears any remembered unit pick so
// tuios's own focus leads again.
func (tuiosMuxer) NewTab(ctx context.Context, q muxQuery, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.unit, err
	}
	args := []string{"new-window"}
	if sess := tuiosSessionFlag(q.shell); sess != "" {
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
		return q.unit, err
	}
	return "", nil
}

// CloseTab closes the picked window (`tuios close-window`) and clears any
// remembered unit pick so tuios's own focus leads again.
func (tuiosMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	args := []string{"close-window"}
	if sess := tuiosSessionFlag(q.shell); sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, id)
	if err := runMuxer(ctx, "tuios", args...); err != nil {
		return q.unit, err
	}
	return "", nil
}
