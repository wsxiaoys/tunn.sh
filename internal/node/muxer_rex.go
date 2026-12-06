package node

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"
)

// rexMuxer drives rex (Superlogical), a headless terminal core. Unlike the TUI
// muxers, rex has a flat block model for tunn.sh: its window/layout tree is
// deliberately not mirrored, so every block is surfaced as a top-level unit
// with an empty Workspace. All session/block inspection and mutations flow over
// a persistent /api/control WebSocket hub (rexHub) instead of CLI subprocesses,
// and agent status comes from OSC 7501 (`program_status`), never guessed from
// screen text.
type rexMuxer struct{}

// rexSampleBudget bounds a single rex snapshot sync (including cold connect +
// initial session.view and per-block metadata RPCs).
const rexSampleBudget = 8 * time.Second

func (rexMuxer) sampleBudget() time.Duration { return rexSampleBudget }

func (rexMuxer) Name() string { return "rex" }

// AttachCmd returns the attach form offered in the install picker. rex's own
// CLI `rex attach` is print-only, so the node intercepts it via protoSource
// and opens an in-process WebSocket stream instead of exec'ing the CLI.
func (rexMuxer) AttachCmd() string { return "rex attach" }

// ensureAttachUnit implements attachUnitEnsurer: scopes to the target session
// (`rexSessionFlag(q.shell)`, or the first session when unset — matching
// rexResolveTarget). When there are no sessions at all, it creates one via
// session.create; when the target session exists with zero blocks, it opens an
// unfocused window via session.new_window so an interactive proto attach has a
// block to open. When no local rex server socket exists yet (and REX_SERVER is
// unset), it falls back to `rex new` so rex can autostart its server. Always
// returns "" because rex attaches in-process.
func (rexMuxer) ensureAttachUnit(ctx context.Context, q muxQuery) (string, error) {
	sock, err := rexSocketPath()
	if err != nil {
		if envLookup("REX_SERVER") == "" {
			_ = runMuxer(ctx, "rex", "new")
		}
		return "", nil
	}
	_ = rexHubFor(sock).EnsureAttachUnit(ctx, q)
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

// rexSessionRow is one session entry from session.list / session.attach_all.
type rexSessionRow struct {
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}

type rexSnapshotProcess struct {
	PID    int    `json:"pid"`
	Name   string `json:"name"`
	Argv0  string `json:"argv0"`
	Script string `json:"script"`
	Cwd    string `json:"cwd"`
}

type rexTitleOwner struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
}

