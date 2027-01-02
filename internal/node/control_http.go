package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/muxer"
)

const (
	// MuxerInputMaxBodyBytes bounds request bodies on POST /v1/muxer/tabs and
	// POST /v1/muxer/tabs/{id}/input.
	MuxerInputMaxBodyBytes = 64 * 1024
	muxerInputMinTimeout   = 15 * time.Second
	pendingChatHarnessTTL  = 15 * time.Second
)

type unixSocketCtxKey struct{}

// WithUnixSocketContext marks requests as originating from the local
// daemon.sock Unix socket or an authenticated SSH direct-streamlocal channel
// targeting daemon.sock.
func WithUnixSocketContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), unixSocketCtxKey{}, true)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// IsUnixSocketRequest reports whether ctx was tagged by WithUnixSocketContext.
func IsUnixSocketRequest(ctx context.Context) bool {
	v, _ := ctx.Value(unixSocketCtxKey{}).(bool)
	return v
}

// MuxerTabResponse is one tab entry returned by GET /v1/muxer/tabs.
// Existing fields match tunn-sh-chat's contract (expanded absolute cwd and
// foreground); chat, cols, and rows are strictly additive.
type MuxerTabResponse struct {
	ID             string                   `json:"id"`
	Title          string                   `json:"title"`
	App            string                   `json:"app,omitempty"`
	Workspace      string                   `json:"workspace,omitempty"`
	WorkspaceLabel string                   `json:"workspace_label,omitempty"`
	Cwd            string                   `json:"cwd,omitempty"`
	CwdLabel       string                   `json:"cwd_label,omitempty"`
	Active         bool                     `json:"active"`
	Status         *muxer.AgentStatus       `json:"status,omitempty"`
	Chat           bool                     `json:"chat,omitempty"`
	Cols           int                      `json:"cols,omitempty"`
	Rows           int                      `json:"rows,omitempty"`
	Foreground     *muxer.ForegroundProcess `json:"foreground,omitempty"`
}

// MuxerTabsResponse is the JSON payload returned by GET /v1/muxer/tabs.
type MuxerTabsResponse struct {
	Muxer     string              `json:"muxer"`
	Home      string              `json:"home,omitempty"`
	Tabs      []MuxerTabResponse  `json:"tabs"`
	Harnesses []muxer.HarnessInfo `json:"harnesses,omitempty"`
	ChatPort  int                 `json:"chat_port,omitempty"`
}

// MuxerCreateTabRequest is the optional JSON body for POST /v1/muxer/tabs.
type MuxerCreateTabRequest struct {
	Cwd       string `json:"cwd,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Harness   string `json:"harness,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
}

// MuxerCreateTabResponse is the JSON payload returned by POST /v1/muxer/tabs.
type MuxerCreateTabResponse struct {
	ID string `json:"id"`
}

// MuxerDeleteTabResponse is the JSON payload returned by DELETE /v1/muxer/tabs/{id}.
type MuxerDeleteTabResponse struct {
	OK         bool   `json:"ok"`
	FallbackID string `json:"fallback_id"`
}

// MuxerScreenResponse is the JSON payload returned by GET /v1/muxer/tabs/{id}/screen.
type MuxerScreenResponse struct {
	ID     string `json:"id"`
	ANSI   bool   `json:"ansi"`
	Screen string `json:"screen"`
}

// ControlConfig configures the shared pure node-level HTTP control routes
// mounted on both daemonSupervisor.buildUnixMux() and sshd's scoped
// direct-streamlocal("daemon.sock") handler.
type ControlConfig struct {
	Shell         func() string
	MuxerProvider func(ctx context.Context, q muxer.Query) *muxer.Provider
	LiveState     *LiveState
}

type pendingChatHarnessEntry struct {
	seq       uint64
	expiresAt time.Time
}

type controlHandler struct {
	cfg ControlConfig
	now func() time.Time

	pendingChatMu        sync.Mutex
	pendingChatSeq       uint64
	pendingChatHarnesses map[string]pendingChatHarnessEntry
}

func newControlHandler(cfg ControlConfig) *controlHandler {
	return &controlHandler{cfg: cfg}
}

