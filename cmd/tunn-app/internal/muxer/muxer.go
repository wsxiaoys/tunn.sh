package muxer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	posixpath "path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultSampleBudget bounds one muxer state query when a provider does not
// declare a larger sampling budget.
const DefaultSampleBudget = 3 * time.Second

// AgentStatus is one of a terminal's tabs' agent status, as reported by
// OSC 7501. It is carried by Tab.Status and omitted entirely when no status
// was reported — never fabricated.
type AgentStatus struct {
	// State is one of "idle", "working", "blocked", "done", "error".
	State string `json:"state"`
	// Kind is set only when State == "blocked": "permission", "question", or
	// "auth".
	Kind string `json:"kind,omitempty"`
	// Msg is the decoded one-line human status message, "" when absent.
	Msg string `json:"msg,omitempty"`
	// PrevMsg is true when Msg was carried over from an earlier status update
	// because the latest status update omitted a message.
	PrevMsg bool `json:"prev_msg,omitempty"`
	// Progress is an optional completion percentage in [0, 100].
	Progress *uint8 `json:"progress,omitempty"`
	// Since is an RFC 3339 UTC timestamp (whole-second precision) recording
	// when the tab entered its current status.
	Since string `json:"since,omitempty"`
}

// Tab is one tab of the muxer a terminal runs. ID is the muxer's own opaque
// identifier, the one select / close take back. App is the canonical coding-
// agent harness ID or explicit non-shell program name ("" for plain shells).
// Workspace is the muxer's native session/workspace id when it has one (rex
// session, herdr workspace, tuios workspace); it stays empty for single-session
// muxers (hc, zellij) and single default rex sessions. WorkspaceLabel is the
// native workspace/session's human label when present (from `herdr workspace
// list` for herdr, or the rex session label); it stays empty otherwise.
// Cwd carries the tab's tilde-collapsed working directory when known (empty
// otherwise). CwdLabel carries the folder basename when it adds context beyond
// WorkspaceLabel and Workspace. Status is the tab's rolled-up OSC 7501 agent
// status.
// ForegroundProcess is optional metadata about the active foreground process
// inside a terminal tab. It is populated by providers that already track it
// (hc, rex, tmux) and intentionally excluded from Tab's default JSON wire
// encoding so mobile TermState contracts over SSH remain unchanged.
type ForegroundProcess struct {
	PID  int      `json:"pid,omitempty"`
	Name string   `json:"name,omitempty"`
	Argv []string `json:"argv,omitempty"`
	Cwd  string   `json:"cwd,omitempty"`
}

type Tab struct {
	ID             string             `json:"id"`
	Title          string             `json:"title"`
	App            string             `json:"app,omitempty"`
	Workspace      string             `json:"workspace,omitempty"`
	WorkspaceLabel string             `json:"workspace_label,omitempty"`
	Cwd            string             `json:"cwd,omitempty"`
	CwdLabel       string             `json:"cwd_label,omitempty"`
	Active         bool               `json:"active"`
	Status         *AgentStatus       `json:"status,omitempty"`
	Chat           bool               `json:"chat,omitempty"`
	Cols           int                `json:"cols,omitempty"`
	Rows           int                `json:"rows,omitempty"`
	Foreground     *ForegroundProcess `json:"-"`

	// paneCwd is the tab's focused pane cwd, used to report the active
	// unit's folder.
	paneCwd string
}

// TabRequest is one tab action as it arrives in the ctrl "tab" request.
//
// Cwd is the requested starting directory for a "new" tab (honoured by all
// muxers when it names an existing absolute or tilde-prefixed directory).
//
// Workspace optionally names the target native session/workspace for a "new"
// tab (e.g. a rex session id/label, herdr workspace id, or tuios workspace).
//
// Harness names the coding agent a "new" tab should launch ("claude",
// "codex", "opencode", "pi", "antigravity"); empty means a plain shell.
// It is honoured only for "new", and an unknown name is an error rather than
// a silently dead tab.
type TabRequest struct {
	Action    string `json:"action"`
	ID        string `json:"id,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Harness   string `json:"harness,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
}

