package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
)

const (
	rexHubEventQueueSize = 512
	rexTerminalCreator   = "com.superlogical.terminal"
	rexTerminalFlavor    = "com.superlogical.terminal.shell"
)

var (
	rexHubsMu sync.Mutex
	rexHubs   = map[string]*rexHub{}
)

// rexHubFor returns the shared persistent /api/control hub for sockPath,
// creating it lazily on first use.
func rexHubFor(sockPath string) *rexHub {
	rexHubsMu.Lock()
	defer rexHubsMu.Unlock()
	if h, ok := rexHubs[sockPath]; ok {
		return h
	}
	h := newRexHub(sockPath)
	rexHubs[sockPath] = h
	return h
}

// closeRexHub closes and removes the cached hub for sockPath (used in tests).
func closeRexHub(sockPath string) {
	rexHubsMu.Lock()
	h, ok := rexHubs[sockPath]
	if ok {
		delete(rexHubs, sockPath)
	}
	rexHubsMu.Unlock()
	if ok {
		h.close()
	}
}

type rexHubSession struct {
	sessionID string
	label     string
	revision  int64
	blocks    []*rexHubBlock
}

type rexProgramStatusRecord struct {
	rawStatus
	App          string `json:"app"`
	EffectiveApp string `json:"effective_app"`
	Title        string `json:"title"`
	Progress     *uint8 `json:"progress"`
	UpdatedAt    string `json:"updated_at"`
}

func (r rexProgramStatusRecord) app() string {
	return firstNonEmpty(strings.TrimSpace(r.EffectiveApp), strings.TrimSpace(r.App))
}

type rexHubBlock struct {
	sessionID   string
	blockID     string
	label       string
	windowLabel string
	creatorName string
	title       string
	titleOwner  *rexTitleOwner
	pwd         string
	foreground  *rexSnapshotProcess
	child       *rexSnapshotProcess
	records     map[string]rexProgramStatusRecord
}

// rexHub maintains a single persistent, auto-reconnecting /api/control
// connection to one local rex server, caching session/window/block metadata
// incrementally from server events and refreshing fully on reconnect or queue
// overflow.
type rexHub struct {
	sockPath string

	connectMu sync.Mutex

	mu         sync.Mutex
	conn       *rexHubConn
	synced     bool
	sessions   []string
	sessionMap map[string]*rexHubSession
	blocks     map[string]*rexHubBlock
}

type rexHubConn struct {
	hub       *rexHub
	ctrl      *rexControl
	eventCh   chan rexControlEvent
	refreshCh chan struct{}
	syncCh    chan chan struct{}
	done      chan struct{}
}

func newRexHub(sockPath string) *rexHub {
	return &rexHub{
		sockPath:   sockPath,
		sessionMap: map[string]*rexHubSession{},
		blocks:     map[string]*rexHubBlock{},
	}
}

func (h *rexHub) close() {
	h.connectMu.Lock()
	defer h.connectMu.Unlock()
	h.mu.Lock()
	hc := h.conn
	h.conn = nil
	h.synced = false
	h.mu.Unlock()
	if hc != nil {
		_ = hc.ctrl.Close()
		<-hc.done
	}
}

func (hc *rexHubConn) enqueueEvent(ev rexControlEvent) {
	select {
	case hc.eventCh <- ev:
	default:
		select {
		case hc.refreshCh <- struct{}{}:
		default:
		}
	}
}

func (hc *rexHubConn) syncEvents(ctx context.Context) {
	reply := make(chan struct{})
	select {
	case hc.syncCh <- reply:
	case <-hc.done:
		return
	case <-ctx.Done():
		return
	}
	select {
	case <-reply:
	case <-hc.done:
	case <-ctx.Done():
	}
}

func (hc *rexHubConn) run() {
	defer func() {
		hc.hub.mu.Lock()
		if hc.hub.conn == hc {
			hc.hub.conn = nil
			hc.hub.synced = false
		}
		hc.hub.mu.Unlock()
		// Drain any pending sync waiters so callers never block.
		for {
			select {
			case reply := <-hc.syncCh:
				close(reply)
			default:
				close(hc.done)
				return
			}
		}
	}()

	drainQueued := func() {
		for {
			select {
			case <-hc.refreshCh:
				hc.drainEventQueue()
				rctx, cancel := context.WithTimeout(context.Background(), rexSampleBudget)
				_ = hc.hub.fullRefresh(rctx, hc.ctrl)
				cancel()
			case ev := <-hc.eventCh:
				hc.handleEvent(ev)
			default:
				return
			}
		}
	}

	for {
		select {
		case <-hc.ctrl.Done():
			return
		case <-hc.refreshCh:
			hc.drainEventQueue()
			rctx, cancel := context.WithTimeout(context.Background(), rexSampleBudget)
			_ = hc.hub.fullRefresh(rctx, hc.ctrl)
			cancel()
		case ev := <-hc.eventCh:
			hc.handleEvent(ev)
		case reply := <-hc.syncCh:
			drainQueued()
			close(reply)
		}
	}
}

func (hc *rexHubConn) drainEventQueue() {
	for {
		select {
		case <-hc.eventCh:
		default:
			return
		}
	}
}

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

