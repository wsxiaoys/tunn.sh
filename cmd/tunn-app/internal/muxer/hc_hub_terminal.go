package muxer

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// hcStatus is one OSC 7501 status record from herdr-core's Terminal API.
type hcStatus struct {
	State    string `json:"state"`
	Kind     string `json:"kind"`
	Msg      string `json:"msg"`
	App      string `json:"app"`
	Title    string `json:"title"`
	Progress *uint8 `json:"progress"`
}

// hcForeground is the live foreground process metadata reported by herdr-core.
type hcForeground struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}

// hcTerminal mirrors herdr-core's Terminal object returned by events.subscribe,
// terminal.list, terminal.get, terminal.run, and terminal.attach.
type hcTerminal struct {
	Address    string              `json:"address"`
	Name       string              `json:"name"`
	Title      string              `json:"title"`
	Agent      string              `json:"agent"`
	Template   string              `json:"template"`
	Argv       []string            `json:"argv"`
	Cwd        string              `json:"cwd"`
	State      string              `json:"state"`
	Keep       bool                `json:"keep"`
	Labels     map[string]string   `json:"labels"`
	Cols       uint16              `json:"cols"`
	Rows       uint16              `json:"rows"`
	PID        *uint32             `json:"pid"`
	Reason     string              `json:"reason"`
	ExitCode   *int32              `json:"exit_code"`
	Signal     *int32              `json:"signal"`
	Turn       uint64              `json:"turn"`
	Reported   bool                `json:"reported"`
	Status     *hcStatus           `json:"status"`
	StatusMs   *uint64             `json:"status_ms"`
	Records    map[string]hcStatus `json:"records"`
	Foreground *hcForeground       `json:"foreground"`
}

func cloneHCTerminal(t *hcTerminal) *hcTerminal {
	if t == nil {
		return nil
	}
	cp := *t
	if len(t.Argv) > 0 {
		cp.Argv = append([]string(nil), t.Argv...)
	}
	if len(t.Labels) > 0 {
		cp.Labels = make(map[string]string, len(t.Labels))
		for k, v := range t.Labels {
			cp.Labels[k] = v
		}
	}
	if t.PID != nil {
		v := *t.PID
		cp.PID = &v
	}
	if t.ExitCode != nil {
		v := *t.ExitCode
		cp.ExitCode = &v
	}
	if t.Signal != nil {
		v := *t.Signal
		cp.Signal = &v
	}
	if t.Status != nil {
		st := *t.Status
		if t.Status.Progress != nil {
			p := *t.Status.Progress
			st.Progress = &p
		}
		cp.Status = &st
	}
	if t.StatusMs != nil {
		v := *t.StatusMs
		cp.StatusMs = &v
	}
	if len(t.Records) > 0 {
		cp.Records = make(map[string]hcStatus, len(t.Records))
		for k, v := range t.Records {
			if v.Progress != nil {
				p := *v.Progress
				v.Progress = &p
			}
			cp.Records[k] = v
		}
	}
	if t.Foreground != nil {
		fg := *t.Foreground
		if len(t.Foreground.Argv) > 0 {
			fg.Argv = append([]string(nil), t.Foreground.Argv...)
		}
		cp.Foreground = &fg
	}
	return &cp
}

// hcTerminalLocal reports whether address refers to a local terminal rather
// than a slash-qualified remote-machine mirror (e.g. "workstation-a/t67").
func hcTerminalLocal(address string) bool {
	return address != "" && !strings.Contains(address, "/")
}

func hcTerminalLive(t *hcTerminal) bool {
	return t != nil && hcTerminalLocal(t.Address) && (t.State == "" || t.State == "live")
}

