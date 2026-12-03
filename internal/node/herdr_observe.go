package node

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"syscall"
)

// herdrObserveArgv builds the read-only observer argv for a herdr pane.
// Unlike `herdr terminal attach` (which takes a terminal id and claims the
// terminal's exclusive writable owner slot), `herdr terminal session observe`
// takes a pane id, claims no slot, and can run alongside an existing desktop
// or remote owner without preempting it.
func herdrObserveArgv(unit string, cols, rows int) []string {
	return []string{
		"terminal", "session", "observe", unit,
		"--cols", strconv.Itoa(cols),
		"--rows", strconv.Itoa(rows),
	}
}

// herdrObserveSpawn starts one read-only observer of the pane unit and returns
// its newline-delimited JSON frame stream. Replaced in tests.
var herdrObserveSpawn = func(unit string, cols, rows int, env []string, dir string) (*exec.Cmd, io.ReadCloser, error) {
	bin, err := exec.LookPath("herdr")
	if err != nil {
		return nil, nil, fmt.Errorf("herdr: %v", err)
	}
	cmd := exec.Command(bin, herdrObserveArgv(unit, cols, rows)...)
	cmd.Env = env
	cmd.Dir = dir
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, out, nil
}

// copyObserveFrames decodes herdr's observer records onto w. Each
// `terminal.frame` carries rendered ANSI under `bytes` (standard base64);
// `terminal.closed` ends the stream.
func copyObserveFrames(w io.Writer, r io.Reader) {
	sc := bufio.NewScanner(r)
	// Full-screen ANSI frames can exceed bufio.Scanner's 64 KiB default token limit.
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec struct {
			Type  string `json:"type"`
			Bytes string `json:"bytes"`
		}
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		if rec.Type == "terminal.closed" {
			return
		}
		if rec.Type != "terminal.frame" || rec.Bytes == "" {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(rec.Bytes)
		if err != nil {
			continue
		}
		if _, err := w.Write(b); err != nil {
			return
		}
	}
}

type observeOutcome int

const (
	observeUnavailable   observeOutcome = iota // observer could not start: fall back to --takeover
	observeTakeover                            // user sent input or prompt: upgrade to --takeover
	observeSwitch                              // client switched to another unit
	observeStreamClosed                        // observer stream ended: retry attach without --takeover
	observeTransportDown                       // resume transport detached: park until it returns
	observeGone                                // caller channel closed: end session
)

type observeWriter struct {
	w io.Writer
	s *oscSniffer
}

func (o observeWriter) Write(p []byte) (int, error) {
	if o.s != nil {
		o.s.Write(p)
	}
	return o.w.Write(p)
}

// observeViewport returns the viewport size to ask the observer to render at:
// the session's current pty size when known, else a common default.
func (s *session) observeViewport() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pty != nil && s.pty.Cols > 0 && s.pty.Rows > 0 {
		return int(s.pty.Cols), int(s.pty.Rows)
	}
	return 100, 30
}

// runObserve watches unit read-only until the user interacts (delay takeover:
// returns observeTakeover + any first input bytes to forward once attached),
// switches to another unit, the transport detaches, the client disconnects, or
// herdr closes the observer stream.
func (s *session) runObserve(
	unit string,
	env []string,
	dir string,
	clientGone, transportDown <-chan struct{},
) (observeOutcome, string, []byte) {
	cols, rows := s.observeViewport()
	cmd, out, err := herdrObserveSpawn(unit, cols, rows, env, dir)
	if err != nil {
		return observeUnavailable, "", nil
	}
	if err := cmd.Start(); err != nil {
		return observeUnavailable, "", nil
	}
	trackChild(cmd)
	defer untrackChild(cmd)

	s.att.setObserving(true)
	defer s.att.setObserving(false)

	streamDone := make(chan struct{})
	go func() {
		copyObserveFrames(observeWriter{w: s.ch, s: s.status}, out)
		close(streamDone)
	}()
	defer func() {
		killAttach(cmd)
		_ = cmd.Wait()
		<-streamDone
	}()

	select {
	case data := <-s.att.observeInput:
		return observeTakeover, "", data
	case <-s.att.takeoverReq:
		return observeTakeover, "", nil
	case next := <-s.att.switches:
		return observeSwitch, next, nil
	case <-transportDown:
		return observeTransportDown, "", nil
	case <-clientGone:
		return observeGone, "", nil
	case <-streamDone:
		return observeStreamClosed, "", nil
	}
}
