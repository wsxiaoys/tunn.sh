package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tunn.sh/internal/node"
	"tunn.sh/pkg/ext"
)

// logsCmd implements `tunn logs [-f] [-n N] [--node|--device|--expose|--extension <name>]`: prefers
// `GET /v1/logs` over `$TUNN_STATE/daemon.sock` when the unified daemon is
// running, falling back to `$TUNN_STATE/daemon.log` when the daemon is stopped
// (or to `journalctl --user -u tunn` on systemd installs when `daemon.log` is
// absent or empty).
func logsCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("logs", usageLogs, stderr)
	follow := fs.Bool("f", false, "follow the log output until interrupted")
	n := fs.Int("n", 50, "number of trailing lines to print")
	nodeOnly := fs.Bool("node", false, "show only node subsystem logs")
	deviceOnly := fs.Bool("device", false, "show only device subsystem logs")
	exposeOnly := fs.Bool("expose", false, "show only expose subsystem logs")
	extOnly := fs.String("extension", "", "show only logs for extension <name>")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 || *n <= 0 {
		fmt.Fprintln(stderr, "usage: "+usageLogs)
		return exitUsage
	}
	extName := strings.TrimSpace(*extOnly)
	if extName != "" && !ext.ValidName(extName) {
		fmt.Fprintf(stderr, "tunn.sh: logs: invalid extension name %q\n", extName)
		return exitUsage
	}
	selected := 0
	if *nodeOnly {
		selected++
	}
	if *deviceOnly {
		selected++
	}
	if *exposeOnly {
		selected++
	}
	if extName != "" {
		selected++
	}
	if selected > 1 {
		fmt.Fprintln(stderr, "tunn.sh: logs: --node, --device, --expose, and --extension cannot be used together")
		return exitUsage
	}

	source := logSourceAll
	if *nodeOnly {
		source = logSourceNode
	} else if *deviceOnly {
		source = logSourceDevice
	} else if *exposeOnly {
		source = logSourceExpose
	} else if extName != "" {
		source = logSourceExtPrefix + extName
	}

	// Prefer the live unified daemon's control socket when reachable.
	dc := newDaemonClient(daemonSockPath())
	if dc.probe() {
		if *follow {
			var stop context.CancelFunc
			ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stop()
		}
		if err := dc.fetchLogs(ctx, *n, *follow, source, stdout); err != nil {
			if *follow && ctx.Err() != nil {
				return 0
			}
			fmt.Fprintln(stderr, "tunn.sh: logs:", err)
			return exitErr
		}
		return 0
	}

	st := node.Status(statusConfig())
	fi, statErr := os.Stat(st.LogPath)
	useJournal := st.Mode == "systemd" && (statErr != nil || fi.Size() == 0)
	if !useJournal && statErr != nil {
		fmt.Fprintf(stderr, "tunn.sh: no daemon log at %s (is the daemon installed?)\n", st.LogPath)
		return exitErr
	}
	if *follow {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	out := stdout
	if source != logSourceAll {
		out = &sourceFilterWriter{prefix: "[" + source + "] ", dst: stdout}
	}
	if useJournal {
		if err := logsJournal(ctx, *n, *follow, out, stderr); err != nil {
			// A Ctrl-C that lands mid-follow is a clean exit, not a failure.
			if *follow && ctx.Err() != nil {
				return 0
			}
			fmt.Fprintln(stderr, "tunn.sh: logs:", err)
			return exitErr
		}
		return 0
	}
	if err := tailLog(ctx, st.LogPath, *n, *follow, out); err != nil {
		fmt.Fprintln(stderr, "tunn.sh: logs:", err)
		return exitErr
	}
	return 0
}

type sourceFilterWriter struct {
	prefix  string
	dst     io.Writer
	partial string
}

func (w *sourceFilterWriter) Write(p []byte) (int, error) {
	s := w.partial + string(p)
	for {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			w.partial = s
			break
		}
		line := s[:idx+1]
		s = s[idx+1:]
		if strings.Contains(line, w.prefix) {
			if _, err := io.WriteString(w.dst, line); err != nil {
				return len(p), err
			}
		}
	}
	return len(p), nil
}

func defaultRunJournalctl(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, "journalctl", args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// logsJournal shows the systemd user unit's journal: the last n lines, plus a
// live follow when follow is set.
func logsJournal(ctx context.Context, n int, follow bool, stdout, stderr io.Writer) error {
	args := []string{"--user", "-u", "tunn", "-n", strconv.Itoa(n), "--no-pager"}
	if follow {
		args = append(args, "-f")
	}
	return appDeps.RunJournalctl(ctx, args, stdout, stderr)
}

// tailLog writes the last n lines of path to w. When follow is set it then
// streams bytes appended to the file on a short ticker until ctx is cancelled,
// tolerating truncation and rotation (a shrunk file is re-read from its start;
// a momentarily absent file is simply waited for).
func tailLog(ctx context.Context, path string, n int, follow bool, w io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if err := writeTail(f, fi.Size(), n, w); err != nil {
		f.Close()
		return err
	}
	f.Close()
	if !follow {
		return nil
	}
	return followLog(ctx, path, fi.Size(), w)
}

// writeTail writes the last n lines of the size-byte file f to w, each line
// terminated by a newline.
func writeTail(f *os.File, size int64, n int, w io.Writer) error {
	data, err := readTail(f, size, n)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	_, err = w.Write(data)
	return err
}

// readTail reads backwards from the end of f (size bytes) in chunks until it
// holds at least n newlines or reaches the start, then returns the last n lines
// with a single trailing newline. It never reads more than the file itself.
func readTail(f *os.File, size int64, n int) ([]byte, error) {
	const chunk = 32 * 1024
	var buf []byte
	off := size
	for off > 0 && newlineCount(buf) <= n {
		start := off - chunk
		if start < 0 {
			start = 0
		}
		part := make([]byte, off-start)
		if _, err := f.ReadAt(part, start); err != nil && err != io.EOF {
			return nil, err
		}
		buf = append(part, buf...)
		off = start
	}
	// Drop the file's trailing newline so the last complete line counts as one.
	end := len(buf)
	if end > 0 && buf[end-1] == '\n' {
		end--
	}
	// Walk back n line starts.
	start := end
	lines := 0
	for start > 0 {
		if buf[start-1] == '\n' {
			lines++
			if lines == n {
				break
			}
		}
		start--
	}
	out := make([]byte, 0, end-start+1)
	out = append(out, buf[start:end]...)
	if len(out) > 0 {
		out = append(out, '\n')
	}
	return out, nil
}

// newlineCount returns the number of '\n' bytes in b.
func newlineCount(b []byte) int {
	c := 0
	for _, x := range b {
		if x == '\n' {
			c++
		}
	}
	return c
}

// followLog streams bytes appended to path after offset off on a short ticker
// until ctx is cancelled. A file that shrank below off (truncation or rotation)
// is re-read from the start; a file that has gone away is waited for.
func followLog(ctx context.Context, path string, off int64, w io.Writer) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			f, err := os.Open(path)
			if err != nil {
				continue
			}
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				continue
			}
			if fi.Size() < off {
				off = 0
			}
			if fi.Size() > off {
				if _, err := f.Seek(off, io.SeekStart); err == nil {
					n, _ := io.Copy(w, f)
					off += n
				}
			}
			f.Close()
		}
	}
}
