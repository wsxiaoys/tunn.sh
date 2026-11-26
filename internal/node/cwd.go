package node

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// term is what a cwd reader may look at: the PTY a web terminal runs on, the
// process the node started there (a shell, or a muxer it runs), and the
// --shell command that started it ("" for the login shell).
type term struct {
	ptmx  *os.File
	pid   int
	shell string
}

// termCwd is the folder a web terminal is "in", for the page's files. A
// muxer answers for its focused pane (muxer.go); with none, it is that of
// the terminal's foreground process (the shell, or what it runs), else of
// the process the node started. "" when unknown.
func termCwd(t term) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if d := muxerCwd(ctx, t); d != "" {
		return d
	}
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