// Query carries the per-terminal context a Muxer needs to answer queries
// and run tab actions.
type Query struct {
	Shell    string
	PID      int
	Unit     string
	NeedCwd  bool
	Cols     uint16
	Rows     uint16
	CellW    uint16
	CellH    uint16
	KeepSize bool
}

// NewTabOpts carries optional parameters for Muxer.NewTab.
// Cwd is the requested starting directory (applied when it names an existing
// absolute or tilde-prefixed directory); Workspace optionally names the target
// native session/workspace; Harness names a coding agent to launch (empty for a
// plain shell); Prompt is an optional initial interactive prompt for Harness.
type NewTabOpts struct {
	Cwd       string
	Workspace string
	Harness   string
	Prompt    string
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
//   - Tabs: lists the session's tabs and (when q.NeedCwd is true) the focused
//     tab's folder.
//   - SelectTab / NewTab / CloseTab: drive the muxer's tabs from a client,
//     returning the next remembered unit selection for the session.
type Muxer interface {
	Name() string
	AttachCmd() string
	StripEnv(key string) bool
	ChildEnv() []string
	Tabs(ctx context.Context, q Query) ([]Tab, string, error)
	SelectTab(ctx context.Context, q Query, id string) (nextUnit string, err error)
	NewTab(ctx context.Context, q Query, opts NewTabOpts) (nextUnit string, err error)
	CloseTab(ctx context.Context, q Query, id string) (nextUnit string, err error)
}

// muxKind classifies how the node talks to a provider:
//   - kindPipeTUI drives a full-screen TUI multiplexer over its CLI.
//   - kindSpeakCore talks directly to a headless core/API (no TUI chrome).
type muxKind string

const (
	kindPipeTUI   muxKind = "pipe-a-tui"
	kindSpeakCore muxKind = "speak-a-core"
)

// Provider pairs a Muxer implementation with its integration kind and
// optional static metadata so every registered backend declares its integration
// boundary in one place.
type Provider struct {
	Muxer
	kind          muxKind
	hostEnv       []string
	sampleBudget  time.Duration
	noAgentStatus bool
}

// SupportsAgentStatus reports whether p can emit OSC 7501 agent status.
// Providers that do not (currently only tmux, which is tabs-only) return false
// so background agent polling skips them without spawning a subprocess.
func (p *Provider) SupportsAgentStatus() bool {
	return p != nil && !p.noAgentStatus
}

// EffectiveSampleBudget returns p's configured sampling budget, or
// defaultBudget (falling back to DefaultSampleBudget if <= 0) when p is nil or
// declares none.
func (p *Provider) EffectiveSampleBudget(defaultBudget time.Duration) time.Duration {
	if p != nil && p.sampleBudget > 0 {
		return p.sampleBudget
	}
	if defaultBudget > 0 {
		return defaultBudget
	}
	return DefaultSampleBudget
}

// muxers is the ordered registry of providers the node detects, queries, and
// offers in the install picker.
//
// Growth policy: a new third-party backend gets in only with its own core/API
// (kindSpeakCore); no new pure pipe-a-TUI backend (the only exceptions are a
// runtime that is itself an OSC 7501 mux, and tmux as an explicit tabs-only
// exception kept last so OSC 7501-capable muxers win default preselection).
// Recording kind per entry keeps that boundary explicit whenever a provider is
// added.
var muxers = []Provider{
	{Muxer: herdrMuxer{}, kind: kindPipeTUI},
	{Muxer: zellijMuxer{}, kind: kindPipeTUI},
	{Muxer: tuiosMuxer{}, kind: kindPipeTUI},
	{Muxer: hcMuxer{}, kind: kindSpeakCore},
	{
		Muxer:        rexMuxer{},
		kind:         kindSpeakCore,
		hostEnv:      []string{"REX_SERVER", "REX_BLOCK"},
		sampleBudget: rexSampleBudget,
	},
	{Muxer: tmuxMuxer{}, kind: kindPipeTUI, noAgentStatus: true},
}

// All returns the ordered list of registered muxer providers.
func All() []Provider {
	out := make([]Provider, len(muxers))
	copy(out, muxers)
	return out
}

// ProtoStream is an in-process bidirectional terminal stream supplied by a
// ProtoSource provider (e.g. rex over its terminal WebSocket, or hc over its
// framed Unix socket) rather than a child process on a PTY.
type ProtoStream interface {
	io.ReadWriteCloser
	Resize(cols, rows uint16) error
}

// ProtoReplayer is an optional capability on a ProtoStream that returns VT
// escape sequences reconstructing the target terminal's existing screen and
// scrollback (including modes, scrolling region, cursor position, and style)
// after the stream has been resized to the client's dimensions.
type ProtoReplayer interface {
	Replay(ctx context.Context) ([]byte, error)
}

// ProtoNoticer is an optional capability on a ProtoStream that returns a dim,
// single-line fallback notice shown at most once per SSH session when screen
// replay is unavailable or fails.
type ProtoNoticer interface {
	AttachNotice() []byte
}

// ProtoUnit is an optional capability on a ProtoStream that reports the
// concrete unit ID the stream resolved to (e.g. a rex block ID when attached
// with an empty pick).
type ProtoUnit interface {
	UnitID() string
}

// ProtoPixelResizer is an optional capability on a ProtoStream that accepts
// character cell pixel dimensions alongside column and row counts.
type ProtoPixelResizer interface {
	ResizePixels(cols, rows, cellW, cellH uint16) error
}

// ProtoFocuser is an optional capability on a ProtoStream for terminal cores
// with dynamic multi-client geometry ownership (e.g. rex, hc). Focus claims
// ownership when the client gains focus; Blur releases ownership so another
// connected client (such as a desktop app) can reclaim its geometry.
type ProtoFocuser interface {
	Focus() error
	Blur() error
}

// ProtoContextFocuser is an optional extension of ProtoFocuser that honors a
// caller-provided context deadline (e.g. for bounded control-channel RPCs).
type ProtoContextFocuser interface {
	FocusContext(ctx context.Context) error
	BlurContext(ctx context.Context) error
}

// ProtoSizeReleaser is an optional capability on a ProtoStream that switches
// the stream into non-resizing (keep-size) mode and releases geometry control
// so competing viewers (e.g. a desktop app) retain their terminal dimensions.
type ProtoSizeReleaser interface {
	ReleaseSize() error
}

// ProtoSizer is an optional capability on a ProtoStream that reports the
// terminal's current column and row dimensions as known from the backing core.
type ProtoSizer interface {
	CurrentSize() (cols, rows uint16)
}

// SizeQuerier is an optional capability on a Muxer (typically pipe-a-TUI
// muxers) that queries the active terminal/pane's current grid dimensions so a
// keep-size client can open its PTY at the existing size without shrinking it.
type SizeQuerier interface {
	CurrentSize(ctx context.Context, q Query) (cols, rows int)
}

// ProtoSource is a provider capability for cores that supply a framed terminal
// stream directly in-process instead of an interactive CLI client to exec.
type ProtoSource interface {
	// Source opens a terminal stream for unit id in this query's session.
	// An empty id lets the provider pick its default unit (e.g. hosted block
	// or first block).
	Source(ctx context.Context, q Query, id string) (ProtoStream, error)
}

// UnitFallbacker is an optional capability for headless-core providers whose
// per-unit stream exits when its unit terminates (rex, hc). When the attached
// unit exits on its own (e.g. `exit` in the shell) rather than via client
// hangup, the session asks FallbackUnit for a surviving unit to attach to so
// the SSH session stays alive while other tabs remain.
type UnitFallbacker interface {
	FallbackUnit(ctx context.Context, q Query, closedUnit string) string
}

// AttachRetargeter is an optional capability on a pipe-a-TUI Muxer whose
// exec'd attach client does not follow the muxer's own focus. A client that
// selects another unit runs a plain focus change (Muxer.SelectTab) that moves
// focus on the muxer's server, but the already-attached TUI keeps painting the
// old pane. The session re-execs the command this returns on the SAME SSH
// channel — the pipe-a-TUI analogue of runProto's protoSwitch — so the client
// repaints to the selected unit while the SSH connection and the muxer's own
// server stay up. Returning "" means no retarget is needed (the muxer's own
// client already follows focus).
type AttachRetargeter interface {
	// RetargetCmd returns the attach command to (re)exec for this query's
	// session after its focus has moved. It is called for "select", "new",
	// and "close".
	RetargetCmd(ctx context.Context, q Query) string
}

// ScreenCapturer is an optional capability on a Muxer that captures a
// read-only plain-text snapshot of a unit's terminal screen without resizing
// the PTY or changing focus.
type ScreenCapturer interface {
	CaptureScreen(ctx context.Context, q Query, id string) (string, error)
}

// ANSIScreenCapturer is an optional capability on a Muxer that can capture a
// read-only snapshot of a unit's terminal screen preserving ANSI escape
// sequences when ansi is true. It returns the captured screen text and whether
// ANSI escape sequences were preserved.
type ANSIScreenCapturer interface {
	CaptureScreenANSI(ctx context.Context, q Query, id string, ansi bool) (screen string, isANSI bool, err error)
}

// CaptureScreenOpts configures CaptureScreenWithOptions.
type CaptureScreenOpts struct {
	ANSI bool
}

// ErrUnsupportedCapture is returned by CaptureScreenWithOptions when the
// active muxer does not support screen capture.
var ErrUnsupportedCapture = errors.New("muxer: screen capture unsupported")

// CaptureScreen captures a read-only plain-text screen snapshot for unit id on
// m, returning ("", nil) when m is nil or does not implement ScreenCapturer.
func CaptureScreen(ctx context.Context, m Muxer, q Query, id string) (string, error) {
	sc, ok := m.(ScreenCapturer)
	if !ok {
		return "", nil
	}
	return sc.CaptureScreen(ctx, q, id)
}

// CaptureScreenWithOptions captures a read-only screen snapshot for unit id on
// m. When opts.ANSI is true and m implements ANSIScreenCapturer, it requests an
// ANSI-preserving capture; otherwise it falls back to ScreenCapturer with
// isANSI=false. Returns ErrUnsupportedCapture when m is nil or implements
// neither interface.
func CaptureScreenWithOptions(ctx context.Context, m Muxer, q Query, id string, opts CaptureScreenOpts) (screen string, isANSI bool, err error) {
	if m == nil {
		return "", false, ErrUnsupportedCapture
	}
	if opts.ANSI {
		if asc, ok := m.(ANSIScreenCapturer); ok {
			return asc.CaptureScreenANSI(ctx, q, id, true)
		}
	}
	if sc, ok := m.(ScreenCapturer); ok {
		text, err := sc.CaptureScreen(ctx, q, id)
		return text, false, err
	}
	if asc, ok := m.(ANSIScreenCapturer); ok {
		return asc.CaptureScreenANSI(ctx, q, id, opts.ANSI)
	}
	return "", false, ErrUnsupportedCapture
}

// attachUnitEnsurer is an optional capability on a Muxer that can attach with
// ZERO units: hc's flat terminals, tuios's windows, rex's blocks. ensureAttachUnit
// creates one unit when the target reports none, so an interactive attach lands in
// a usable terminal instead of an empty picker, and returns the attach command to
// exec ("" keeps AttachCmd unchanged). It runs ONCE at attach, never on a state
// refresh, so closing the last unit never respawns one. Providers that already
// create on attach (zellij's `attach -c`, herdr) do not implement it.
type attachUnitEnsurer interface {
	ensureAttachUnit(ctx context.Context, q Query) (string, error)
}

// EnsureAttachUnit runs m's attach-time ensure step and returns the
// attach-command override, or "" when m has no such capability or the ensure
// step fails.
func EnsureAttachUnit(ctx context.Context, m Muxer, q Query) string {
	if e, ok := m.(attachUnitEnsurer); ok {
		if cmd, err := e.ensureAttachUnit(ctx, q); err == nil && cmd != "" {
			return cmd
		}
	}
	return ""
}

// Close shuts down all cached background muxer hubs (hc, rex). Call on daemon
// exit so background hub goroutines terminate cleanly.
func Close() {
	resetHCHubs()
	resetRexHubs()
}

// environ returns the node's environment; a test replaces it.
var environ = os.Environ

// NestingEnv reports whether k belongs to tunn.sh itself or to a terminal
// multiplexer the daemon may have been started inside. A child must not
// inherit these, or a muxer run as the terminal's --shell would attach to
// the daemon's session instead of starting its own. TERM is dropped so the
// caller's pty-req terminal type wins (buildEnv appends it last).
func NestingEnv(k string) bool {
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

func muxerCommand(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	HideWindow(cmd)
	return cmd
}

// runContext runs a muxer's query; a test replaces it.
var runContext = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return muxerCommand(ctx, "", name, args...).Output()
}

// runContextDir runs a muxer action with an explicit working directory (when
// dir != ""); a test replaces it.
var runContextDir = func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return muxerCommand(ctx, dir, name, args...).Output()
}

