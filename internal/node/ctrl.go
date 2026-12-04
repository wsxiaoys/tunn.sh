package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/webproto"
)

// connState is one inner SSH connection's shared state. It names the
// connection's active interactive shell so a control channel opened on the
// same connection can report that shell's state and drive its muxer's tabs.
// At most one login is tracked: a second shell replaces the first.
type connState struct {
	srv          *innerServer
	callerFP     string
	callerX25519 [32]byte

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

// ctrlMaxLine bounds one control request line (64 KiB).
const ctrlMaxLine = 64 * 1024

// serveCtrl runs the JSON-lines control protocol on an accepted channel: one
// request object per line, one response object per line, until the caller
// closes the channel or a write fails. A malformed line or unknown op is
// answered with an error and does not end the stream.
func (c *connState) serveCtrl(ch ssh.Channel) {
	defer ch.Close()
	sc := bufio.NewScanner(ch)
	sc.Buffer(make([]byte, 0, ctrlMaxLine), ctrlMaxLine)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			Op        string              `json:"op"`
			Action    string              `json:"action"`
			ID        string              `json:"id"`
			Workspace string              `json:"workspace"`
			Harness   string              `json:"harness"`
			TabID     string              `json:"tab_id"`
			Cursor    string              `json:"cursor"`
			SessionID string              `json:"session_id"`
			Text      string              `json:"text"`
			Device    string              `json:"device"`
			Token     string              `json:"token"`
			Prefs     webproto.AlertPrefs `json:"prefs"`
			Watching  *string             `json:"watching"`
			Visible   bool                `json:"visible"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			if !writeCtrl(ch, map[string]string{"error": "bad request"}) {
				return
			}
			continue
		}
		switch req.Op {
		case "state":
			if !writeCtrl(ch, c.state()) {
				return
			}
		case "tab":
			// A failed action answers with the error; a good one answers with
			// the state the client can redraw from.
			if err := c.tabAction(req.Action, req.ID, req.Workspace, req.Harness); err != nil {
				if !writeCtrl(ch, map[string]string{"error": err.Error()}) {
					return
				}
				continue
			}
			if !writeCtrl(ch, c.state()) {
				return
			}
		case "conversation":
			ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
			resp := c.conversation(ctx, convReq{
				Action:    req.Action,
				TabID:     req.TabID,
				Cursor:    req.Cursor,
				SessionID: req.SessionID,
				Text:      req.Text,
			})
			cancel()
			if !writeCtrl(ch, resp) {
				return
			}
		case "push":
			if c.srv == nil || c.srv.push == nil {
				if !writeCtrl(ch, map[string]string{"error": "push unavailable"}) {
					return
				}
				continue
			}
			if err := c.srv.push.register(c.callerFP, req.Device, c.callerX25519, webproto.PushRegister{
				Token: req.Token,
				Prefs: req.Prefs,
			}); err != nil {
				if !writeCtrl(ch, map[string]string{"error": err.Error()}) {
					return
				}
				continue
			}
			if !writeCtrl(ch, map[string]bool{"ok": true}) {
				return
			}
		case "heartbeat":
			if c.srv != nil && c.srv.push != nil {
				c.srv.push.heartbeat(c.callerFP, webproto.WatchingHeartbeat{
					Watching: req.Watching,
					Visible:  req.Visible,
				})
			}
			if !writeCtrl(ch, map[string]bool{"ok": true}) {
				return
			}
		default:
			if !writeCtrl(ch, map[string]string{"error": "unknown op"}) {
				return
			}
		}
	}
}

// writeCtrl writes one JSON object plus a newline; false on marshal or write
// error, so the caller stops serving.
func writeCtrl(ch ssh.Channel, v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	b = append(b, '\n')
	_, err = ch.Write(b)
	return err == nil
}
