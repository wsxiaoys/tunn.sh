package muxer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
	h.refreshHerdrDoc(ctx, client)
	return nil
}

// refreshHerdrDoc performs a best-effort read-only doc.get for "herdr-app" to
// refresh cached Herdr.app space names and ordering. It never holds h.mu during
// the RPC and never calls doc.set.
func (h *hcHub) refreshHerdrDoc(ctx context.Context, client *hcConn) {
	raw, err := client.Call(ctx, "doc.get", map[string]any{"name": hcHerdrAppDocName})
	if err != nil {
		return
	}
	var resp struct {
		Version uint64          `json:"version"`
		Value   json.RawMessage `json:"value"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return
	}
	order, spaces := parseHerdrAppDoc(resp.Value)
	h.mu.Lock()
	h.herdrDocVersion = resp.Version
	h.herdrSpaceOrder = order
	h.herdrSpaces = spaces
	h.mu.Unlock()
}

func parseHerdrAppDoc(raw json.RawMessage) ([]string, map[string]hcHerdrSpace) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var doc struct {
		Spaces []struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Folder string `json:"folder"`
		} `json:"spaces"`
	}
	if json.Unmarshal(trimmed, &doc) != nil || len(doc.Spaces) == 0 {
		return nil, nil
	}
	order := make([]string, 0, len(doc.Spaces))
	spaces := make(map[string]hcHerdrSpace, len(doc.Spaces))
	for _, sp := range doc.Spaces {
		id := hcValidWorkspace(sp.ID)
		if id == "" {
			continue
		}
		if _, dup := spaces[id]; dup {
			continue
		}
		order = append(order, id)
		spaces[id] = hcHerdrSpace{
			ID:     id,
			Name:   strings.TrimSpace(sp.Name),
			Folder: strings.TrimSpace(sp.Folder),
		}
	}
	if len(order) == 0 {
		return nil, nil
	}
	return order, spaces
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

// applyNotification applies one framed event notification and reports whether
// the caller should asynchronously refresh the cached "herdr-app" document.
func (h *hcHub) applyNotification(note hcNotification) bool {
	switch note.method {
	case "heartbeat":
		return false

	case "missed":
		var p struct {
			Seq       uint64       `json:"seq"`
			Terminals []hcTerminal `json:"terminals"`
		}
		if json.Unmarshal(note.params, &p) != nil {
			return false
		}
		h.replaceSnapshot(p.Seq, p.Terminals)
		return true

	case "event":
		var ev struct {
			Seq      uint64          `json:"seq"`
			Type     string          `json:"type"`
			Terminal string          `json:"terminal"`
			Data     json.RawMessage `json:"data"`
		}
		if json.Unmarshal(note.params, &ev) != nil {
			return false
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if ev.Seq > 0 {
			if ev.Seq <= h.seq {
				return false
			}
			h.seq = ev.Seq
		}
		return h.applyEventLocked(ev.Type, ev.Terminal, ev.Data)
	}
	return false
}

func (h *hcHub) applyEventLocked(evType, terminal string, data json.RawMessage) bool {
	switch evType {
	case "doc":
		var p struct {
			Name    string `json:"name"`
			Version uint64 `json:"version"`
		}
		if json.Unmarshal(data, &p) != nil {
			return false
		}
		return p.Name == hcHerdrAppDocName

	case "created", "restarted":
		var t hcTerminal
		if json.Unmarshal(data, &t) != nil {
			return false
		}
		if t.Address == "" {
			t.Address = terminal
		}
		h.upsertTerminalLocked(&t)

	case "lost":
		t, ok := h.terms[terminal]
		if !ok {
			return false
		}
		var p struct {
			Reason   string `json:"reason"`
			ExitCode *int32 `json:"exit_code"`
			Signal   *int32 `json:"signal"`
		}
		if json.Unmarshal(data, &p) != nil {
			return false
		}
		t.Reason = p.Reason
		t.ExitCode = p.ExitCode
		t.Signal = p.Signal
		t.PID = nil
		t.Foreground = nil

	case "keep":
		t, ok := h.terms[terminal]
		if !ok {
			return false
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
			return false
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
			return false
		}
		var p struct {
			Status   *hcStatus           `json:"status"`
			Records  map[string]hcStatus `json:"records"`
			Reported bool                `json:"reported"`
			StatusMs *uint64             `json:"status_ms"`
		}
		if json.Unmarshal(data, &p) != nil {
			return false
		}
		t.Status = p.Status
		t.Records = p.Records
		t.Reported = p.Reported
		t.StatusMs = p.StatusMs

	case "turn":
		t, ok := h.terms[terminal]
		if !ok {
			return false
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
			return false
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
			return false
		}
		var wrapped struct {
			Labels map[string]string `json:"labels"`
		}
		if json.Unmarshal(data, &wrapped) == nil && wrapped.Labels != nil {
			t.Labels = wrapped.Labels
			return false
		}
		var raw map[string]string
		if json.Unmarshal(data, &raw) == nil {
			t.Labels = raw
		}

	case "size":
		t, ok := h.terms[terminal]
		if !ok {
			return false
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
			return false
		}
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			t.Foreground = nil
			return false
		}
		// Support both direct Foreground object (observed in hc 0.1.23) and
		// {"foreground": ...} wrapper without false-matching argv strings.
		var fields map[string]json.RawMessage
		if json.Unmarshal(trimmed, &fields) != nil {
			return false
		}
		if rawFG, hasKey := fields["foreground"]; hasKey {
			if len(bytes.TrimSpace(rawFG)) == 0 || bytes.Equal(bytes.TrimSpace(rawFG), []byte("null")) {
				t.Foreground = nil
				return false
			}
			var fg hcForeground
			if json.Unmarshal(rawFG, &fg) == nil {
				t.Foreground = &fg
			}
			return false
		}
		var fg hcForeground
		if json.Unmarshal(trimmed, &fg) == nil {
			t.Foreground = &fg
		}
	}
	return false
}

func (h *hcHub) visibleIDsLocked() []string {
	visible := h.orderedVisibleTermsLocked()
	ids := make([]string, 0, len(visible))
	for _, t := range visible {
		ids = append(ids, t.Address)
	}
	return ids
}