func (h *controlHandler) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/muxer/tabs", h.handleMuxerTabs)
	mux.HandleFunc("/v1/muxer/tabs/{id}", h.handleMuxerTab)
	mux.HandleFunc("/v1/muxer/tabs/{id}/screen", h.handleMuxerTabScreen)
	mux.HandleFunc("/v1/muxer/tabs/{id}/input", h.handleMuxerTabInput)
	mux.HandleFunc("/v1/git/status", h.handleGitStatus)
	mux.HandleFunc("/v1/git/diff", h.handleGitDiff)
	mux.HandleFunc("/v1/git/docs", h.handleGitDocs)
}

// RegisterControlRoutes mounts the shared pure node-level control routes
// (/v1/muxer/* and /v1/git/*) onto mux.
func RegisterControlRoutes(mux *http.ServeMux, cfg ControlConfig) {
	newControlHandler(cfg).registerRoutes(mux)
}

func (h *controlHandler) nowTime() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *controlHandler) pendingChatGeneration() uint64 {
	h.pendingChatMu.Lock()
	seq := h.pendingChatSeq
	h.pendingChatMu.Unlock()
	return seq
}

func (h *controlHandler) recordPendingChatHarness(id, harness string) {
	id = strings.TrimSpace(id)
	if id == "" || !matchesChatAgentToken(harness) {
		return
	}
	now := h.nowTime()
	h.pendingChatMu.Lock()
	for k, entry := range h.pendingChatHarnesses {
		if !now.Before(entry.expiresAt) {
			delete(h.pendingChatHarnesses, k)
		}
	}
	if h.pendingChatHarnesses == nil {
		h.pendingChatHarnesses = make(map[string]pendingChatHarnessEntry)
	}
	h.pendingChatSeq++
	h.pendingChatHarnesses[id] = pendingChatHarnessEntry{
		seq:       h.pendingChatSeq,
		expiresAt: now.Add(pendingChatHarnessTTL),
	}
	h.pendingChatMu.Unlock()
}

func (h *controlHandler) clearPendingChatHarness(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	h.pendingChatMu.Lock()
	delete(h.pendingChatHarnesses, id)
	h.pendingChatMu.Unlock()
}

func (h *controlHandler) resolveTabChatFlags(tabs []muxer.Tab, chatPort int, sampledSeq uint64) []bool {
	flags := make([]bool, len(tabs))
	for i, tb := range tabs {
		flags[i] = tabSupportsChat(tb)
	}

	now := h.nowTime()
	h.pendingChatMu.Lock()
	if len(h.pendingChatHarnesses) > 0 {
		present := make(map[string]struct{}, len(tabs))
		for _, tb := range tabs {
			present[tb.ID] = struct{}{}
		}
		for id, entry := range h.pendingChatHarnesses {
			if !now.Before(entry.expiresAt) {
				delete(h.pendingChatHarnesses, id)
				continue
			}
			if entry.seq <= sampledSeq {
				if _, ok := present[id]; !ok {
					delete(h.pendingChatHarnesses, id)
				}
			}
		}
		for i, tb := range tabs {
			if flags[i] {
				delete(h.pendingChatHarnesses, tb.ID)
				continue
			}
			if chatPort > 0 {
				if entry, ok := h.pendingChatHarnesses[tb.ID]; ok && now.Before(entry.expiresAt) {
					flags[i] = true
				}
			}
		}
	}
	h.pendingChatMu.Unlock()

	if chatPort <= 0 {
		for i := range flags {
			flags[i] = false
		}
	}
	return flags
}

func (h *controlHandler) shell() string {
	if h.cfg.Shell != nil {
		return strings.TrimSpace(h.cfg.Shell())
	}
	return ""
}

func (h *controlHandler) resolveMuxerProvider(ctx context.Context, q muxer.Query) *muxer.Provider {
	if h.cfg.MuxerProvider != nil {
		return h.cfg.MuxerProvider(ctx, q)
	}
	return muxer.ActiveProvider(ctx, q)
}

