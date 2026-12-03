package node

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"github.com/creack/pty"
)

// herdrObserveArgv is the read-only observer argv. herdr's own docs pin the
// shape (`herdr terminal session observe w1:p1 --cols 120 --rows 40`), and the
// important part is what it is NOT: `terminal atach` takes the terminal id and
// claims the terminal's only writable owner slot, while the observer takes the
// pane id, needs no slot, and can be opened by any number of clients at once
// ("multiple observers can watch the same terminal without taking input,
// resize, scroll, or take over ownership"). That is the shape a session falls
// back to when another client already owns the pane.
func herdrObserveArgv(unit string, cols, rows int) []string {
	return []string{
		"terminal", "session", "observe", unit,
		"--cols", strconv.Itoa(cols),
		"--rows", strconv.Itoa(rows),
	}
}

// herdrObserveSpawn starts one read-only observer of the pane unit and returns
// its frame stream. The observer writes newline-delimited JSON records, so its
// stdout is a pipe that the caller decodes onto the session's tty: it is never
// handed the tty itself, which would put raw JSON on the client's screen. It
// leads its own group (Setsid) so the caller can hang the whole thing up.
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
// `terminal.frame` carries the rendered ANSI under `bytes` (standard base64;
// `full` marks the first full-screen render), and `terminal.closed` ends the
// stream.
func copyObserveFrames(w io.Writer, r io.Reader) {
	sc := bufio.NewScanner(r)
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

// observeViewport is the size to ask the observer to render at: the session's
// own viewport when it can be read (so the pane is not re-wrapped for the
// client), else a common default.
func observeViewport(tty *os.File) (int, int) {
	rows, cols, err := pty.Getsize(tty)
	if err == nil && rows > 0 && cols > 0 {
		return int(cols), int(rows)
	}
	return 100, 30
}

// runObserve shows the pane read-only until the client switches away, the
// session ends, or herdr closes the observer's stream (the owner released the
// terminal). It reports the pending unit and true when the client switched, or
// "" and false when there is nothing left to attach.
func (s *session) runObserve(unit string, tty *os.File, env []string, dir string, clientGone, drained <-chan struct{}) (string, bool) {
	cols, rows := observeViewport(tty)
	cmd, out, err := herdrObserveSpawn(unit, cols, rows, env, dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[probe] observe: %v\n", err)
		return "", false
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "[probe] observe: start: %v\n", err)
		return "", false
	}
	trackChild(cmd)
	defer untrackChild(cmd)
	done := make(chan struct{})
	go func() {
		copyObserveFrames(tty, out)
		close(done)
	}()
	defer func() {
		killAttach(cmd)
		_ = cmd.Wait()
	}()
	type observeExit struct {
		unit string
		ok   bool
	}
	switched := make(chan observeExit, 1)
	go func() {
		u, ok := s.att.waitSwitch(clientGone, drained)
		switched <- observeExit{u, ok}
	}()
	select {
	case r := <-switched:
		fmt.Fprintf(os.Stderr, "[probe] observe: leaving (%q, %v)\n", r.unit, r.ok)
		return r.unit, r.ok
	case <-done:
		fmt.Fprintf(os.Stderr, "[probe] observe: stream closed\n")
		return "", true
	}
}