// runContextDaemon cold-starts a long-lived muxer daemon in a detached
// session/job so restarting tunn-app never terminates user muxer servers or
// Coding Agents; a test replaces it.
var runContextDaemon = func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return runDaemonCommand(ctx, dir, name, args...)
}

// homeDir returns the current user's home directory, or "" when unknown.
func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

// ActiveProvider returns the registered Provider this terminal runs: the
// program its --shell command names, the program the node started (which may
// have exec'd into a muxer), or a hosted core recognised from its hostEnv
// markers. nil for a plain shell.
func ActiveProvider(ctx context.Context, q Query) *Provider {
	shell := ProgramName(q.Shell)
	head := ""
	haveHead := false
	for i := range muxers {
		p := &muxers[i]
		name := p.Name()
		if shell != name {
			if !haveHead {
				head, haveHead = headName(ctx, q.PID), true
			}
			if head != name {
				continue
			}
		}
		return p
	}
	if env := environ(); len(env) > 0 {
		vals := make(map[string]string, len(env))
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
				vals[k] = v
			}
		}
		for i := range muxers {
			p := &muxers[i]
			for _, k := range p.hostEnv {
				if vals[k] != "" {
					return p
				}
			}
		}
	}
	return nil
}

// Active returns the unwrapped Muxer this terminal runs, or nil for a
// plain shell.
func Active(ctx context.Context, q Query) Muxer {
	if p := ActiveProvider(ctx, q); p != nil {
		return p.Muxer
	}
	return nil
}

