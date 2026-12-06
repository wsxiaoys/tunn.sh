package node

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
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

// Cwd returns "" because rex has no focused-pane query; the picked unit's
// own cwd comes back from Tabs, and termState falls back to procTermCwd.
func (rexMuxer) Cwd(context.Context, muxQuery) string { return "" }

// rexSessionRow is one entry of `rex ls --json`.
type rexSessionRow struct {
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}

// rexBlockRow is one entry of `rex block ls -s <session> --json`.
type rexBlockRow struct {
	BlockID     string `json:"block_id"`
	Label       string `json:"label"`
	CreatorName string `json:"creator_name"`
}

// rexSnapshotScript is run via `rex do -e <script> --json` to fetch every
// session, block, terminal title, running process (for title and cwd), and
// OSC 7501 program_status record in a single connection.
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
--   rex.session.view{session_id=sid}       -> {windows=[{label,layers=[{blocks=[...]}]}]}
--   rex.block.call("com.superlogical.terminal","program_status",
--                  {session_id=sid, block_id=bid}) -> {records=[...]}
--   rex.block.call("com.superlogical.terminal","title",
--                  {session_id=sid, block_id=bid}) -> {title=...}
--   rex.block.call("com.superlogical.terminal","process",
--                  {session_id=sid, block_id=bid}) -> {foreground=..., child=...}
--
-- rex.session_id / rex.block_id are nil in a standalone rex do run, so every id
-- is passed explicitly. Every call returns (result, err); a failed per-block
-- call degrades that field to empty/nil, while a failed session enumeration
-- raises so the node skips the poll instead of publishing a snapshot with
-- every status missing.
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
        local title = ""
        local tres = rex.block.call("com.superlogical.terminal", "title", {
          session_id = sid,
          block_id = b.block_id,
        })
        if tres ~= nil and tres.title ~= nil then
          title = tres.title
        end
        local proc = rex.block.call("com.superlogical.terminal", "process", {
          session_id = sid,
          block_id = b.block_id,
        })
        local fg = nil
        local child = nil
        if proc ~= nil then
          if proc.foreground ~= nil then
            fg = {
              name = proc.foreground.name,
              argv0 = proc.foreground.argv0,
              script = proc.foreground.script,
              cwd = proc.foreground.cwd,
            }
          end
          if proc.child ~= nil then
            child = {
              name = proc.child.name,
              argv0 = proc.child.argv0,
              script = proc.child.script,
              cwd = proc.child.cwd,
            }
          end
        end
        entry.blocks[#entry.blocks + 1] = {
          block_id = b.block_id,
          label = b.label,
          window_label = w.label,
          title = title,
          foreground = fg,
          child = child,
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

type rexSnapshotProcess struct {
	Name   string `json:"name"`
	Argv0  string `json:"argv0"`
	Script string `json:"script"`
	Cwd    string `json:"cwd"`
}

type rexSnapshotBlock struct {
	BlockID     string              `json:"block_id"`
	Label       string              `json:"label"`
	WindowLabel string              `json:"window_label"`
	Title       string              `json:"title"`
	Foreground  *rexSnapshotProcess `json:"foreground"`
	Child       *rexSnapshotProcess `json:"child"`
	Records     rexList[rawStatus]  `json:"records"`
}

// isRexAutoLabel reports whether label matches Rex's auto-generated
// "<prefix><8-hex>" default (e.g. "Window 2c9adc7b" or "Block 89abcdef").
func isRexAutoLabel(label, prefix string) bool {
	hex, ok := strings.CutPrefix(label, prefix)
	if !ok || len(hex) != 8 {
		return false
	}
	for i := 0; i < len(hex); i++ {
		c := hex[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isRexDefaultBlockLabel(label string) bool {
	return label == "" || label == "shell" || isRexAutoLabel(label, "Block ")
}

func isRexDefaultWindowLabel(label string) bool {
	return label == "" || isRexAutoLabel(label, "Window ")
}

// rexProcessLabel names a running process following Rex's process schema:
// script basename first, then argv0 (stripping a login-shell leading '-'),
// then the executable name.
func rexProcessLabel(p *rexSnapshotProcess) string {
	if p == nil {
		return ""
	}
	if s := strings.TrimSpace(p.Script); s != "" {
		if base := filepath.Base(s); base != "" && base != "." && base != "/" {
			return normalizeTabLabel(base)
		}
	}
	if a := strings.TrimPrefix(strings.TrimSpace(p.Argv0), "-"); a != "" {
		if prog := strings.TrimPrefix(programName(a), "-"); prog != "" && prog != "." && prog != "/" {
			return normalizeTabLabel(prog)
		}
	}
	if n := strings.TrimPrefix(strings.TrimSpace(p.Name), "-"); n != "" {
		return normalizeTabLabel(n)
	}
	return ""
}

// rexBlockTitle chooses a human-readable tab title for a rex block:
// custom block label (ignoring Rex's default "shell" / "Block <hex>"),
// terminal OSC title, custom window label (ignoring "Window <hex>"),
// foreground or child process name, and finally the raw label or block ID.
func rexBlockTitle(row rexSnapshotBlock) string {
	if lbl := normalizeTabLabel(row.Label); lbl != "" && !isRexDefaultBlockLabel(lbl) {
		return lbl
	}
	if title := normalizeTabLabel(row.Title); title != "" {
		return title
	}
	if wlbl := normalizeTabLabel(row.WindowLabel); wlbl != "" && !isRexDefaultWindowLabel(wlbl) {
		return wlbl
	}
	if proc := rexProcessLabel(row.Foreground); proc != "" {
		return proc
	}
	if proc := rexProcessLabel(row.Child); proc != "" {
		return proc
	}
	return firstNonEmpty(normalizeTabLabel(row.Label), row.BlockID)
}

func rexBlockCwd(row rexSnapshotBlock) string {
	if row.Foreground != nil {
		if d := dir(row.Foreground.Cwd); d != "" {
			return d
		}
	}
	if row.Child != nil {
		if d := dir(row.Child.Cwd); d != "" {
			return d
		}
	}
	return ""
}

// Tabs lists rex's blocks across all sessions as flat units (empty Workspace)
// in one `rex do` snapshot exec that enumerates sessions, views, and each
// block's terminal title, running process, and OSC 7501 program_status records.
// Because rex's own focus is deliberately dropped, Active simply follows the
// session's remembered pick (q.unit).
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
	cwd := ""
	for _, sess := range snap.Sessions {
		for _, row := range sess.Blocks {
			var status *AgentStatus
			for _, rec := range row.Records {
				if st := rec.status(); st != nil {
					status = higherStatus(status, st)
				}
			}
			active := q.unit != "" && row.BlockID == q.unit
			paneCwd := rexBlockCwd(row)
			tabs = append(tabs, Tab{
				ID:      row.BlockID,
				Title:   rexBlockTitle(row),
				Active:  active,
				Status:  status,
				paneCwd: paneCwd,
			})
			if q.needCwd && active && paneCwd != "" {
				cwd = paneCwd
			}
		}
	}
	if len(tabs) == 0 {
		return nil, "", nil
	}
	return tabs, cwd, nil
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
// <session> --json --focus=false [--cwd <dir>] [-- COMMAND]` when a session
// exists (scoped to --shell or the active/hosted block), or `rex new --json
// [--cwd <dir>] [-- COMMAND]` when no session exists yet. `rex run` requires
// `-- COMMAND`, whereas `rex new` and `rex window new` default to the user's
// shell when no command is given. When workspace names an existing directory
// it is passed via --cwd (matching hc and zellij). Returns the newly created
// block ID parsed from stdout so session.tabAction updates selectedUnit and
// retargets the live protoStream to it (falling back to q.unit if stdout
// cannot be decoded).
func (rexMuxer) NewTab(ctx context.Context, q muxQuery, workspace, harness string) (string, error) {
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
	if d := dir(strings.TrimSpace(workspace)); d != "" {
		args = append(args, "--cwd", d)
	}
	if cmd != "" {
		args = append(args, "--", cmd)
	}
	out, err := runContextDir(ctx, homeDir(), "rex", args...)
	if err != nil {
		return q.unit, err
	}
	if id := rexCreatedBlockID(out); id != "" {
		return id, nil
	}
	return q.unit, nil
}

// rexCreatedBlockID extracts the first created block ID from the JSON output
// of either `rex window new --json` (`block_ids`) or `rex new --json`
// (`initial_windows[].block_ids`), returning "" when none is present.
func rexCreatedBlockID(out []byte) string {
	var resp struct {
		BlockIDs       []string `json:"block_ids"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if json.Unmarshal(out, &resp) != nil {
		return ""
	}
	for _, id := range resp.BlockIDs {
		if id != "" {
			return id
		}
	}
	for _, w := range resp.InitialWindows {
		for _, id := range w.BlockIDs {
			if id != "" {
				return id
			}
		}
	}
	return ""
}

// rexListSessionBlocks returns the ordered block IDs of sess via `rex block ls`,
// preferring terminal blocks (matching rexResolveTarget) when present.
func rexListSessionBlocks(ctx context.Context, sess string) []string {
	bout, err := runContext(ctx, "rex", "block", "ls", "-s", sess, "--json")
	if err != nil {
		return nil
	}
	var blocks struct {
		Blocks []rexBlockRow `json:"blocks"`
	}
	if json.Unmarshal(bout, &blocks) != nil || len(blocks.Blocks) == 0 {
		return nil
	}
	termIDs := make([]string, 0, len(blocks.Blocks))
	allIDs := make([]string, 0, len(blocks.Blocks))
	for _, row := range blocks.Blocks {
		if row.BlockID == "" {
			continue
		}
		allIDs = append(allIDs, row.BlockID)
		if row.CreatorName == "" || row.CreatorName == "com.superlogical.terminal" {
			termIDs = append(termIDs, row.BlockID)
		}
	}
	if len(termIDs) > 0 {
		return termIDs
	}
	return allIDs
}

// rexLookupCloseTarget resolves the session owning id (from --shell or via
// `rex ls` / `rex block ls`) and, when needFallback is true, also picks the
// surviving neighbour block ID (or "" when no other block remains).
func rexLookupCloseTarget(ctx context.Context, q muxQuery, id string, needFallback bool) (sess, nextUnit string) {
	sess = rexSessionFlag(q.shell)
	if sess != "" {
		if !needFallback {
			return sess, ""
		}
		return sess, neighbourUnit(rexListSessionBlocks(ctx, sess), id)
	}
	out, err := runContext(ctx, "rex", "ls", "--json")
	if err != nil {
		return "", ""
	}
	var sessions struct {
		Sessions []rexSessionRow `json:"sessions"`
	}
	if json.Unmarshal(out, &sessions) != nil || len(sessions.Sessions) == 0 {
		return "", ""
	}
	var allIDs []string
	for _, s := range sessions.Sessions {
		ids := rexListSessionBlocks(ctx, s.SessionID)
		for _, bid := range ids {
			if bid == id && sess == "" {
				sess = s.SessionID
			}
		}
		if !needFallback {
			if sess != "" {
				return sess, ""
			}
			continue
		}
		allIDs = append(allIDs, ids...)
	}
	if !needFallback {
		return sess, ""
	}
	return sess, neighbourUnit(allIDs, id)
}

// CloseTab closes the block via `rex block close [-s <session>] <id>`, scoped
// to the session from --shell or the block's owning session when resolvable.
// Closing a non-active block preserves q.unit; closing the active block (or
// when no pick is recorded yet) returns the surviving neighbour block ID (or
// "" when no other block remains) so session.tabAction retargets runProto
// instead of dropping the SSH session.
func (rexMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	closingActive := q.unit == "" || id == q.unit
	sess, nextUnit := rexLookupCloseTarget(ctx, q, id, closingActive)
	args := []string{"block", "close"}
	if sess != "" {
		args = append(args, "-s", sess)
	}
	args = append(args, id)
	if err := runMuxer(ctx, "rex", args...); err != nil {
		return q.unit, err
	}
	if !closingActive {
		return q.unit, nil
	}
	return nextUnit, nil
}

// fallbackUnit implements unitFallbacker: when the currently attached rex
// block exits on its own (e.g. `exit` in the shell) while other blocks remain,
// return a surviving block so runProto stays attached instead of dropping the
// SSH session.
func (rexMuxer) fallbackUnit(ctx context.Context, q muxQuery, closedUnit string) string {
	_, nextUnit := rexLookupCloseTarget(ctx, q, closedUnit, true)
	return nextUnit
}
