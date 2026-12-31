package server

import (
	"encoding/binary"
	"sync"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"
)

type sessionPtyStateKey struct{}

// sessionPtyState holds per-channel PTY dimensions and a non-blocking,
// latest-wins window-change channel. It replaces charm.land/ssh's internal
// sess.winch, which performs an unconditional blocking send on every
// "window-change" request (blocking non-draining sessions and leaking
// ServerConn/handleRequests goroutines until OOM).
//
// Invariant: winch is pre-buffered with the initial ssh.Window on valid
// "pty-req" (required by charm.land/wish/v2/bubbletea, which discards the
// returned Pty and reads the initial size from windowChanges) and is NEVER
// closed (wish/v2/bubbletea reads `case w := <-windowChanges:` without
// comma-ok, so closing winch while the connection context is alive would spin
// forever).
type sessionPtyState struct {
	mu     sync.Mutex
	hasPty bool
	win    ssh.Window
	winch  chan ssh.Window
}

func (st *sessionPtyState) setPty(win ssh.Window) {
	ch := make(chan ssh.Window, 1)
	ch <- win
	st.mu.Lock()
	st.hasPty = true
	st.win = win
	st.winch = ch
	st.mu.Unlock()
}

func (st *sessionPtyState) updateWindow(win ssh.Window) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.hasPty || st.winch == nil {
		return
	}
	st.win = win
	// Latest-wins non-blocking coalescing into cap-1 buffer.
	select {
	case st.winch <- win:
	default:
		select {
		case <-st.winch:
		default:
		}
		select {
		case st.winch <- win:
		default:
		}
	}
}

func (st *sessionPtyState) snapshot() (ssh.Window, <-chan ssh.Window, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.hasPty {
		return ssh.Window{}, nil, false
	}
	return st.win, st.winch, true
}

// sessionChannelContext attaches per-channel *sessionPtyState without mutating
// the connection-scoped ssh.Context via SetValue (which is shared across
// concurrent "session" channels on the same SSH connection).
type sessionChannelContext struct {
	ssh.Context
	ptyState *sessionPtyState
}

func (c *sessionChannelContext) Value(key any) any {
	if key == (sessionPtyStateKey{}) {
		return c.ptyState
	}
	return c.Context.Value(key)
}

type filteredSessionNewChannel struct {
	gossh.NewChannel
	srv   *ssh.Server
	state *sessionPtyState
	done  <-chan struct{}
}

func (f *filteredSessionNewChannel) Accept() (gossh.Channel, <-chan *gossh.Request, error) {
	ch, rawReqs, err := f.NewChannel.Accept()
	if err != nil {
		return nil, nil, err
	}
	filteredReqs := make(chan *gossh.Request)
	go f.pumpRequests(rawReqs, filteredReqs)
	return ch, filteredReqs, nil
}

// pumpRequests filters incoming SSH session channel requests before they reach
// charm.land/ssh.DefaultSessionHandler. "window-change" is handled locally with
// non-blocking latest-wins coalescing and is NEVER forwarded to
// DefaultSessionHandler.
func (f *filteredSessionNewChannel) pumpRequests(rawReqs <-chan *gossh.Request, filteredReqs chan<- *gossh.Request) {
	defer close(filteredReqs)

	var (
		hasPty  bool
		handled bool
	)
	for {
		select {
		case <-f.done:
			return
		default:
		}
		var (
			req *gossh.Request
			ok  bool
		)
		select {
		case req, ok = <-rawReqs:
			if !ok {
				return
			}
		case <-f.done:
			return
		}

		switch req.Type {
		case "pty-req":
			if !handled && !hasPty {
				if win, valid := parsePtyRequestWindow(req.Payload); valid {
					hasPty = true
					f.state.setPty(win)
				}
			}
		case "window-change":
			if !hasPty {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			win, _, valid := parseSSHWindow(req.Payload)
			if !valid {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			f.state.updateWindow(win)
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			continue
		case "shell", "exec":
			if !handled && f.srv != nil && f.srv.Handler != nil {
				handled = true
			}
		case "subsystem":
			if !handled && f.srv != nil {
				var payload struct{ Value string }
				_ = gossh.Unmarshal(req.Payload, &payload)
				if f.srv.SubsystemHandlers[payload.Value] != nil || f.srv.SubsystemHandlers["default"] != nil {
					handled = true
				}
			}
		}

		select {
		case filteredReqs <- req:
		case <-f.done:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			return
		}
	}
}

// handleSessionChannel wraps ssh.DefaultSessionHandler with per-channel PTY
// state and a request-filtering pump that handles "window-change" locally so it
// never reaches charm.land/ssh's blocking send.
func (s *Server) handleSessionChannel(srv *ssh.Server, conn *gossh.ServerConn, newChan gossh.NewChannel, ctx ssh.Context) {
	state := &sessionPtyState{}
	chanCtx := &sessionChannelContext{
		Context:  ctx,
		ptyState: state,
	}
	done := make(chan struct{})
	defer close(done)
	wrapped := &filteredSessionNewChannel{
		NewChannel: newChan,
		srv:        srv,
		state:      state,
		done:       done,
	}
	ssh.DefaultSessionHandler(srv, conn, wrapped, chanCtx)
}

// parsePtyRequestWindow validates an RFC 4254 §6.2 "pty-req" payload using the
// exact same grammar as charm.land/ssh@v0.4.3/util.go and returns its initial
// ssh.Window.
func parsePtyRequestWindow(payload []byte) (ssh.Window, bool) {
	rem, ok := skipSSHString(payload)
	if !ok {
		return ssh.Window{}, false
	}
	win, rem, ok := parseSSHWindow(rem)
	if !ok {
		return ssh.Window{}, false
	}
	if !validateTerminalModes(rem) {
		return ssh.Window{}, false
	}
	return win, true
}

func validateTerminalModes(in []byte) bool {
	_, rem, ok := parseSSHUint32(in)
	if !ok {
		return false
	}
	const ttyOpEnd = 0
	for len(rem) > 0 {
		code := rem[0]
		rem = rem[1:]
		if code == ttyOpEnd || code > 160 {
			break
		}
		_, rem, ok = parseSSHUint32(rem)
		if !ok {
			return false
		}
	}
	return true
}

func parseSSHWindow(in []byte) (ssh.Window, []byte, bool) {
	wCols, rem, ok := parseSSHUint32(in)
	if !ok {
		return ssh.Window{}, nil, false
	}
	hRows, rem, ok := parseSSHUint32(rem)
	if !ok {
		return ssh.Window{}, nil, false
	}
	wPixels, rem, ok := parseSSHUint32(rem)
	if !ok {
		return ssh.Window{}, nil, false
	}
	hPixels, rem, ok := parseSSHUint32(rem)
	if !ok {
		return ssh.Window{}, nil, false
	}
	return ssh.Window{
		Width:        int(wCols),
		Height:       int(hRows),
		WidthPixels:  int(wPixels),
		HeightPixels: int(hPixels),
	}, rem, true
}

func skipSSHString(in []byte) ([]byte, bool) {
	length, rem, ok := parseSSHUint32(in)
	if !ok || uint64(len(rem)) < uint64(length) {
		return nil, false
	}
	return rem[length:], true
}

func parseSSHUint32(in []byte) (uint32, []byte, bool) {
	if len(in) < 4 {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(in), in[4:], true
}