// Tabs queries m for its tabs and applies Cwd / CwdLabel enrichment and (on
// successful listings) per-tab status memory for last-msg carry-over and stable
// Since timestamps.
func Tabs(ctx context.Context, m Muxer, q Query) ([]Tab, string, error) {
	tabs, cwd, err := m.Tabs(ctx, q)
	applyCwdLabel(tabs)
	if err == nil {
		applyTabStatusMemory(m.Name(), tabs)
	}
	return tabs, cwd, err
}

// tildePath cleans cleanDir and replaces a leading home prefix with "~".
// An empty cleanDir returns ""; an empty, "/", or separator-only home leaves
// cleanDir as-is. The home prefix is matched with the platform path separator.
func tildePath(cleanDir, home string) string {
	if cleanDir == "" {
		return ""
	}
	cleanDir = filepath.Clean(cleanDir)
	if home != "" {
		cleanHome := filepath.Clean(home)
		sep := string(filepath.Separator)
		if cleanHome != "/" && cleanHome != sep {
			if cleanDir == cleanHome {
				return "~"
			}
			if strings.HasPrefix(cleanDir, cleanHome+sep) {
				return "~" + cleanDir[len(cleanHome):]
			}
		}
	}
	return cleanDir
}

// applyCwdLabel populates Cwd (tilde-normalized from paneCwd) and CwdLabel
// (folder basename) from paneCwd for every muxer, omitting CwdLabel only when
// it duplicates a non-empty WorkspaceLabel or Workspace.
func applyCwdLabel(tabs []Tab) {
	home := homeDir()
	for i := range tabs {
		if tabs[i].paneCwd == "" {
			continue
		}
		if tabs[i].Cwd == "" {
			tabs[i].Cwd = tildePath(tabs[i].paneCwd, home)
		}
		lbl := workspaceLabelForDir(tabs[i].paneCwd, home)
		if lbl != "" && lbl != tabs[i].WorkspaceLabel && lbl != tabs[i].Workspace {
			tabs[i].CwdLabel = lbl
		}
	}
}

