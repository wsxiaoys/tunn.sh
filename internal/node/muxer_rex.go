package node

import (
	"context"
	"encoding/json"
	"strings"
)

// rexMuxer drives rex (Superlogical), a headless terminal core. Unlike the TUI
// muxers, rex has a flat block model for tunn.sh: its window/layout tree is
// deliberately not mirrored, so every block is surfaced as a top-level unit
// with an empty Workspace. Agent status comes from OSC 7501 via
// `rex block call ... program_status`, never guessed from screen text.
type rexMuxer struct{}

func (rexMuxer) Name() string { return "rex" }

// AttachCmd returns "" because rex has no interactive CLI attach client; it is
// therefore omitted from the install picker's --shell choices and recognised
// from its host environment markers instead.
func (rexMuxer) AttachCmd() string { return "" }

// StripEnv drops rex's nesting markers (REX_SERVER, REX_BLOCK, REX_BIN_DIR,
// etc.) so a child terminal started by a daemon running inside rex does not
// inherit the parent block's identity.
func (rexMuxer) StripEnv(key string) bool {
	return strings.HasPrefix(key, "REX_")
}

func (rexMuxer) ChildEnv() []string { return nil }

// hostEnv names the environment variables rex sets in every terminal block it
// opens, allowing activeMuxer to recognise a rex-hosted node without a --shell
// attach client.
func (rexMuxer) hostEnv() []string {
	return []string{"REX_SERVER", "REX_BLOCK"}
}

// Cwd returns "" because rex has no focused-pane query; termState falls back
// to procTermCwd.
func (rexMuxer) Cwd(context.Context, muxQuery) string { return "" }

// rexSessionRow is one entry of `rex ls --json`.
type rexSessionRow struct {
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}

// rexBlockRow is one entry of `rex block ls -s <session> --json`.
type rexBlockRow struct {
	BlockID string `json:"block_id"`
	Label   string `json:"label"`
}

// Tabs lists rex's blocks across all sessions as flat units (empty Workspace).
// `rex block ls --all --json` errors in rex 1.0.1 ("requires one session"), so
// Tabs first enumerates sessions with `rex ls --json`, then lists each
// session's blocks and queries each block's OSC 7501 program_status. Because
// rex's own focus is deliberately dropped, Active simply follows the session's
// remembered pick (q.unit).
func (rexMuxer) Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error) {
	out, err := runContext(ctx, "rex", "ls", "--json")
	if err != nil {
		return nil, "", err
	}
	var sessions struct {
		Sessions []rexSessionRow `json:"sessions"`
	}
	if err := json.Unmarshal(out, &sessions); err != nil {
		return nil, "", err
	}
	if len(sessions.Sessions) == 0 {
		return nil, "", nil
	}

	var tabs []Tab
	for _, sess := range sessions.Sessions {
		bout, err := runContext(ctx, "rex", "block", "ls", "-s", sess.SessionID, "--json")
		if err != nil {
			return nil, "", err
		}
		var blocks struct {
			Blocks []rexBlockRow `json:"blocks"`
		}
		if err := json.Unmarshal(bout, &blocks); err != nil {
			return nil, "", err
		}
		for _, row := range blocks.Blocks {
			tabs = append(tabs, Tab{
				ID:     row.BlockID,
				Title:  firstNonEmpty(row.Label, row.BlockID),
				Active: q.unit != "" && row.BlockID == q.unit,
				Status: rexBlockStatus(ctx, sess.SessionID, row.BlockID),
			})
		}
	}
	if len(tabs) == 0 {
		return nil, "", nil
	}
	return tabs, "", nil
}

// rexBlockStatus reads one block's OSC 7501 status
// (`rex block call -s <session> -b <block> program_status`) and decodes the
// first record via rawStatus so state, kind, and msg survive. Returns nil if
// the lookup fails, records is empty, or the record carries no valid status.
func rexBlockStatus(ctx context.Context, sessionID, blockID string) *AgentStatus {
	out, err := runContext(ctx, "rex", "block", "call", "-s", sessionID, "-b", blockID, "program_status")
	if err != nil {
		return nil
	}
	var resp struct {
		Records []rawStatus `json:"records"`
	}
	if json.Unmarshal(out, &resp) != nil || len(resp.Records) == 0 {
		return nil
	}
	return resp.Records[0].status()
}

// SelectTab is the identity: rex's own focus is deliberately dropped, so the
// session simply remembers the client's picked block ID.
func (rexMuxer) SelectTab(_ context.Context, _ muxQuery, id string) (string, error) {
	return id, nil
}

// NewTab starts a new unfocused block in rex (`rex run --json --focus=false
// [-- COMMAND]`). Workspace is ignored because rex blocks are surfaced flat.
// Clears the remembered pick so no stale selection lingers.
func (rexMuxer) NewTab(ctx context.Context, q muxQuery, _, harness string) (string, error) {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return q.unit, err
	}
	args := []string{"run", "--json", "--focus=false"}
	if cmd != "" {
		args = append(args, "--", cmd)
	}
	if err := runMuxer(ctx, "rex", args...); err != nil {
		return q.unit, err
	}
	return "", nil
}

// CloseTab closes the block via `rex block close <id>` and clears the
// remembered pick.
func (rexMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	if err := runMuxer(ctx, "rex", "block", "close", id); err != nil {
		return q.unit, err
	}
	return "", nil
}
