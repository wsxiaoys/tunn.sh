package node

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"
)

// convReq is one conversation request, as tunn.ctrl:0 carries it.
type convReq struct {
	Action    string
	TabID     string
	Cursor    string
	SessionID string
	Text      string
}

// convFetch is the fetch reply, one JSON line on the wire. Everything past
// Available is omitted when the conversation cannot be bound to exactly one
// session, so the client cleanly stays in — or returns to — its terminal.
type convFetch struct {
	Available bool `json:"available"`

	TabID     string        `json:"tab_id,omitempty"`
	Harness   string        `json:"harness,omitempty"`
	SessionID string        `json:"session_id,omitempty"`
	Model     string        `json:"model,omitempty"`
	Status    *AgentStatus  `json:"status,omitempty"`
	Cursor    string        `json:"cursor,omitempty"`
	Reset     bool          `json:"reset,omitempty"`
	Messages  []convMessage `json:"messages,omitempty"`
}

// convSend is the send reply: {"ok":true}, or a short human reason.
type convSend struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// convPastePause is the beat between the pasted text and the carriage return
// that submits it, so a TUI that reads the paste has consumed it first.
const convPastePause = 30 * time.Millisecond

// convTarget is the pane a conversation is read from: the tab it belongs to,
// the process roots its agent is detected under, the harness found there, and
// the OSC 7501 status the client sees.
type convTarget struct {
	tabID       string
	harness     string
	sessionPath string
	agent       paneProc
	status      *AgentStatus
}

// convTargetOf resolves the requested tab — or the active one — to the pane
// its agent runs in. It fails when the named tab does not exist, or when no
// coding agent is provably there.
func convTargetOf(ctx context.Context, t term, want string) (convTarget, bool) {
	q := t.muxQuery(false)
	m := activeMuxer(ctx, q)
	if m == nil {
		// The agent layer is muxer-tabs only: a terminal with no muxer
		// resolves no agent.
		return convTarget{}, false
	}
	tabs, _, _ := m.Tabs(ctx, q)
	var chosen *Tab
	for i := range tabs {
		if want != "" {
			if tabs[i].ID == want {
				chosen = &tabs[i]
				break
			}
			continue
		}
		if tabs[i].Active {
			chosen = &tabs[i]
			break
		}
	}
	if chosen == nil {
		if want != "" || len(tabs) == 0 {
			return convTarget{}, false
		}
		chosen = &tabs[0] // no tab is focused: the first is the visible one
	}
	// When the muxer already proved both the harness and a direct transcript
	// file path (herdr's agent_session with kind="path"), trust it directly:
	// it stays unambiguous even when multiple instances share a directory.
	if chosen.Harness != "" && chosen.sessionPath != "" {
		return convTarget{
			tabID:       chosen.ID,
			harness:     chosen.Harness,
			sessionPath: chosen.sessionPath,
			status:      chosen.Status,
		}, true
	}
	roots := chosen.panes
	if len(roots) == 0 {
		// Ask the muxer for the tab's shell PID and foreground processes when
		// Tabs did not already populate pane PIDs.
		shellPID, fg := m.TabProcs(ctx, q, *chosen)
		for _, fp := range fg {
			if h := classifyProc(fp.Exe, fp.Argv); h != "" {
				cwd := fp.Cwd
				if cwd == "" {
					cwd = chosen.paneCwd
				}
				return convTarget{
					tabID:   chosen.ID,
					harness: h,
					agent:   paneProc{pid: fp.PID, argv: fp.Argv, cwd: cwd},
					status:  chosen.Status,
				}, true
			}
		}
		if shellPID > 0 {
			roots = []int{shellPID}
		}
	}
	if len(roots) == 0 && t.pid > 0 {
		// A muxer that names no pane process id (some zellij builds): the
		// terminal's own subtree still proves an agent, provided exactly one
		// is found there.
		roots = []int{t.pid}
	}
	tgt, ok := convTargetOfRoots(ctx, chosen.ID, chosen.Status, roots...)
	if ok && tgt.agent.cwd == "" && chosen.paneCwd != "" {
		tgt.agent.cwd = chosen.paneCwd
	}
	return tgt, ok
}

// convTargetOfRoots finds the single agent under roots and reports it.
func convTargetOfRoots(ctx context.Context, tabID string, status *AgentStatus, roots ...int) (convTarget, bool) {
	h, p, ok := findAgent(procSnapshot(ctx), roots...)
	if !ok {
		return convTarget{}, false
	}
	return convTarget{
		tabID:   tabID,
		harness: h,
		agent:   paneProc{pid: p.PID, argv: p.Argv, cwd: p.Cwd, start: p.Start},
		status:  status,
	}, true
}

// conversation answers one conversation request against this session's
// terminal: a fetch that reads the bound transcript from a cursor, or a send
// that pastes a prompt into the live pty.
func (s *session) conversation(ctx context.Context, req convReq) any {
	s.ptmxMu.RLock()
	defer s.ptmxMu.RUnlock()
	if req.Action == "send" {
		return sendPrompt(ctx, s.term(), req)
	}
	return fetchConversation(ctx, s.term(), req)
}

func (s *session) fetchConversation(ctx context.Context, req convReq) convFetch {
	return fetchConversation(ctx, s.term(), req)
}