type tabStatusEntry struct {
	app     string
	lastMsg string
	state   string
	kind    string
	since   time.Time
}

type tabStatusMemoryStore struct {
	mu      sync.Mutex
	entries map[string]*tabStatusEntry
	now     func() time.Time
}

var tabStatusMemory = &tabStatusMemoryStore{
	entries: map[string]*tabStatusEntry{},
	now:     time.Now,
}

// resetTabStatusMemory clears cached per-tab status memory and restores the
// default clock (used by tests).
func resetTabStatusMemory() {
	tabStatusMemory.mu.Lock()
	tabStatusMemory.entries = map[string]*tabStatusEntry{}
	tabStatusMemory.now = time.Now
	tabStatusMemory.mu.Unlock()
}

// setTabStatusClock swaps the clock used by tabStatusMemory and returns the
// previous clock (used by tests for deterministic timestamps).
func setTabStatusClock(fn func() time.Time) func() time.Time {
	tabStatusMemory.mu.Lock()
	prev := tabStatusMemory.now
	if fn == nil {
		fn = time.Now
	}
	tabStatusMemory.now = fn
	tabStatusMemory.mu.Unlock()
	return prev
}

// applyTabStatusMemory enriches tabs returned by a successful muxer listing
// with carried-over last non-empty status messages (PrevMsg=true when reused on
// a non-idle empty-msg status) and stable RFC 3339 Since timestamps, then
// prunes entries belonging to muxerName that are no longer present.
func applyTabStatusMemory(muxerName string, tabs []Tab) {
	tabStatusMemory.apply(muxerName, tabs)
}

