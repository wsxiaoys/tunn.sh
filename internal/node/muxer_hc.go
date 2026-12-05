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

// SelectTab is the identity: hc has no shared focus to move, so the session
// simply remembers the client's picked terminal address.
func (hcMuxer) SelectTab(_ context.Context, _ muxQuery, id string) (string, error) {
	return id, nil
}

// NewTab starts a new background terminal in hc (`hc run --bg [--cwd <dir>]
// [cmd]`). An empty harness starts the machine's own shell; when workspace
// names an existing directory it is passed via --cwd. Clears the remembered
// pick so no stale selection lingers.
func (hcMuxer) NewTab(ctx context.Context, q muxQuery, workspace, harness string) (string, error) {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return q.unit, err
	}
	args := []string{"run", "--bg"}
	if d := dir(strings.TrimSpace(workspace)); d != "" {
		args = append(args, "--cwd", d)
	}
	if cmd != "" {
		args = append(args, cmd)
	}
	if err := runMuxer(ctx, "hc", args...); err != nil {
		return q.unit, err
	}
	return "", nil
}

// CloseTab ends the terminal's program via `hc kill <id>` and clears the
// remembered pick only when the closed terminal was the picked one.
func (hcMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	if err := runMuxer(ctx, "hc", "kill", id); err != nil {
		return q.unit, err
	}
	if id == q.unit {
		return "", nil
	}
	return q.unit, nil
}
