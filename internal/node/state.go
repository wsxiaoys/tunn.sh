package node

import (
	"context"
	"time"
)

// stateTimeout bounds one TermState query: the muxer's tab listing and the
// process fallback together.
const stateTimeout = 3 * time.Second

// AgentStatus is one of a terminal's tabs' agent status, as reported by
// OSC 7501. It is carried by Tab.Status and omitted entirely when no status
// was reported — never fabricated.
type AgentStatus struct {
	// State is one of "idle", "working", "blocked", "done", "error".
	State string `json:"state"`
	// Kind is set only when State == "blocked": "permission", "question", or
	// "auth".
	Kind string `json:"kind,omitempty"`
	// Msg is the decoded one-line human status message, "" when absent.
	Msg string `json:"msg,omitempty"`
	// PrevMsg is true when Msg was carried over from an earlier status update
	// because the latest status update omitted a message.
	PrevMsg bool `json:"prev_msg,omitempty"`
	// Progress is an optional completion percentage in [0, 100].
	Progress *uint8 `json:"progress,omitempty"`
	// Since is an RFC 3339 UTC timestamp (whole-second precision) recording
	// when the tab entered its current status.
	Since string `json:"since,omitempty"`
}

// Tab is one tab of the muxer a terminal runs. ID is the muxer's own opaque
// identifier, the one select / close take back. App is the canonical coding-
// agent harness ID or explicit non-shell program name ("" for plain shells).
// Workspace is the muxer's native workspace id when it has one (herdr, tuios),
// or — via applyWorkspaceFallback — the tab's cleaned paneCwd for muxers
// without native workspaces (hc, zellij, rex). WorkspaceLabel is the
// workspace's human label (from `herdr workspace list` for herdr, or the folder
// basename for paneCwd-backed workspaces); it stays empty when neither applies,
// so a client can fall back to Workspace. CwdLabel carries the folder basename
// when it adds context beyond WorkspaceLabel and Workspace. Status is the tab's
// rolled-up OSC 7501 agent status.
type Tab struct {
	ID             string       `json:"id"`
	Title          string       `json:"title"`
	App            string       `json:"app,omitempty"`
	Workspace      string       `json:"workspace,omitempty"`
	WorkspaceLabel string       `json:"workspace_label,omitempty"`
	CwdLabel       string       `json:"cwd_label,omitempty"`
	Active         bool         `json:"active"`
	Status         *AgentStatus `json:"status,omitempty"`

	// paneCwd is the tab's focused pane cwd, used to report the active
	// unit's folder.
	paneCwd string
}

// TermState is one terminal's snapshot, served over the SSH control door
// (`tunn.ctrl:0`): the focused folder, the machine's status sample, the
// muxer's name, its tabs, and the coding-agent harnesses installed on this
// node. Cwd, Muxer, Tabs and Harnesses are omitted when there is nothing to
// say.
type TermState struct {
	Cwd       string        `json:"cwd,omitempty"`
	Stats     sysStats      `json:"stats"`
	Muxer     string        `json:"muxer,omitempty"`
	Tabs      []Tab         `json:"tabs,omitempty"`
	Harnesses []HarnessInfo `json:"harnesses,omitempty"`
}

// tabRequest is one tab action as it arrives in the ctrl "tab" request.
//
// Workspace names a native muxer workspace (herdr, tuios); Cwd is the requested
// starting directory for a "new" tab (honoured by all muxers when it names an
// existing absolute directory). Both are orthogonal and may be sent together.
//
// Harness names the coding agent a "new" tab should launch ("claude",
// "codex", "opencode", "pi", "antigravity"); empty means a plain shell.
// It is honoured only for "new", and an unknown name is an error rather than
// a silently dead tab.
type tabRequest struct {
	Action    string `json:"action"`
	ID        string `json:"id,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Harness   string `json:"harness,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
}

// termState samples one terminal for a client's poll. The folder comes from
// the muxer's tab listing when it can name one and from the terminal's own
// process (procTermCwd) otherwise — the muxer is not asked a second time for
// what its tab query already answered. Agent status rides on the muxer's
// tabs — the agent layer is muxer-only.
func termState(ctx context.Context, t term) TermState {
	st, _ := termStateResult(ctx, t)
	return st
}

// termStateResult is termState plus a boolean indicating whether the muxer tab
// listing succeeded (true when there is no active muxer or muxerTabs returned
// err == nil, false on a transient muxerTabs error).
func termStateResult(ctx context.Context, t term) (TermState, bool) {
	st := TermState{Stats: stats()}
	q := t.muxQuery(true)
	tabsOK := true
	if m := activeMuxer(ctx, q); m != nil {
		st.Muxer = m.Name()
		tabs, cwd, err := muxerTabs(ctx, m, q)
		if err != nil {
			tabsOK = false
		} else {
			st.Tabs = tabs
			st.Cwd = cwd
		}
		st.Harnesses = availableHarnesses()
	}
	if st.Cwd == "" {
		st.Cwd = procTermCwd(ctx, t)
	}
	return st, tabsOK
}

// termSampleBudget returns the active muxer's sampling budget for t, falling
// back to stateTimeout when no muxer is active or it does not declare one.
func termSampleBudget(t term) time.Duration {
	probeCtx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	if m := activeMuxer(probeCtx, t.muxQuery(false)); m != nil {
		return muxerSampleBudget(m)
	}
	return stateTimeout
}
