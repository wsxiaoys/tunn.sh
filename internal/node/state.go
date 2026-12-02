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
// only (tmux and zellij tabs have none). Status is the tab's rolled-up OSC
// 7501 agent status, and is always nil for tmux (excluded from the agent
// layer).
type Tab struct {
	ID        string       `json:"id"`
	Title     string       `json:"title"`
	Workspace string       `json:"workspace,omitempty"`
	Active    bool         `json:"active"`
	Status    *AgentStatus `json:"status,omitempty"`
}

// TermState is one terminal's snapshot, shared verbatim by both control
// channels (the `tunn.ctrl:0` "state" request and webproto's FrameState): the
// focused folder, the machine's status sample, the muxer's name, its agent
// status, and its tabs. Cwd, Muxer, Status and Tabs are omitted when there is
// nothing to say.
type TermState struct {
	Cwd    string       `json:"cwd,omitempty"`
	Stats  sysStats     `json:"stats"`
	Muxer  string       `json:"muxer,omitempty"`
	Status *AgentStatus `json:"status,omitempty"`
	Tabs   []Tab        `json:"tabs,omitempty"`
}

// tabRequest is one tab action as it arrives: over `tunn.ctrl:0` in the "tab"
// request, and over webproto in a FrameTabAction payload.
type tabRequest struct {
	Action    string `json:"action"`
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
}

// termState samples one terminal for a client's poll. The folder comes from
// the muxer's tab listing when it can name one and from the terminal's own
// process (procTermCwd) otherwise — the muxer is not asked a second time for
// what its tab query already answered. A plain shell's agent status comes from
// the session's PTY sniffer; with a muxer running, the status lives on the
// muxer's tabs instead.
func termState(ctx context.Context, t term) TermState {
	st := TermState{Stats: stats()}
	if m := activeMuxer(ctx, t); m != nil {
		if m.tabs != nil {
			st.Muxer = m.name
			st.Tabs, st.Cwd = m.tabs(ctx, t)
		} else if m.cwd != nil {
			st.Cwd = m.cwd(ctx, t)
		}
	}
	if st.Cwd == "" {
		st.Cwd = procTermCwd(ctx, t)
	}
	if st.Muxer == "" && t.status != nil {
		st.Status = t.status.Status()
	}
	return st
}
