package muxer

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
// tagged with its owning rex session in Workspace/WorkspaceLabel (omitted for a
// single default session). All session/block inspection and mutations flow over
// a persistent /api/control WebSocket hub (rexHub) instead of CLI subprocesses,
// and agent status comes from OSC 7501 (`program_status`), never guessed from
// screen text.
type rexMuxer struct{}

// rexSampleBudget bounds a single rex snapshot sync (including cold connect +
// initial session.view and per-block metadata RPCs).
const rexSampleBudget = 8 * time.Second

func (rexMuxer) Name() string { return "rex" }

// AttachCmd returns the attach form offered in the install picker. rex's own
// CLI `rex attach` is print-only, so the node intercepts it via protoSource
// and opens an in-process WebSocket stream instead of exec'ing the CLI.
func (rexMuxer) AttachCmd() string { return "rex attach" }

// ensureAttachUnit implements attachUnitEnsurer: ensures a local rex server is
// running (starting it once via `rex server start` through rexEnsureSocket when
// no socket exists and REX_SERVER is unset) and scopes to the target session
// (`rexSessionFlag(q.Shell)`, or the first session when unset — matching
// rexResolveTarget). When there are no sessions at all, it creates one via
// session.create; when the target session exists with zero blocks, it opens an
// unfocused window via session.new_window so an interactive proto attach has a
// block to open. Always returns "" because rex attaches in-process.
func (rexMuxer) ensureAttachUnit(ctx context.Context, q Query) (string, error) {
	_ = rexWithSocket(ctx, true, func(sock string) error {
		return rexHubFor(sock).EnsureAttachUnit(ctx, q)
	})
	return "", nil
}

// StripEnv drops rex's nesting markers (REX_SERVER, REX_BLOCK, REX_BIN_DIR,
// etc.) so a child terminal started by a daemon running inside rex does not
// inherit the parent block's identity.
func (rexMuxer) StripEnv(key string) bool {
	return strings.HasPrefix(key, "REX_")
}

func (rexMuxer) ChildEnv() []string { return nil }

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

