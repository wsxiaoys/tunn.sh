package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// muxQuery carries the per-terminal context a Muxer needs to answer queries
// and run tab actions.
type muxQuery struct {
	shell   string
	pid     int
	unit    string
	needCwd bool
}

// muxQuery builds a muxQuery from this terminal snapshot.
func (t term) muxQuery(needCwd bool) muxQuery {
	return muxQuery{shell: t.shell, pid: t.pid, unit: t.unit, needCwd: needCwd}
}

// Muxer is a terminal multiplexer the node knows how to detect, query, and
// drive. One implementation collects everything tunn.sh knows about it:
//
//   - Name: the program as the node runs it — the base of the --shell command,
//     or the executable the node started ("herdr", "zellij").
//   - AttachCmd: the invocation the install picker offers as --shell, an
//     attach-or-create that lands a reconnecting login back in the same
//     session.
//   - StripEnv: reports whether an environment variable belongs to this muxer
//     and must not be inherited by child terminals (avoiding nested-session
//     attachment).
//   - ChildEnv: returns any environment variables a child session running this
//     muxer needs re-exported after StripEnv has scrubbed the parent's env.
//   - Cwd: asks the muxer for the focused pane's folder, or "" when unknown.
//   - Tabs: lists the session's tabs and (when q.needCwd is true) the focused
//     tab's folder.
//   - SelectTab / NewTab / CloseTab: drive the muxer's tabs from a client,
//     returning the next remembered unit selection for the session.
type Muxer interface {
	Name() string
	AttachCmd() string
	StripEnv(key string) bool
	ChildEnv() []string
	Cwd(ctx context.Context, q muxQuery) string
	Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error)
	SelectTab(ctx context.Context, q muxQuery, id string) (nextUnit string, err error)
	NewTab(ctx context.Context, q muxQuery, workspace, harness string) (nextUnit string, err error)
	CloseTab(ctx context.Context, q muxQuery, id string) (nextUnit string, err error)
}

// muxKind classifies how the node talks to a provider:
//   - kindPipeTUI drives a full-screen TUI multiplexer over its CLI.
//   - kindSpeakCore talks directly to a headless core/API (no TUI chrome).
type muxKind string

const (
	kindPipeTUI   muxKind = "pipe-a-tui"
	kindSpeakCore muxKind = "speak-a-core"
)

// muxProvider pairs a Muxer implementation with its integration kind so every
// registered backend must declare which kind it is.
type muxProvider struct {
	Muxer
	kind muxKind
}

// muxers is the ordered registry of providers the node detects, queries, and
// offers in the install picker.
//
// Growth policy: a new third-party backend gets in only with its own core/API
// (kindSpeakCore); no new pure pipe-a-TUI backend (the only planned exception
// is a runtime that is itself an OSC 7501 mux). Recording kind per entry keeps
// that boundary explicit whenever a provider is added.
var muxers = []muxProvider{
	{herdrMuxer{}, kindPipeTUI},
	{zellijMuxer{}, kindPipeTUI},
	{tuiosMuxer{}, kindPipeTUI},
	{hcMuxer{}, kindSpeakCore},
	{rexMuxer{}, kindSpeakCore},
}

// hostedCore is a provider whose core runs the node's terminal inside itself:
// the node recognises it from the markers the core sets in the environment of
// every terminal it opens, even when the core ships no --shell client.
type hostedCore interface{ hostEnv() []string }

// protoStream is an in-process bidirectional terminal stream supplied by a
// protoSource provider (e.g. rex over its terminal WebSocket) rather than a
// child process on a PTY.
type protoStream interface {
	io.ReadWriteCloser
	Resize(cols, rows uint16) error
}

// protoNoticer is an optional capability on a protoStream that supplies a
// one-time user-visible notice to write to the client terminal before live
// stream output begins (or as a fallback when protoReplayer fails).
type protoNoticer interface {
	AttachNotice() []byte
}

// protoReplayer is an optional capability on a protoStream that returns VT
// escape sequences reconstructing the target terminal's existing screen and
// scrollback (including modes, scrolling region, cursor position, and style)
// after the stream has been resized to the client's dimensions.
type protoReplayer interface {
	Replay(ctx context.Context) ([]byte, error)
}

