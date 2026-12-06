package node

import (
	"context"
	"encoding/json"
	"strings"
)

// hcMuxer drives herdr-core (hc), herdr's headless runtime. Unlike the TUI
// muxers, hc has a flat machine × terminal model: no tabs, workspaces, panes,
// or shared focus. Agent status comes from OSC 7501 only, never guessed from
// screen text.
type hcMuxer struct{}

func (hcMuxer) Name() string { return "hc" }

// AttachCmd returns the id-less attach form, which is hc's own terminal picker;
// a client that already picked a terminal supplies its address separately.
func (hcMuxer) AttachCmd() string { return "hc attach" }

// ensureAttachUnit implements attachUnitEnsurer: an interactive hc attach must
// always land inside a concrete terminal, never hc's id-less picker. When hc
// has no terminals yet, it creates one in the background (`hc run --bg`) and
// re-lists. It then returns a concrete `<hc> attach <id>` command targeting
// q.unit if it matches a listed terminal, else the first listed terminal. It
// returns "" only on failure (or if the listing is still empty after create).
func (h hcMuxer) ensureAttachUnit(ctx context.Context, q muxQuery) (string, error) {
	tabs, _, err := h.Tabs(ctx, q)
	if err != nil {
		return "", nil
	}
	if len(tabs) == 0 {
		if err := runMuxer(ctx, "hc", "run", "--bg"); err != nil {
			return "", nil
		}
		tabs, _, err = h.Tabs(ctx, q)
		if err != nil {
			return "", nil
		}
	}
	if len(tabs) == 0 {
		return "", nil
	}
	id := ""
	if q.unit != "" {
		for _, t := range tabs {
			if t.ID == q.unit {
				id = t.ID
				break
			}
		}
	}
	if id == "" {
		id = tabs[0].ID
	}
	if id == "" {
		return "", nil
	}
	return h.attachCommand(q, id), nil
}

// attachCommand implements attachRetargeter: it builds the shell command that
// attaches to terminal id, preserving the program path from q.shell (defaulting
// to "hc") and quoting id only when it is not a plain safe shell token.
func (hcMuxer) attachCommand(q muxQuery, id string) string {
	prog := "hc"
	if fields := strings.Fields(q.shell); len(fields) > 0 {
		prog = fields[0]
	}
	return prog + " attach " + shellQuoteToken(id)
}

