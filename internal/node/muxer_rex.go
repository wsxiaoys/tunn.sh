package node

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"
)

// rexMuxer drives rex (Superlogical), a headless terminal core. Unlike the TUI
// muxers, rex has a flat block model for tunn.sh: its window/layout tree is
// deliberately not mirrored, so every block is surfaced as a top-level unit
// with an empty Workspace. Agent status comes from OSC 7501 via `rex do`
// (`program_status`), never guessed from screen text.
type rexMuxer struct{}

// rexSampleBudget bounds a single `rex do` snapshot poll, which enumerates
// every session, block, and program_status record in one exec (within rex's
// 10s CLI request timeout).
const rexSampleBudget = 8 * time.Second

func (rexMuxer) sampleBudget() time.Duration { return rexSampleBudget }

func (rexMuxer) Name() string { return "rex" }

// AttachCmd returns the attach form offered in the install picker. rex's own
// CLI `rex attach` is print-only, so the node intercepts it via protoSource
// and opens an in-process WebSocket stream instead of exec'ing the CLI.
func (rexMuxer) AttachCmd() string { return "rex attach" }

// ensureAttachUnit implements attachUnitEnsurer: scopes to the target session
// (`rexSessionFlag(q.shell)`, or `Sessions[0]` from `rex ls --json` when
// unset — matching rexResolveTarget). When there are no sessions at all, it
// creates one (`rex new`, which opens a window with a shell terminal); when
// the target session exists with zero blocks, it opens an unfocused window
// (`rex window new -s <session> --focus=false`) so an interactive proto attach
// has a block to open. When the target session already has a block — or on any
// error — it does nothing. Always returns "" because rex attaches in-process.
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
	if sess == "" {
		_ = runMuxer(ctx, "rex", "new")
		return "", nil
	}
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
	_ = runMuxer(ctx, "rex", "window", "new", "-s", sess, "--focus=false")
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

// rexSnapshotScript is run via `rex do -e <script> --json` to fetch every
// session, block, and OSC 7501 program_status record in a single connection.
const rexSnapshotScript = `-- tunn.sh agent-state snapshot for the rex node sampler.
--
-- Emitted in one "rex do -e <this> --json" exec so the poll costs one process
-- and one connection regardless of block count (the per-block program_status
-- fan-out it replaces was 1 + sessions + blocks serial CLI execs).
--
-- Contract:
--   rex.call("session.list")               -> {sessions=[{session_id,label}]}
--   rex.session.attach{session_id=sid}     -> REQUIRED before reading a session's
--     view: without it rex.session.view fails "stream is not attached to session
--     <sid>" (409/conflict). The attach leaves no lingering client once the
--     script exits, so it is kept on purpose -- do not remove it.
--   rex.session.view{session_id=sid}       -> {windows=[{layers=[{blocks=[...]}]}]}
--   rex.block.call("com.superlogical.terminal","program_status",
--                  {session_id=sid, block_id=bid}) -> {records=[...]}
--
-- rex.session_id / rex.block_id are nil in a standalone rex do run, so every id
-- is passed explicitly. Every call returns (result, err); a failed per-block
-- call degrades that block to no records (nil status), while a failed session
-- enumeration raises so the node skips the poll instead of publishing a
-- snapshot with every status missing.
--
-- Order is deterministic: the API's own arrays are walked with ipairs (never
-- pairs over a map), so two identical polls produce byte-equal arrays.

local sessions, serr = rex.call("session.list")
if sessions == nil then
  error("session.list failed: " .. tostring(serr))
end

local out = { sessions = {} }
for _, s in ipairs(sessions.sessions or {}) do
  local sid = s.session_id
  local _, aerr = rex.session.attach({ session_id = sid })
  if aerr then
    error("attach " .. tostring(sid) .. " failed: " .. tostring(aerr))
  end
  local view, verr = rex.session.view({ session_id = sid })
  if view == nil then
    error("session.view " .. tostring(sid) .. " failed: " .. tostring(verr))
  end
  local entry = { session_id = sid, blocks = {} }
  for _, w in ipairs(view.windows or {}) do
    for _, l in ipairs(w.layers or {}) do
      for _, b in ipairs(l.blocks or {}) do
        local records = {}
        local res = rex.block.call("com.superlogical.terminal", "program_status", {
          session_id = sid,
          block_id = b.block_id,
        })
        if res ~= nil and res.records ~= nil then
          records = res.records
        end
        entry.blocks[#entry.blocks + 1] = {
          block_id = b.block_id,
          label = b.label,
          records = records,
        }
      end
    end
  end
  out.sessions[#out.sessions + 1] = entry
end
return out`