type rexSnapshotBlock struct {
	BlockID     string              `json:"block_id"`
	Label       string              `json:"label"`
	WindowLabel string              `json:"window_label"`
	StatusTitle string              `json:"status_title,omitempty"`
	Title       string              `json:"title"`
	TitleOwner  *rexTitleOwner      `json:"title_owner,omitempty"`
	Agent       string              `json:"agent,omitempty"`
	Pwd         string              `json:"pwd,omitempty"`
	Foreground  *rexSnapshotProcess `json:"foreground"`
	Child       *rexSnapshotProcess `json:"child"`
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

// rexTitleIsStale reports whether row.Title was written by a shell process
// that is no longer in the foreground (e.g. bash set "user@host: ~" before
// launching a coding agent or editor that has not set its own OSC title).
func rexTitleIsStale(row rexSnapshotBlock) bool {
	if row.TitleOwner == nil || row.TitleOwner.PID <= 0 || row.Foreground == nil || row.Foreground.PID <= 0 {
		return false
	}
	if row.TitleOwner.PID == row.Foreground.PID {
		return false
	}
	if isShellName(row.TitleOwner.Name) {
		return true
	}
	return row.Child != nil && row.TitleOwner.PID == row.Child.PID && isShellName(rexProcessLabel(row.Child))
}

// rexBlockRawCwd returns the block's reported working directory without
// requiring it to exist on disk (so title deduplication also works in tests).
func rexBlockRawCwd(row rexSnapshotBlock) string {
	if row.Foreground != nil && strings.TrimSpace(row.Foreground.Cwd) != "" {
		return strings.TrimSpace(row.Foreground.Cwd)
	}
	if row.Child != nil && strings.TrimSpace(row.Child.Cwd) != "" {
		return strings.TrimSpace(row.Child.Cwd)
	}
	return strings.TrimSpace(row.Pwd)
}

func rexBlockLabelInput(row rexSnapshotBlock) tabLabelInput {
	explicit := ""
	if lbl := normalizeTabLabel(row.Label); lbl != "" && !isRexDefaultBlockLabel(lbl) {
		explicit = lbl
	}
	group := ""
	if wlbl := normalizeTabLabel(row.WindowLabel); wlbl != "" && !isRexDefaultWindowLabel(wlbl) {
		group = wlbl
	}
	rawCwd := rexBlockRawCwd(row)
	home := homeDir()
	return tabLabelInput{
		ExplicitName:       explicit,
		StatusTitle:        row.StatusTitle,
		GroupName:          group,
		TerminalTitle:      row.Title,
		TerminalTitleStale: rexTitleIsStale(row),
		Agent:              row.Agent,
		Foreground:         rexProcessLabel(row.Foreground),
		Shell:              rexProcessLabel(row.Child),
		Cwd:                rawCwd,
		WorkspaceLabel:     workspaceLabelForDir(rawCwd, home),
		HomeDir:            home,
		Fallback:           firstNonEmpty(normalizeTabLabel(row.Label), row.BlockID),
	}
}

// rexBlockTitle chooses a human-readable tab title for a rex block through the
// shared label pipeline: custom block label (ignoring Rex's default "shell" /
// "Block <hex>"), cleaned OSC 7501 status title, cleaned meaningful terminal
// OSC title (skipping stale shell-owned titles), custom window label (ignoring
// "Window <hex>"), canonical agent or foreground/child process label, and
// finally the raw label or block ID.
func rexBlockTitle(row rexSnapshotBlock) string {
	return resolveTabTitle(rexBlockLabelInput(row))
}

// rexBlockApp resolves the canonical harness or explicit non-shell app for a
// rex block.
func rexBlockApp(row rexSnapshotBlock) string {
	return resolveTabApp(rexBlockLabelInput(row))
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
// via the persistent /api/control hub. Because rex's own focus is deliberately
// dropped, Active simply follows the session's remembered pick (q.unit).
func (rexMuxer) Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error) {
	sock, err := rexSocketPath()
	if err != nil {
		return nil, "", err
	}
	return rexHubFor(sock).Tabs(ctx, q)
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

// SelectTab is the identity: rex's own focus is deliberately dropped, so the
// session simply remembers the client's picked block ID (and session.tabAction
// retargets any active protoSource stream to it).
func (rexMuxer) SelectTab(_ context.Context, _ muxQuery, id string) (string, error) {
	return id, nil
}

// NewTab starts a new unfocused terminal window via rexHub (`session.new_window`
// or `session.create`), falling back to `rex new --json` only when no local rex
// server socket exists yet so rex can autostart its server.
func (rexMuxer) NewTab(ctx context.Context, q muxQuery, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.unit, err
	}
	sock, err := rexSocketPath()
	if err != nil {
		if envLookup("REX_SERVER") == "" {
			return rexCLINewTab(ctx, q, opts.Cwd, argv)
		}
		return q.unit, err
	}
	return rexHubFor(sock).NewTab(ctx, q, opts)
}

// rexCLINewTab runs `rex new --json` as an autostart fallback when no local
// rex server socket exists yet.
func rexCLINewTab(ctx context.Context, q muxQuery, cwd string, argv []string) (string, error) {
	args := []string{"new", "--json"}
	if d := dir(strings.TrimSpace(cwd)); d != "" {
		args = append(args, "--cwd", d)
	}
	if len(argv) > 0 {
		args = append(args, "--")
		args = append(args, argv...)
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
// of either `session.new_window` (`block_ids`) or `session.create` / `rex new`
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

// CloseTab closes the block via rexHub (`block.close`), scoped to the session
// from --shell or the block's owning session when resolvable. Closing a
// non-active block preserves q.unit; closing the active block returns the
// surviving neighbour block ID (or "" when no other block remains).
func (rexMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	sock, err := rexSocketPath()
	if err != nil {
		return q.unit, err
	}
	return rexHubFor(sock).CloseTab(ctx, q, id)
}

// fallbackUnit implements unitFallbacker: when the currently attached rex
// block exits on its own (e.g. `exit` in the shell) while other blocks remain,
// return a surviving block so runProto stays attached instead of dropping the
// SSH session.
func (rexMuxer) fallbackUnit(ctx context.Context, q muxQuery, closedUnit string) string {
	sock, err := rexSocketPath()
	if err != nil {
		return ""
	}
	return rexHubFor(sock).FallbackUnit(ctx, q, closedUnit)
}