func (h *rexHub) ensureConnected(ctx context.Context) (*rexHubConn, error) {
	h.mu.Lock()
	hc := h.conn
	synced := h.synced
	h.mu.Unlock()
	if hc != nil && synced {
		select {
		case <-hc.ctrl.Done():
		default:
			return hc, nil
		}
	}

	h.connectMu.Lock()
	defer h.connectMu.Unlock()

	h.mu.Lock()
	hc = h.conn
	synced = h.synced
	h.mu.Unlock()
	if hc != nil && synced {
		select {
		case <-hc.ctrl.Done():
		default:
			return hc, nil
		}
	}

	hc = &rexHubConn{
		hub:       h,
		eventCh:   make(chan rexControlEvent, rexHubEventQueueSize),
		refreshCh: make(chan struct{}, 1),
		syncCh:    make(chan chan struct{}, 16),
		done:      make(chan struct{}),
	}
	ctrl, err := rexConnectControlWithEvents(ctx, h.sockPath, hc.enqueueEvent)
	if err != nil {
		return nil, err
	}
	hc.ctrl = ctrl

	raw, err := ctrl.Call(ctx, "session.attach_all", map[string]any{
		"event_scope": "all",
	})
	if err != nil {
		_ = ctrl.Close()
		return nil, err
	}
	var attachResp struct {
		Sessions []rexSessionRow `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &attachResp); err != nil {
		_ = ctrl.Close()
		return nil, fmt.Errorf("rex: decode session.attach_all: %w", err)
	}

	if err := h.fullRefreshWithSessions(ctx, ctrl, attachResp.Sessions); err != nil {
		_ = ctrl.Close()
		return nil, err
	}

	h.mu.Lock()
	h.conn = hc
	h.synced = true
	h.mu.Unlock()

	go hc.run()
	return hc, nil
}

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
			v.Progress = cloneUint8(v.Progress)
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
	delete(h.blocks, blockID)
	if hs, ok := h.sessionMap[b.sessionID]; ok {
		hs.blocks = slices.DeleteFunc(hs.blocks, func(x *rexHubBlock) bool { return x.blockID == blockID })
	}
}

// Tabs returns the cached flat list of rex blocks across all sessions, synced
// with any queued server events.
func (h *rexHub) Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return nil, "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	defer h.mu.Unlock()

	var tabs []Tab
	cwd := ""
	for _, sid := range h.sessions {
		hs, ok := h.sessionMap[sid]
		if !ok {
			continue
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
						st.Since = normalizeStatusSince(rec.UpdatedAt)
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
			active := q.unit != "" && b.blockID == q.unit
			paneCwd := rexBlockCwd(row)
			if paneCwd == "" && b.pwd != "" {
				paneCwd = dir(b.pwd)
			}
			tabs = append(tabs, Tab{
				ID:      b.blockID,
				Title:   rexBlockTitle(row),
				App:     rexBlockApp(row),
				Active:  active,
				Status:  status,
				paneCwd: paneCwd,
			})
			if q.needCwd && active && paneCwd != "" {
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

// NewTab creates a new unfocused terminal window via session.new_window (or a
// new session via session.create when no session exists yet) and returns the
// created block ID.
func (h *rexHub) NewTab(ctx context.Context, q muxQuery, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.unit, err
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.unit, err
	}
	hc.syncEvents(ctx)

	sess := h.resolveSessionID(ctx, hc, rexSessionFlag(q.shell))
	if sess == "" {
		sess = h.findBlockSession(ctx, hc, firstNonEmpty(q.unit, envLookup("REX_BLOCK")))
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
		return q.unit, err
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
		return id, nil
	}
	return q.unit, nil
}

// CloseTab closes block id via block.close, evicts it from the cache, and
// returns the surviving neighbour block ID when closing the active block.
func (h *rexHub) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.unit, err
	}
	hc.syncEvents(ctx)

	closingActive := q.unit == "" || id == q.unit
	scopeSess := h.resolveSessionID(ctx, hc, rexSessionFlag(q.shell))
	sess := scopeSess
	if sess == "" {
		sess = h.findBlockSession(ctx, hc, id)
	}
	if sess == "" {
		return q.unit, fmt.Errorf("rex: block %q session not found", id)
	}

	var nextUnit string
	if closingActive {
		nextUnit = neighbourUnit(h.listBlockIDs(scopeSess), id)
	}

	if _, err := hc.ctrl.Call(ctx, "block.close", map[string]any{
		"session_id": sess,
		"block_id":   id,
	}); err != nil {
		return q.unit, err
	}
	h.removeBlock(id)

	if !closingActive {
		return q.unit, nil
	}
	return nextUnit, nil
}

// EnsureAttachUnit ensures the target session has at least one block before
// interactive proto attach, creating a session or unfocused window via RPC when
// needed.
func (h *rexHub) EnsureAttachUnit(ctx context.Context, q muxQuery) error {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return err
	}
	hc.syncEvents(ctx)

	sess := h.resolveSessionID(ctx, hc, rexSessionFlag(q.shell))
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
func (h *rexHub) FallbackUnit(ctx context.Context, q muxQuery, closedUnit string) string {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return ""
	}
	hc.syncEvents(ctx)
	scopeSess := h.resolveSessionID(ctx, hc, rexSessionFlag(q.shell))
	return neighbourUnit(h.listBlockIDs(scopeSess), closedUnit)
}
