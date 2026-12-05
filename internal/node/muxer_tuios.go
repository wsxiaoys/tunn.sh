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
// answers. Active follows the session's remembered pick (q.unit), else tuios's
// focused window.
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
		active := q.unit != "" && win.WindowID == q.unit
		if q.unit == "" {
			active = win.Focused
		}
		tabs = append(tabs, Tab{
			ID:        win.WindowID,
			Title:     tuiosWindowTitle(win),
			Workspace: strconv.Itoa(win.Workspace),
			Active:    active,
			Status:    tuiosWindowStatus(ctx, sess, win),
			paneCwd:   dir(win.Cwd),
		})
		if q.needCwd && active {
			cwd = dir(win.Cwd)
		}
	}
	return tabs, cwd, nil
}

// tuiosWindowTitle names one unit; the title is never empty, so a client never
// falls back to the opaque id. The display name tuios shows wins, then the
// window's own name, its terminal title, and last the id. Titles are
// normalized to a single line without truncating length.
func tuiosWindowTitle(win tuiosWindow) string {
	t := normalizeTabLabel(firstNonEmpty(win.DisplayName, win.CustomName, win.Title))
	if t == "" {
		return win.WindowID
	}
	return t
}

// tuiosWindowStatus reads one window's agent status. `list-windows` carries
// only the collapsed state and message, so the cheap path builds from those; a
// blocked window — the only state whose `kind` matters — forks
// `tuios get-agent-state --json`, whose program_status records are read
// through rawStatus so the kind (permission / question / auth) survives.
func tuiosWindowStatus(ctx context.Context, session string, win tuiosWindow) *AgentStatus {
	state := tuiosState(win.AgentState)
	if state == "" {
		return nil
	}
	kind, msg := "", win.AgentMessage
	if state == "blocked" {
		if full := tuiosAgentStatus(ctx, session, win.WindowID); full != nil {
			kind = full.Kind
			if full.Msg != "" {
				msg = full.Msg
			}
		}
	}
	st, ok := newAgentStatus(state, kind, msg)
	if !ok {
		return nil
	}
	return &st
}

// tuiosAgentState is `tuios get-agent-state -w <window> --json`: the collapsed
// agent state in tuios's vocabulary, the blocked kind as `blocked_by`, and the
// OSC 7501 records themselves under `program_status`.
type tuiosAgentState struct {
	State         string      `json:"state"`
	BlockedBy     string      `json:"blocked_by"`
	Message       string      `json:"message"`
	ProgramStatus []rawStatus `json:"program_status"`
}

// tuiosAgentStatus reads one window's full agent state. The program_status
// records are the raw OSC 7501 reports: each is decoded through rawStatus and
// folded by priority, so a `blocked`/`permission` report is never hidden behind
// an earlier `working` one. When the state came from a harness hook rather than
// OSC 7501 (no program_status), the collapsed state and `blocked_by` are
// mapped instead. Returns nil when nothing names a state on either path.
func tuiosAgentStatus(ctx context.Context, session, window string) *AgentStatus {
	args := []string{"get-agent-state", "-w", window}
	if session != "" {
		args = append(args, "-s", session)
	}
	args = append(args, "--json")
	out, err := runContext(ctx, "tuios", args...)
	if err != nil {
		return nil
	}
	var resp tuiosAgentState
	if json.Unmarshal(out, &resp) != nil {
		return nil
	}
	var acc *AgentStatus
	for _, rec := range resp.ProgramStatus {
		if st := rec.status(); st != nil {
			acc = higherStatus(acc, st)
		}
	}
	if acc != nil {
		return acc
	}
	if st, ok := newAgentStatus(tuiosState(resp.State), tuiosKind(resp.BlockedBy), resp.Message); ok {
		return &st
	}
	return nil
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
	// An explicit -s / --session wins wherever it appears.
	for i := 0; i < len(args); i++ {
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
	// Otherwise the session is the positional after the attach/new subcommand.
	if args[0] == "attach" || args[0] == "a" || args[0] == "new" {
		for _, a := range args[1:] {
			if a == "--" || strings.HasPrefix(a, "-") {
				continue
			}
			return a
		}
	}
	return ""
}

// SelectTab moves tuios's focus to the picked window (`tuios focus-window`) and
// returns the picked id so the session remembers it.
func (tuiosMuxer) SelectTab(ctx context.Context, q muxQuery, id string) (string, error) {
	args := []string{"focus-window"}
	if sess := tuiosSessionFlag(q.shell); sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, id)
	if err := runMuxer(ctx, "tuios", args...); err != nil {
		return q.unit, err
	}
	return id, nil
}

// NewTab opens a new window in the session from --shell (`tuios new-window`),
// in the named workspace when one is given (tuios numbers its workspaces). A
// non-empty harness runs that coding agent in the new window. Clears any
// remembered unit pick so tuios's own focus leads again.
func (tuiosMuxer) NewTab(ctx context.Context, q muxQuery, workspace, harness string) (string, error) {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return q.unit, err
	}
	args := []string{"new-window"}
	if sess := tuiosSessionFlag(q.shell); sess != "" {
		args = append(args, "-s", sess)
	}
	if ws := strings.TrimSpace(workspace); ws != "" {
		args = append(args, "--workspace", ws)
	}
	if cmd != "" {
		args = append(args, "--", cmd)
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
