package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

// connState is one inner SSH connection's shared state. It names the
// connection's active interactive shell so a control channel opened on the
// same connection can report that shell's state and drive its muxer's tabs.
// At most one login is tracked: a second shell replaces the first.
type connState struct {
	mu    sync.Mutex
	shell *session
}

func (c *connState) setShell(s *session) {
	c.mu.Lock()
	c.shell = s
	c.mu.Unlock()
}

// clearShell forgets s only if it is still the registered shell, so a later
// login is not dropped when an earlier one finishes.
func (c *connState) clearShell(s *session) {
	c.mu.Lock()
	if c.shell == s {
		c.shell = nil
	}
	c.mu.Unlock()
}

// state is the active shell's TermState, or a bare status sample when no
// shell is running.
func (c *connState) state() TermState {
	c.mu.Lock()
	s := c.shell
	c.mu.Unlock()
	if s == nil {
		ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
		defer cancel()
		return termState(ctx, term{})
	}
	return s.state()
}

// tabAction drives a tab action on the active shell's muxer; it fails when
// there is no shell to act on.
func (c *connState) tabAction(action, id, workspace, harness string) error {
	c.mu.Lock()
	s := c.shell
	c.mu.Unlock()
	if s == nil {
		return errors.New("no active shell")
	}
	return s.tabAction(action, id, workspace, harness)
}

// conversation answers one conversation request against the active shell.
// With no shell there is nothing to read or write, so a fetch reports the
// conversation unavailable and a send is refused.
func (c *connState) conversation(ctx context.Context, req convReq) any {
	c.mu.Lock()
	s := c.shell
	c.mu.Unlock()
	if s == nil {
		if req.Action == "send" {
			return convSend{Error: "no active shell"}
		}
		return convFetch{}
	}
	return s.conversation(ctx, req)
}

// ctrlProvider is the terminal backing a JSON-lines control stream: either an
// SSH connection's connState or a web session's webCtrl.
type ctrlProvider interface {
	state() TermState
	tabAction(action, id, workspace, harness string) error
	conversation(ctx context.Context, req convReq) any
}

// ctrlMaxLine bounds one control request line (64 KiB).
const ctrlMaxLine = 64 * 1024

// serveCtrl runs the JSON-lines control protocol on an accepted stream: one
// request object per line, one response object per line, until the caller
// closes the stream or a write fails. A malformed line or unknown op is
// answered with an error and does not end the stream.
func serveCtrl(rw io.ReadWriteCloser, p ctrlProvider) {
	defer rw.Close()
	sc := bufio.NewScanner(rw)
	sc.Buffer(make([]byte, 0, ctrlMaxLine), ctrlMaxLine)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			Op        string `json:"op"`
			Action    string `json:"action"`
			ID        string `json:"id"`
			Workspace string `json:"workspace"`
			Harness   string `json:"harness"`
			TabID     string `json:"tab_id"`
			Cursor    string `json:"cursor"`
			SessionID string `json:"session_id"`
			Text      string `json:"text"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			if !writeCtrl(rw, map[string]string{"error": "bad request"}) {
				return
			}
			continue
		}
		switch req.Op {
		case "state":
			if !writeCtrl(rw, p.state()) {
				return
			}
		case "tab":
			// A failed action answers with the error; a good one answers with
			// the state the client can redraw from.
			if err := p.tabAction(req.Action, req.ID, req.Workspace, req.Harness); err != nil {
				if !writeCtrl(rw, map[string]string{"error": err.Error()}) {
					return
				}
				continue
			}
			if !writeCtrl(rw, p.state()) {
				return
			}
		case "conversation":
			ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
			resp := p.conversation(ctx, convReq{
				Action:    req.Action,
				TabID:     req.TabID,
				Cursor:    req.Cursor,
				SessionID: req.SessionID,
				Text:      req.Text,
			})
			cancel()
			if !writeCtrl(rw, resp) {
				return
			}
		default:
			if !writeCtrl(rw, map[string]string{"error": "unknown op"}) {
				return
			}
		}
	}
}

// writeCtrl writes one JSON object plus a newline; false on marshal or write
// error, so the caller stops serving.
func writeCtrl(w io.Writer, v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err == nil
}
