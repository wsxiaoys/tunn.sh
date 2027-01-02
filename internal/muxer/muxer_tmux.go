package muxer

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// tmuxMuxer drives tmux as a minimal, tabs-only multiplexer (no OSC 7501 agent
// status). Each tmux window is one tab keyed by its stable window_id (@0, @1).
type tmuxMuxer struct{}

func (tmuxMuxer) Name() string      { return "tmux" }
func (tmuxMuxer) AttachCmd() string { return "tmux new -A -s tunn" }

func (tmuxMuxer) StripEnv(key string) bool {
	return key == "TMUX" || key == "TMUX_PANE" || strings.HasPrefix(key, "TMUX_")
}

func (tmuxMuxer) ChildEnv() []string { return nil }

const tmuxFieldSep = "\t"

// tmuxTabFormat requests stable window ID, active flag, window name, active
// pane cwd/command, tmux's host name (used to ignore tmux's unset default
// pane_title, which equals #{host}), and pane_title last so SplitN preserves
// any tabs inside pane_title. Tab is used rather than non-printable control
// bytes (like \x1f) because tmux escapes control bytes via strvis.
const tmuxTabFormat = "#{window_id}" + tmuxFieldSep +
	"#{window_active}" + tmuxFieldSep +
	"#{window_name}" + tmuxFieldSep +
	"#{pane_current_path}" + tmuxFieldSep +
	"#{pane_current_command}" + tmuxFieldSep +
	"#{pane_pid}" + tmuxFieldSep +
	"#{window_width}" + tmuxFieldSep +
	"#{window_height}" + tmuxFieldSep +
	"#{host}" + tmuxFieldSep +
	"#{pane_title}"

// tmuxParseShell extracts leading server-targeting flags (-L <socket-name>,
// -S <socket-path>) and the target session name from a node --shell command.
//
// Handled forms:
//   - tmux new [-A|...] -s <name> / tmux new-session -As <name> / -s=<name> / -s<name>
//   - tmux attach [-d|...] -t <name> / tmux a -t=<name> / tmux attach-session -dt <name>
//   - leading global flags such as -L <sock>, -S <path>, -f <cfg>, -2, -u
func tmuxParseShell(shell string) (serverArgs []string, session string) {
	fields := strings.Fields(shell)
	if len(fields) < 2 || ProgramName(fields[0]) != "tmux" {
		return nil, ""
	}
	args := fields[1:]
	cmdIdx := -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				cmdIdx = i + 1
			}
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			cmdIdx = i
			break
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		stopTop := false
		for j := 1; j < len(a); j++ {
			ch := a[j]
			switch ch {
			case 'L', 'S', 'f', 'T', 'c':
				var val string
				if j+1 < len(a) {
					val = strings.TrimPrefix(a[j+1:], "=")
				} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
					val = args[i]
				}
				if (ch == 'L' || ch == 'S') && val != "" && !strings.HasPrefix(val, "-") {
					serverArgs = append(serverArgs, "-"+string(ch), val)
				}
				if ch == 'c' {
					// `tmux -c <shell-command>` runs a shell command rather than a subcommand.
					return serverArgs, ""
				}
				stopTop = true
			}
			if stopTop {
				break
			}
		}
	}
	if cmdIdx < 0 || cmdIdx >= len(args) {
		return serverArgs, ""
	}

	sub := args[cmdIdx]
	var wantFlag byte
	var valueFlags string
	switch sub {
	case "new", "new-session":
		wantFlag = 's'
		valueFlags = "cefFnstxy"
	case "attach", "attach-session", "a", "at":
		wantFlag = 't'
		valueFlags = "cft"
	default:
		return serverArgs, ""
	}

	for i := cmdIdx + 1; i < len(args); i++ {
		a := args[i]
		if a == "--" || !strings.HasPrefix(a, "-") || a == "-" {
			// Positional argument starts the optional shell command; stop so
			// flags inside it are never mistaken for tmux flags.
			break
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		for j := 1; j < len(a); j++ {
			ch := a[j]
			if !strings.ContainsRune(valueFlags, rune(ch)) {
				continue
			}
			var val string
			if j+1 < len(a) {
				val = strings.TrimPrefix(a[j+1:], "=")
			} else if i+1 < len(args) {
				next := args[i+1]
				if strings.HasPrefix(next, "-") {
					// Missing value followed by another flag: never mistake a
					// flag for a session name.
					break
				}
				i++
				val = next
			}
			if ch == wantFlag && val != "" && !strings.HasPrefix(val, "-") {
				session = val
			}
			break
		}
	}
	return serverArgs, session
}

// tmuxCmdArgs builds argv for a tmux command, preserving any leading -L/-S
// server flags from shell.
func tmuxCmdArgs(shell, subcmd string, args ...string) []string {
	serverArgs, _ := tmuxParseShell(shell)
	out := make([]string, 0, len(serverArgs)+1+len(args))
	out = append(out, serverArgs...)
	out = append(out, subcmd)
	out = append(out, args...)
	return out
}

