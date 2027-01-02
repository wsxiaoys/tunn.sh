package workspace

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

	"tunn.sh/cmd/tunn-app/internal/muxer"
)

const (
	// MuxerInputMaxBodyBytes bounds request bodies on POST /v1/muxer/tabs and
	// POST /v1/muxer/tabs/{id}/input.
	MuxerInputMaxBodyBytes = 64 * 1024
	muxerInputMinTimeout   = 15 * time.Second
	pendingChatHarnessTTL  = 15 * time.Second
)

// MuxerTabResponse is one tab entry returned by GET /v1/muxer/tabs.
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

// Config configures a workspace Server.
type Config struct {
	Shell         func() string
	MuxerProvider func(ctx context.Context, q muxer.Query) *muxer.Provider
	Now           func() time.Time
}

type pendingChatHarnessEntry struct {
	seq       uint64
	expiresAt time.Time
}

// Server serves tunn-app's workspace HTTP routes (/v1/muxer/*, /v1/git/*,
// /v1/stats) and interactive muxer /_shell sessions, sharing in-process live
// session state for O(1) live cols/rows overlay and DELETE close-guard.
type Server struct {
	cfg Config

	pendingChatMu        sync.Mutex
	pendingChatSeq       uint64
	pendingChatHarnesses map[string]pendingChatHarnessEntry

	sessionsMu sync.RWMutex
	sessions   map[*shellSession]struct{}
}

// NewServer creates a workspace Server.
func NewServer(cfg Config) *Server {
	return &Server{
		cfg:      cfg,
		sessions: make(map[*shellSession]struct{}),
	}
}

// Handler returns the http.Handler serving /v1/muxer/*, /v1/git/*, and /v1/stats.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/muxer/tabs", s.handleMuxerTabs)
	mux.HandleFunc("/v1/muxer/tabs/{id}", s.handleMuxerTab)
	mux.HandleFunc("/v1/muxer/tabs/{id}/screen", s.handleMuxerTabScreen)
	mux.HandleFunc("/v1/muxer/tabs/{id}/input", s.handleMuxerTabInput)
	mux.HandleFunc("/v1/git/status", s.handleGitStatus)
	mux.HandleFunc("/v1/git/diff", s.handleGitDiff)
	mux.HandleFunc("/v1/git/docs", s.handleGitDocs)
	mux.HandleFunc("/v1/stats", s.handleStats)
	return mux
}

func (s *Server) registerSession(sess *shellSession) {
	s.sessionsMu.Lock()
	if s.sessions == nil {
		s.sessions = make(map[*shellSession]struct{})
	}
	s.sessions[sess] = struct{}{}
	s.sessionsMu.Unlock()
}

func (s *Server) unregisterSession(sess *shellSession) {
	s.sessionsMu.Lock()
	delete(s.sessions, sess)
	s.sessionsMu.Unlock()
}

func (s *Server) snapshotSessions() []*shellSession {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	if len(s.sessions) == 0 {
		return nil
	}
	out := make([]*shellSession, 0, len(s.sessions))
	for sess := range s.sessions {
		out = append(out, sess)
	}
	return out
}

func (s *Server) nowTime() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now()
	}
	return time.Now()
}

func (s *Server) shell() string {
	if s.cfg.Shell != nil {
		return strings.TrimSpace(s.cfg.Shell())
	}
	return EffectiveShell(DefaultConfigPath())
}

func (s *Server) resolveMuxerProvider(ctx context.Context, q muxer.Query) *muxer.Provider {
	if s.cfg.MuxerProvider != nil {
		return s.cfg.MuxerProvider(ctx, q)
	}
	return muxer.ActiveProvider(ctx, q)
}

func (s *Server) pendingChatGeneration() uint64 {
	s.pendingChatMu.Lock()
	seq := s.pendingChatSeq
	s.pendingChatMu.Unlock()
	return seq
}

func (s *Server) recordPendingChatHarness(id, harness string) {
	id = strings.TrimSpace(id)
	if id == "" || !matchesChatAgentToken(harness) {
		return
	}
	now := s.nowTime()
	s.pendingChatMu.Lock()
	for k, entry := range s.pendingChatHarnesses {
		if !now.Before(entry.expiresAt) {
			delete(s.pendingChatHarnesses, k)
		}
	}
	if s.pendingChatHarnesses == nil {
		s.pendingChatHarnesses = make(map[string]pendingChatHarnessEntry)
	}
	s.pendingChatSeq++
	s.pendingChatHarnesses[id] = pendingChatHarnessEntry{
		seq:       s.pendingChatSeq,
		expiresAt: now.Add(pendingChatHarnessTTL),
	}
	s.pendingChatMu.Unlock()
}

