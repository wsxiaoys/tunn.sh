package node

import (
	"context"
	"encoding/json"
	"errors"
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

func (zellijMuxer) TabProcs(context.Context, muxQuery, Tab) (int, []procInfo) {
	return 0, nil
}

// zellijSession extracts the target session name from a node --shell command,
// or "" when the command does not name one.
//
// Handled forms:
//   - zellij attach [-c|--create|-b|-f|...] <name>
//   - zellij a [-c|--create|-b|-f|...] <name>
//   - zellij -s <name> / zellij --session <name> / zellij --session=<name>
func zellijSession(shell string) string {
	fields := strings.Fields(shell)
	if len(fields) < 2 || programName(fields[0]) != "zellij" {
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
func (zellijMuxer) Cwd(ctx context.Context, q muxQuery) string {
	out, err := runContext(ctx, "zellij", zellijArgs(q.shell, "list-panes", "--json")...)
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
	Msg   string `json:"msg"`
}

// zellijPane is one entry of `zellij action list-panes --json`.
type zellijPane struct {
	TabID         int                   `json:"tab_id"`
	TabName       string                `json:"tab_name"`
	Focused       bool                  `json:"is_focused"`
	IsPlugin      bool                  `json:"is_plugin"`
	Cwd           string                `json:"pane_cwd"`
	CwdAlt        string                `json:"cwd"`
	PID           int                   `json:"pid"`
	PanePID       int                   `json:"pane_pid"`
	PaneCommand   string                `json:"pane_command"`
	ProgramStatus []zellijProgramStatus `json:"program_status"`
	rawStatus
}

// procID is the pane's process id, in whichever field the listing names it.
func (p zellijPane) procID() int {
	if p.PID > 0 {
		return p.PID
	}
	return p.PanePID
}

// paneStatus returns the pane's rolled-up AgentStatus, preferring Zellij
// 0.46+'s program_status[] (normalizing PascalCase state/kind to lowercase)
// and falling back to rawStatus for older shapes.
func (p zellijPane) paneStatus() *AgentStatus {
	var stat *AgentStatus
	for _, ps := range p.ProgramStatus {
		if st, ok := newAgentStatus(strings.ToLower(ps.State), strings.ToLower(ps.Kind), ps.Msg); ok {
			stat = higherStatus(stat, &st)
		}
	}
	if stat != nil {
		return stat
	}
	return p.rawStatus.status()
}

// paneHarness returns the display harness name reported on this pane,
// checking program_status[].app first (normalizing registered agents and
// passing unknown OSC 7501 app names through for read-only display) and
// falling back to pane_command.
func (p zellijPane) paneHarness() string {
	for _, ps := range p.ProgramStatus {
		if h := displayHarness(ps.App); h != "" {
			return h
		}
	}
	if fields := strings.Fields(p.PaneCommand); len(fields) > 0 {
		return classifyProc(fields[0], fields)
	}
	return ""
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
func (zellijMuxer) Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error) {
	out, err := runContext(ctx, "zellij", zellijArgs(q.shell, "list-panes", "--json")...)
	if err != nil {
		return nil, "", err
	}
	panes, perr := zellijPanesErr(out)
	tabs, cwd := zellijTabsParse(panes)
	return tabs, cwd, perr
}

// zellijTabsParse folds zellij's non-plugin panes into tabs — one per tab_id,
// in first-seen order — with each tab's OSC 7501 status rolled up from its
// panes (blocked > error > working > done > idle), harness populated from
// program_status[].app or pane_command when present, and returns the focused
// pane's folder. Zellij tabs have no workspace, so that field stays empty. A
// zellij version that reports no status leaves every tab's status nil, never
// guessed.
func zellijTabsParse(panes []zellijPane) ([]Tab, string) {
	var tabs []Tab
	at := map[int]int{}
	cwd := ""
	for _, p := range panes {
		if p.IsPlugin {
			continue
		}
		i, ok := at[p.TabID]
		if !ok {
			tabs = append(tabs, Tab{ID: strconv.Itoa(p.TabID), Title: p.TabName})
			i = len(tabs) - 1
			at[p.TabID] = i
		}
		if st := p.paneStatus(); st != nil {
			tabs[i].Status = higherStatus(tabs[i].Status, st)
		}
		if tabs[i].Harness == "" {
			if h := p.paneHarness(); h != "" {
				tabs[i].Harness = h
			}
		}
		tabs[i].panes = appendPanePID(tabs[i].panes, p.procID())
		if !p.Focused {
			continue
		}
		tabs[i].Active = true
		if d := dir(p.Cwd); d != "" {
			cwd = d
		} else if d := dir(p.CwdAlt); d != "" {
			cwd = d
		}
	}
	return tabs, cwd
}

func (zellijMuxer) SelectTab(ctx context.Context, q muxQuery, id string) (string, error) {
	return q.unit, runMuxer(ctx, "zellij", zellijArgs(q.shell, "go-to-tab-by-id", id)...)
}

func (zellijMuxer) NewTab(ctx context.Context, q muxQuery, _, harness string) (string, error) {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return q.unit, err
	}
	args := []string{"new-tab"}
	if cmd != "" {
		args = append(args, "--", cmd)
	}
	return q.unit, runMuxer(ctx, "zellij", zellijArgs(q.shell, args...)...)
}

func (zellijMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	return q.unit, runMuxer(ctx, "zellij", zellijArgs(q.shell, "close-tab-by-id", id)...)
}
