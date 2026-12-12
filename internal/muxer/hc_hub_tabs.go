package muxer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Tabs returns the cached live hc terminals as flat Tab units, synced with any
// queued server events.
func (h *hcHub) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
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
	for _, addr := range h.order {
		t := h.terms[addr]
		if !hcTerminalLive(t) {
			continue
		}
		active := activeUnit != "" && t.Address == activeUnit
		paneCwd := hcTerminalCwd(t)
		status, statusTitle, statusApp := hcTerminalStatusDetails(t)
		labelIn := hcTerminalLabelInput(t, statusTitle, statusApp)
		tabs = append(tabs, Tab{
			ID:      t.Address,
			Title:   resolveTabTitle(labelIn),
			App:     resolveTabApp(labelIn),
			Active:  active,
			Status:  status,
			paneCwd: paneCwd,
		})
		if q.NeedCwd && active {
			cwd = paneCwd
		}
	}
	if len(tabs) == 0 {
		return nil, "", nil
	}
	return tabs, cwd, nil
}

// NoteActive remembers id as the most recently active terminal address for
// cold-start default attaches when no explicit unit is requested.
func (h *hcHub) NoteActive(id string) {
	if id == "" {
		return
	}
	h.mu.Lock()
	h.lastUnit = id
	h.mu.Unlock()
}

// TerminalSize returns the cached (or freshly synced) grid dimensions for
// terminal id, or (0, 0) when unknown.
func (h *hcHub) TerminalSize(ctx context.Context, id string) (uint16, uint16) {
	if id == "" {
		return 0, 0
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return 0, 0
	}
	hc.syncEvents(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.terms[id]; t != nil && t.Cols > 0 && t.Rows > 0 {
		return t.Cols, t.Rows
	}
	return 0, 0
}

// DefaultAttachID returns the last active terminal address if it is still live
// in the hub cache, falling back to the first live terminal address (or "").
func (h *hcHub) DefaultAttachID(ctx context.Context) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	ids := h.liveIDsLocked()
	last := h.lastUnit
	h.mu.Unlock()
	if last != "" && slices.Contains(ids, last) {
		return last, nil
	}
	if len(ids) > 0 {
		return ids[0], nil
	}
	return "", nil
}

// FirstLiveID returns the first live terminal address from the hub cache.
func (h *hcHub) FirstLiveID(ctx context.Context) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	ids := h.liveIDsLocked()
	h.mu.Unlock()
	if len(ids) > 0 {
		return ids[0], nil
	}
	return "", nil
}

// NewTab starts a new terminal via `terminal.run` RPC and returns its address.
func (h *hcHub) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.Unit, err
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.Unit, err
	}

	params := map[string]any{}
	if d := dir(strings.TrimSpace(opts.Cwd)); d != "" {
		params["cwd"] = d
	} else if home := homeDir(); home != "" {
		params["cwd"] = home
	}
	if len(argv) > 0 {
		params["argv"] = argv
	}

	raw, err := hc.client.Call(ctx, "terminal.run", params)
	if err != nil {
		return q.Unit, err
	}
	var created hcTerminal
	if json.Unmarshal(raw, &created) == nil && created.Address != "" {
		if created.State == "" {
			created.State = "live"
		}
		h.mu.Lock()
		h.upsertTerminalLocked(&created)
		h.lastUnit = created.Address
		h.mu.Unlock()
		return created.Address, nil
	}
	return q.Unit, nil
}

// CloseTab kills terminal id via `terminal.kill` RPC, preserving q.Unit when
// closing a non-active terminal or returning the surviving neighbour when
// closing the active terminal.
func (h *hcHub) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.Unit, err
	}
	hc.syncEvents(ctx)

	closingActive := q.Unit == "" || id == q.Unit
	nextUnit := ""
	if closingActive {
		h.mu.Lock()
		nextUnit = neighbourUnit(h.liveIDsLocked(), id)
		h.mu.Unlock()
	}

	if _, err := hc.client.Call(ctx, "terminal.kill", map[string]any{
		"terminal": id,
	}); err != nil {
		return q.Unit, err
	}

	h.mu.Lock()
	if t, ok := h.terms[id]; ok {
		t.State = "finished"
		t.PID = nil
		t.Foreground = nil
		t.Status = nil
		t.Records = nil
	}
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

// EnsureAttachUnit ensures at least one live terminal exists before an
// interactive proto attach, creating one via `terminal.run` when empty.
func (h *hcHub) EnsureAttachUnit(ctx context.Context, _ Query) error {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	hasLive := len(h.liveIDsLocked()) > 0
	h.mu.Unlock()
	if hasLive {
		return nil
	}

	params := map[string]any{}
	if home := homeDir(); home != "" {
		params["cwd"] = home
	}
	raw, err := hc.client.Call(ctx, "terminal.run", params)
	if err != nil {
		return err
	}
	var created hcTerminal
	if json.Unmarshal(raw, &created) == nil && created.Address != "" {
		if created.State == "" {
			created.State = "live"
		}
		h.mu.Lock()
		h.upsertTerminalLocked(&created)
		h.lastUnit = created.Address
		h.mu.Unlock()
	}
	return nil
}

// FallbackUnit picks a surviving neighbour terminal address after closedUnit
// exits.
func (h *hcHub) FallbackUnit(ctx context.Context, _ Query, closedUnit string) string {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return ""
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	ids := h.liveIDsLocked()
	h.mu.Unlock()
	return neighbourUnit(ids, closedUnit)
}

// ReadScreen reads the visible screen text of terminal id via OpenRPC
// `terminal.read` with `lines: 0` (read-only screen capture, zero subprocesses).
func (h *hcHub) ReadScreen(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("hc: terminal id required")
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	raw, err := hc.client.Call(ctx, "terminal.read", map[string]any{
		"terminal": id,
		"lines":    0,
	})
	if err != nil {
		return "", err
	}
	var resp struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("hc: decode terminal.read: %w", err)
	}
	return resp.Text, nil
}