func (s *tabStatusMemoryStore) apply(muxerName string, tabs []Tab) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.entries == nil {
		s.entries = map[string]*tabStatusEntry{}
	}
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}

	prefix := muxerName + "\x00"
	seen := make(map[string]bool, len(tabs))

	for i := range tabs {
		tb := &tabs[i]
		key := prefix + tb.ID
		seen[key] = true

		if tb.Status == nil {
			delete(s.entries, key)
			continue
		}

		// Clone before mutating so we never alias a muxer's internal struct.
		st := *tb.Status
		st.Progress = CloneUint8(tb.Status.Progress)
		tb.Status = &st

		entry, ok := s.entries[key]
		if !ok {
			entry = &tabStatusEntry{}
			s.entries[key] = entry
		}

		if tb.App != "" {
			if entry.app != "" && entry.app != tb.App {
				entry.lastMsg = ""
			}
			entry.app = tb.App
		}

		if st.Msg != "" {
			entry.lastMsg = st.Msg
			st.PrevMsg = false
		} else if entry.lastMsg != "" && st.State == "working" {
			st.Msg = entry.lastMsg
			st.PrevMsg = true
		}

		state := st.State
		kind := ""
		if state == "blocked" {
			kind = st.Kind
		}

		if native := NormalizeStatusSince(st.Since); native != "" {
			st.Since = native
			entry.state = state
			entry.kind = kind
			if t, err := time.Parse(time.RFC3339, native); err == nil {
				entry.since = t.UTC()
			}
		} else {
			if entry.state != state || entry.kind != kind || entry.since.IsZero() {
				entry.since = nowFn().UTC()
				entry.state = state
				entry.kind = kind
			}
			st.Since = entry.since.Format(time.RFC3339)
		}
	}

	for k := range s.entries {
		if strings.HasPrefix(k, prefix) && !seen[k] {
			delete(s.entries, k)
		}
	}
}