// shellQuoteToken returns s unchanged when it consists solely of shell-safe
// token characters, or wraps it in POSIX single quotes otherwise.
func shellQuoteToken(s string) string {
	if s == "" {
		return "''"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		safe := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':' || c == '/' || c == '@' || c == '+' || c == '%'
		if !safe {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

// StripEnv drops hc's nesting markers (HC_TERMINAL_ID, HC_SCOPE, etc.) so a
// child terminal started by a daemon running inside hc does not inherit the
// parent terminal's identity.
func (hcMuxer) StripEnv(key string) bool {
	return strings.HasPrefix(key, "HC_")
}

func (hcMuxer) ChildEnv() []string { return nil }

// Cwd returns "" because hc has no focused pane to query; the picked unit's
// own cwd comes back from Tabs, and termState falls back to procTermCwd.
func (hcMuxer) Cwd(context.Context, muxQuery) string { return "" }

// hcTerminalRow is one entry of `hc ls --json`. Note that `state` in hc's
// listing is the terminal's lifecycle ("live" / "finished"), not OSC 7501
// agent status, so it is intentionally not decoded here; `status` holds the
// collapsed 7501 state string and is absent when the program never reported.
type hcTerminalRow struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	Title   string `json:"title"`
	Agent   string `json:"agent"`
	Cwd     string `json:"cwd"`
	Status  string `json:"status"`
}

// Tabs lists hc's terminals as flat units (empty Workspace). Because hc has no
// shared focus, Active simply follows the session's remembered pick (q.unit).
//
// `hc ls --json` collapses OSC 7501 status to a bare state string, dropping
// `kind`. Because `kind` is only meaningful for "blocked" (and hc drops `msg`
// even in full records), `hc get <address> --json` is forked only for blocked
// terminals so non-blocked rows never pay an extra process.
func (hcMuxer) Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error) {
	out, err := runContext(ctx, "hc", "ls", "--json")
	if err != nil {
		return nil, "", err
	}
	var got struct {
		Terminals []hcTerminalRow `json:"terminals"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, "", err
	}
	if len(got.Terminals) == 0 {
		return nil, "", nil
	}

	tabs := make([]Tab, 0, len(got.Terminals))
	cwd := ""
	for _, row := range got.Terminals {
		active := q.unit != "" && row.Address == q.unit
		var st *AgentStatus
		if s, ok := newAgentStatus(row.Status, "", ""); ok {
			st = &s
			if s.State == "blocked" {
				if full := hcTerminalStatus(ctx, row.Address); full != nil {
					st = full
				}
			}
		}
		paneCwd := dir(row.Cwd)
		tabs = append(tabs, Tab{
			ID:      row.Address,
			Title:   firstNonEmpty(row.Name, row.Title, row.Agent, row.Address),
			Active:  active,
			Status:  st,
			paneCwd: paneCwd,
		})
		if q.needCwd && active {
			cwd = paneCwd
		}
	}
	return tabs, cwd, nil
}

// hcTerminalStatus reads one terminal's full record (`hc get <address> --json`)
// and decodes its nested OSC 7501 status object via rawStatus so `kind`
// survives. Returns nil if the lookup fails or carries no valid status.
func hcTerminalStatus(ctx context.Context, address string) *AgentStatus {
	out, err := runContext(ctx, "hc", "get", address, "--json")
	if err != nil {
		return nil
	}
	var raw rawStatus
	if json.Unmarshal(out, &raw) != nil {
		return nil
	}
	return raw.status()
}

// SelectTab is the identity: hc has no shared focus verb, so the session
// remembers the client's picked terminal address and retargets the live PTY
// child via attachRetargeter.
func (hcMuxer) SelectTab(_ context.Context, _ muxQuery, id string) (string, error) {
	return id, nil
}

// NewTab starts a new background terminal in hc (`hc run --bg --json
// [--cwd <dir>] [cmd]`). An empty harness starts the machine's own shell; when
// workspace names an existing directory it is passed via --cwd. Returns the
// newly created terminal's address parsed from stdout so session.tabAction
// updates selectedUnit and retargets the live PTY attach to it (falling back
// to q.unit if stdout cannot be decoded).
func (hcMuxer) NewTab(ctx context.Context, q muxQuery, workspace, harness string) (string, error) {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return q.unit, err
	}
	args := []string{"run", "--bg", "--json"}
	if d := dir(strings.TrimSpace(workspace)); d != "" {
		args = append(args, "--cwd", d)
	}
	if cmd != "" {
		args = append(args, cmd)
	}
	out, err := runContextDir(ctx, homeDir(), "hc", args...)
	if err != nil {
		return q.unit, err
	}
	if addr := hcCreatedAddress(out); addr != "" {
		return addr, nil
	}
	return q.unit, nil
}

// hcCreatedAddress extracts the created terminal's address from `hc run --bg
// --json` output, returning "" when absent or malformed.
func hcCreatedAddress(out []byte) string {
	var resp struct {
		Address string `json:"address"`
	}
	if json.Unmarshal(out, &resp) != nil {
		return ""
	}
	return resp.Address
}

// CloseTab ends the terminal's program via `hc kill <id>`. Closing a non-active
// terminal preserves the remembered pick; closing the active terminal (or when
// no pick is recorded yet) returns the surviving neighbour address (or "" when
// none remain) so session.tabAction retargets runMuxAttach instead of dropping
// the SSH session.
func (h hcMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	closingActive := q.unit == "" || id == q.unit
	nextUnit := ""
	if closingActive {
		nextUnit = h.fallbackUnit(ctx, q, id)
	}
	if err := runMuxer(ctx, "hc", "kill", id); err != nil {
		return q.unit, err
	}
	if !closingActive {
		return q.unit, nil
	}
	return nextUnit, nil
}

// fallbackUnit implements unitFallbacker: picks a surviving hc terminal when
// the attached terminal exits so runMuxAttach stays alive while other tabs
// remain.
func (hcMuxer) fallbackUnit(ctx context.Context, _ muxQuery, closedUnit string) string {
	out, err := runContext(ctx, "hc", "ls", "--json")
	if err != nil {
		return ""
	}
	var got struct {
		Terminals []hcTerminalRow `json:"terminals"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	ids := make([]string, 0, len(got.Terminals))
	for _, row := range got.Terminals {
		if row.Address != "" {
			ids = append(ids, row.Address)
		}
	}
	return neighbourUnit(ids, closedUnit)
}
