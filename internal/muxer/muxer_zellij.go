package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type zellijMuxer struct{}

func (zellijMuxer) Name() string      { return "zellij" }
func (zellijMuxer) AttachCmd() string { return "zellij attach -c tunn" }

func (zellijMuxer) StripEnv(key string) bool {
	return strings.HasPrefix(key, "ZELLIJ")
}

func (zellijMuxer) ChildEnv() []string { return nil }

// zellijSession extracts the target session name from a node --shell command,
// or "" when the command does not name one.
//
// Handled forms:
//   - zellij attach [-c|--create|-b|-f|...] <name>
//   - zellij a [-c|--create|-b|-f|...] <name>
//   - zellij -s <name> / zellij --session <name> / zellij --session=<name>
func zellijSession(shell string) string {
	fields := strings.Fields(shell)
	if len(fields) < 2 || ProgramName(fields[0]) != "zellij" {
		return ""
	}
	args := fields[1:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-s" || a == "--session":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				return args[i+1]
			}
			return ""
		case strings.HasPrefix(a, "--session="):
			return strings.TrimPrefix(a, "--session=")
		case a == "attach" || a == "a":
			for j := i + 1; j < len(args); j++ {
				sub := args[j]
				if sub == "--" {
					if j+1 < len(args) {
						return args[j+1]
					}
					return ""
				}
				if sub == "--index" || sub == "-i" {
					j++
					continue
				}
				if strings.HasPrefix(sub, "-") {
					continue
				}
				return sub
			}
			return ""
		}
	}
	return ""
}

// zellijArgs builds the argv for a `zellij ... action <actionArgs>` call,
// targeting the session named in shell when one is present.
func zellijArgs(shell string, actionArgs ...string) []string {
	if sess := zellijSession(shell); sess != "" {
		return append([]string{"-s", sess, "action"}, actionArgs...)
	}
	return append([]string{"action"}, actionArgs...)
}

// Cwd asks zellij for the focused non-plugin pane's working directory.
func (zellijMuxer) Cwd(ctx context.Context, q Query) string {
	out, err := runContext(ctx, "zellij", zellijArgs(q.Shell, "list-panes", "--json")...)
	if err != nil {
		return ""
	}
	return zellijPaneCwd(out)
}

func zellijPaneCwd(out []byte) string {
	for _, p := range zellijPanes(out) {
		if p.IsPlugin || !p.Focused {
			continue
		}
		if d := dir(p.Cwd); d != "" {
			return d
		}
		return dir(p.CwdAlt)
	}
	return ""
}

// zellijProgramStatus is one entry of Zellij 0.46+'s `program_status` array on
// `zellij action list-panes --json` (e.g.
// {"id": null, "state": "Blocked", "kind": "Permission", "app": "claude", "msg": "Allow git push?"}).
type zellijProgramStatus struct {
	State string `json:"state"`
	Kind  string `json:"kind"`
	App   string `json:"app"`
	Title string `json:"title"`
	Msg   string `json:"msg"`
}

// zellijPane is one entry of `zellij action list-panes --json`.
type zellijPane struct {
	ID            *int                  `json:"id"`
	PaneID        string                `json:"pane_id"`
	TabID         int                   `json:"tab_id"`
	TabName       string                `json:"tab_name"`
	Focused       bool                  `json:"is_focused"`
	IsPlugin      bool                  `json:"is_plugin"`
	Cwd           string                `json:"pane_cwd"`
	CwdAlt        string                `json:"cwd"`
	PID           int                   `json:"pid"`
	PanePID       int                   `json:"pane_pid"`
	PaneCommand   string                `json:"pane_command"`
	PaneX         int                   `json:"pane_x"`
	PaneY         int                   `json:"pane_y"`
	PaneColumns   int                   `json:"pane_columns"`
	PaneRows      int                   `json:"pane_rows"`
	ProgramStatus []zellijProgramStatus `json:"program_status"`
	rawStatus
}