func validateTmuxID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "-") || strings.ContainsAny(id, " \t\r\n") {
		return "", fmt.Errorf("%w: tmux: invalid window id %q", ErrInvalidTabRequest, id)
	}
	return id, nil
}

// tmuxCommandLabel extracts a clean process name from #{pane_current_command}.
func tmuxCommandLabel(cmd string) string {
	prog := strings.TrimPrefix(ProgramName(strings.TrimPrefix(strings.TrimSpace(cmd), "-")), "-")
	if prog == "" || prog == "." || prog == "/" {
		return ""
	}
	return normalizeTabLabel(prog)
}

// isTmuxDefaultPaneTitle reports whether title matches tmux's unset default
// pane_title (the host's full or short hostname).
func isTmuxDefaultPaneTitle(title, host string) bool {
	t := strings.TrimSpace(title)
	h := strings.TrimSpace(host)
	if t == "" || h == "" {
		return false
	}
	if t == h {
		return true
	}
	if short, _, ok := strings.Cut(h, "."); ok && short != "" && t == short {
		return true
	}
	return false
}

// Tabs lists the target tmux session's windows — one Tab per window keyed by
// its stable #{window_id} — and returns the active window's cleaned cwd.
// Tab.Status is always nil (tmux is tabs-only, no OSC 7501).
func (tmuxMuxer) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	serverArgs, sess := tmuxParseShell(q.Shell)
	args := make([]string, 0, len(serverArgs)+5)
	args = append(args, serverArgs...)
	args = append(args, "list-windows")
	if sess != "" {
		args = append(args, "-t", sess)
	}
	args = append(args, "-F", tmuxTabFormat)
	out, err := runContext(ctx, "tmux", args...)
	if err != nil {
		return nil, "", err
	}
	return tmuxTabsParseErr(out)
}

func tmuxTabsParseErr(out []byte) ([]Tab, string, error) {
	trimmed := strings.TrimRight(string(out), "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return nil, "", nil
	}
	home := homeDir()
	var tabs []Tab
	cwd := ""
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		f := strings.SplitN(line, tmuxFieldSep, 10)
		if len(f) < 10 {
			continue
		}
		id := strings.TrimSpace(f[0])
		if id == "" {
			continue
		}
		active := strings.TrimSpace(f[1]) == "1"
		rawWinName := f[2]
		rawCwd := strings.TrimSpace(f[3])
		rawCmd := strings.TrimSpace(f[4])
		cmd := tmuxCommandLabel(rawCmd)
		panePID, _ := strconv.Atoi(strings.TrimSpace(f[5]))
		cols, _ := strconv.Atoi(strings.TrimSpace(f[6]))
		rows, _ := strconv.Atoi(strings.TrimSpace(f[7]))
		host := f[8]
		rawPaneTitle := f[9]

		winName := normalizeTabLabel(rawWinName)
		explicit := ""
		if winName != "" && !isShellName(winName) && !strings.EqualFold(winName, cmd) {
			explicit = winName
		}

		termTitle := rawPaneTitle
		if isTmuxDefaultPaneTitle(termTitle, host) {
			termTitle = ""
		}

		d := dir(rawCwd)
		labelCwd := firstNonEmpty(d, rawCwd)
		labelIn := tabLabelInput{
			ExplicitName:   explicit,
			TerminalTitle:  termTitle,
			Foreground:     cmd,
			Cwd:            labelCwd,
			WorkspaceLabel: workspaceLabelForDir(labelCwd, home),
			HomeDir:        home,
			Fallback:       firstNonEmpty(winName, id),
		}
		var fg *ForegroundProcess
		fgName := firstNonEmpty(cmd, strings.TrimPrefix(rawCmd, "-"))
		if panePID > 0 || fgName != "" {
			fg = &ForegroundProcess{
				PID:  panePID,
				Name: fgName,
				Cwd:  labelCwd,
			}
		}
		var tabCols, tabRows int
		if cols > 0 && rows > 0 {
			tabCols, tabRows = cols, rows
		}
		tab := Tab{
			ID:         id,
			Title:      resolveTabTitle(labelIn),
			App:        resolveTabApp(labelIn),
			Active:     active,
			Cols:       tabCols,
			Rows:       tabRows,
			Foreground: fg,
			paneCwd:    d,
		}
		tabs = append(tabs, tab)
		if active && d != "" {
			cwd = d
		}
	}
	if len(tabs) == 0 {
		return nil, "", errors.New("tmux: malformed list-windows output")
	}
	return tabs, cwd, nil
}

func (tmuxMuxer) SelectTab(ctx context.Context, q Query, id string) (string, error) {
	winID, err := validateTmuxID(id)
	if err != nil {
		return q.Unit, err
	}
	return q.Unit, runMuxer(ctx, "tmux", tmuxCmdArgs(q.Shell, "select-window", "-t", winID)...)
}

