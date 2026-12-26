package muxer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Tabs returns the cached flat list of rex blocks across all sessions, synced
// with any queued server events.
func (h *rexHub) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return nil, "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	defer h.mu.Unlock()

	var tabs []Tab
	cwd := ""
	activeUnit := firstNonEmpty(q.Unit, h.lastUnit)
	multiSession := len(h.sessions) >= 2
	for _, sid := range h.sessions {
		hs, ok := h.sessionMap[sid]
		if !ok {
			continue
		}
		ws := ""
		wsLabel := ""
		trimmedLabel := strings.TrimSpace(hs.label)
		if multiSession || !isRexDefaultSessionLabel(trimmedLabel) {
			ws = hs.sessionID
			wsLabel = trimmedLabel
		}
		for _, b := range hs.blocks {
			var status *AgentStatus
			agentApp := ""
			statusTitle := ""
			if len(b.records) > 0 {
				keys := make([]string, 0, len(b.records))
				for k := range b.records {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, k := range keys {
					rec := b.records[k]
					app := rec.app()
					recTitle := strings.TrimSpace(rec.Title)
					if st := rec.status(); st != nil {
						st.Progress = normalizeProgress(rec.Progress)
						st.Since = NormalizeStatusSince(rec.UpdatedAt)
						next := higherStatus(status, st)
						if next != status {
							if app != "" {
								agentApp = app
							}
							if recTitle != "" {
								statusTitle = recTitle
							}
						} else {
							if agentApp == "" && app != "" {
								agentApp = app
							}
							if statusTitle == "" && recTitle != "" {
								statusTitle = recTitle
							}
						}
						status = next
					} else {
						if agentApp == "" && app != "" {
							agentApp = app
						}
						if statusTitle == "" && recTitle != "" {
							statusTitle = recTitle
						}
					}
				}
			}
			row := rexSnapshotBlock{
				BlockID:     b.blockID,
				Label:       b.label,
				WindowLabel: b.windowLabel,
				StatusTitle: statusTitle,
				Title:       b.title,
				TitleOwner:  b.titleOwner,
				Agent:       agentApp,
				Pwd:         b.pwd,
				Foreground:  b.foreground,
				Child:       b.child,
			}
			active := activeUnit != "" && b.blockID == activeUnit
			paneCwd := rexBlockCwd(row)
			if paneCwd == "" && b.pwd != "" {
				paneCwd = dir(b.pwd)
			}
			tabs = append(tabs, Tab{
				ID:             b.blockID,
				Title:          rexBlockTitle(row),
				App:            rexBlockApp(row),
				Workspace:      ws,
				WorkspaceLabel: wsLabel,
				Active:         active,
				Status:         status,
				paneCwd:        paneCwd,
			})
			if q.NeedCwd && active && paneCwd != "" {
				cwd = paneCwd
			}
		}
	}
	if len(tabs) == 0 {
		return nil, "", nil
	}
	return tabs, cwd, nil
}

func rexShellBlockLayout(cwd string, argv []string) map[string]any {
	opts := map[string]any{}
	if d := dir(strings.TrimSpace(cwd)); d != "" {
		opts["cwd"] = d
	}
	if len(argv) > 0 {
		opts["command"] = argv
	}
	block := map[string]any{
		"flavor": rexTerminalFlavor,
	}
	if len(opts) > 0 {
		block["options"] = opts
	}
	return map[string]any{
		"block": block,
	}
}

func (h *rexHub) resolveSessionID(ctx context.Context, hc *rexHubConn, query string) string {
	if query == "" {
		return ""
	}
	h.mu.Lock()
	if _, ok := h.sessionMap[query]; ok {
		h.mu.Unlock()
		return query
	}
	for _, sid := range h.sessions {
		if hs := h.sessionMap[sid]; hs != nil && hs.label == query {
			h.mu.Unlock()
			return sid
		}
	}
	h.mu.Unlock()

	raw, err := hc.ctrl.Call(ctx, "target.resolve", map[string]any{
		"kinds":   []string{"session"},
		"queries": []string{query},
	})
	if err != nil {
		return query
	}
	var resp struct {
		Results []struct {
			Status string `json:"status"`
			Target struct {
				SessionID string `json:"session_id"`
			} `json:"target"`
		} `json:"results"`
	}
	if json.Unmarshal(raw, &resp) == nil && len(resp.Results) == 1 && resp.Results[0].Status == "resolved" && resp.Results[0].Target.SessionID != "" {
		return resp.Results[0].Target.SessionID
	}
	return query
}

