package muxer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

func (h *hcHub) fullRefresh(ctx context.Context, client *hcConn) error {
	raw, err := client.Call(ctx, "terminal.list", map[string]any{})
	if err != nil {
		return err
	}
	var resp struct {
		Terminals []hcTerminal `json:"terminals"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("hc: decode terminal.list: %w", err)
	}
	h.mu.Lock()
	h.replaceSnapshotLocked(h.seq, resp.Terminals)
	h.mu.Unlock()
	return nil
}

func (h *hcHub) replaceSnapshot(seq uint64, terminals []hcTerminal) {
	h.mu.Lock()
	h.replaceSnapshotLocked(seq, terminals)
	h.mu.Unlock()
}

func (h *hcHub) replaceSnapshotLocked(seq uint64, terminals []hcTerminal) {
	newOrder := make([]string, 0, len(terminals))
	newTerms := make(map[string]*hcTerminal, len(terminals))
	for i := range terminals {
		t := cloneHCTerminal(&terminals[i])
		if t.Address == "" {
			continue
		}
		if _, dup := newTerms[t.Address]; !dup {
			newOrder = append(newOrder, t.Address)
		}
		newTerms[t.Address] = t
	}
	h.seq = seq
	h.order = newOrder
	h.terms = newTerms
}

func (h *hcHub) upsertTerminalLocked(t *hcTerminal) {
	if t == nil || t.Address == "" {
		return
	}
	cp := cloneHCTerminal(t)
	if _, exists := h.terms[cp.Address]; !exists {
		h.order = append(h.order, cp.Address)
	}
	h.terms[cp.Address] = cp
}

func (h *hcHub) removeTerminalLocked(address string) {
	if _, exists := h.terms[address]; !exists {
		return
	}
	delete(h.terms, address)
	h.order = slices.DeleteFunc(h.order, func(a string) bool { return a == address })
}

func (h *hcHub) applyNotification(note hcNotification) {
	switch note.method {
	case "heartbeat":
		return

	case "missed":
		var p struct {
			Seq       uint64       `json:"seq"`
			Terminals []hcTerminal `json:"terminals"`
		}
		if json.Unmarshal(note.params, &p) != nil {
			return
		}
		h.replaceSnapshot(p.Seq, p.Terminals)

	case "event":
		var ev struct {
			Seq      uint64          `json:"seq"`
			Type     string          `json:"type"`
			Terminal string          `json:"terminal"`
			Data     json.RawMessage `json:"data"`
		}
		if json.Unmarshal(note.params, &ev) != nil {
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if ev.Seq > 0 {
			if ev.Seq <= h.seq {
				return
			}
			h.seq = ev.Seq
		}
		h.applyEventLocked(ev.Type, ev.Terminal, ev.Data)
	}
}

func (h *hcHub) applyEventLocked(evType, terminal string, data json.RawMessage) {
	switch evType {
	case "created", "restarted":
		var t hcTerminal
		if json.Unmarshal(data, &t) != nil {
			return
		}
		if t.Address == "" {
			t.Address = terminal
		}
		h.upsertTerminalLocked(&t)

	case "lost":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Reason   string `json:"reason"`
			ExitCode *int32 `json:"exit_code"`
			Signal   *int32 `json:"signal"`
		}
		if json.Unmarshal(data, &p) != nil {
			return
		}
		t.Reason = p.Reason
		t.ExitCode = p.ExitCode
		t.Signal = p.Signal
		t.PID = nil
		t.Foreground = nil

	case "keep":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Keep bool `json:"keep"`
		}
		if json.Unmarshal(data, &p) == nil {
			t.Keep = p.Keep
		}

	case "finished":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Reason   string `json:"reason"`
			ExitCode *int32 `json:"exit_code"`
			Signal   *int32 `json:"signal"`
		}
		_ = json.Unmarshal(data, &p)
		t.State = "finished"
		t.Reason = p.Reason
		t.ExitCode = p.ExitCode
		t.Signal = p.Signal
		t.PID = nil
		t.Foreground = nil
		t.Status = nil
		t.Records = nil

	case "removed":
		h.removeTerminalLocked(terminal)

	case "status":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Status   *hcStatus           `json:"status"`
			Records  map[string]hcStatus `json:"records"`
			Reported bool                `json:"reported"`
			StatusMs *uint64             `json:"status_ms"`
		}
		if json.Unmarshal(data, &p) != nil {
			return
		}
		t.Status = p.Status
		t.Records = p.Records
		t.Reported = p.Reported
		t.StatusMs = p.StatusMs

	case "turn":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Turn uint64 `json:"turn"`
		}
		if json.Unmarshal(data, &p) == nil {
			t.Turn = p.Turn
		}

	case "title":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(data, &p) == nil {
			t.Title = p.Title
		}

	case "labels":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var wrapped struct {
			Labels map[string]string `json:"labels"`
		}
		if json.Unmarshal(data, &wrapped) == nil && wrapped.Labels != nil {
			t.Labels = wrapped.Labels
			return
		}
		var raw map[string]string
		if json.Unmarshal(data, &raw) == nil {
			t.Labels = raw
		}

	case "size":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Cols uint16 `json:"cols"`
			Rows uint16 `json:"rows"`
		}
		if json.Unmarshal(data, &p) == nil {
			t.Cols = p.Cols
			t.Rows = p.Rows
		}

	case "foreground":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			t.Foreground = nil
			return
		}
		// Support both direct Foreground object (observed in hc 0.1.23) and
		// {"foreground": ...} wrapper without false-matching argv strings.
		var fields map[string]json.RawMessage
		if json.Unmarshal(trimmed, &fields) != nil {
			return
		}
		if rawFG, hasKey := fields["foreground"]; hasKey {
			if len(bytes.TrimSpace(rawFG)) == 0 || bytes.Equal(bytes.TrimSpace(rawFG), []byte("null")) {
				t.Foreground = nil
				return
			}
			var fg hcForeground
			if json.Unmarshal(rawFG, &fg) == nil {
				t.Foreground = &fg
			}
			return
		}
		var fg hcForeground
		if json.Unmarshal(trimmed, &fg) == nil {
			t.Foreground = &fg
		}
	}
}

func (h *hcHub) liveIDsLocked() []string {
	ids := make([]string, 0, len(h.order))
	for _, addr := range h.order {
		if t := h.terms[addr]; hcTerminalLive(t) {
			ids = append(ids, t.Address)
		}
	}
	return ids
}