// protoUnit is an optional capability on a protoStream that reports the
// concrete unit ID the stream resolved to (e.g. a rex block ID when attached
// with an empty pick).
type protoUnit interface {
	UnitID() string
}

// protoPixelResizer is an optional capability on a protoStream that accepts
// character cell pixel dimensions alongside column and row counts.
type protoPixelResizer interface {
	ResizePixels(cols, rows, cellW, cellH uint16) error
}

// protoFocuser is an optional capability on a protoStream for terminal cores
// with dynamic multi-client block ownership (e.g. rex). Focus claims ownership
// when the client gains focus; Blur releases ownership so another connected
// client (such as a desktop app) can reclaim its geometry.
type protoFocuser interface {
	Focus() error
	Blur() error
}

// protoSource is a provider capability for cores that supply a framed terminal
// stream directly in-process instead of an interactive CLI client to exec.
type protoSource interface {
	// source opens a terminal stream for unit id in this query's session.
	// An empty id lets the provider pick its default unit (e.g. hosted block
	// or first block).
	source(ctx context.Context, q muxQuery, id string) (protoStream, error)
}

// unitFallbacker is an optional capability for headless-core providers whose
// per-unit stream or attach child exits when its unit terminates (rex, hc).
// When the attached unit exits on its own (e.g. `exit` in the shell) rather
// than via client hangup, the session asks fallbackUnit for a surviving unit
// to attach to so the SSH session stays alive while other tabs remain.
type unitFallbacker interface {
	fallbackUnit(ctx context.Context, q muxQuery, closedUnit string) string
}

// asUnitFallbacker unwraps a Muxer (including muxProvider) to unitFallbacker,
// or returns nil when m does not implement it.
func asUnitFallbacker(m Muxer) unitFallbacker {
	if mp, ok := m.(muxProvider); ok {
		m = mp.Muxer
	}
	f, _ := m.(unitFallbacker)
	return f
}

// attachUnitEnsurer is an optional capability on a Muxer that can attach with
// ZERO units: hc's flat terminals, tuios's windows, rex's blocks. ensureAttachUnit
// creates one unit when the target reports none, so an interactive attach lands in
// a usable terminal instead of an empty picker, and returns the attach command to
// exec ("" keeps AttachCmd unchanged — a CLI provider such as hc names the created
// unit). It runs ONCE at attach, never on a state refresh, so closing the last unit
// never respawns one. Providers that already create on attach (zellij's `attach -c`,
// herdr) do not implement it.
type attachUnitEnsurer interface {
	ensureAttachUnit(ctx context.Context, q muxQuery) (string, error)
}

// ensureAttachUnit runs m's attach-time ensure step (unwrapping muxProvider) and
// returns the attach-command override, or "" when m has no such capability or the
// ensure step fails.
func ensureAttachUnit(ctx context.Context, m Muxer, q muxQuery) string {
	if mp, ok := m.(muxProvider); ok {
		m = mp.Muxer
	}
	if e, ok := m.(attachUnitEnsurer); ok {
		if cmd, err := e.ensureAttachUnit(ctx, q); err == nil && cmd != "" {
			return cmd
		}
	}
	return ""
}

// attachRetargeter is an optional Muxer capability for a provider whose
// interactive attach names a unit in the exec'd child (hc's `hc attach <id>`).
// Such a provider has no focus verb, so a tab select moves the live view by
// ending that child and re-exec'ing the attach for the new unit in the same
// session. Providers that focus natively (herdr/zellij/tuios) or retarget an
// in-process stream (rex) do NOT implement it.
type attachRetargeter interface {
	attachCommand(q muxQuery, id string) string
}

// asAttachRetargeter unwraps a Muxer (including muxProvider) to
// attachRetargeter, or returns nil when m does not implement it.
func asAttachRetargeter(m Muxer) attachRetargeter {
	if mp, ok := m.(muxProvider); ok {
		m = mp.Muxer
	}
	r, _ := m.(attachRetargeter)
	return r
}

