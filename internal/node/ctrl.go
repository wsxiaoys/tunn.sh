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
	mu               sync.Mutex
	shell            *session
	fp               string // authenticated caller key fingerprint (SHA256:...); immutable after creation
	transportTracked bool
	transportUp      bool
	sftps            map[*sftpDisconnectWatch]struct{}
}

func newConnState(fp string) *connState {
	return &connState{fp: fp, transportUp: true}
}

func (c *connState) setTransport(up bool) {
	c.mu.Lock()
	c.transportTracked = true
	c.transportUp = up
	for w := range c.sftps {
		w.onTransport(up)
	}
	c.mu.Unlock()
}

func (c *connState) registerSFTP(w *sftpDisconnectWatch) {
	c.mu.Lock()
	if c.sftps == nil {
		c.sftps = map[*sftpDisconnectWatch]struct{}{}
	}
	c.sftps[w] = struct{}{}
	if c.transportTracked && !c.transportUp {
		w.onTransport(false)
	}
	c.mu.Unlock()
}

func (c *connState) unregisterSFTP(w *sftpDisconnectWatch) {
	c.mu.Lock()
	delete(c.sftps, w)
	w.stop()
	c.mu.Unlock()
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
		t := term{}
		ctx, cancel := context.WithTimeout(context.Background(), termSampleBudget(t))
		defer cancel()
		return termState(ctx, t)
	}
	return s.state()
}

// tabAction drives a tab action on the active shell's muxer; it fails when
// there is no shell to act on.
func (c *connState) tabAction(req tabRequest) error {
	c.mu.Lock()
	s := c.shell
	c.mu.Unlock()
	if s == nil {
		return errors.New("no active shell")
	}
	return s.tabAction(req)
}

// focus notifies the active shell's protoStream (if any) that the client
// gained focus. It is a no-op when no shell or protoFocuser is active.
func (c *connState) focus() error {
	c.mu.Lock()
	s := c.shell
	c.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.focus()
}

// blur notifies the active shell's protoStream (if any) that the client lost
// focus. It is a no-op when no shell or protoFocuser is active.
func (c *connState) blur() error {
	c.mu.Lock()
	s := c.shell
	c.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.blur()
}

// releaseSize switches the active shell into keep-size (non-fit) mode and
// releases geometry control on its protoStream (if any). No-op when no shell
// is active.
func (c *connState) releaseSize() error {
	c.mu.Lock()
	s := c.shell
	c.mu.Unlock()
	if s == nil {
		return nil
	}
	return s.releaseSize()
}

// ctrlProvider is the terminal backing a JSON-lines control stream: either an
// SSH connection's connState or a web session's webCtrl.
type ctrlProvider interface {
	state() TermState
	tabAction(req tabRequest) error
}

// ctrlFocuser is an optional capability on ctrlProvider for focus/blur signals.
type ctrlFocuser interface {
	focus() error
	blur() error
}

// ctrlSizeReleaser is an optional capability on ctrlProvider to enter keep-size
// mode and release geometry control on the active terminal stream.
type ctrlSizeReleaser interface {
	releaseSize() error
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
			Op string `json:"op"`
			tabRequest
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
			if err := p.tabAction(req.tabRequest); err != nil {
				if !writeCtrl(rw, map[string]string{"error": err.Error()}) {
					return
				}
				continue
			}
			if !writeCtrl(rw, p.state()) {
				return
			}
		case "focus":
			if f, ok := p.(ctrlFocuser); ok {
				if err := f.focus(); err != nil {
					if !writeCtrl(rw, map[string]string{"error": err.Error()}) {
						return
					}
					continue
				}
			}
			if !writeCtrl(rw, struct{}{}) {
				return
			}
		case "blur":
			if f, ok := p.(ctrlFocuser); ok {
				if err := f.blur(); err != nil {
					if !writeCtrl(rw, map[string]string{"error": err.Error()}) {
						return
					}
					continue
				}
			}
			if !writeCtrl(rw, struct{}{}) {
				return
			}
		case "release_size":
			if r, ok := p.(ctrlSizeReleaser); ok {
				if err := r.releaseSize(); err != nil {
					if !writeCtrl(rw, map[string]string{"error": err.Error()}) {
						return
					}
					continue
				}
			}
			if !writeCtrl(rw, struct{}{}) {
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
