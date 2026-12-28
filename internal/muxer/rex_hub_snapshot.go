package muxer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
)

func (h *rexHub) fullRefresh(ctx context.Context, ctrl *rexControl) error {
	raw, err := ctrl.Call(ctx, "session.list", map[string]any{})
	if err != nil {
		return err
	}
	var sl struct {
		Sessions []rexSessionRow `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &sl); err != nil {
		return fmt.Errorf("rex: decode session.list: %w", err)
	}
	return h.fullRefreshWithSessions(ctx, ctrl, sl.Sessions)
}

type rexViewResponse struct {
	Revision  int64  `json:"revision"`
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
	Windows   []struct {
		WindowID string `json:"window_id"`
		Label    string `json:"label"`
		Layers   []struct {
			Blocks []struct {
				BlockID     string `json:"block_id"`
				Label       string `json:"label"`
				CreatorName string `json:"creator_name"`
			} `json:"blocks"`
		} `json:"layers"`
	} `json:"windows"`
}

func (h *rexHub) fullRefreshWithSessions(ctx context.Context, ctrl *rexControl, sessions []rexSessionRow) error {
	newOrder := make([]string, 0, len(sessions))
	newSessMap := make(map[string]*rexHubSession, len(sessions))
	newBlocks := make(map[string]*rexHubBlock)

	for _, s := range sessions {
		if s.SessionID == "" {
			continue
		}
		hs, err := h.fetchSession(ctx, ctrl, s.SessionID, s.Label, nil)
		if err != nil {
			if isRexBadRequest(err) {
				// Session disappeared concurrently between list and view.
				continue
			}
			return err
		}
		newOrder = append(newOrder, s.SessionID)
		newSessMap[s.SessionID] = hs
		for _, b := range hs.blocks {
			newBlocks[b.blockID] = b
		}
	}

	h.mu.Lock()
	h.sessions = newOrder
	h.sessionMap = newSessMap
	h.blocks = newBlocks
	h.mu.Unlock()
	return nil
}

func (h *rexHub) refreshSession(ctx context.Context, ctrl *rexControl, sessionID, label string) error {
	h.mu.Lock()
	existing := make(map[string]*rexHubBlock)
	if cur, ok := h.sessionMap[sessionID]; ok {
		if label == "" {
			label = cur.label
		}
		for _, b := range cur.blocks {
			existing[b.blockID] = b
		}
	}
	h.mu.Unlock()

	hs, err := h.fetchSession(ctx, ctrl, sessionID, label, existing)
	if err != nil {
		if isRexBadRequest(err) {
			h.removeSession(sessionID)
			return nil
		}
		return err
	}

	h.mu.Lock()
	if old, ok := h.sessionMap[sessionID]; ok {
		for _, b := range old.blocks {
			delete(h.blocks, b.blockID)
		}
	} else {
		h.sessions = append(h.sessions, sessionID)
	}
	h.sessionMap[sessionID] = hs
	for _, b := range hs.blocks {
		h.blocks[b.blockID] = b
	}
	h.mu.Unlock()
	return nil
}

func (h *rexHub) fetchSession(ctx context.Context, ctrl *rexControl, sessionID, fallbackLabel string, existing map[string]*rexHubBlock) (*rexHubSession, error) {
	raw, err := ctrl.Call(ctx, "session.view", map[string]any{"session_id": sessionID})
	if err != nil {
		return nil, err
	}
	var view rexViewResponse
	if err := json.Unmarshal(raw, &view); err != nil {
		return nil, fmt.Errorf("rex: decode session.view: %w", err)
	}
	hs := &rexHubSession{
		sessionID: sessionID,
		label:     firstNonEmpty(view.Label, fallbackLabel),
		revision:  view.Revision,
	}

	var toFetch []*rexHubBlock
	for _, w := range view.Windows {
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if b.BlockID == "" {
					continue
				}
				if prev, ok := existing[b.BlockID]; ok {
					cp := cloneRexHubBlock(prev)
					cp.label = b.Label
					cp.windowLabel = w.Label
					cp.creatorName = b.CreatorName
					hs.blocks = append(hs.blocks, cp)
					continue
				}
				hb := &rexHubBlock{
					sessionID:   sessionID,
					blockID:     b.BlockID,
					label:       b.Label,
					windowLabel: w.Label,
					creatorName: b.CreatorName,
				}
				hs.blocks = append(hs.blocks, hb)
				if b.CreatorName == "" || b.CreatorName == rexTerminalCreator {
					toFetch = append(toFetch, hb)
				}
			}
		}
	}

	if len(toFetch) > 0 {
		var wg sync.WaitGroup
		for _, hb := range toFetch {
			wg.Add(1)
			go func(b *rexHubBlock) {
				defer wg.Done()
				h.fetchBlockMetadata(ctx, ctrl, b)
			}(hb)
		}
		wg.Wait()
	}
	return hs, nil
}

func (h *rexHub) fetchBlockMetadata(ctx context.Context, ctrl *rexControl, b *rexHubBlock) {
	req := map[string]any{
		"session_id": b.sessionID,
		"block_id":   b.blockID,
		"args":       map[string]any{},
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		raw, err := ctrl.Call(ctx, "com.superlogical.terminal.title", req)
		if err != nil {
			return
		}
		var tr struct {
			Title string         `json:"title"`
			Owner *rexTitleOwner `json:"owner"`
		}
		if json.Unmarshal(raw, &tr) == nil {
			b.title = tr.Title
			b.titleOwner = tr.Owner
		}
	}()
	go func() {
		defer wg.Done()
		raw, err := ctrl.Call(ctx, "com.superlogical.terminal.process", req)
		if err != nil {
			return
		}
		var pr struct {
			Foreground *rexSnapshotProcess `json:"foreground"`
			Child      *rexSnapshotProcess `json:"child"`
		}
		if json.Unmarshal(raw, &pr) == nil {
			b.foreground = pr.Foreground
			b.child = pr.Child
		}
	}()
	go func() {
		defer wg.Done()
		raw, err := ctrl.Call(ctx, "com.superlogical.terminal.program_status", req)
		if err != nil {
			return
		}
		var sr struct {
			Records []struct {
				ID string `json:"id"`
				rexProgramStatusRecord
			} `json:"records"`
		}
		if json.Unmarshal(raw, &sr) == nil && len(sr.Records) > 0 {
			recs := make(map[string]rexProgramStatusRecord, len(sr.Records))
			for i, rec := range sr.Records {
				key := rec.ID
				if _, dup := recs[key]; dup {
					key = fmt.Sprintf("%s#%d", key, i)
				}
				recs[key] = rec.rexProgramStatusRecord
			}
			b.records = recs
		}
	}()
	wg.Wait()
}

func cloneRexHubBlock(b *rexHubBlock) *rexHubBlock {
	cp := *b
	if b.titleOwner != nil {
		ow := *b.titleOwner
		cp.titleOwner = &ow
	}
	if b.foreground != nil {
		fg := *b.foreground
		cp.foreground = &fg
	}
	if b.child != nil {
		ch := *b.child
		cp.child = &ch
	}
	if len(b.records) > 0 {
		cp.records = make(map[string]rexProgramStatusRecord, len(b.records))
		for k, v := range b.records {
			v.Progress = CloneUint8(v.Progress)
			cp.records[k] = v
		}
	}
	return &cp
}

func (h *rexHub) removeSession(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if old, ok := h.sessionMap[sessionID]; ok {
		for _, b := range old.blocks {
			delete(h.blocks, b.blockID)
		}
		delete(h.sessionMap, sessionID)
	}
	h.sessions = slices.DeleteFunc(h.sessions, func(s string) bool { return s == sessionID })
}

func (h *rexHub) removeBlock(blockID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, ok := h.blocks[blockID]
	if !ok {
		return
	}
	h.lastClosedBlock = blockID
	h.lastClosedSess = b.sessionID
	delete(h.blocks, blockID)
	if hs, ok := h.sessionMap[b.sessionID]; ok {
		hs.blocks = slices.DeleteFunc(hs.blocks, func(x *rexHubBlock) bool { return x.blockID == blockID })
	}
}