// isAttachRetargeter reports whether m implements attachRetargeter (unwrapping
// muxProvider).
func isAttachRetargeter(m Muxer) bool {
	return asAttachRetargeter(m) != nil
}

// sampleBudgeter is an optional provider capability: a muxer whose per-sample
// cost is a fixed one-shot batch (rex's single `rex do` snapshot) may declare a
// larger sampling budget than the shared stateTimeout.
type sampleBudgeter interface{ sampleBudget() time.Duration }

// muxerSampleBudget returns m's sampling budget (unwrapping muxProvider), or
// stateTimeout when m does not implement sampleBudgeter.
func muxerSampleBudget(m Muxer) time.Duration {
	if mp, ok := m.(muxProvider); ok {
		m = mp.Muxer
	}
	if b, ok := m.(sampleBudgeter); ok {
		if d := b.sampleBudget(); d > 0 {
			return d
		}
	}
	return stateTimeout
}

// environ returns the node's environment; a test replaces it.
var environ = os.Environ

// nestingEnv reports whether k belongs to tunn.sh itself or to a terminal
// multiplexer the daemon may have been started inside. A child must not
// inherit these, or a muxer run as the terminal's --shell would attach to
// the daemon's session instead of starting its own. TERM is dropped so the
// caller's pty-req terminal type wins (buildEnv appends it last).
func nestingEnv(k string) bool {
	if strings.HasPrefix(k, "TUNN_") || k == "TERM" {
		return true
	}
	for _, m := range muxers {
		if m.StripEnv(k) {
			return true
		}
	}
	return false
}

// runContext runs a muxer's query; a test replaces it.
var runContext = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// runContextDir runs a muxer action with an explicit working directory (when
// dir != ""); a test replaces it.
var runContextDir = func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	return cmd.Output()
}

// homeDir returns the current user's home directory, or "" when unknown.
func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

// activeMuxer returns the muxer this terminal runs: the program its --shell
// command names, or — when the node ran that command through a login shell —
// the program the node started, which may have exec'd into a muxer. nil for a
// plain shell.
func activeMuxer(ctx context.Context, q muxQuery) Muxer {
	shell := programName(q.shell)
	head := ""
	haveHead := false
	for _, m := range muxers {
		name := m.Name()
		if shell != name {
			if !haveHead {
				head, haveHead = headName(ctx, q.pid), true
			}
			if head != name {
				continue
			}
		}
		return m
	}
	if env := environ(); len(env) > 0 {
		vals := make(map[string]string, len(env))
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
				vals[k] = v
			}
		}
		for _, m := range muxers {
			hc, ok := m.Muxer.(hostedCore)
			if !ok {
				continue
			}
			for _, k := range hc.hostEnv() {
				if vals[k] != "" {
					return m
				}
			}
		}
	}
	return nil
}

// muxerTabs queries m for its tabs and applies the uniform paneCwd -> Workspace
// fallback so muxers without native workspaces still group tabs by folder.
func muxerTabs(ctx context.Context, m Muxer, q muxQuery) ([]Tab, string, error) {
	tabs, cwd, err := m.Tabs(ctx, q)
	applyWorkspaceFallback(tabs)
	return tabs, cwd, err
}

// applyWorkspaceFallback populates Workspace and WorkspaceLabel from paneCwd
// when a muxer left Workspace empty. Tabs that already carry a native Workspace
// (e.g. herdr, tuios) are preserved unchanged.
func applyWorkspaceFallback(tabs []Tab) {
	for i := range tabs {
		if tabs[i].Workspace != "" || tabs[i].paneCwd == "" {
			continue
		}
		clean := filepath.Clean(tabs[i].paneCwd)
		tabs[i].Workspace = clean
		tabs[i].WorkspaceLabel = filepath.Base(clean)
	}
}

// muxerCwd asks the muxer this terminal runs, if any, for its focused pane.
func muxerCwd(ctx context.Context, t term) string {
	q := t.muxQuery(true)
	if m := activeMuxer(ctx, q); m != nil {
		return m.Cwd(ctx, q)
	}
	return ""
}