// fetchConversation reads the target pane's session transcript. A confirmed
// single agent whose transcript is simply not on disk yet answers an available
// empty snapshot (so the client can open Chat view and send the first prompt);
// everything that cannot be proven — no agent, a missing tab, two agents
// under one pane, or a genuinely ambiguous multi-session bind — answers
// "unavailable" rather than a wrong session.
func fetchConversation(ctx context.Context, t term, req convReq) convFetch {
	tgt, ok := convTargetOf(ctx, t, req.TabID)
	if !ok || harnessByName(tgt.harness) == nil {
		return convFetch{}
	}
	var tr transcript
	if tgt.sessionPath != "" {
		tr = transcript{
			harness:   tgt.harness,
			path:      tgt.sessionPath,
			sessionID: sessionIDFromPath(tgt.sessionPath),
		}
	} else {
		var out resolveOutcome
		tr, out = resolveSession(ctx, tgt.harness, tgt.agent)
		switch out {
		case resolveFound:
			// bound to exactly one transcript
		case resolvePending:
			// one agent, its transcript not written yet: stay in Chat view.
			// When the client already holds a bound session, keep its messages
			// and cursor intact across a transient resolution blip (e.g.
			// SQLITE_BUSY or a momentary fd/summary miss) while still sending
			// the live status.
			if req.SessionID != "" {
				return convHold(tgt, req)
			}
			return convEmpty(tgt, "")
		default: // resolveAmbiguous: refuse to guess
			return convFetch{}
		}
	}
	msgs, model, cursor, reset, ok := readTranscript(ctx, tr, req.Cursor, req.SessionID)
	if !ok {
		if transcriptNotYetWritten(tr) {
			if req.SessionID != "" && req.SessionID == tr.sessionID {
				return convHold(tgt, req)
			}
			return convEmpty(tgt, tr.sessionID)
		}
		return convFetch{}
	}
	return convFetch{
		Available: true,
		TabID:     tgt.tabID,
		Harness:   tgt.harness,
		SessionID: tr.sessionID,
		Model:     model,
		Status:    tgt.status,
		Cursor:    cursor,
		Reset:     reset,
		Messages:  msgs,
	}
}

// convEmpty is an available-but-empty snapshot: a proven single agent whose
// transcript has not been created yet. Reset is set so the client starts (and
// re-uses) a fresh list; when the transcript later appears, the next fetch
// binds it and returns its messages.
func convEmpty(tgt convTarget, sessionID string) convFetch {
	return convFetch{
		Available: true,
		TabID:     tgt.tabID,
		Harness:   tgt.harness,
		SessionID: sessionID,
		Status:    tgt.status,
		Reset:     true,
	}
}

// convHold keeps an already-bound conversation intact across a transient
// resolvePending blip: Reset is false and Messages is empty, so the client
// preserves its loaded messages and cursor while still receiving live status
// updates (such as blocked).
func convHold(tgt convTarget, req convReq) convFetch {
	return convFetch{
		Available: true,
		TabID:     tgt.tabID,
		Harness:   tgt.harness,
		SessionID: req.SessionID,
		Status:    tgt.status,
		Cursor:    req.Cursor,
	}
}

// transcriptNotYetWritten reports whether a path transcript is merely absent
// from disk — the "not created yet" case — as opposed to a read that failed
// for another reason. OpenCode (db) transcripts are handled by their resolver.
func transcriptNotYetWritten(tr transcript) bool {
	if tr.db != "" || tr.path == "" {
		return false
	}
	_, err := convStat(tr.path)
	return errors.Is(err, os.ErrNotExist)
}

// sendPrompt pastes a prompt into the active pane's pty and submits it. It is
// refused for anything but the active tab of a proven agent that is not
// waiting on a human: a blocked agent needs the real terminal, and a shell
// with no agent would only run the text as a command. Callers must hold the
// lock guarding t.ptmx against concurrent close.
func sendPrompt(ctx context.Context, t term, req convReq) convSend {
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return convSend{Error: "empty prompt"}
	}
	tgt, ok := convTargetOf(ctx, t, "")
	if !ok {
		return convSend{Error: "no agent terminal"}
	}
	if req.TabID != "" && req.TabID != tgt.tabID {
		return convSend{Error: "tab is not active"}
	}
	if tgt.status != nil && tgt.status.State == "blocked" {
		return convSend{Error: "agent is waiting in terminal"}
	}
	if t.ptmx == nil {
		return convSend{Error: "no active terminal"}
	}
	// Strip embedded bracketed-paste markers so pasted logs cannot break out of
	// the paste envelope early.
	text = strings.ReplaceAll(text, "\x1b[200~", "")
	text = strings.ReplaceAll(text, "\x1b[201~", "")
	text = strings.TrimSpace(text)
	if text == "" {
		return convSend{Error: "empty prompt"}
	}
	if _, err := io.WriteString(t.ptmx, "\x1b[200~"+text+"\x1b[201~"); err != nil {
		return convSend{Error: "terminal write failed"}
	}
	time.Sleep(convPastePause)
	if _, err := io.WriteString(t.ptmx, "\r"); err != nil {
		return convSend{Error: "terminal write failed"}
	}
	return convSend{OK: true}
}