func (s *Server) clearPendingChatHarness(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.pendingChatMu.Lock()
	delete(s.pendingChatHarnesses, id)
	s.pendingChatMu.Unlock()
}

// resolveTabChatFlags computes tab.chat unconditionally via tabSupportsChat
// (plus the short pendingChatHarnesses window for newly launched harness tabs).
// Flutter gates Chat UI on chatPort > 0 && tab.chat using extensions.chat.meta.port.
func (s *Server) resolveTabChatFlags(tabs []muxer.Tab, sampledSeq uint64) []bool {
	flags := make([]bool, len(tabs))
	for i, tb := range tabs {
		flags[i] = tabSupportsChat(tb)
	}

	now := s.nowTime()
	s.pendingChatMu.Lock()
	if len(s.pendingChatHarnesses) > 0 {
		present := make(map[string]struct{}, len(tabs))
		for _, tb := range tabs {
			present[tb.ID] = struct{}{}
		}
		for id, entry := range s.pendingChatHarnesses {
			if !now.Before(entry.expiresAt) {
				delete(s.pendingChatHarnesses, id)
				continue
			}
			if entry.seq <= sampledSeq {
				if _, ok := present[id]; !ok {
					delete(s.pendingChatHarnesses, id)
				}
			}
		}
		for i, tb := range tabs {
			if flags[i] {
				delete(s.pendingChatHarnesses, tb.ID)
				continue
			}
			if entry, ok := s.pendingChatHarnesses[tb.ID]; ok && now.Before(entry.expiresAt) {
				flags[i] = true
			}
		}
	}
	s.pendingChatMu.Unlock()
	return flags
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

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method != method {
		writeMethodNotAllowed(w, method)
		return false
	}
	return true
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, SampleStats())
}

func (s *Server) handleMuxerTabs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleMuxerTabsGet(w, r)
	case http.MethodPost:
		s.handleMuxerTabsCreate(w, r)
	default:
		writeMethodNotAllowed(w, "GET, POST")
	}
}

func (s *Server) handleMuxerTabsGet(w http.ResponseWriter, r *http.Request) {
	home, _ := os.UserHomeDir()
	q := muxer.Query{Shell: s.shell(), NeedCwd: true}
	p := s.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeJSON(w, http.StatusOK, MuxerTabsResponse{
			Muxer: "",
			Home:  home,
			Tabs:  []MuxerTabResponse{},
		})
		return
	}

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	qCtx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()

	sampledSeq := s.pendingChatGeneration()
	tabs, _, err := muxer.Tabs(qCtx, p.Muxer, q)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	chatFlags := s.resolveTabChatFlags(tabs, sampledSeq)
	out := make([]MuxerTabResponse, 0, len(tabs))
	for i, tb := range tabs {
		out = append(out, toMuxerTabResponse(tb, home, chatFlags[i]))
	}

	s.overlayLiveTabSizes(out)

	writeJSON(w, http.StatusOK, MuxerTabsResponse{
		Muxer:     p.Name(),
		Home:      home,
		Tabs:      out,
		Harnesses: muxer.AvailableHarnesses(),
	})
}

// overlayLiveTabSizes overlays O(1) in-memory dimensions from live attached
// /_shell sessions (ProtoSizer.CurrentSize for rex/hc, ptySize for Unix PTY)
// onto matching tabs without spawning any subprocesses or RPCs.
func (s *Server) overlayLiveTabSizes(tabs []MuxerTabResponse) {
	if len(tabs) == 0 {
		return
	}
	sessions := s.snapshotSessions()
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

func (s *Server) handleMuxerTabsCreate(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, MuxerInputMaxBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(raw) > MuxerInputMaxBodyBytes {
		writeJSONError(w, http.StatusBadRequest, "request body exceeds 64 KiB limit")
		return
	}
	var req MuxerCreateTabRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		if err := dec.Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON request body")
			return
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "unexpected trailing JSON data")
			return
		}
	}

	q := muxer.Query{Shell: s.shell(), NeedCwd: false}
	p := s.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeJSONError(w, http.StatusNotFound, "no active muxer")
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
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.recordPendingChatHarness(id, req.Harness)
	writeJSON(w, http.StatusOK, MuxerCreateTabResponse{ID: id})
}