func hcTerminalLabelInput(t *hcTerminal, statusTitle, statusApp string) tabLabelInput {
	if t == nil {
		return tabLabelInput{}
	}
	fgName := ""
	fgCwd := ""
	if t.Foreground != nil {
		fgName = normalizeTabLabel(strings.TrimPrefix(strings.TrimSpace(t.Foreground.Name), "-"))
		fgCwd = strings.TrimSpace(t.Foreground.Cwd)
	}
	argvName := ""
	if len(t.Argv) > 0 {
		if a := strings.TrimPrefix(strings.TrimSpace(t.Argv[0]), "-"); a != "" {
			if prog := strings.TrimPrefix(ProgramName(a), "-"); prog != "" && prog != "." && prog != "/" {
				argvName = normalizeTabLabel(prog)
			}
		}
	}
	rawCwd := firstNonEmpty(fgCwd, strings.TrimSpace(t.Cwd))
	home := homeDir()
	return tabLabelInput{
		ExplicitName:   t.Name,
		StatusTitle:    statusTitle,
		TerminalTitle:  t.Title,
		Agent:          firstNonEmpty(statusApp, t.Agent, t.Template),
		Foreground:     fgName,
		Shell:          argvName,
		Cwd:            rawCwd,
		AltCwd:         strings.TrimSpace(t.Cwd),
		WorkspaceLabel: workspaceLabelForDir(rawCwd, home),
		HomeDir:        home,
		Fallback:       t.Address,
	}
}

// hcTerminalForeground extracts optional foreground process metadata from an
// hcTerminal, cloning slices so callers never alias hub state.
func hcTerminalForeground(t *hcTerminal) *ForegroundProcess {
	if t == nil {
		return nil
	}
	var pid int
	var name string
	var argv []string
	var cwd string
	if t.Foreground != nil {
		pid = t.Foreground.PID
		name = strings.TrimSpace(t.Foreground.Name)
		if len(t.Foreground.Argv) > 0 {
			argv = append([]string(nil), t.Foreground.Argv...)
		}
		cwd = strings.TrimSpace(t.Foreground.Cwd)
	}
	if pid == 0 && t.PID != nil {
		pid = int(*t.PID)
	}
	if len(argv) == 0 && len(t.Argv) > 0 {
		argv = append([]string(nil), t.Argv...)
	}
	if name == "" && len(argv) > 0 {
		if prog := strings.TrimPrefix(ProgramName(strings.TrimPrefix(strings.TrimSpace(argv[0]), "-")), "-"); prog != "" && prog != "." && prog != "/" {
			name = prog
		}
	}
	if cwd == "" {
		cwd = strings.TrimSpace(t.Cwd)
	}
	if pid <= 0 && name == "" && len(argv) == 0 && cwd == "" {
		return nil
	}
	return &ForegroundProcess{
		PID:  pid,
		Name: name,
		Argv: argv,
		Cwd:  cwd,
	}
}

// hcTerminalCwd prefers the live foreground process cwd over the initial cwd.
func hcTerminalCwd(t *hcTerminal) string {
	if t == nil {
		return ""
	}
	if t.Foreground != nil {
		if d := dir(t.Foreground.Cwd); d != "" {
			return d
		}
	}
	return dir(t.Cwd)
}

// hcTerminalStatusDetails folds both the root OSC 7501 status and all keyed
// records via higherStatus, preserving full state, kind, msg, progress,
// StatusMs -> Since, plus the winning status title and app.
func hcTerminalStatusDetails(t *hcTerminal) (*AgentStatus, string, string) {
	if t == nil {
		return nil, "", ""
	}
	var acc statusAccumulator
	fold := func(src hcStatus) {
		var stPtr *AgentStatus
		if st, ok := newAgentStatus(src.State, src.Kind, src.Msg); ok {
			st.Progress = normalizeProgress(src.Progress)
			stPtr = &st
		}
		acc.add(stPtr, src.App, src.Title)
	}
	if t.Status != nil {
		fold(*t.Status)
	}
	if len(t.Records) > 0 {
		keys := make([]string, 0, len(t.Records))
		for k := range t.Records {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fold(t.Records[k])
		}
	}
	if acc.status != nil && t.StatusMs != nil && *t.StatusMs > 0 {
		acc.status.Since = time.UnixMilli(int64(*t.StatusMs)).UTC().Format(time.RFC3339)
	}
	return acc.status, acc.title, acc.app
}

type hcNotification struct {
	method string
	params json.RawMessage
}