// dumpPaneArg returns the `--pane-id` value for `zellij action dump-screen`,
// preferring an explicit `pane_id` string or formatting numeric `id` as
// `terminal_<id>`.
func (p zellijPane) dumpPaneArg() string {
	if s := strings.TrimSpace(p.PaneID); s != "" {
		return s
	}
	if p.ID != nil {
		return "terminal_" + strconv.Itoa(*p.ID)
	}
	return ""
}

// paneStatusMeta returns the pane's rolled-up AgentStatus and the winning
// program_status app name and status title (if any), preferring Zellij 0.46+'s
// program_status[] (normalizing PascalCase state/kind to lowercase) and falling
// back to rawStatus for older shapes.
func (p zellijPane) paneStatusMeta() (*AgentStatus, string, string) {
	var stat *AgentStatus
	app := ""
	statusTitle := ""
	for _, ps := range p.ProgramStatus {
		psApp := strings.TrimSpace(ps.App)
		psTitle := strings.TrimSpace(ps.Title)
		if st, ok := newAgentStatus(strings.ToLower(ps.State), strings.ToLower(ps.Kind), ps.Msg); ok {
			next := higherStatus(stat, &st)
			if next != stat {
				if psApp != "" {
					app = psApp
				}
				if psTitle != "" {
					statusTitle = psTitle
				}
			} else {
				if app == "" && psApp != "" {
					app = psApp
				}
				if statusTitle == "" && psTitle != "" {
					statusTitle = psTitle
				}
			}
			stat = next
		} else {
			if app == "" && psApp != "" {
				app = psApp
			}
			if statusTitle == "" && psTitle != "" {
				statusTitle = psTitle
			}
		}
	}
	if stat != nil {
		return stat, app, statusTitle
	}
	return p.rawStatus.status(), app, statusTitle
}

// isZellijDefaultTabName reports whether name matches Zellij's auto-generated
// "Tab #<N>" default label.
func isZellijDefaultTabName(name string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(name), "Tab #")
	if !ok || rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// zellijCommandLabel extracts a clean process name from a Zellij pane_command
// (e.g. "/usr/local/bin/codex --full-auto" -> "codex", "-/bin/zsh" -> "zsh").
func zellijCommandLabel(cmd string) string {
	prog := strings.TrimPrefix(ProgramName(strings.TrimPrefix(strings.TrimSpace(cmd), "-")), "-")
	if prog == "" || prog == "." || prog == "/" {
		return ""
	}
	return normalizeTabLabel(prog)
}

// zellijPanes reads `zellij action list-panes --json`. Recent zellij prints a
// bare array; older builds wrap it in {"panes":[…]}.
func zellijPanes(out []byte) []zellijPane {
	panes, _ := zellijPanesErr(out)
	return panes
}

// zellijPanesErr reads `zellij action list-panes --json`, distinguishing a
// parsed (possibly empty) pane list from malformed output so the agent observer
// can skip a snapshot instead of blanking every tab. Recent zellij prints a
// bare array; older builds wrap it in {"panes":[...]}.
func zellijPanesErr(out []byte) ([]zellijPane, error) {
	var arr []zellijPane
	if err := json.Unmarshal(out, &arr); err == nil {
		return arr, nil
	}
	var wrapped struct {
		Panes []zellijPane `json:"panes"`
	}
	if err := json.Unmarshal(out, &wrapped); err == nil {
		return wrapped.Panes, nil
	}
	return nil, errors.New("zellij: malformed list-panes output")
}

// Tabs lists zellij's tabs — one per tab_id, in first-seen order — and the
// focused pane's folder. Zellij tabs have no workspace, so that field stays
// empty.
func (zellijMuxer) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	out, err := runContext(ctx, "zellij", zellijArgs(q.Shell, "list-panes", "--json")...)
	if err != nil {
		return nil, "", err
	}
	panes, perr := zellijPanesErr(out)
	tabs, cwd := zellijTabsParse(panes)
	return tabs, cwd, perr
}

