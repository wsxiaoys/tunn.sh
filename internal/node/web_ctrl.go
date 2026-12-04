package node

import (
	"context"
	"errors"
)

// webCtrl adapts a webSession's active terminal to ctrlProvider so the web
// FrameCtrl stream runs the same serveCtrl protocol as SSH's tunn.ctrl:0.
type webCtrl struct {
	w *webSession
}

func (c *webCtrl) state() TermState {
	c.w.termMu.RLock()
	defer c.w.termMu.RUnlock()
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	t, ok := c.w.currentTerm()
	if !ok {
		return termState(ctx, term{})
	}
	return termState(ctx, t)
}

func (c *webCtrl) tabAction(action, id, workspace, harness string) error {
	c.w.termMu.RLock()
	defer c.w.termMu.RUnlock()
	t, ok := c.w.currentTerm()
	if !ok {
		return errors.New("no active terminal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	if next := herdrPick(ctx, t.shell, action, id, t.unit); next != t.unit {
		c.w.setHerdrUnit(next)
		t.unit = next
	}
	return muxerTabAction(ctx, t, action, id, workspace, harness)
}

func (c *webCtrl) conversation(ctx context.Context, req convReq) any {
	c.w.termMu.RLock()
	defer c.w.termMu.RUnlock()
	t, ok := c.w.currentTerm()
	if !ok {
		if req.Action == "send" {
			return convSend{Error: "no active terminal"}
		}
		return convFetch{}
	}
	if req.Action == "send" {
		return sendPrompt(ctx, t, req)
	}
	return fetchConversation(ctx, t, req)
}
