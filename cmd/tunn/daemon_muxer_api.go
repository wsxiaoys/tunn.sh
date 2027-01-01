package main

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
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/muxer"
	"tunn.sh/internal/prefs"
)

const (
	muxerInputMaxBodyBytes = 64 * 1024
	muxerInputMinTimeout   = 15 * time.Second
)

type muxerTabResp struct {
	ID             string                   `json:"id"`
	Title          string                   `json:"title"`
	App            string                   `json:"app,omitempty"`
	Workspace      string                   `json:"workspace,omitempty"`
	WorkspaceLabel string                   `json:"workspace_label,omitempty"`
	Cwd            string                   `json:"cwd,omitempty"`
	CwdLabel       string                   `json:"cwd_label,omitempty"`
	Active         bool                     `json:"active"`
	Status         *muxer.AgentStatus       `json:"status,omitempty"`
	Foreground     *muxer.ForegroundProcess `json:"foreground,omitempty"`
}

type muxerTabsResp struct {
	Muxer string         `json:"muxer"`
	Tabs  []muxerTabResp `json:"tabs"`
}

type muxerScreenResp struct {
	ID     string `json:"id"`
	ANSI   bool   `json:"ansi"`
	Screen string `json:"screen"`
}

func (d *daemonSupervisor) effectiveNodeShell() string {
	p, _ := prefs.Load(env.DataDir())
	shell := p.Node.Shell
	if d.cfg.Mode != daemonModeUnified {
		if d.cfg.ShellSet || (shell == "" && d.cfg.ShellOverride != "") {
			shell = d.cfg.ShellOverride
		}
	}
	return strings.TrimSpace(shell)
}

func (d *daemonSupervisor) resolveMuxerProvider(ctx context.Context, q muxer.Query) *muxer.Provider {
	if d.deps.MuxerProvider != nil {
		return d.deps.MuxerProvider(ctx, q)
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

func toMuxerTabResp(tb muxer.Tab, home string) muxerTabResp {
	var fg *muxer.ForegroundProcess
	if tb.Foreground != nil {
		cp := *tb.Foreground
		if len(tb.Foreground.Argv) > 0 {
			cp.Argv = append([]string(nil), tb.Foreground.Argv...)
		}
		cp.Cwd = expandHomeTilde(cp.Cwd, home)
		fg = &cp
	}
	return muxerTabResp{
		ID:             tb.ID,
		Title:          tb.Title,
		App:            tb.App,
		Workspace:      tb.Workspace,
		WorkspaceLabel: tb.WorkspaceLabel,
		Cwd:            expandHomeTilde(tb.Cwd, home),
		CwdLabel:       tb.CwdLabel,
		Active:         tb.Active,
		Status:         tb.Status,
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

func (d *daemonSupervisor) handleMuxerTabs(w http.ResponseWriter, r *http.Request) {
	if !requireUnixMethod(w, r, http.MethodGet, "muxer API") {
		return
	}
	q := muxer.Query{Shell: d.effectiveNodeShell(), NeedCwd: true}
	p := d.resolveMuxerProvider(r.Context(), q)
	if p == nil || p.Muxer == nil {
		writeJSON(w, http.StatusOK, muxerTabsResp{
			Muxer: "",
			Tabs:  []muxerTabResp{},
		})
		return
	}

	budget := p.EffectiveSampleBudget(muxer.DefaultSampleBudget)
	qCtx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()

	tabs, _, err := muxer.Tabs(qCtx, p.Muxer, q)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	home, _ := os.UserHomeDir()
	out := make([]muxerTabResp, 0, len(tabs))
	for _, tb := range tabs {
		out = append(out, toMuxerTabResp(tb, home))
	}
	writeJSON(w, http.StatusOK, muxerTabsResp{
		Muxer: p.Name(),
		Tabs:  out,
	})
}

func (d *daemonSupervisor) handleMuxerTabScreen(w http.ResponseWriter, r *http.Request) {
	if !requireUnixMethod(w, r, http.MethodGet, "muxer API") {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "tab id is required")
		return
	}

	ansiParam := strings.TrimSpace(r.URL.Query().Get("ansi"))
	wantANSI := ansiParam == "1" || strings.EqualFold(ansiParam, "true")

	q := muxer.Query{Shell: d.effectiveNodeShell(), NeedCwd: false}
	p := d.resolveMuxerProvider(r.Context(), q)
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
	writeJSON(w, http.StatusOK, muxerScreenResp{
		ID:     id,
		ANSI:   isANSI,
		Screen: screen,
	})
}

func (d *daemonSupervisor) handleMuxerTabInput(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "muxer API") {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "tab id is required")
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, muxerInputMaxBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(raw) > muxerInputMaxBodyBytes {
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

	q := muxer.Query{Shell: d.effectiveNodeShell(), NeedCwd: false}
	p := d.resolveMuxerProvider(r.Context(), q)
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