func (tmuxMuxer) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.Unit, err
	}
	serverArgs, sess := tmuxParseShell(q.Shell)
	args := make([]string, 0, len(serverArgs)+9+len(argv))
	args = append(args, serverArgs...)
	args = append(args, "new-window", "-P", "-F", "#{window_id}")
	if sess != "" {
		args = append(args, "-t", sess)
	}
	if d := dir(strings.TrimSpace(opts.Cwd)); d != "" {
		args = append(args, "-c", d)
	}
	if len(argv) > 0 {
		args = append(args, "--")
		args = append(args, argv...)
	}
	out, err := runContextDir(ctx, homeDir(), "tmux", args...)
	if err != nil {
		return q.Unit, err
	}
	if id := strings.TrimSpace(string(out)); id != "" {
		return id, nil
	}
	return q.Unit, nil
}

func (tmuxMuxer) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	winID, err := validateTmuxID(id)
	if err != nil {
		return q.Unit, err
	}
	return q.Unit, runMuxer(ctx, "tmux", tmuxCmdArgs(q.Shell, "kill-window", "-t", winID)...)
}

// CurrentSize implements SizeQuerier by asking tmux for the active window's
// width and height.
func (tmuxMuxer) CurrentSize(ctx context.Context, q Query) (int, int) {
	serverArgs, sess := tmuxParseShell(q.Shell)
	args := make([]string, 0, len(serverArgs)+5)
	args = append(args, serverArgs...)
	args = append(args, "display-message", "-p")
	if sess != "" {
		args = append(args, "-t", sess)
	}
	args = append(args, "#{window_width} #{window_height}")
	out, err := runContext(ctx, "tmux", args...)
	if err != nil {
		return 0, 0
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return 0, 0
	}
	cols, err1 := strconv.Atoi(fields[0])
	rows, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil || cols <= 0 || rows <= 0 {
		return 0, 0
	}
	return cols, rows
}

// CaptureScreen implements ScreenCapturer by reading the window's active pane
// viewport via `tmux capture-pane -p -t <id>`.
func (m tmuxMuxer) CaptureScreen(ctx context.Context, q Query, id string) (string, error) {
	screen, _, err := m.CaptureScreenANSI(ctx, q, id, false)
	return screen, err
}

// CaptureScreenANSI implements ANSIScreenCapturer by reading the window's
// active pane viewport via `tmux capture-pane -p [-e] -t <id>`.
func (tmuxMuxer) CaptureScreenANSI(ctx context.Context, q Query, id string, ansi bool) (string, bool, error) {
	winID, err := validateTmuxID(id)
	if err != nil {
		return "", false, err
	}
	var args []string
	if ansi {
		args = tmuxCmdArgs(q.Shell, "capture-pane", "-p", "-e", "-t", winID)
	} else {
		args = tmuxCmdArgs(q.Shell, "capture-pane", "-p", "-t", winID)
	}
	out, err := runContext(ctx, "tmux", args...)
	if err != nil {
		return "", false, err
	}
	return string(out), ansi, nil
}

// SendInput implements InputSender using `tmux send-keys` with `-l --` literal
// safety for text and strict canonical key mapping for named keys.
func (tmuxMuxer) SendInput(ctx context.Context, q Query, id string, req InputRequest) error {
	winID, err := validateTmuxID(id)
	if err != nil {
		return err
	}
	if err := ValidateInputRequest(req); err != nil {
		return err
	}
	var tmuxKeys []string
	if len(req.Keys) > 0 {
		tmuxKeys = make([]string, 0, len(req.Keys))
		for _, k := range req.Keys {
			spec, _ := lookupInputKey(k)
			tmuxKeys = append(tmuxKeys, spec.tmux)
		}
	}

	if req.Interrupt {
		if err := runMuxer(ctx, "tmux", tmuxCmdArgs(q.Shell, "send-keys", "-t", winID, "C-c")...); err != nil {
			return err
		}
	}
	if req.Text != "" {
		if err := runMuxer(ctx, "tmux", tmuxCmdArgs(q.Shell, "send-keys", "-l", "-t", winID, "--", req.Text)...); err != nil {
			return err
		}
	}
	if len(tmuxKeys) > 0 {
		keyArgs := make([]string, 0, 2+len(tmuxKeys))
		keyArgs = append(keyArgs, "-t", winID)
		keyArgs = append(keyArgs, tmuxKeys...)
		if err := runMuxer(ctx, "tmux", tmuxCmdArgs(q.Shell, "send-keys", keyArgs...)...); err != nil {
			return err
		}
	}
	if req.Submit {
		if err := runMuxer(ctx, "tmux", tmuxCmdArgs(q.Shell, "send-keys", "-t", winID, "Enter")...); err != nil {
			return err
		}
	}
	return nil
}
