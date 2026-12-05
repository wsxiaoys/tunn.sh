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

// AttachCmd returns the attach form offered in the install picker. rex's own
// CLI `rex attach` is print-only, so the node intercepts it via protoSource
// and opens an in-process WebSocket stream instead of exec'ing the CLI.
func (rexMuxer) AttachCmd() string { return "rex attach" }

// ensureAttachUnit implements attachUnitEnsurer: scopes to the target session
// (`rexSessionFlag(q.shell)`, or `Sessions[0]` from `rex ls --json` when
// unset — matching rexResolveTarget). When that session has zero blocks (or
// there are no sessions at all), it creates one (`rex run [-s <session>]
// --focus=false`) so an interactive proto attach has a block to open. When the
// target session already has a block — or on any error — it does nothing.
// Always returns "" because rex attaches in-process.
func (rexMuxer) ensureAttachUnit(ctx context.Context, q muxQuery) (string, error) {
	sess := rexSessionFlag(q.shell)
	if sess == "" {
		out, err := runContext(ctx, "rex", "ls", "--json")
		if err != nil {
			return "", nil
		}
		var sessions struct {
			Sessions []rexSessionRow `json:"sessions"`
		}
		if err := json.Unmarshal(out, &sessions); err != nil {
			return "", nil
		}
		if len(sessions.Sessions) > 0 {
			sess = sessions.Sessions[0].SessionID
		}
	}
	if sess != "" {
		bout, err := runContext(ctx, "rex", "block", "ls", "-s", sess, "--json")
		if err != nil {
			return "", nil
		}
		var blocks struct {
			Blocks []rexBlockRow `json:"blocks"`
		}
		if err := json.Unmarshal(bout, &blocks); err != nil {
			return "", nil
		}
		if len(blocks.Blocks) > 0 {
			return "", nil
		}
	}
	args := []string{"run"}
	if sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, "--focus=false")
	_ = runMuxer(ctx, "rex", args...)
	return "", nil
}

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

// source opens an in-process terminal stream for unit id (or $REX_BLOCK, or
// the first block in the target session) over rex's local Unix socket.
func (rexMuxer) source(ctx context.Context, q muxQuery, id string) (protoStream, error) {
	sock, err := rexSocketPath()
	if err != nil {
		return nil, err
	}
	wantBlock := firstNonEmpty(id, q.unit, envLookup("REX_BLOCK"))
	wantSession := rexSessionFlag(q.shell)
	return openRexTarget(ctx, sock, wantSession, wantBlock)
}

// rexSessionFlag extracts a target session from a --shell command line
// (`rex attach -s <sess>`, `rex attach --session <sess>`, `--session=<sess>`),
// or "" when none is specified.
func rexSessionFlag(shell string) string {
	fields := strings.Fields(shell)
	if len(fields) < 2 || programName(fields[0]) != "rex" {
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
		}
	}
	return ""
}

// rexFindBlockSession resolves the session ID owning blockID via `rex ls` and
// `rex block ls`, returning "" if it cannot be determined.
func rexFindBlockSession(ctx context.Context, blockID string) string {
	out, err := runContext(ctx, "rex", "ls", "--json")
	if err != nil {
		return ""
	}
	var sessions struct {
		Sessions []rexSessionRow `json:"sessions"`
	}
	if json.Unmarshal(out, &sessions) != nil || len(sessions.Sessions) == 0 {
		return ""
	}
	if blockID == "" {
		return sessions.Sessions[0].SessionID
	}
	for _, sess := range sessions.Sessions {
		bout, err := runContext(ctx, "rex", "block", "ls", "-s", sess.SessionID, "--json")
		if err != nil {
			continue
		}
		var blocks struct {
			Blocks []rexBlockRow `json:"blocks"`
		}
		if json.Unmarshal(bout, &blocks) != nil {
			continue
		}
		for _, row := range blocks.Blocks {
			if row.BlockID == blockID {
				return sess.SessionID
			}
		}
	}
	return ""
}

// rexBlockStatus reads one block's OSC 7501 status
// (`rex block call -s <session> -b <block> program_status`) and folds across
// all records via higherStatus so a later higher-priority record (e.g.
// blocked) is never hidden behind an earlier one. Returns nil if the lookup
// fails, records is empty, or no record carries a valid status.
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
	var acc *AgentStatus
	for _, rec := range resp.Records {
		if st := rec.status(); st != nil {
			acc = higherStatus(acc, st)
		}
	}
	return acc
}

// SelectTab is the identity: rex's own focus is deliberately dropped, so the
// session simply remembers the client's picked block ID (and session.tabAction
// retargets any active protoSource stream to it).
func (rexMuxer) SelectTab(_ context.Context, _ muxQuery, id string) (string, error) {
	return id, nil
}

// NewTab starts a new unfocused block in rex (`rex run [-s <session>] --json
// --focus=false [-- COMMAND]`), scoped to the session from --shell or the
// active/hosted block when resolvable. Workspace is ignored because rex blocks
// are surfaced flat. Clears the remembered pick so no stale selection lingers.
func (rexMuxer) NewTab(ctx context.Context, q muxQuery, _, harness string) (string, error) {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return q.unit, err
	}
	args := []string{"run"}
	sess := rexSessionFlag(q.shell)
	if sess == "" {
		sess = rexFindBlockSession(ctx, firstNonEmpty(q.unit, envLookup("REX_BLOCK")))
	}
	if sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, "--json", "--focus=false")
	if cmd != "" {
		args = append(args, "--", cmd)
	}
	if err := runMuxer(ctx, "rex", args...); err != nil {
		return q.unit, err
	}
	return "", nil
}

// CloseTab closes the block via `rex block close [-s <session>] <id>`, scoped
// to the session from --shell or the block's owning session when resolvable,
// and clears the remembered pick.
func (rexMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	args := []string{"block", "close"}
	sess := rexSessionFlag(q.shell)
	if sess == "" {
		sess = rexFindBlockSession(ctx, id)
	}
	if sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, id)
	if err := runMuxer(ctx, "rex", args...); err != nil {
		return q.unit, err
	}
	return "", nil
}
