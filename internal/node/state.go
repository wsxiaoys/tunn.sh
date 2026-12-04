package node

import (
	"context"
	"time"
)

// stateTimeout bounds one TermState query: the muxer's tab listing and the
// process fallback together.
const stateTimeout = 3 * time.Second

// AgentStatus is a terminal's (or one of its tabs') agent status, as reported
// by OSC 7501. It is one reusable shape, carried by both Tab.Status (herdr and
// zellij tabs) and TermState.Status (a plain shell, sniffed off the PTY). It is
// omitted entirely when no status was reported — never fabricated.
type AgentStatus struct {
	// State is one of "idle", "working", "blocked", "done", "error".
	State string `json:"state"`
	// Kind is set only when State == "blocked": "permission", "question", or
	// "auth".
	Kind string `json:"kind,omitempty"`
	// Msg is the decoded one-line human status message, "" when absent.
	Msg string `json:"msg,omitempty"`
}

// Tab is one tab of the muxer a terminal runs. ID is the muxer's own opaque
// identifier, the one select / close take back; Workspace is set by herdr
// only (tmux and zellij tabs have none). WorkspaceLabel is that workspace's
// human label, resolved from `herdr workspace list`; it stays empty for
// tmux / zellij and for a herdr workspace herdr reports no label for, so a
// client can fall back to the opaque id. Status is the tab's rolled-up OSC
// 7501 agent status, and is always nil for tmux (excluded from the agent
// layer).
type Tab struct {
	ID             string       `json:"id"`
	Title          string       `json:"title"`
	Workspace      string       `json:"workspace,omitempty"`
	WorkspaceLabel string       `json:"workspace_label,omitempty"`
	Active         bool         `json:"active"`
	Status         *AgentStatus `json:"status,omitempty"`
	// Harness names the coding agent detected in this tab ("claude",
	// "codex", "opencode", "pi", "antigravity"), or is omitted when none
	// is proven. It is never set for tmux. Detection reads process
	// metadata only — never a transcript file — so a state poll stays
	// cheap.
	Harness string `json:"harness,omitempty"`

	// panes holds the tab's pane PIDs as the muxer reported them. It never
	// reaches a client: it only feeds harness detection.
	panes []int
	// sessionPath is a direct transcript file path reported by the muxer
	// (herdr's agent_session with kind="path"). Unexported; bypasses process
	// tree / cwd guessing when set.
	sessionPath string
	// paneID is the tab's focused pane id (herdr), used as a fallback to query
	// `herdr pane process-info` when agent_session is absent.
	paneID string
	// paneCwd is the tab's focused pane cwd (herdr), used as a fallback when
	// resolving a session on non-Linux hosts.
	paneCwd string
	// tabNumber is herdr's own place for the tab (herdr numbers unnamed tabs,
	// so a tab's label equal to it is not a name). Unexported: it only feeds
	// herdr unit titles.
	tabNumber int
}

// TermState is one terminal's snapshot, shared verbatim by both control
// doors (SSH's `tunn.ctrl:0` and webproto's FrameCtrl): the focused folder,
// the machine's status sample, the muxer's name, its agent status, and its
// tabs. Cwd, Muxer, Harness, Status and Tabs are omitted when there is nothing
// to say.
type TermState struct {
	Cwd    string       `json:"cwd,omitempty"`
	Stats  sysStats     `json:"stats"`
	Muxer  string       `json:"muxer,omitempty"`
	Status *AgentStatus `json:"status,omitempty"`
	// Harness names the coding agent behind a plain shell (muxer == ""),
	// the same values Tab.Harness carries. Omitted for a muxer's terminal.
	Harness string `json:"harness,omitempty"`
	Tabs    []Tab  `json:"tabs,omitempty"`
}

// tabRequest is one tab action as it arrives in the ctrl "tab" request.
//
// Harness names the coding agent a "new" tab should launch ("claude",
// "codex", "opencode", "pi", "antigravity"); empty means a plain shell,
// today's behaviour. It is honoured only for "new", and an unknown name is
// an error rather than a silently dead tab.
type tabRequest struct {
	Action    string `json:"action"`
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Harness   string `json:"harness,omitempty"`
}

// herdrUnitTabHook is swapped in tests to exercise herdr pick bookkeeping
// without a live herdr binary.
var herdrUnitTabHook = herdrUnitTab

// herdrPick returns the herdr unit a tab action leaves picked: the picked id on
// a real select, "" on new/close, and the unchanged unit otherwise.
func herdrPick(ctx context.Context, shell, action, id, unit string) string {
	if programName(shell) != "herdr" {
		return unit
	}
	switch {
	case action == "select" && id != "" && herdrUnitTabHook(ctx, id) != "":
		return id
	case action == "new" || action == "close":
		return ""
	default:
		return unit
	}
}

// termState samples one terminal for a client's poll. The folder comes from
// the muxer's tab listing when it can name one and from the terminal's own
// process (procTermCwd) otherwise — the muxer is not asked a second time for
// what its tab query already answered. A plain shell's agent status comes from
// the session's PTY sniffer; with a muxer running, the status lives on the
// muxer's tabs instead.
//
// The harness is filled from process metadata alone (never a transcript
// file), so a poll stays cheap and never touches the disk for a conversation.
func termState(ctx context.Context, t term) TermState {
	st := TermState{Stats: stats()}
	if m := activeMuxer(ctx, t); m != nil {
		if m.tabs != nil {
			st.Muxer = m.name
			st.Tabs, st.Cwd = m.tabs(ctx, t)
		} else if m.cwd != nil {
			st.Cwd = m.cwd(ctx, t)
		}
		// tmux is excluded from the agent layer, so its tabs are never
		// labelled with a harness.
		if m.name != "tmux" && m.tabs != nil {
			detectTabHarness(ctx, st.Tabs)
		}
	}
	if st.Cwd == "" {
		st.Cwd = procTermCwd(ctx, t)
	}
	if st.Muxer == "" && t.status != nil {
		st.Status = t.status.Status()
	}
	if st.Muxer == "" && t.pid > 0 {
		st.Harness = detectHarness(procSnapshot(ctx), t.pid)
	}
	return st
}

// detectTabHarness fills each tab's Harness from the process trees of the
// panes the muxer named. A tab whose panes the muxer did not name stays
// unlabelled: an unproven harness is omitted, never guessed.
func detectTabHarness(ctx context.Context, tabs []Tab) {
	need := false
	for i := range tabs {
		if tabs[i].Harness == "" && len(tabs[i].panes) > 0 {
			need = true
			break
		}
	}
	if !need {
		return
	}
	snap := procSnapshot(ctx)
	for i := range tabs {
		if tabs[i].Harness != "" || len(tabs[i].panes) == 0 {
			continue
		}
		tabs[i].Harness = detectHarness(snap, tabs[i].panes...)
	}
}