// rexList decodes a JSON array while accepting Lua's empty-table serialization
// (`{}`) and `null` as an empty slice.
type rexList[T any] []T

func (l *rexList[T]) UnmarshalJSON(b []byte) error {
	t := bytes.TrimSpace(b)
	if len(t) == 0 || string(t) == "null" || string(t) == "{}" {
		*l = nil
		return nil
	}
	var items []T
	if err := json.Unmarshal(t, &items); err != nil {
		return err
	}
	*l = items
	return nil
}

type rexSnapshot struct {
	Sessions rexList[rexSnapshotSession] `json:"sessions"`
}

type rexSnapshotSession struct {
	SessionID string                    `json:"session_id"`
	Blocks    rexList[rexSnapshotBlock] `json:"blocks"`
}

type rexSnapshotBlock struct {
	BlockID string             `json:"block_id"`
	Label   string             `json:"label"`
	Records rexList[rawStatus] `json:"records"`
}

// Tabs lists rex's blocks across all sessions as flat units (empty Workspace)
// in one `rex do` snapshot exec that enumerates sessions, views, and each
// block's OSC 7501 program_status records. Because rex's own focus is
// deliberately dropped, Active simply follows the session's remembered pick
// (q.unit).
func (rexMuxer) Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error) {
	out, err := runContext(ctx, "rex", "do", "-e", rexSnapshotScript, "--json")
	if err != nil {
		return nil, "", err
	}
	var snap rexSnapshot
	if err := json.Unmarshal(out, &snap); err != nil {
		return nil, "", err
	}

	var tabs []Tab
	for _, sess := range snap.Sessions {
		for _, row := range sess.Blocks {
			var status *AgentStatus
			for _, rec := range row.Records {
				if st := rec.status(); st != nil {
					status = higherStatus(status, st)
				}
			}
			tabs = append(tabs, Tab{
				ID:     row.BlockID,
				Title:  firstNonEmpty(row.Label, row.BlockID),
				Active: q.unit != "" && row.BlockID == q.unit,
				Status: status,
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

// SelectTab is the identity: rex's own focus is deliberately dropped, so the
// session simply remembers the client's picked block ID (and session.tabAction
// retargets any active protoSource stream to it).
func (rexMuxer) SelectTab(_ context.Context, _ muxQuery, id string) (string, error) {
	return id, nil
}

// NewTab starts a new unfocused terminal window in rex: `rex window new -s
// <session> --json --focus=false [-- COMMAND]` when a session exists (scoped
// to --shell or the active/hosted block), or `rex new --json [-- COMMAND]`
// when no session exists yet. `rex run` requires `-- COMMAND`, whereas `rex
// new` and `rex window new` default to the user's shell when no command is
// given. Workspace is ignored because rex blocks are surfaced flat. Clears the
// remembered pick so no stale selection lingers.
func (rexMuxer) NewTab(ctx context.Context, q muxQuery, _, harness string) (string, error) {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return q.unit, err
	}
	sess := rexSessionFlag(q.shell)
	if sess == "" {
		sess = rexFindBlockSession(ctx, firstNonEmpty(q.unit, envLookup("REX_BLOCK")))
	}
	var args []string
	if sess != "" {
		args = []string{"window", "new", "-s", sess, "--json", "--focus=false"}
	} else {
		args = []string{"new", "--json"}
	}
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