func expandHomeTilde(p, home string) string {
	if p == "" || home == "" {
		return p
	}
	cleanHome := filepath.Clean(home)
	if p == "~" {
		return cleanHome
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(cleanHome, p[2:])
	}
	if filepath.Separator != '/' && strings.HasPrefix(p, `~\`) {
		return filepath.Join(cleanHome, p[2:])
	}
	return p
}

func toMuxerTabResponse(tb muxer.Tab, home string, chat bool) MuxerTabResponse {
	var fg *muxer.ForegroundProcess
	if tb.Foreground != nil {
		cp := *tb.Foreground
		if len(tb.Foreground.Argv) > 0 {
			cp.Argv = append([]string(nil), tb.Foreground.Argv...)
		}
		cp.Cwd = expandHomeTilde(cp.Cwd, home)
		fg = &cp
	}
	return MuxerTabResponse{
		ID:             tb.ID,
		Title:          tb.Title,
		App:            tb.App,
		Workspace:      tb.Workspace,
		WorkspaceLabel: tb.WorkspaceLabel,
		Cwd:            expandHomeTilde(tb.Cwd, home),
		CwdLabel:       tb.CwdLabel,
		Active:         tb.Active,
		Status:         tb.Status,
		Chat:           chat,
		Cols:           tb.Cols,
		Rows:           tb.Rows,
		Foreground:     fg,
	}
}

func muxerHasTab(tabs []muxer.Tab, id string) bool {
	for _, tb := range tabs {
		if tb.ID == id {
			return true
		}
	}
	return false
}

func writeControlJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeControlJSONError(w http.ResponseWriter, code int, msg string) {
	writeControlJSON(w, code, map[string]string{"error": msg})
}

func writeControlMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeControlJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func requireControlUnixSocket(w http.ResponseWriter, r *http.Request, scope string) bool {
	if !IsUnixSocketRequest(r.Context()) {
		writeControlJSONError(w, http.StatusForbidden, "forbidden: "+scope+" is only allowed over daemon.sock")
		return false
	}
	return true
}

func requireControlUnixMethod(w http.ResponseWriter, r *http.Request, method, scope string) bool {
	if r.Method != method {
		writeControlMethodNotAllowed(w, method)
		return false
	}
	return requireControlUnixSocket(w, r, scope)
}

func (h *controlHandler) handleMuxerTabs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !requireControlUnixSocket(w, r, "muxer API") {
			return
		}
		h.handleMuxerTabsGet(w, r)
	case http.MethodPost:
		if !requireControlUnixSocket(w, r, "muxer API") {
			return
		}
		h.handleMuxerTabsCreate(w, r)
	default:
		writeControlMethodNotAllowed(w, "GET, POST")
	}
}

func (h *controlHandler) handleMuxerTabsGet(w http.ResponseWriter, r *http.Request) {
	home, _ := os.UserHomeDir()
	q := muxer.Query{Shell: h.shell(), NeedCwd: true}
	p := h.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeControlJSON(w, http.StatusOK, MuxerTabsResponse{
			Muxer: "",
			Home:  home,
			Tabs:  []MuxerTabResponse{},
		})
		return
	}

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	qCtx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()

	sampledSeq := h.pendingChatGeneration()
	tabs, _, err := muxer.Tabs(qCtx, p.Muxer, q)
	if err != nil {
		writeControlJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	chatPort := 0
	if len(tabs) > 0 {
		if port := discoverChatPort(qCtx); port > 0 {
			chatPort = port
		}
	}

	chatFlags := h.resolveTabChatFlags(tabs, chatPort, sampledSeq)
	out := make([]MuxerTabResponse, 0, len(tabs))
	for i, tb := range tabs {
		out = append(out, toMuxerTabResponse(tb, home, chatFlags[i]))
	}

	h.overlayLiveTabSizes(out)

	writeControlJSON(w, http.StatusOK, MuxerTabsResponse{
		Muxer:     p.Name(),
		Home:      home,
		Tabs:      out,
		Harnesses: muxer.AvailableHarnesses(),
		ChatPort:  chatPort,
	})
}

// overlayLiveTabSizes overlays O(1) in-memory dimensions from live attached
// PTY sessions (ProtoSizer.CurrentSize for rex/hc, ptySize for herdr/pipe-a-TUI)
// onto matching tabs without spawning any subprocesses or RPCs.
func (h *controlHandler) overlayLiveTabSizes(tabs []MuxerTabResponse) {
	if len(tabs) == 0 || h.cfg.LiveState == nil {
		return
	}
	sessions := h.cfg.LiveState.snapshotPTYSessions()
	if len(sessions) == 0 {
		return
	}
	for _, sess := range sessions {
		sess.ptmxMu.RLock()
		sess.mu.Lock()
		unit := sess.selectedUnit
		ps := sess.proto
		ptmx := sess.ptmx
		sess.mu.Unlock()
		var cols, rows int
		if sizer, ok := ps.(muxer.ProtoSizer); ok {
			c, r := sizer.CurrentSize()
			cols, rows = int(c), int(r)
		} else if ptmx != nil {
			if c, r, ok := ptySize(ptmx); ok {
				cols, rows = c, r
			}
		}
		sess.ptmxMu.RUnlock()

		if cols <= 0 || rows <= 0 {
			continue
		}
		if unit != "" {
			for i := range tabs {
				if tabs[i].ID == unit {
					tabs[i].Cols = cols
					tabs[i].Rows = rows
					break
				}
			}
			continue
		}
		for i := range tabs {
			if tabs[i].Active && (tabs[i].Cols == 0 || tabs[i].Rows == 0) {
				tabs[i].Cols = cols
				tabs[i].Rows = rows
				break
			}
		}
	}
}

func (h *controlHandler) handleMuxerTabsCreate(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, MuxerInputMaxBodyBytes+1))
	if err != nil {
		writeControlJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(raw) > MuxerInputMaxBodyBytes {
		writeControlJSONError(w, http.StatusBadRequest, "request body exceeds 64 KiB limit")
		return
	}
	var req MuxerCreateTabRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		if err := dec.Decode(&req); err != nil {
			writeControlJSONError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			writeControlJSONError(w, http.StatusBadRequest, "unexpected trailing JSON data")
			return
		}
	}

	q := muxer.Query{Shell: h.shell(), NeedCwd: false}
	p := h.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeControlJSONError(w, http.StatusNotFound, "no active muxer")
		return
	}

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	createCtx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()

	id, err := muxer.DoTabActionOn(createCtx, p.Muxer, q, muxer.TabRequest{
		Action:    "new",
		Cwd:       req.Cwd,
		Workspace: req.Workspace,
		Harness:   req.Harness,
		Prompt:    req.Prompt,
	})
	if err != nil {
		if errors.Is(err, muxer.ErrInvalidTabRequest) {
			writeControlJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeControlJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	h.recordPendingChatHarness(id, req.Harness)
	writeControlJSON(w, http.StatusOK, MuxerCreateTabResponse{ID: id})
}

func (h *controlHandler) handleMuxerTab(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodDelete, "muxer API") {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeControlJSONError(w, http.StatusBadRequest, "tab id is required")
		return
	}

	q := muxer.Query{Shell: h.shell(), NeedCwd: false}
	p := h.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeControlJSONError(w, http.StatusNotFound, "no active muxer")
		return
	}

	type guardedSession struct {
		sess           *session
		attachRetarget muxer.AttachRetargeter
		hasAttach      bool
	}
	var guarded []guardedSession
	if h.cfg.LiveState != nil {
		for _, sess := range h.cfg.LiveState.snapshotPTYSessions() {
			sess.mu.Lock()
			match := sess.selectedUnit == id || sess.attachRetarget != nil
			var ar muxer.AttachRetargeter
			var hasAttach bool
			if match {
				sess.beginCloseLocked()
				ar = sess.attachRetarget
				hasAttach = sess.attachSwitch != nil
			}
			sess.mu.Unlock()
			if match {
				guarded = append(guarded, guardedSession{
					sess:           sess,
					attachRetarget: ar,
					hasAttach:      hasAttach,
				})
			}
		}
	}

	released := false
	releaseAll := func() {
		if released {
			return
		}
		released = true
		for _, g := range guarded {
			g.sess.mu.Lock()
			g.sess.endCloseLocked()
			g.sess.mu.Unlock()
		}
	}
	defer releaseAll()

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	closeCtx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()

	// Leave q.Unit empty so proto muxers (hc, rex) compute and return the
	// surviving neighbour ID while non-proto muxers return "".
	fallbackID, err := muxer.DoTabActionOn(closeCtx, p.Muxer, q, muxer.TabRequest{
		Action: "close",
		ID:     id,
	})
	if err != nil {
		switch {
		case errors.Is(err, muxer.ErrInvalidTabRequest):
			writeControlJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, muxer.ErrTabNotFound):
			h.clearPendingChatHarness(id)
			writeControlJSONError(w, http.StatusNotFound, err.Error())
		default:
			writeControlJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	h.clearPendingChatHarness(id)

	// Resolve any AttachRetargeter commands (e.g. tuios) outside s.mu.
	attachCmds := make([]string, len(guarded))
	for i, g := range guarded {
		if g.attachRetarget != nil && g.hasAttach {
			attachCmds[i] = g.attachRetarget.RetargetCmd(closeCtx, g.sess.muxQuery(false))
		}
	}

	if fallbackID == "" {
		// Queue any non-empty attachSwitch (e.g. tuios with surviving window)
		// and clear matching selectedUnit, but keep endCloseLocked() held until
		// HTTP 200 has been written and flushed so a last-tab PTY exit /
		// sshClient.Close() cannot kill the in-flight HTTP response.
		var terminateChildren []func()
		for i, g := range guarded {
			g.sess.mu.Lock()
			if g.sess.selectedUnit == id {
				g.sess.selectedUnit = ""
			}
			if attachCmd := attachCmds[i]; attachCmd != "" && g.sess.attachSwitch != nil {
				if len(g.sess.attachSwitch) > 0 || attachCmd != g.sess.attachCmd {
					select {
					case <-g.sess.attachSwitch:
					default:
					}
					g.sess.attachSwitch <- attachCmd
					if fn := g.sess.prepareChildTerminateLocked(); fn != nil {
						terminateChildren = append(terminateChildren, fn)
					}
				}
			}
			g.sess.mu.Unlock()
		}

		writeControlJSON(w, http.StatusOK, MuxerDeleteTabResponse{
			OK:         true,
			FallbackID: "",
		})
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}

		releaseAll()
		for _, fn := range terminateChildren {
			fn()
		}
		return
	}

	var retargetStreams []muxer.ProtoStream
	var terminateChildren []func()
	for i, g := range guarded {
		g.sess.mu.Lock()
		if g.sess.selectedUnit == id {
			g.sess.selectedUnit = fallbackID
			if g.sess.protoSwitch != nil {
				select {
				case <-g.sess.protoSwitch:
				default:
				}
				g.sess.protoSwitch <- fallbackID
				if g.sess.proto != nil {
					retargetStreams = append(retargetStreams, g.sess.proto)
					g.sess.proto = nil
					g.sess.protoReady = false
				}
			}
		}
		if attachCmd := attachCmds[i]; attachCmd != "" && g.sess.attachSwitch != nil {
			if len(g.sess.attachSwitch) > 0 || attachCmd != g.sess.attachCmd {
				select {
				case <-g.sess.attachSwitch:
				default:
				}
				g.sess.attachSwitch <- attachCmd
				if fn := g.sess.prepareChildTerminateLocked(); fn != nil {
					terminateChildren = append(terminateChildren, fn)
				}
			}
		}
		g.sess.endCloseLocked()
		g.sess.mu.Unlock()
	}
	released = true

	for _, ps := range retargetStreams {
		_ = ps.Close()
	}
	for _, fn := range terminateChildren {
		fn()
	}

	writeControlJSON(w, http.StatusOK, MuxerDeleteTabResponse{
		OK:         true,
		FallbackID: fallbackID,
	})
}

func (h *controlHandler) handleMuxerTabScreen(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodGet, "muxer API") {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeControlJSONError(w, http.StatusBadRequest, "tab id is required")
		return
	}

	ansiParam := strings.TrimSpace(r.URL.Query().Get("ansi"))
	wantANSI := ansiParam == "1" || strings.EqualFold(ansiParam, "true")

	q := muxer.Query{Shell: h.shell(), NeedCwd: false}
	p := h.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeControlJSONError(w, http.StatusNotFound, "no active muxer")
		return
	}
	_, hasPlain := p.Muxer.(muxer.ScreenCapturer)
	_, hasANSI := p.Muxer.(muxer.ANSIScreenCapturer)
	if !hasPlain && !hasANSI {
		writeControlJSONError(w, http.StatusNotImplemented, fmt.Sprintf("screen capture not supported by muxer %q", p.Name()))
		return
	}

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	qCtx, cancel := context.WithTimeout(r.Context(), budget)
	tabs, _, err := muxer.Tabs(qCtx, p.Muxer, q)
	cancel()
	if err != nil {
		writeControlJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !muxerHasTab(tabs, id) {
		writeControlJSONError(w, http.StatusNotFound, fmt.Sprintf("tab %q not found", id))
		return
	}

	capCtx, capCancel := context.WithTimeout(r.Context(), budget)
	defer capCancel()

	screen, isANSI, err := muxer.CaptureScreenWithOptions(capCtx, p.Muxer, q, id, muxer.CaptureScreenOpts{ANSI: wantANSI})
	if err != nil {
		switch {
		case errors.Is(err, muxer.ErrUnsupportedCapture):
			writeControlJSONError(w, http.StatusNotImplemented, err.Error())
		case errors.Is(err, muxer.ErrTabNotFound):
			writeControlJSONError(w, http.StatusNotFound, err.Error())
		default:
			writeControlJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeControlJSON(w, http.StatusOK, MuxerScreenResponse{
		ID:     id,
		ANSI:   isANSI,
		Screen: screen,
	})
}

func (h *controlHandler) handleMuxerTabInput(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodPost, "muxer API") {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeControlJSONError(w, http.StatusBadRequest, "tab id is required")
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, MuxerInputMaxBodyBytes+1))
	if err != nil {
		writeControlJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(raw) > MuxerInputMaxBodyBytes {
		writeControlJSONError(w, http.StatusBadRequest, "request body exceeds 64 KiB limit")
		return
	}
	var req muxer.InputRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&req); err != nil {
		writeControlJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeControlJSONError(w, http.StatusBadRequest, "unexpected trailing JSON data")
		return
	}
	if err := muxer.ValidateInputRequest(req); err != nil {
		writeControlJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	q := muxer.Query{Shell: h.shell(), NeedCwd: false}
	p := h.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeControlJSONError(w, http.StatusNotFound, "no active muxer")
		return
	}
	sender, ok := p.Muxer.(muxer.InputSender)
	if !ok {
		writeControlJSONError(w, http.StatusNotImplemented, fmt.Sprintf("input sending not supported by muxer %q", p.Name()))
		return
	}

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	qCtx, cancel := context.WithTimeout(r.Context(), budget)
	tabs, _, err := muxer.Tabs(qCtx, p.Muxer, q)
	cancel()
	if err != nil {
		writeControlJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !muxerHasTab(tabs, id) {
		writeControlJSONError(w, http.StatusNotFound, fmt.Sprintf("tab %q not found", id))
		return
	}

	sendBudget := max(budget, muxerInputMinTimeout)
	sendCtx, sendCancel := context.WithTimeout(r.Context(), sendBudget)
	defer sendCancel()

	if err := sender.SendInput(sendCtx, q, id, req); err != nil {
		switch {
		case errors.Is(err, muxer.ErrEmptyInput), errors.Is(err, muxer.ErrInvalidKey):
			writeControlJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, muxer.ErrTabNotFound):
			writeControlJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, muxer.ErrUnsupportedInput):
			writeControlJSONError(w, http.StatusNotImplemented, err.Error())
		default:
			writeControlJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeControlJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