func isRexDefaultSessionLabel(label string) bool {
	l := strings.TrimSpace(label)
	return l == "" || strings.EqualFold(l, "default") || isRexAutoLabel(l, "Session ")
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
		if prog := strings.TrimPrefix(ProgramName(a), "-"); prog != "" && prog != "." && prog != "/" {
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

func rexBlockForeground(row rexSnapshotBlock) *ForegroundProcess {
	p := row.Foreground
	if p == nil {
		p = row.Child
	}
	if p == nil {
		return nil
	}
	name := firstNonEmpty(strings.TrimSpace(p.Name), rexProcessLabel(p))
	var argv []string
	if a := strings.TrimSpace(p.Argv0); a != "" {
		argv = append(argv, a)
		if s := strings.TrimSpace(p.Script); s != "" && s != a {
			argv = append(argv, s)
		}
	}
	cwd := strings.TrimSpace(p.Cwd)
	if p.PID <= 0 && name == "" && len(argv) == 0 && cwd == "" {
		return nil
	}
	return &ForegroundProcess{
		PID:  p.PID,
		Name: name,
		Argv: argv,
		Cwd:  cwd,
	}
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

// Tabs lists rex's blocks across all sessions via the persistent /api/control
// hub, tagging Workspace/WorkspaceLabel with each owning session when 2+
// sessions exist or the session has a custom name. Because rex's own focus is deliberately
// dropped, Active simply follows the session's remembered pick (q.Unit).
func (rexMuxer) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	var (
		tabs []Tab
		cwd  string
	)
	err := rexWithSocket(ctx, false, func(sock string) error {
		var err error
		tabs, cwd, err = rexHubFor(sock).Tabs(ctx, q)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	return tabs, cwd, nil
}

// source opens an in-process terminal stream for unit id (or $REX_BLOCK, or
// the first block in the target session) over rex's local Unix socket.
func (rexMuxer) Source(ctx context.Context, q Query, id string) (ProtoStream, error) {
	var stream *rexStream
	err := rexWithSocket(ctx, false, func(sock string) error {
		hub := rexHubFor(sock)
		wantBlock := firstNonEmpty(id, q.Unit, envLookup("REX_BLOCK"))
		wantSession := rexSessionFlag(q.Shell)
		usedDefault := false
		if wantBlock == "" {
			if def := hub.DefaultAttachID(ctx, wantSession); def != "" {
				wantBlock = def
				usedDefault = true
			}
		}
		s, err := openRexTarget(ctx, sock, wantSession, wantBlock)
		if err != nil && usedDefault {
			s, err = openRexTarget(ctx, sock, wantSession, "")
		}
		if err != nil {
			return err
		}
		hub.NoteActive(s.blockID)
		stream = s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// rexSessionFlag extracts a target session from a --shell command line
// (`rex attach -s <sess>`, `rex attach --session <sess>`, `--session=<sess>`),
// or "" when none is specified.
func rexSessionFlag(shell string) string {
	fields := strings.Fields(shell)
	if len(fields) < 2 || ProgramName(fields[0]) != "rex" {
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
func (rexMuxer) SelectTab(_ context.Context, _ Query, id string) (string, error) {
	if id != "" {
		if sock, err := rexSocketPath(); err == nil {
			rexHubFor(sock).NoteActive(id)
		}
	}
	return id, nil
}

// NewTab starts a new unfocused terminal window via rexHub (`session.new_window`
// or `session.create`), starting the local rex server once via
// `rex server start` (through rexEnsureSocket) when no socket exists yet and
// REX_SERVER is unset.
func (rexMuxer) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	if _, err := harnessCommand(opts.Harness, opts.Prompt); err != nil {
		return q.Unit, err
	}
	next := q.Unit
	err := rexWithSocket(ctx, true, func(sock string) error {
		id, err := rexHubFor(sock).NewTab(ctx, q, opts)
		if err != nil {
			return err
		}
		next = id
		return nil
	})
	if err != nil {
		return q.Unit, err
	}
	return next, nil
}

// rexCreatedBlockID extracts the first created block ID from the JSON output
// of either `session.new_window` (`block_ids`) or `session.create`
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
// non-active block preserves q.Unit; closing the active block returns the
// surviving neighbour block ID (or "" when no other block remains).
func (rexMuxer) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	next := q.Unit
	err := rexWithSocket(ctx, false, func(sock string) error {
		var err error
		next, err = rexHubFor(sock).CloseTab(ctx, q, id)
		return err
	})
	if err != nil {
		return q.Unit, err
	}
	return next, nil
}

// fallbackUnit implements unitFallbacker: when the currently attached rex
// block exits on its own (e.g. `exit` in the shell) while other blocks remain,
// return a surviving block so runProto stays attached instead of dropping the
// SSH session.
func (rexMuxer) FallbackUnit(ctx context.Context, q Query, closedUnit string) string {
	var next string
	if err := rexWithSocket(ctx, false, func(sock string) error {
		var err error
		next, err = rexHubFor(sock).fallbackUnit(ctx, q, closedUnit)
		return err
	}); err != nil {
		return ""
	}
	return next
}

// CaptureScreen implements ScreenCapturer via rexHub's persistent control
// WebSocket (`com.superlogical.terminal.format` with text/trim/unwrap).
func (rexMuxer) CaptureScreen(ctx context.Context, q Query, id string) (string, error) {
	var text string
	err := rexWithSocket(ctx, false, func(sock string) error {
		var err error
		text, err = rexHubFor(sock).CaptureScreen(ctx, q, id)
		return err
	})
	if err != nil {
		return "", err
	}
	return text, nil
}

// CaptureScreenANSI implements ANSIScreenCapturer via rexHub's persistent
// control WebSocket (`com.superlogical.terminal.format` with format="vt" when
// ansi is true, or format="text" when false).
func (rexMuxer) CaptureScreenANSI(ctx context.Context, q Query, id string, ansi bool) (string, bool, error) {
	var text string
	err := rexWithSocket(ctx, false, func(sock string) error {
		var err error
		if ansi {
			text, err = rexHubFor(sock).CaptureScreenANSI(ctx, q, id)
		} else {
			text, err = rexHubFor(sock).CaptureScreen(ctx, q, id)
		}
		return err
	})
	if err != nil {
		return "", false, err
	}
	return text, ansi, nil
}

// SendInput implements InputSender by writing VT bytes / text directly to the
// target block over rexHub's persistent control WebSocket
// (`com.superlogical.terminal.write`), leaving zero dangling connections.
func (rexMuxer) SendInput(ctx context.Context, q Query, id string, req InputRequest) error {
	if err := ValidateInputRequest(req); err != nil {
		return err
	}
	return rexWithSocket(ctx, false, func(sock string) error {
		return rexHubFor(sock).SendInput(ctx, q, id, req)
	})
}