// zellijTabsParse folds zellij's non-plugin panes into tabs — one per tab_id,
// in first-seen order — with each tab's OSC 7501 status rolled up from its
// panes (blocked > error > working > done > idle), and returns the focused
// pane's folder. Zellij tabs have no workspace, so that field stays empty. A
// zellij version that reports no status leaves every tab's status nil, never
// guessed.
func zellijTabsParse(panes []zellijPane) ([]Tab, string) {
	type tabAcc struct {
		tab         Tab
		rawTabName  string
		agent       string
		statusTitle string
		focusedCmd  string
		firstCmd    string
		rawCwd      string
	}
	var accs []tabAcc
	at := map[int]int{}
	cwd := ""
	for _, p := range panes {
		if p.IsPlugin {
			continue
		}
		i, ok := at[p.TabID]
		if !ok {
			accs = append(accs, tabAcc{
				tab:        Tab{ID: strconv.Itoa(p.TabID)},
				rawTabName: p.TabName,
			})
			i = len(accs) - 1
			at[p.TabID] = i
		}
		if st, app, stTitle := p.paneStatusMeta(); st != nil {
			next := higherStatus(accs[i].tab.Status, st)
			if next != accs[i].tab.Status {
				if app != "" {
					accs[i].agent = app
				}
				if stTitle != "" {
					accs[i].statusTitle = stTitle
				}
			} else {
				if accs[i].agent == "" && app != "" {
					accs[i].agent = app
				}
				if accs[i].statusTitle == "" && stTitle != "" {
					accs[i].statusTitle = stTitle
				}
			}
			accs[i].tab.Status = next
		} else {
			if accs[i].agent == "" && app != "" {
				accs[i].agent = app
			}
			if accs[i].statusTitle == "" && stTitle != "" {
				accs[i].statusTitle = stTitle
			}
		}
		if cmd := zellijCommandLabel(p.PaneCommand); cmd != "" {
			if accs[i].firstCmd == "" {
				accs[i].firstCmd = cmd
			}
			if p.Focused {
				accs[i].focusedCmd = cmd
			}
		}
		rawDir := firstNonEmpty(strings.TrimSpace(p.Cwd), strings.TrimSpace(p.CwdAlt))
		if rawDir != "" && (p.Focused || accs[i].rawCwd == "") {
			accs[i].rawCwd = rawDir
		}
		d := firstNonEmpty(dir(p.Cwd), dir(p.CwdAlt))
		if d != "" && (p.Focused || accs[i].tab.paneCwd == "") {
			accs[i].tab.paneCwd = d
		}
		if !p.Focused {
			continue
		}
		accs[i].tab.Active = true
		if d != "" {
			cwd = d
		}
	}
	home := homeDir()
	tabs := make([]Tab, len(accs))
	for i, a := range accs {
		explicit := ""
		if name := normalizeTabLabel(a.rawTabName); name != "" && !isZellijDefaultTabName(name) {
			explicit = name
		}
		cmd := firstNonEmpty(a.focusedCmd, a.firstCmd)
		rawCwd := firstNonEmpty(a.tab.paneCwd, a.rawCwd)
		labelIn := tabLabelInput{
			ExplicitName:   explicit,
			StatusTitle:    a.statusTitle,
			Agent:          a.agent,
			Foreground:     cmd,
			Cwd:            rawCwd,
			WorkspaceLabel: workspaceLabelForDir(rawCwd, home),
			HomeDir:        home,
			Fallback:       firstNonEmpty(a.rawTabName, a.tab.ID),
		}
		a.tab.Title = resolveTabTitle(labelIn)
		a.tab.App = resolveTabApp(labelIn)
		tabs[i] = a.tab
	}
	return tabs, cwd
}

func (zellijMuxer) SelectTab(ctx context.Context, q Query, id string) (string, error) {
	return q.Unit, runMuxer(ctx, "zellij", zellijArgs(q.Shell, "go-to-tab-by-id", id)...)
}

