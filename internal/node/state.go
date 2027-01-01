package node

import (
	"context"
	"time"

	"tunn.sh/internal/muxer"
)

// stateTimeout bounds one TermState query: the muxer's tab listing and the
// process fallback together.
const stateTimeout = muxer.DefaultSampleBudget

// Type aliases for muxer wire types so JSON shapes and node code stay clean.
type (
	AgentStatus = muxer.AgentStatus
	Tab         = muxer.Tab
	HarnessInfo = muxer.HarnessInfo
	tabRequest  = muxer.TabRequest
)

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
	Cols      int           `json:"cols,omitempty"`
	Rows      int           `json:"rows,omitempty"`
	ChatPort  int           `json:"chat_port,omitempty"`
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
// listing succeeded (true when there is no active muxer or muxer.Tabs returned
// err == nil, false on a transient muxer.Tabs error).
func termStateResult(ctx context.Context, t term) (TermState, bool) {
	st := TermState{Stats: stats()}
	q := t.muxQuery(true)
	tabsOK := true
	if m := muxer.Active(ctx, q); m != nil {
		st.Muxer = m.Name()
		tabs, cwd, err := muxer.Tabs(ctx, m, q)
		if err != nil {
			tabsOK = false
		} else {
			st.Tabs = tabs
			st.Cwd = cwd
		}
		st.Harnesses = muxer.AvailableHarnesses()
	}
	if st.Muxer != "" && len(st.Tabs) > 0 {
		if port := discoverChatPort(ctx); port > 0 {
			st.ChatPort = port
			for i := range st.Tabs {
				st.Tabs[i].Chat = tabSupportsChat(st.Tabs[i])
			}
		}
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
	return muxer.ActiveProvider(probeCtx, t.muxQuery(false)).EffectiveSampleBudget(stateTimeout)
}
