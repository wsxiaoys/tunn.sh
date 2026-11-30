package node

import (
	"bufio"
	"bytes"
	"encoding/json"
	"sync"

	"golang.org/x/crypto/ssh"
)

// connState is one inner SSH connection's shared state. It names the
// connection's active interactive shell so a control channel opened on the
// same connection can report that shell's working directory. At most one
// login is tracked: a second shell replaces the first.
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

// cwd is the active shell's working directory, "" when none is running.
func (c *connState) cwd() string {
	c.mu.Lock()
	s := c.shell
	c.mu.Unlock()
	if s == nil {
		return ""
	}
	return s.cwd()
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
			Op string `json:"op"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			if !writeCtrl(ch, map[string]string{"error": "bad request"}) {
				return
			}
			continue
		}
		switch req.Op {
		case "stats":
			if !writeCtrl(ch, stats()) {
				return
			}
		case "cwd":
			if !writeCtrl(ch, map[string]string{"cwd": c.cwd()}) {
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