func (zellijMuxer) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.Unit, err
	}
	args := []string{"new-tab"}
	if d := dir(strings.TrimSpace(opts.Cwd)); d != "" {
		args = append(args, "--cwd", d)
	}
	if len(argv) > 0 {
		args = append(args, "--")
		args = append(args, argv...)
	}
	return q.Unit, runMuxer(ctx, "zellij", zellijArgs(q.Shell, args...)...)
}

func (zellijMuxer) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	return q.Unit, runMuxer(ctx, "zellij", zellijArgs(q.Shell, "close-tab-by-id", id)...)
}

// zellijCaptureRank scores a pane for alert screen capture so a tab with
// multiple split panes captures the alertable pane (`blocked` > `error` >
// other), breaking ties by focus and then first seen.
func zellijCaptureRank(st *AgentStatus) int {
	if st == nil {
		return 0
	}
	switch st.State {
	case "blocked":
		return 2
	case "error":
		return 1
	default:
		return 0
	}
}

func zellijPickCapturePane(panes []zellijPane, tabID int) string {
	bestArg := ""
	bestRank := -1
	bestFocused := false
	for _, p := range panes {
		if p.IsPlugin || p.TabID != tabID {
			continue
		}
		arg := p.dumpPaneArg()
		if arg == "" {
			continue
		}
		st, _, _ := p.paneStatusMeta()
		rank := zellijCaptureRank(st)
		if bestArg == "" || rank > bestRank || (rank == bestRank && p.Focused && !bestFocused) {
			bestArg = arg
			bestRank = rank
			bestFocused = p.Focused
		}
	}
	return bestArg
}

// CaptureScreen implements ScreenCapturer by resolving the tab's winning
// non-plugin pane via `list-panes --json` and dumping its viewport via
// `zellij action dump-screen -p <pane_id>`.
func (zellijMuxer) CaptureScreen(ctx context.Context, q Query, id string) (string, error) {
	tabID, err := strconv.Atoi(id)
	if err != nil {
		return "", fmt.Errorf("zellij: invalid tab id %q", id)
	}
	out, err := runContext(ctx, "zellij", zellijArgs(q.Shell, "list-panes", "--json")...)
	if err != nil {
		return "", err
	}
	panes, err := zellijPanesErr(out)
	if err != nil {
		return "", err
	}
	paneArg := zellijPickCapturePane(panes, tabID)
	if paneArg == "" {
		return "", fmt.Errorf("zellij: no capturable pane for tab %q", id)
	}
	screen, err := runContext(ctx, "zellij", zellijArgs(q.Shell, "dump-screen", "-p", paneArg)...)
	if err != nil {
		return "", err
	}
	return string(screen), nil
}

// CurrentSize implements SizeQuerier by computing the bounding box of
// non-plugin panes on the focused tab via `zellij action list-panes --json`.
func (zellijMuxer) CurrentSize(ctx context.Context, q Query) (int, int) {
	out, err := runContext(ctx, "zellij", zellijArgs(q.Shell, "list-panes", "--json")...)
	if err != nil {
		return 0, 0
	}
	panes, err := zellijPanesErr(out)
	if err != nil || len(panes) == 0 {
		return 0, 0
	}
	focusedTab := -1
	for _, p := range panes {
		if !p.IsPlugin && p.Focused {
			focusedTab = p.TabID
			break
		}
	}
	if focusedTab < 0 {
		for _, p := range panes {
			if !p.IsPlugin {
				focusedTab = p.TabID
				break
			}
		}
	}
	if focusedTab < 0 {
		return 0, 0
	}
	maxCols, maxRows := 0, 0
	for _, p := range panes {
		if p.IsPlugin || p.TabID != focusedTab || p.PaneColumns <= 0 || p.PaneRows <= 0 {
			continue
		}
		if right := p.PaneX + p.PaneColumns; right > maxCols {
			maxCols = right
		}
		if bottom := p.PaneY + p.PaneRows; bottom > maxRows {
			maxRows = bottom
		}
	}
	return maxCols, maxRows
}