// ErrInvalidTabRequest wraps client-side tab action validation errors
// (missing id, unknown harness, invalid prompt combination, or unknown action).
var ErrInvalidTabRequest = errors.New("muxer: invalid tab request")

// DoTabAction runs one tab action ("select", "new", "close") on the muxer
// this terminal runs, returning the next remembered unit selection for the
// session. It fails when the terminal has no muxer, the action needs an id
// that is missing, or a "new" action names an unknown harness.
func DoTabAction(ctx context.Context, q Query, req TabRequest) (string, error) {
	q.NeedCwd = false
	m := Active(ctx, q)
	if m == nil {
		return q.Unit, errors.New("no muxer")
	}
	return DoTabActionOn(ctx, m, q, req)
}

// DoTabActionOn runs one tab action ("select", "new", "close") directly on m
// with the same validation rules as DoTabAction.
func DoTabActionOn(ctx context.Context, m Muxer, q Query, req TabRequest) (string, error) {
	q.NeedCwd = false
	if m == nil {
		return q.Unit, errors.New("no muxer")
	}
	switch req.Action {
	case "select":
		if req.ID == "" {
			return q.Unit, fmt.Errorf("%w: tab id required", ErrInvalidTabRequest)
		}
		return m.SelectTab(ctx, q, req.ID)
	case "new":
		// Fail before any tab is created: an unknown harness or invalid
		// prompt combination must not leave a dead tab behind.
		if _, err := harnessCommand(req.Harness, req.Prompt); err != nil {
			return q.Unit, fmt.Errorf("%w: %w", ErrInvalidTabRequest, err)
		}
		return m.NewTab(ctx, q, NewTabOpts{
			Cwd:       req.Cwd,
			Workspace: req.Workspace,
			Harness:   req.Harness,
			Prompt:    req.Prompt,
		})
	case "close":
		if req.ID == "" {
			return q.Unit, fmt.Errorf("%w: tab id required", ErrInvalidTabRequest)
		}
		return m.CloseTab(ctx, q, req.ID)
	}
	return q.Unit, fmt.Errorf("%w: unknown tab action %q", ErrInvalidTabRequest, req.Action)
}

// runMuxer runs one muxer action in $HOME, discarding its output; the error
// reaches the client, so a failed action is not silent.
func runMuxer(ctx context.Context, name string, args ...string) error {
	_, err := runContextDir(ctx, homeDir(), name, args...)
	return err
}

// runMuxerDaemon cold-starts a long-lived muxer daemon in $HOME detached from
// tunn-app's process session / Windows Job Object.
func runMuxerDaemon(ctx context.Context, name string, args ...string) error {
	_, err := runContextDaemon(ctx, homeDir(), name, args...)
	return err
}

// ProgramName is a command line's program as run: its first word without its
// folder ("/usr/bin/zellij", "zellij attach -c tunn" both name "zellij").
func ProgramName(cmd string) string {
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

func isWinSlash(c byte) bool {
	return c == '/' || c == '\\'
}

func isASCIILetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func upperDrive(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - ('a' - 'A')
	}
	return c
}

// isDisallowedWindowsPath reports whether p uses a UNC or Win32/NT device
// namespace prefix (\\..., //..., /\..., \/..., \??\..., /??/...) that must
// be rejected before calling os.Stat to prevent outbound SMB/NTLM credential
// leaks or device namespace access.
func isDisallowedWindowsPath(p string) bool {
	if len(p) >= 2 && isWinSlash(p[0]) && isWinSlash(p[1]) {
		return true
	}
	if len(p) >= 3 && isWinSlash(p[0]) && p[1] == '?' && p[2] == '?' && (len(p) == 3 || isWinSlash(p[3])) {
		return true
	}
	return false
}