func (s *Server) handleMuxerTab(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodDelete) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "tab id is required")
		return
	}

	q := muxer.Query{Shell: s.shell(), NeedCwd: false}
	p := s.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeJSONError(w, http.StatusNotFound, "no active muxer")
		return
	}

	type guardedSession struct {
		sess           *shellSession
		attachRetarget muxer.AttachRetargeter
		hasAttach      bool
	}
	var guarded []guardedSession
	for _, sess := range s.snapshotSessions() {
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
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, muxer.ErrTabNotFound):
			s.clearPendingChatHarness(id)
			writeJSONError(w, http.StatusNotFound, err.Error())
		default:
			writeJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	s.clearPendingChatHarness(id)

	// Resolve any AttachRetargeter commands (e.g. tuios) outside sess.mu.
	attachCmds := make([]string, len(guarded))
	for i, g := range guarded {
		if g.attachRetarget != nil && g.hasAttach {
			attachCmds[i] = g.attachRetarget.RetargetCmd(closeCtx, g.sess.muxQuery(false))
		}
	}

	if fallbackID == "" {
		// Queue any non-empty attachSwitch (e.g. tuios with surviving window)
		// and clear matching selectedUnit, keeping endCloseLocked() held until
		// HTTP 200 has been written and flushed so a last-tab PTY exit cannot
		// race ahead of the HTTP response.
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

		writeJSON(w, http.StatusOK, MuxerDeleteTabResponse{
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

	writeJSON(w, http.StatusOK, MuxerDeleteTabResponse{
		OK:         true,
		FallbackID: fallbackID,
	})
}

func (s *Server) handleMuxerTabScreen(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "tab id is required")
		return
	}

	ansiParam := strings.TrimSpace(r.URL.Query().Get("ansi"))
	wantANSI := ansiParam == "1" || strings.EqualFold(ansiParam, "true")

	q := muxer.Query{Shell: s.shell(), NeedCwd: false}
	p := s.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeJSONError(w, http.StatusNotFound, "no active muxer")
		return
	}
	_, hasPlain := p.Muxer.(muxer.ScreenCapturer)
	_, hasANSI := p.Muxer.(muxer.ANSIScreenCapturer)
	if !hasPlain && !hasANSI {
		writeJSONError(w, http.StatusNotImplemented, fmt.Sprintf("screen capture not supported by muxer %q", p.Name()))
		return
	}

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	qCtx, cancel := context.WithTimeout(r.Context(), budget)
	tabs, _, err := muxer.Tabs(qCtx, p.Muxer, q)
	cancel()
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !muxerHasTab(tabs, id) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("tab %q not found", id))
		return
	}

	capCtx, capCancel := context.WithTimeout(r.Context(), budget)
	defer capCancel()

	screen, isANSI, err := muxer.CaptureScreenWithOptions(capCtx, p.Muxer, q, id, muxer.CaptureScreenOpts{ANSI: wantANSI})
	if err != nil {
		switch {
		case errors.Is(err, muxer.ErrUnsupportedCapture):
			writeJSONError(w, http.StatusNotImplemented, err.Error())
		case errors.Is(err, muxer.ErrTabNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		default:
			writeJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, MuxerScreenResponse{
		ID:     id,
		ANSI:   isANSI,
		Screen: screen,
	})
}

func (s *Server) handleMuxerTabInput(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "tab id is required")
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, MuxerInputMaxBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(raw) > MuxerInputMaxBodyBytes {
		writeJSONError(w, http.StatusBadRequest, "request body exceeds 64 KiB limit")
		return
	}
	var req muxer.InputRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "unexpected trailing JSON data")
		return
	}
	if err := muxer.ValidateInputRequest(req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	q := muxer.Query{Shell: s.shell(), NeedCwd: false}
	p := s.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeJSONError(w, http.StatusNotFound, "no active muxer")
		return
	}
	sender, ok := p.Muxer.(muxer.InputSender)
	if !ok {
		writeJSONError(w, http.StatusNotImplemented, fmt.Sprintf("input sending not supported by muxer %q", p.Name()))
		return
	}

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	qCtx, cancel := context.WithTimeout(r.Context(), budget)
	tabs, _, err := muxer.Tabs(qCtx, p.Muxer, q)
	cancel()
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !muxerHasTab(tabs, id) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("tab %q not found", id))
		return
	}

	sendBudget := max(budget, muxerInputMinTimeout)
	sendCtx, sendCancel := context.WithTimeout(r.Context(), sendBudget)
	defer sendCancel()

	if err := sender.SendInput(sendCtx, q, id, req); err != nil {
		switch {
		case errors.Is(err, muxer.ErrEmptyInput), errors.Is(err, muxer.ErrInvalidKey):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, muxer.ErrTabNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, muxer.ErrUnsupportedInput):
			writeJSONError(w, http.StatusNotImplemented, err.Error())
		default:
			writeJSONError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
