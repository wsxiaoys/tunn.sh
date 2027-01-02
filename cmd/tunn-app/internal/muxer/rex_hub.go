package muxer

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	rexTerminalCreator = "com.superlogical.terminal"
	rexTerminalFlavor  = "com.superlogical.terminal.shell"
)

var rexHubs = newHubRegistry(func(h *rexHub) { h.close() })

// rexHubFor returns the shared persistent /api/control hub for sockPath,
// creating it lazily on first use.
func rexHubFor(sockPath string) *rexHub {
	return rexHubs.forKey(sockPath, newRexHub)
}

// closeRexHub closes and removes the cached hub for sockPath (used in tests).
func closeRexHub(sockPath string) {
	rexHubs.closeKey(sockPath)
}

// resetRexHubs closes and clears every cached rexHub.
func resetRexHubs() {
	rexHubs.reset()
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
	hubConnSlot[rexHubConn]

	sessions        []string
	sessionMap      map[string]*rexHubSession
	blocks          map[string]*rexHubBlock
	lastUnit        string
	lastClosedBlock string
	lastClosedSess  string
}

type rexHubConn struct {
	hub  *rexHub
	ctrl *rexControl
	hubEventLoop[rexControlEvent]
}

func newRexHub(sockPath string) *rexHub {
	return &rexHub{
		sockPath:   sockPath,
		sessionMap: map[string]*rexHubSession{},
		blocks:     map[string]*rexHubBlock{},
	}
}

func (h *rexHub) close() {
	h.closeConn(func(hc *rexHubConn) {
		_ = hc.ctrl.Close()
		<-hc.done
	})
}

func (hc *rexHubConn) enqueueEvent(ev rexControlEvent) {
	hc.enqueue(ev)
}

func (hc *rexHubConn) refreshAll() {
	rctx, cancel := context.WithTimeout(hc.ctrl.context(), rexSampleBudget)
	defer cancel()
	_ = hc.hub.fullRefresh(rctx, hc.ctrl)
}

func (hc *rexHubConn) refreshSession(sessionID, label string) {
	rctx, cancel := context.WithTimeout(hc.ctrl.context(), rexSampleBudget)
	defer cancel()
	_ = hc.hub.refreshSession(rctx, hc.ctrl, sessionID, label)
}

func (hc *rexHubConn) run() {
	hc.hubEventLoop.run(
		hc.ctrl.Done(),
		nil,
		nil,
		hc.handleEvent,
		hc.refreshAll,
		func() {
			hc.hub.clear(hc)
		},
	)
}

func (h *rexHub) ensureConnected(ctx context.Context) (*rexHubConn, error) {
	return h.ensure(
		func(hc *rexHubConn) <-chan struct{} { return hc.ctrl.Done() },
		func() (*rexHubConn, error) {
			hc := &rexHubConn{
				hub:          h,
				hubEventLoop: newHubEventLoop[rexControlEvent](),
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
			return hc, nil
		},
		func(hc *rexHubConn) { go hc.run() },
	)
}