// parseWindowsDrivePath parses an explicit Windows drive path in either
// canonical SFTP form ("/C:/...", "/C:\...", "/C:") or native form
// ("C:/...", "C:\...", "C:") into its uppercase drive letter and slash-cleaned
// path component (always starting with "/"). Rejects drive-relative paths like
// "C:foo" or "/C:foo" and root-relative backslash paths like "\C:\foo".
func parseWindowsDrivePath(p string) (drive byte, rest string, ok bool) {
	var rawRest string
	switch {
	case len(p) >= 3 && p[0] == '/' && isASCIILetter(p[1]) && p[2] == ':':
		if len(p) > 3 && !isWinSlash(p[3]) {
			return 0, "", false
		}
		drive = p[1]
		rawRest = p[3:]
	case len(p) >= 2 && isASCIILetter(p[0]) && p[1] == ':':
		if len(p) > 2 && !isWinSlash(p[2]) {
			return 0, "", false
		}
		drive = p[0]
		rawRest = p[2:]
	default:
		return 0, "", false
	}
	cleaned := posixpath.Clean("/" + strings.ReplaceAll(rawRest, "\\", "/"))
	return upperDrive(drive), cleaned, true
}

// formatWindowsNativeDrivePath formats a parsed Windows drive letter and
// slash-cleaned path component as a native Windows absolute path (e.g.
// `C:\Users\Alice\repo`, or `C:\` for a drive root).
func formatWindowsNativeDrivePath(drive byte, cleanedSlashPath string) string {
	cleaned := posixpath.Clean("/" + strings.ReplaceAll(cleanedSlashPath, "\\", "/"))
	return string(upperDrive(drive)) + ":" + strings.ReplaceAll(cleaned, "/", "\\")
}

// normalizeDirInput normalizes a candidate directory path for either POSIX
// (isWindows=false) or Windows (isWindows=true) without touching the
// filesystem:
//
//   - On POSIX: expands "~" and "~/..." against home and requires a leading
//     "/". Leading "/" on paths like "/C:/foo" is preserved and "~\" is never
//     treated as tilde expansion.
//   - On Windows: rejects NUL bytes and UNC/device paths (\\..., //...,
//     /\..., \/..., \??\..., /??/...) up front, expands "~", "~/...", and
//     "~\..." against home, converts explicit SFTP ("/[A-Za-z]:...") and
//     native ("[A-Za-z]:...") drive paths (canonicalizing bare/root forms to
//     "C:\"), and rejects generic POSIX paths like "/tmp".
func normalizeDirInput(path, home string, isWindows bool) (string, bool) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", false
	}
	if !isWindows {
		if path == "~" || strings.HasPrefix(path, "~/") {
			if home == "" || strings.ContainsRune(home, 0) {
				return "", false
			}
			if path == "~" {
				path = home
			} else {
				path = posixpath.Join(home, path[2:])
			}
		}
		if !strings.HasPrefix(path, "/") {
			return "", false
		}
		return path, true
	}

	if isDisallowedWindowsPath(path) {
		return "", false
	}

	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		if home == "" || strings.ContainsRune(home, 0) || isDisallowedWindowsPath(home) {
			return "", false
		}
		drive, homeRest, ok := parseWindowsDrivePath(home)
		if !ok {
			return "", false
		}
		if path == "~" {
			return formatWindowsNativeDrivePath(drive, homeRest), true
		}
		sub := strings.ReplaceAll(path[2:], "\\", "/")
		return formatWindowsNativeDrivePath(drive, homeRest+"/"+sub), true
	}

	drive, rest, ok := parseWindowsDrivePath(path)
	if !ok {
		return "", false
	}
	return formatWindowsNativeDrivePath(drive, rest), true
}

// dir normalizes path for the host platform (expanding "~"/"~/" on POSIX, and
// "~"/"~/"/"~\" plus SFTP/native drive paths on Windows while rejecting UNC
// and device paths before os.Stat) and returns it only when it names an
// existing absolute directory; "" otherwise.
func dir(path string) string {
	home := ""
	if path == "~" || strings.HasPrefix(path, "~/") || (runtime.GOOS == "windows" && strings.HasPrefix(path, `~\`)) {
		home = homeDir()
	}
	norm, ok := normalizeDirInput(path, home, runtime.GOOS == "windows")
	if !ok || !filepath.IsAbs(norm) {
		return ""
	}
	if info, err := os.Stat(norm); err == nil && info.IsDir() {
		return norm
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