func (h *rexHub) findBlockSession(ctx context.Context, hc *rexHubConn, blockID string) string {
	h.mu.Lock()
	if blockID != "" {
		if b, ok := h.blocks[blockID]; ok {
			sid := b.sessionID
			h.mu.Unlock()
			return sid
		}
	} else if len(h.sessions) > 0 {
		sid := h.sessions[0]
		h.mu.Unlock()
		return sid
	}
	h.mu.Unlock()

	if blockID != "" {
		raw, err := hc.ctrl.Call(ctx, "target.resolve", map[string]any{
			"kinds":   []string{"block"},
			"queries": []string{blockID},
		})
		if err == nil {
			var resp struct {
				Results []struct {
					Status string `json:"status"`
					Target struct {
						SessionID string `json:"session_id"`
					} `json:"target"`
				} `json:"results"`
			}
			if json.Unmarshal(raw, &resp) == nil && len(resp.Results) == 1 && resp.Results[0].Status == "resolved" && resp.Results[0].Target.SessionID != "" {
				return resp.Results[0].Target.SessionID
			}
		}
	}
	return ""
}

func (h *rexHub) listBlockIDs(scopeSession string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	var termIDs, allIDs []string
	collect := func(hs *rexHubSession) {
		if hs == nil {
			return
		}
		for _, b := range hs.blocks {
			if b.blockID == "" {
				continue
			}
			allIDs = append(allIDs, b.blockID)
			if b.creatorName == "" || b.creatorName == rexTerminalCreator {
				termIDs = append(termIDs, b.blockID)
			}
		}
	}
	if scopeSession != "" {
		collect(h.sessionMap[scopeSession])
	} else {
		for _, sid := range h.sessions {
			collect(h.sessionMap[sid])
		}
	}
	if len(termIDs) > 0 {
		return termIDs
	}
	return allIDs
}

// NoteActive remembers id as the most recently active block ID for cold-start
// default attaches when no explicit block is requested.
func (h *rexHub) NoteActive(id string) {
	if id == "" {
		return
	}
	h.mu.Lock()
	h.lastUnit = id
	h.mu.Unlock()
}

// DefaultAttachID returns the last active block ID if it is still live in the
// target session (or any session when wantSession is empty), or "" otherwise.
func (h *rexHub) DefaultAttachID(ctx context.Context, wantSession string) string {
	h.mu.Lock()
	last := h.lastUnit
	h.mu.Unlock()
	if last == "" {
		return ""
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return ""
	}
	hc.syncEvents(ctx)
	scopeSession := h.resolveSessionID(ctx, hc, wantSession)
	if slices.Contains(h.listBlockIDs(scopeSession), last) {
		return last
	}
	return ""
}

// NewTab creates a new unfocused terminal window via session.new_window (or a
// new session via session.create when no session exists yet) and returns the
// created block ID.
func (h *rexHub) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.Unit, err
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.Unit, err
	}
	hc.syncEvents(ctx)

	sess := ""
	if ws := strings.TrimSpace(opts.Workspace); ws != "" {
		sess = h.resolveSessionID(ctx, hc, ws)
	}
	if sess == "" {
		sess = h.resolveSessionID(ctx, hc, rexSessionFlag(q.Shell))
	}
	if sess == "" {
		sess = h.findBlockSession(ctx, hc, firstNonEmpty(q.Unit, envLookup("REX_BLOCK")))
	}
	layout := rexShellBlockLayout(opts.Cwd, argv)

	var raw json.RawMessage
	if sess != "" {
		raw, err = hc.ctrl.Call(ctx, "session.new_window", map[string]any{
			"session_id": sess,
			"focus":      false,
			"layout":     layout,
		})
	} else {
		raw, err = hc.ctrl.Call(ctx, "session.create", map[string]any{
			"initial_windows": []any{
				map[string]any{"layout": layout},
			},
		})
	}
	if err != nil {
		return q.Unit, err
	}

	var created struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(raw, &created)
	refreshSID := firstNonEmpty(sess, created.SessionID)
	if refreshSID != "" {
		_ = h.refreshSession(ctx, hc.ctrl, refreshSID, "")
	}
	if id := rexCreatedBlockID(raw); id != "" {
		h.NoteActive(id)
		return id, nil
	}
	return q.Unit, nil
}

