package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// A muxer answers "which folder is this terminal showing?" for the panes it
// manages, so the terminal's own process (a muxer client) need not speak for
// them. Add one by writing its name and cwd, then listing it in muxers.
type muxer interface {
	// name is the program as the node runs it: the base of the --shell
	// command, or the executable the node started ("tmux", "herdr").
	name() string
	// cwd is the focused pane's folder, or "" when it cannot be read. The
	// terminal's own process then answers (termCwd).
	cwd(ctx context.Context, t term) string
}

// muxers is the registry. The first whose name matches the terminal answers;
// a muxer whose query fails leaves the next, then the process, to try.
var muxers = []muxer{tmuxMuxer{}, herdrMuxer{}, zellijMuxer{}}

// runContext runs a muxer's query; a test replaces it.
var runContext = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// muxerCwd asks the muxer this terminal runs, if any, for its focused pane.
func muxerCwd(ctx context.Context, t term) string {
	shell := programName(t.shell)
	head := ""
	haveHead := false
	for _, m := range muxers {
		if shell != m.name() {
			if !haveHead {
				head, haveHead = headName(ctx, t.pid), true
			}
			if head != m.name() {
				continue
			}
		}
		if d := m.cwd(ctx, t); d != "" {
			return d
		}
	}
	return ""
}

// programName is a command line's program as run: its first word without its
// folder ("/usr/bin/tmux", "tmux new -A -s main" both name "tmux").
func programName(cmd string) string {
	word := strings.TrimSpace(cmd)
	if i := strings.IndexAny(word, " \t"); i >= 0 {
		word = word[:i]
	}
	if word == "" {
		return ""
	}
	return filepath.Base(word)
}

// headName is the program the node started, by name: the shell that exec'd a
// muxer, or the muxer itself.
func headName(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		return filepath.Base(exe)
	}
	out, err := runContext(ctx, "ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	if err != nil {
		return ""
	}
	return filepath.Base(strings.TrimSpace(string(out)))
}

// ttyOf is the terminal a process is attached to (/dev/ttys003, /dev/pts/3),
// so a query can name the client that terminal runs. "" when unknown.
func ttyOf(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	out, err := runContext(ctx, "ps", "-o", "tty=", "-p", strconv.Itoa(pid))
	if err != nil {
		return ""
	}
	tty := strings.TrimSpace(string(out))
	if tty == "" || tty == "?" || tty == "-" {
		return ""
	}
	if !strings.HasPrefix(tty, "/") {
		tty = "/dev/" + tty
	}
	return tty
}

// dir is a path only when it names a folder there; "" otherwise.
func dir(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return path
	}
	return ""
}

// tmuxMuxer asks tmux. Each client has its own active pane, so the query
// names the client on this terminal's tty; without one, tmux's current
// client answers.
type tmuxMuxer struct{}

func (tmuxMuxer) name() string { return "tmux" }

func (tmuxMuxer) cwd(ctx context.Context, t term) string {
	args := []string{"display-message", "-p"}
	if tty := ttyOf(ctx, t.pid); tty != "" {
		args = append(args, "-c", tty)
	}
	out, err := runContext(ctx, "tmux", append(args, "#{pane_current_path}")...)
	if err != nil {
		return ""
	}
	return dir(strings.TrimSpace(string(out)))
}

// herdrMuxer asks herdr, whose `pane current` reports the focused pane's
// live folder.
type herdrMuxer struct{}

func (herdrMuxer) name() string { return "herdr" }

func (herdrMuxer) cwd(ctx context.Context, _ term) string {
	out, err := runContext(ctx, "herdr", "pane", "current")
	if err != nil {
		return ""
	}
	return herdrPaneCwd(out)
}

// herdrPaneCwd is `herdr pane current`'s answer: the focused pane's live
// folder (foreground_cwd), else where its shell started (cwd).
func herdrPaneCwd(out []byte) string {
	var got struct {
		Result struct {
			Pane struct {
				ForegroundCwd string `json:"foreground_cwd"`
				Cwd           string `json:"cwd"`
			} `json:"pane"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	if d := dir(got.Result.Pane.ForegroundCwd); d != "" {
		return d
	}
	return dir(got.Result.Pane.Cwd)
}

// zellijMuxer asks zellij. The pane fields differ by version, so both
// spellings are read; anything else leaves the process to answer.
type zellijMuxer struct{}

func (zellijMuxer) name() string { return "zellij" }

func (zellijMuxer) cwd(ctx context.Context, _ term) string {
	out, err := runContext(ctx, "zellij", "action", "list-panes", "--json")
	if err != nil {
		return ""
	}
	return zellijPaneCwd(out)
}

func zellijPaneCwd(out []byte) string {
	var listing struct {
		Panes []struct {
			Focused bool   `json:"is_focused"`
			Cwd     string `json:"pane_cwd"`
			Cwd2    string `json:"cwd"`
		} `json:"panes"`
	}
	if json.Unmarshal(out, &listing) != nil {
		return ""
	}
	for _, p := range listing.Panes {
		if !p.Focused {
			continue
		}
		if d := dir(p.Cwd); d != "" {
			return d
		}
		return dir(p.Cwd2)
	}
	return ""
}