// muxerTabAction runs one tab action ("select", "new", "close") on the muxer
// this terminal runs, returning the next remembered unit selection for the
// session. It fails when the terminal has no muxer, the action needs an id
// that is missing, or a "new" action names an unknown harness.
func muxerTabAction(ctx context.Context, t term, action, id, workspace, harness string) (string, error) {
	q := t.muxQuery(false)
	m := activeMuxer(ctx, q)
	if m == nil {
		return q.unit, errors.New("no muxer")
	}
	switch action {
	case "select":
		if id == "" {
			return q.unit, errors.New("tab id required")
		}
		return m.SelectTab(ctx, q, id)
	case "new":
		// Fail before any tab is created: an unknown harness must not
		// leave a dead tab behind.
		if _, err := harnessCommand(harness); err != nil {
			return q.unit, err
		}
		return m.NewTab(ctx, q, workspace, harness)
	case "close":
		if id == "" {
			return q.unit, errors.New("tab id required")
		}
		return m.CloseTab(ctx, q, id)
	}
	return q.unit, fmt.Errorf("unknown tab action %q", action)
}

// runMuxer runs one muxer action in $HOME, discarding its output; the error
// reaches the client, so a failed action is not silent.
func runMuxer(ctx context.Context, name string, args ...string) error {
	_, err := runContextDir(ctx, homeDir(), name, args...)
	return err
}

// programName is a command line's program as run: its first word without its
// folder ("/usr/bin/zellij", "zellij attach -c tunn" both name "zellij").
func programName(cmd string) string {
	word := strings.TrimSpace(cmd)
	if i := strings.IndexAny(word, " \t"); i >= 0 {
		word = word[:i]
	}
	if word == "" {
		return ""
	}
	return filepath.Base(word)
}

// headName is the program the node started, by name: the shell that exec'd a
// muxer, or the muxer itself.
func headName(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		return filepath.Base(exe)
	}
	out, err := runContext(ctx, "ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	if err != nil {
		return ""
	}
	return filepath.Base(strings.TrimSpace(string(out)))
}

// dir is a path only when it names a folder there; "" otherwise.
func dir(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return path
	}
	return ""
}

// rawStatus is one record's OSC 7501 status as a muxer prints it, in any of
// the shapes seen in the wild: a nested "status" object (state / kind / msg),
// flat fields of the same names, or a single "agent_status" state string. It
// is embedded in each muxer's tab and pane records, so one decoder reads them
// all. A record that names no state we know reports nothing.
type rawStatus struct {
	Status      *rawStatusDetail `json:"status"`
	State       string           `json:"state"`
	Kind        string           `json:"kind"`
	Msg         string           `json:"msg"`
	AgentStatus string           `json:"agent_status"`
}

type rawStatusDetail struct {
	State string `json:"state"`
	Kind  string `json:"kind"`
	Msg   string `json:"msg"`
}

// status reads the record's status, tolerating each shape (nested object
// first, then the flat fields, then agent_status). nil when none is present.
func (r rawStatus) status() *AgentStatus {
	if r.Status != nil {
		if st, ok := newAgentStatus(r.Status.State, r.Status.Kind, r.Status.Msg); ok {
			return &st
		}
	}
	if st, ok := newAgentStatus(r.State, r.Kind, r.Msg); ok {
		return &st
	}
	if r.AgentStatus != "" {
		if st, ok := newAgentStatus(r.AgentStatus, "", ""); ok {
			return &st
		}
	}
	return nil
}

// firstNonEmpty returns the first non-empty string among ss, or "".
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// neighbourUnit picks the surviving unit adjacent to closedID in ids (same
// position if another unit follows, else the new last unit; or the first
// surviving unit if closedID is already absent). Returns "" when no surviving
// unit remains.
func neighbourUnit(ids []string, closedID string) string {
	idx := -1
	remaining := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if id == closedID {
			if idx < 0 {
				idx = len(remaining)
			}
			continue
		}
		remaining = append(remaining, id)
	}
	if len(remaining) == 0 {
		return ""
	}
	if idx < 0 {
		return remaining[0]
	}
	if idx < len(remaining) {
		return remaining[idx]
	}
	return remaining[len(remaining)-1]
}