// CloseTab closes block id via block.close, evicts it from the cache, and
// returns the surviving neighbour block ID when closing the active block.
func (h *rexHub) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.Unit, err
	}
	hc.syncEvents(ctx)

	closingActive := q.Unit == "" || id == q.Unit
	scopeSess := h.resolveSessionID(ctx, hc, rexSessionFlag(q.Shell))
	sess := scopeSess
	if sess == "" {
		sess = h.findBlockSession(ctx, hc, id)
	}
	if sess == "" {
		return q.Unit, fmt.Errorf("rex: block %q session not found", id)
	}

	var nextUnit string
	if closingActive {
		if scopeSess != "" {
			nextUnit = neighbourUnit(h.listBlockIDs(scopeSess), id)
		} else {
			nextUnit = neighbourUnit(h.listBlockIDs(sess), id)
			if nextUnit == "" {
				nextUnit = neighbourUnit(h.listBlockIDs(""), id)
			}
		}
	}

	if _, err := hc.ctrl.Call(ctx, "block.close", map[string]any{
		"session_id": sess,
		"block_id":   id,
	}); err != nil {
		return q.Unit, err
	}
	h.removeBlock(id)
	h.mu.Lock()
	if closingActive {
		h.lastUnit = nextUnit
	} else if h.lastUnit == id {
		h.lastUnit = q.Unit
	}
	h.mu.Unlock()

	if !closingActive {
		return q.Unit, nil
	}
	return nextUnit, nil
}

// EnsureAttachUnit ensures the target session has at least one block before
// interactive proto attach, creating a session or unfocused window via RPC when
// needed.
func (h *rexHub) EnsureAttachUnit(ctx context.Context, q Query) error {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return err
	}
	hc.syncEvents(ctx)

	sess := h.resolveSessionID(ctx, hc, rexSessionFlag(q.Shell))
	if sess == "" {
		h.mu.Lock()
		if len(h.sessions) > 0 {
			sess = h.sessions[0]
		}
		h.mu.Unlock()
	}

	if sess == "" {
		raw, err := hc.ctrl.Call(ctx, "session.create", map[string]any{
			"initial_windows": []any{
				map[string]any{"layout": rexShellBlockLayout("", nil)},
			},
		})
		if err != nil {
			return err
		}
		var created struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(raw, &created) == nil && created.SessionID != "" {
			_ = h.refreshSession(ctx, hc.ctrl, created.SessionID, "")
		}
		return nil
	}

	h.mu.Lock()
	hs := h.sessionMap[sess]
	hasBlocks := hs != nil && len(hs.blocks) > 0
	h.mu.Unlock()
	if hasBlocks {
		return nil
	}

	_, err = hc.ctrl.Call(ctx, "session.new_window", map[string]any{
		"session_id": sess,
		"focus":      false,
		"layout":     rexShellBlockLayout("", nil),
	})
	if err != nil {
		return err
	}
	_ = h.refreshSession(ctx, hc.ctrl, sess, "")
	return nil
}

// FallbackUnit picks a surviving neighbour block ID after closedUnit exits.
func (h *rexHub) FallbackUnit(ctx context.Context, q Query, closedUnit string) string {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return ""
	}
	hc.syncEvents(ctx)
	scopeSess := h.resolveSessionID(ctx, hc, rexSessionFlag(q.Shell))
	if scopeSess != "" {
		return neighbourUnit(h.listBlockIDs(scopeSess), closedUnit)
	}
	sess := h.findBlockSession(ctx, hc, closedUnit)
	if sess == "" {
		h.mu.Lock()
		if h.lastClosedBlock == closedUnit {
			sess = h.lastClosedSess
		}
		h.mu.Unlock()
	}
	if sess != "" {
		if next := neighbourUnit(h.listBlockIDs(sess), closedUnit); next != "" {
			return next
		}
	}
	return neighbourUnit(h.listBlockIDs(""), closedUnit)
}

// CaptureScreen reads a bounded, read-only plain-text tail of block id via
// rex's persistent control hub (`com.superlogical.terminal.format`).
func (h *rexHub) CaptureScreen(ctx context.Context, q Query, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("rex: block id required")
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	hc.syncEvents(ctx)

	sess := h.findBlockSession(ctx, hc, id)
	if sess == "" {
		sess = h.resolveSessionID(ctx, hc, rexSessionFlag(q.Shell))
	}
	if sess == "" {
		return "", fmt.Errorf("rex: block %q session not found", id)
	}
	return rexCaptureBlockText(ctx, hc.ctrl, sess, id, rexCaptureMaxBytes)
}
