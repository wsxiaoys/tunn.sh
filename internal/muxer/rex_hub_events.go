package muxer

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
)

func (hc *rexHubConn) handleEvent(ev rexControlEvent) {
	var outer struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(ev.Payload, &outer); err != nil {
		return
	}

	switch outer.Type {
	case "event_dropped", "client_script_events_dropped":
		rctx, cancel := context.WithTimeout(context.Background(), rexSampleBudget)
		_ = hc.hub.fullRefresh(rctx, hc.ctrl)
		cancel()

	case "session_created":
		var p struct {
			SessionID string `json:"session_id"`
			Label     string `json:"label"`
			Session   *struct {
				SessionID string `json:"session_id"`
				Label     string `json:"label"`
			} `json:"session"`
		}
		if json.Unmarshal(outer.Payload, &p) != nil {
			return
		}
		sid, label := p.SessionID, p.Label
		if p.Session != nil && p.Session.SessionID != "" {
			sid = p.Session.SessionID
			label = p.Session.Label
		}
		if sid == "" {
			return
		}
		rctx, cancel := context.WithTimeout(context.Background(), rexSampleBudget)
		_ = hc.hub.refreshSession(rctx, hc.ctrl, sid, label)
		cancel()

	case "session_destroyed":
		var p struct {
			SessionID string `json:"session_id"`
			Session   *struct {
				SessionID string `json:"session_id"`
			} `json:"session"`
		}
		if json.Unmarshal(outer.Payload, &p) != nil {
			return
		}
		sid := p.SessionID
		if sid == "" && p.Session != nil {
			sid = p.Session.SessionID
		}
		if sid != "" {
			hc.hub.removeSession(sid)
		}

	case "session_event":
		var se struct {
			SessionID string `json:"session_id"`
			Event     struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			} `json:"event"`
		}
		if json.Unmarshal(outer.Payload, &se) != nil || se.SessionID == "" {
			return
		}
		hc.handleSessionEvent(se.SessionID, se.Event.Type, se.Event.Payload)
	}
}

func (hc *rexHubConn) handleSessionEvent(sessionID, evType string, payload json.RawMessage) {
	switch evType {
	case "session_view_changed", "view_changed":
		var p struct {
			Revision int64 `json:"revision"`
		}
		_ = json.Unmarshal(payload, &p)
		hc.hub.mu.Lock()
		cur, exists := hc.hub.sessionMap[sessionID]
		stale := !exists || p.Revision == 0 || p.Revision > cur.revision
		hc.hub.mu.Unlock()
		if stale {
			rctx, cancel := context.WithTimeout(context.Background(), rexSampleBudget)
			_ = hc.hub.refreshSession(rctx, hc.ctrl, sessionID, "")
			cancel()
		}

	case "block_created":
		rctx, cancel := context.WithTimeout(context.Background(), rexSampleBudget)
		_ = hc.hub.refreshSession(rctx, hc.ctrl, sessionID, "")
		cancel()

	case "block_closed":
		var p struct {
			BlockID string `json:"block_id"`
		}
		if json.Unmarshal(payload, &p) == nil && p.BlockID != "" {
			hc.hub.removeBlock(p.BlockID)
		}

	case "block_event":
		var be struct {
			BlockID     string          `json:"block_id"`
			CreatorName string          `json:"creator_name"`
			Name        string          `json:"name"`
			Payload     json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(payload, &be) != nil || be.BlockID == "" {
			return
		}
		hc.handleBlockEvent(be.BlockID, be.Name, be.Payload)

	case "event_dropped":
		rctx, cancel := context.WithTimeout(context.Background(), rexSampleBudget)
		_ = hc.hub.fullRefresh(rctx, hc.ctrl)
		cancel()
	}
}

func (hc *rexHubConn) handleBlockEvent(blockID, name string, payload json.RawMessage) {
	switch name {
	case "program_status_changed":
		var p struct {
			ID     string                 `json:"id"`
			Record rexProgramStatusRecord `json:"record"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return
		}
		hc.hub.mu.Lock()
		if b, ok := hc.hub.blocks[blockID]; ok {
			if b.records == nil {
				b.records = map[string]rexProgramStatusRecord{}
			}
			b.records[p.ID] = p.Record
		}
		hc.hub.mu.Unlock()

	case "program_status_removed":
		var p struct {
			IDs []string `json:"ids"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return
		}
		hc.hub.mu.Lock()
		if b, ok := hc.hub.blocks[blockID]; ok && b.records != nil {
			for _, id := range p.IDs {
				delete(b.records, id)
			}
		}
		hc.hub.mu.Unlock()

	case "title_changed":
		var p struct {
			Title string         `json:"title"`
			Owner *rexTitleOwner `json:"owner"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return
		}
		hc.hub.mu.Lock()
		if b, ok := hc.hub.blocks[blockID]; ok {
			b.title = p.Title
			b.titleOwner = p.Owner
		}
		hc.hub.mu.Unlock()

	case "process_changed":
		var p struct {
			Foreground *rexSnapshotProcess `json:"foreground"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return
		}
		hc.hub.mu.Lock()
		if b, ok := hc.hub.blocks[blockID]; ok {
			b.foreground = p.Foreground
		}
		hc.hub.mu.Unlock()

	case "pwd_changed":
		var p struct {
			Pwd string `json:"pwd"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return
		}
		parsed := parseRexPwd(p.Pwd)
		hc.hub.mu.Lock()
		if b, ok := hc.hub.blocks[blockID]; ok {
			b.pwd = parsed
		}
		hc.hub.mu.Unlock()
	}
}

func parseRexPwd(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "file://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			return u.Path
		}
	}
	return s
}
