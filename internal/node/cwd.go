package node

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// term is what a cwd reader may look at: the PTY a web terminal runs on, the
// process the node started there (a shell, or a muxer it runs), the --shell
// command that started it ("" for the login shell), and the OSC 7501 sniffer
// tapping the terminal's output (nil when nothing taps it).
type term struct {
	ptmx   *os.File
	pid    int
	shell  string
	status *oscSniffer
	// unit is the herdr attach unit (a pane's terminal_id) this terminal is
	// bound to, "" for any other muxer. herdr's tab query reports it as the
	// active unit, so ctrl / conversation target what the client selected
	// rather than herdr's own focused pane.
	unit string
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
