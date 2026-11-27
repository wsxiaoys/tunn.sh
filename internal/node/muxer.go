package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// A muxer is a terminal multiplexer the node may run. One entry collects
// everything tunn.sh knows about it:
//
//   - name: the program as the node runs it — the base of the --shell
//     command, or the executable the node started ("tmux", "herdr").
//   - env: environment variables the muxer sets, which a child terminal must
//     not inherit. Otherwise a muxer run as the terminal's --shell would
//     attach to the daemon's own session instead of starting its own. A
//     trailing "*" matches any variable with that prefix.
//   - cwd: ask it for the focused pane's folder, or nil when it cannot answer
//     (the terminal's own process then answers; see termCwd).
//
// Add a muxer by adding one entry and, if it can be queried, a cwd function.
type muxer struct {
	name string
	env  []string
	cwd  func(context.Context, term) string
}

var muxers = []muxer{
	{
		name: "tmux",
		env:  []string{"TMUX", "TMUX_PANE"},
		cwd:  tmuxCwd,
	},
	{
		name: "screen",
		env:  []string{"STY", "WINDOW", "WINDOWNAME"},
	},
	{
		name: "herdr",
		env:  []string{"HERDR_*"},
		cwd:  herdrCwd,
	},
	{
		name: "zellij",
		env:  []string{"ZELLIJ*"},
		cwd:  zellijCwd,
	},
	{
		name: "rex",
		env:  []string{"REX_*"},
		cwd:  rexCwd,
	},
}

// sets reports whether k is one of the muxer's environment markers.
func (m muxer) sets(k string) bool {
	for _, v := range m.env {
		if prefix, ok := strings.CutSuffix(v, "*"); ok {
			if strings.HasPrefix(k, prefix) {
				return true
			}
		} else if k == v {
			return true
		}
	}
	return false
}

// nestingEnv reports whether k belongs to tunn.sh itself or to a terminal
// multiplexer the daemon may have been started inside. A child must not
// inherit these, or a muxer run as the terminal's --shell would attach to
// the daemon's session instead of starting its own. TERM is dropped so the
// caller's pty-req terminal type wins (buildEnv appends it last).
func nestingEnv(k string) bool {
	if strings.HasPrefix(k, "TUNN_") || k == "TERM" {
		return true
	}
	for _, m := range muxers {
		if m.sets(k) {
			return true
		}
	}
	return false
}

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
		if m.cwd == nil {
			continue
		}
		if shell != m.name {
			if !haveHead {
				head, haveHead = headName(ctx, t.pid), true
			}
			if head != m.name {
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

// tmuxCwd asks tmux. Each client has its own active pane, so the query
// names the client on this terminal's tty; without one, tmux's current
// client answers.
func tmuxCwd(ctx context.Context, t term) string {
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

// herdrCwd asks herdr, whose `pane current` reports the focused pane's
// live folder.
func herdrCwd(ctx context.Context, _ term) string {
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

// zellijCwd asks zellij. The pane fields differ by version, so both
// spellings are read; anything else leaves the process to answer.
func zellijCwd(ctx context.Context, _ term) string {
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

// rexCwd asks rex, whose `block call process` describes the terminal's child
// and foreground processes. The foreground process's folder is the live one;
// `block call pwd` is the folder the terminal last reported, for a shell set
// up to report it. With no -b, both act on the terminal's own block when
// REX_BLOCK names a live one, else on the focused block of the default
// window.
func rexCwd(ctx context.Context, _ term) string {
	if out, err := runContext(ctx, "rex", "block", "call", "process"); err == nil {
		if d := rexPaneCwd(out); d != "" {
			return d
		}
	}
	out, err := runContext(ctx, "rex", "block", "call", "pwd")
	if err != nil {
		return ""
	}
	return rexPaneCwd(out)
}

// rexPaneCwd is a rex reply naming a folder: the terminal's foreground
// process (foreground.cwd), else the folder the terminal reports for itself
// (cwd), or the one it last reported (pwd). Rex's documentation does not pin
// these shapes, so every spelling is read and a reply that is a bare JSON
// string is accepted too; dir() rejects whatever is not a folder here.
func rexPaneCwd(out []byte) string {
	var s string
	if json.Unmarshal(out, &s) == nil {
		return rexPath(s)
	}
	var got struct {
		Foreground struct {
			Cwd string `json:"cwd"`
		} `json:"foreground"`
		Cwd    string `json:"cwd"`
		Pwd    string `json:"pwd"`
		Result struct {
			Foreground struct {
				Cwd string `json:"cwd"`
			} `json:"foreground"`
			Cwd string `json:"cwd"`
			Pwd string `json:"pwd"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	for _, c := range []string{
		got.Foreground.Cwd, got.Result.Foreground.Cwd,
		got.Cwd, got.Result.Cwd, got.Pwd, got.Result.Pwd,
	} {
		if d := rexPath(c); d != "" {
			return d
		}
	}
	return ""
}

// rexPath is a folder a rex reply names: a plain path, or a file:// URL such
// as file://hostname/Users/you/src, which is how the events reference
// reports pwd. The scheme and authority are dropped to leave the path.
func rexPath(v string) string {
	if strings.HasPrefix(v, "file://") {
		if u, err := url.Parse(v); err == nil {
			v = u.Path
		}
	}
	return dir(v)
}
