package node

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"tunn.sh/internal/muxer"
)

// term is what a cwd reader may look at: the PTY a web terminal runs on, the
// process the node started there (a shell, or a muxer it runs), and the
// --shell command that started it ("" for the login shell).
type term struct {
	ptmx  *os.File
	pid   int
	shell string
	// unit is the unit a client picked (a pane id) for a herdr session: the
	// state marks THAT unit active instead of herdr's own focused pane, so the
	// app's tab strip — and the Chat view that follows it — move with the pick.
	// "" means no pick yet, and herdr's own focused pane leads.
	unit string
}

// muxQuery builds a muxer.Query from this terminal snapshot.
func (t term) muxQuery(needCwd bool) muxer.Query {
	return muxer.Query{Shell: t.shell, PID: t.pid, Unit: t.unit, NeedCwd: needCwd}
}

// procTermCwd is the folder a terminal's own process is in, without asking a
// muxer: that of the terminal's foreground process (the shell, or what it
// runs), else of the process the node started. It is termState's fallback for
// when the muxer cannot name the folder. "" when unknown.
func procTermCwd(ctx context.Context, t term) string {
	if t.ptmx != nil {
		if pg, err := unix.IoctlGetInt(int(t.ptmx.Fd()), unix.TIOCGPGRP); err == nil && pg > 0 {
			if d := procCwd(ctx, pg); d != "" {
				return d
			}
		}
	}
	if t.pid > 0 {
		return procCwd(ctx, t.pid)
	}
	return ""
}

// procCwd is a process's working directory.
func procCwd(ctx context.Context, pid int) string {
	if runtime.GOOS == "linux" {
		d, _ := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
		return d
	}
	// macOS: no /proc; lsof names it (-d cwd), one field per line (-Fn).
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-p", fmt.Sprint(pid), "-d", "cwd", "-Fn").Output()
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(out), "\n") {
		if d, ok := strings.CutPrefix(l, "n"); ok && strings.HasPrefix(d, "/") {
			return d
		}
	}
	return ""
}
