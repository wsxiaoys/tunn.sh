package muxer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// hostGOOS is the current OS name; replaced in tests.
var hostGOOS = runtime.GOOS

type herdrMuxer struct{}

func (herdrMuxer) Name() string      { return "herdr" }
func (herdrMuxer) AttachCmd() string { return "herdr" }

func (herdrMuxer) StripEnv(key string) bool {
	return strings.HasPrefix(key, "HERDR_")
}

// ChildEnv returns the environment a herdr child needs from us: the daemon's
// own HERDR_SOCKET_PATH, re-exported (buildEnv drops every HERDR_* as a
// nesting marker, so a herdr session spawned by a daemon that itself runs
// inside a herdr pane would otherwise lose the server its session belongs to).
//
// Nothing else: a herdr session gets no config file of its own, so the TUI
// runs on the node user's own ~/.config/herdr/config.toml.
func (herdrMuxer) ChildEnv() []string {
	if s := os.Getenv("HERDR_SOCKET_PATH"); s != "" {
		return []string{"HERDR_SOCKET_PATH=" + s}
	}
	return nil
}

// Tabs lists herdr's attach units — one per pane — and (when q.NeedCwd is
// true) the folder the selected unit is in. A herdr unit is a pane, not a tab:
// `herdr terminal attach` binds one terminal, so a split tab is two units.
// herdr's tabs label the units (their workspace's human label comes from
// `herdr workspace list`); `herdr pane list` names the panes, their terminal
// ids, focus, folder and agent. The folder of the selected (or focused) unit
// wins over `pane current`, which names herdr's own focus rather than the
// attached unit.
func (herdrMuxer) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	cwd := ""
	if q.NeedCwd {
		cwd = herdrCwd(ctx)
	}
	out, err := runContext(ctx, "herdr", "tab", "list")
	if err != nil {
		return nil, cwd, err
	}
	tabs, err := herdrTabsParseErr(out)
	if err != nil {
		return nil, cwd, err
	}
	if len(tabs) == 0 {
		return nil, cwd, nil
	}
	if wout, werr := runContext(ctx, "herdr", "workspace", "list"); werr == nil {
		herdrMergeWorkspaceLabels(tabs, herdrWorkspacesParse(wout))
	}
	panes, perr := herdrPanesList(ctx)
	units := herdrUnitsBuild(tabs, panes, herdrPickInFocus(panes, q.Unit))
	if q.NeedCwd {
		if c := activeUnitCwd(units); c != "" {
			cwd = c
		}
	}
	// Return the tab-only fallback units together with the pane-list error:
	// `tunn status` ignores it and keeps its degraded listing, while the agent
	// observer checks it and skips this poll rather than publishing a snapshot
	// with every pane's harness/status missing (which would blank the agents
	// and reset their `since`).
	return units, cwd, perr
}

func (herdrMuxer) SelectTab(ctx context.Context, q Query, id string) (string, error) {
	// The client sends a unit id (a pane's pane_id or terminal_id). herdr's
	// CLI focuses a tab, so the unit's owning tab is resolved first; a bare
	// tab id is used as is. Remember the pick when id names a real pane unit.
	unitTab, paneID := herdrLookupUnit(herdrPanes(ctx), id)
	tab := unitTab
	if tab == "" {
		tab = id
	}
	if err := runMuxer(ctx, "herdr", "tab", "focus", tab); err != nil {
		return q.Unit, err
	}
	// herdr's CLI focuses a tab but cannot address a pane inside it, while a
	// client picks a unit — one pane. Walk the focused tab's pane focus to the
	// picked one, or a pick inside the tab herdr already has focused would
	// leave the client rendering that tab's old pane.
	if paneID != "" {
		herdrFocusPane(ctx, paneID)
	}
	if unitTab != "" {
		return id, nil
	}
	return q.Unit, nil
}

// NewTab creates a tab and focuses it in herdr's active workspace, in opts.Cwd
// when it names an existing absolute directory. A non-empty harness runs that
// coding agent in the new tab's root pane. Clears any remembered unit pick so
// herdr's focus leads again.
func (herdrMuxer) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	if _, err := herdrCreateTab(ctx, opts); err != nil {
		return q.Unit, err
	}
	return "", nil
}

// CloseTab closes the picked pane (or bare tab) and clears any remembered unit
// pick so herdr's focus leads again.
func (herdrMuxer) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	var err error
	// A unit id names a pane: herdr closes the tab itself when its last pane
	// goes. A bare tab id falls back to the tab-close verb.
	if _, pane := herdrLookupUnit(herdrPanes(ctx), id); pane != "" {
		err = runMuxer(ctx, "herdr", "pane", "close", pane)
	} else {
		err = runMuxer(ctx, "herdr", "tab", "close", id)
	}
	if err != nil {
		return q.Unit, err
	}
	return "", nil
}

// CaptureScreen implements ScreenCapturer by reading the pane's recent
// unwrapped plain text via `herdr pane read`.
func (herdrMuxer) CaptureScreen(ctx context.Context, _ Query, id string) (string, error) {
	if id == "" {
		return "", errors.New("herdr: pane id required")
	}
	paneID := id
	if _, resolved := herdrLookupUnit(herdrPanes(ctx), id); resolved != "" {
		paneID = resolved
	}
	out, err := runContext(ctx, "herdr", "pane", "read", paneID, "--source", "recent-unwrapped", "--format", "text", "--lines", "20")
	if err != nil {
		return "", err
	}
	return herdrPaneReadParse(out), nil
}

// CurrentSize implements SizeQuerier by inspecting the target or focused tab's
// pane layout. A single-pane tab reports that pane's width x height; a split
// tab reports the bounding box of all pane rects.
func (herdrMuxer) CurrentSize(ctx context.Context, q Query) (int, int) {
	panes := herdrPanes(ctx)
	targetPane := ""
	if q.Unit != "" {
		_, targetPane = herdrLookupUnit(panes, q.Unit)
	}
	if targetPane == "" {
		for _, p := range panes {
			if p.Focused && p.PaneID != "" {
				targetPane = p.PaneID
				break
			}
		}
	}
	if targetPane == "" && len(panes) > 0 {
		targetPane = panes[0].PaneID
	}
	if targetPane == "" {
		return 0, 0
	}
	layout, ok := herdrLayoutOf(ctx, targetPane)
	if !ok || len(layout.Panes) == 0 {
		return 0, 0
	}
	if len(layout.Panes) == 1 {
		r := layout.Panes[0].Rect
		if r.W > 0 && r.H > 0 {
			return r.W, r.H
		}
		return 0, 0
	}
	maxCols, maxRows := 0, 0
	for _, p := range layout.Panes {
		if p.Rect.W <= 0 || p.Rect.H <= 0 {
			continue
		}
		if right := p.Rect.X + p.Rect.W; right > maxCols {
			maxCols = right
		}
		if bottom := p.Rect.Y + p.Rect.H; bottom > maxRows {
			maxRows = bottom
		}
	}
	return maxCols, maxRows
}

// herdrPaneReadParse extracts the captured text from `herdr pane read` output,
// accepting herdr's JSON envelope (`{"result":{"read":{"text":...}}}` or
// `{"result":{"text":...}}`), flat JSON (`{"text":...}`), or raw plain text.
// A JSON envelope with an explicit `result` or `error` field that carries no
// text (e.g. `text: null` or an error response) returns "" rather than leaking
// raw JSON onto lock-screen notifications.
func herdrPaneReadParse(out []byte) string {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var got struct {
			Result *struct {
				Read *struct {
					Text *string `json:"text"`
				} `json:"read"`
				Text *string `json:"text"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
			Text  *string         `json:"text"`
		}
		if json.Unmarshal(trimmed, &got) == nil {
			if got.Result != nil {
				if got.Result.Read != nil && got.Result.Read.Text != nil {
					return *got.Result.Read.Text
				}
				if got.Result.Text != nil {
					return *got.Result.Text
				}
				return ""
			}
			if len(bytes.TrimSpace(got.Error)) > 0 && !bytes.Equal(bytes.TrimSpace(got.Error), []byte("null")) {
				return ""
			}
			if got.Text != nil {
				return *got.Text
			}
		}
	}
	return string(out)
}

// herdrCwd asks herdr, whose `pane current` reports the focused pane's
// live folder.
func herdrCwd(ctx context.Context) string {
	out, err := runContext(ctx, "herdr", "pane", "current")
	if err != nil {
		return ""
	}
	return herdrPaneCwd(out)
}

// herdrPaneCwd is `herdr pane current`'s answer: the focused pane's live
// folder (foreground_cwd), else where its shell started (cwd).
func herdrPaneCwd(out []byte) string {
	var got struct {
		Result struct {
			Pane struct {
				ForegroundCwd string `json:"foreground_cwd"`
				Cwd           string `json:"cwd"`
			} `json:"pane"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return ""
	}
	if d := dir(got.Result.Pane.ForegroundCwd); d != "" {
		return d
	}
	return dir(got.Result.Pane.Cwd)
}

// herdrTab is one entry of `herdr tab list`: the tab's opaque id, its
// workspace, its label and its place there (herdr numbers unnamed tabs), the
// tab's (or its panes') rolled-up OSC 7501 status, and the tab's panes.
type herdrTab struct {
	ID        string `json:"tab_id"`
	Workspace string `json:"workspace_id"`
	Label     string `json:"label"`
	Number    int    `json:"number"`
	Focused   bool   `json:"focused"`
	rawStatus
	Panes []rawPaneStatus `json:"panes"`
}

// herdrParsedTab pairs a parsed Tab with herdr's internal tab number so
// tabNumber stays private to herdr and never leaks onto Tab.
type herdrParsedTab struct {
	tab    Tab
	number int
}

// herdrAgentSession is the read-only native session reference herdr reports
// on `pane list` when an integration has recorded the pane's session file path
// (e.g. {"agent":"pi","kind":"path","value":"/Users/.../.jsonl"}).
type herdrAgentSession struct {
	Agent string `json:"agent"`
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// rawPaneStatus is one pane record, from either `herdr tab list` (nested in
// its tab) or `herdr pane list` (where tab_id names the owning tab). It also
// carries the pane's process id, herdr's detected agent name (and the name it
// displays for it), the pane's own label and terminal titles, and any native
// agent_session reference.
type rawPaneStatus struct {
	PaneID                string             `json:"pane_id"`
	TerminalID            string             `json:"terminal_id"`
	TabID                 string             `json:"tab_id"`
	WorkspaceID           string             `json:"workspace_id"`
	Focused               bool               `json:"focused"`
	PID                   int                `json:"pid"`
	PanePID               int                `json:"pane_pid"`
	Agent                 string             `json:"agent"`
	DisplayAgent          string             `json:"display_agent"`
	Label                 string             `json:"label"`
	Title                 string             `json:"title"`
	TerminalTitle         string             `json:"terminal_title"`
	TerminalTitleStripped string             `json:"terminal_title_stripped"`
	AgentSession          *herdrAgentSession `json:"agent_session"`
	ForegroundCwd         string             `json:"foreground_cwd"`
	Cwd                   string             `json:"cwd"`
	rawStatus
}

// herdrPaneHarness returns the display harness name herdr reported on this
// pane (from `agent` or `agent_session.agent`), or "" when none. Registered
// agents are normalized to their canonical ID; unknown names pass through
// lowercased.
func (p rawPaneStatus) herdrPaneHarness() string {
	if h := displayHarness(p.Agent); h != "" {
		return h
	}
	if p.AgentSession != nil {
		return displayHarness(p.AgentSession.Agent)
	}
	return ""
}

// herdrPickInFocus keeps a client's remembered pick honest. The client can only
// move herdr's tab focus, so a pick is trusted while it names a pane of the tab
// herdr itself has focused — the pick then disambiguates which pane of that tab
// leads. Once herdr's own focus moves to another tab (the person driving the TUI
// with its own keys), the remembered pick is stale and herdr's focus leads.
func herdrPickInFocus(panes []rawPaneStatus, pick string) string {
	if pick == "" {
		return ""
	}
	focusedTab := ""
	for _, p := range panes {
		if p.Focused {
			focusedTab = p.TabID
			break
		}
	}
	if focusedTab == "" {
		return ""
	}
	for _, p := range panes {
		if firstNonEmpty(p.PaneID, p.TerminalID) == pick {
			if p.TabID == focusedTab {
				return pick
			}
			return ""
		}
	}
	return ""
}

// herdrPanesList runs `herdr pane list` and parses it. A non-nil error means
// the command failed or the output was malformed, so the caller may only use
// the result as a degraded fallback.
func herdrPanesList(ctx context.Context) ([]rawPaneStatus, error) {
	out, err := runContext(ctx, "herdr", "pane", "list")
	if err != nil {
		return nil, err
	}
	return herdrPanesParseErr(out)
}

// herdrUnitsBuild flattens herdr's tabs and panes into units, one per
// pane, ordered by (workspace, tab, pane). A unit's id is the pane's pane_id —
// the handle a client echoes back. A tab the pane listing
// omits contributes one unit derived from the tab itself, so a partial listing
// still yields a unit.
func herdrUnitsBuild(tabs []herdrParsedTab, panes []rawPaneStatus, selected string) []Tab {
	byTab := make(map[string][]rawPaneStatus, len(tabs))
	for _, p := range panes {
		byTab[p.TabID] = append(byTab[p.TabID], p)
	}
	// Workspaces in order of first appearance; tabs keep their listing order.
	var wsOrder []string
	seenWS := map[string]bool{}
	tabsByWS := map[string][]herdrParsedTab{}
	for _, tb := range tabs {
		if !seenWS[tb.tab.Workspace] {
			seenWS[tb.tab.Workspace] = true
			wsOrder = append(wsOrder, tb.tab.Workspace)
		}
		tabsByWS[tb.tab.Workspace] = append(tabsByWS[tb.tab.Workspace], tb)
	}
	// A tab herdr gave no place falls back to its order in the workspace.
	for _, ws := range wsOrder {
		for i := range tabsByWS[ws] {
			if tabsByWS[ws][i].number <= 0 {
				tabsByWS[ws][i].number = i + 1
			}
		}
	}

	var units []Tab
	emitted := make(map[string]bool, len(tabs))
	addTab := func(tb herdrParsedTab) {
		emitted[tb.tab.ID] = true
		ps := byTab[tb.tab.ID]
		if len(ps) == 0 {
			units = append(units, herdrUnitFromTab(tb, selected))
			return
		}
		for i, p := range ps {
			units = append(units, herdrUnitFromPane(tb, p, i, len(ps), selected))
		}
	}
	for _, ws := range wsOrder {
		for _, tb := range tabsByWS[ws] {
			addTab(tb)
		}
	}
	// Panes whose tab the tab listing omitted: keep the pane listing's order.
	for _, p := range panes {
		if emitted[p.TabID] {
			continue
		}
		emitted[p.TabID] = true
		ps := byTab[p.TabID]
		for i := range ps {
			units = append(units, herdrUnitFromPane(herdrParsedTab{tab: Tab{ID: p.TabID}, number: 1}, ps[i], i, len(ps), selected))
		}
	}
	return units
}

// herdrUnitFromTab is the unit a tab contributes when the pane listing names
// none of its panes.
func herdrUnitFromTab(tb herdrParsedTab, selected string) Tab {
	u := tb.tab
	u.Title = herdrUnitTitle(tb, nil, 0, 1)
	u.Active = herdrUnitActive(tb.tab.ID, tb.tab.Active, selected)
	return u
}

// herdrUnitFromPane is the attach unit one pane contributes: the pane's label
// chain names it, the pane supplies the id, app, folder, and status.
func herdrUnitFromPane(tb herdrParsedTab, p rawPaneStatus, idx, nPanes int, selected string) Tab {
	id := firstNonEmpty(p.PaneID, p.TerminalID, tb.tab.ID)
	in := herdrUnitLabelInput(tb, &p, idx, nPanes)
	return Tab{
		ID:             id,
		Title:          resolveTabTitle(in),
		App:            resolveTabApp(in),
		Workspace:      tb.tab.Workspace,
		WorkspaceLabel: tb.tab.WorkspaceLabel,
		Active:         herdrUnitActive(id, p.Focused, selected),
		Status:         p.status(),
		paneCwd:        paneFolder(p),
	}
}

func herdrUnitLabelInput(tb herdrParsedTab, p *rawPaneStatus, idx, nPanes int) tabLabelInput {
	in := tabLabelInput{
		GroupName:           herdrCustomTabLabel(tb),
		WorkspaceLabel:      tb.tab.WorkspaceLabel,
		HomeDir:             homeDir(),
		SkipProcessFallback: true,
		Fallback:            strconv.Itoa(herdrTabPlace(tb)),
	}
	if p != nil {
		in.ExplicitName = p.Label
		in.TerminalTitle = firstNonEmpty(p.TerminalTitleStripped, p.TerminalTitle, p.Title)
		in.Agent = firstNonEmpty(p.Agent, p.herdrPaneHarness())
		in.DisplayAgent = p.DisplayAgent
		in.Cwd = p.ForegroundCwd
		in.AltCwd = p.Cwd
	}
	if nPanes > 1 {
		in.Suffix = fmt.Sprintf(" · %d", idx+1)
	}
	return in
}

// herdrUnitTitle names one attach unit; the title is never empty, so a client
// never falls back to the opaque id. It feeds herdr's signals into the shared
// label pipeline (pane label > cleaned meaningful terminal title > custom tab
// label > bare tab place number, keeping herdr's numbered-tab fallback). A tab
// holding more than one pane appends the pane's 1-based index.
func herdrUnitTitle(tb herdrParsedTab, p *rawPaneStatus, idx, nPanes int) string {
	return resolveTabTitle(herdrUnitLabelInput(tb, p, idx, nPanes))
}

// herdrCustomTabLabel is the name a herdr tab was given, "" while herdr names
// it by its place (herdr numbers unnamed tabs, so a label equal to the place
// is not a name).
func herdrCustomTabLabel(tb herdrParsedTab) string {
	l := strings.TrimSpace(tb.tab.Title)
	if l == "" || l == strconv.Itoa(herdrTabPlace(tb)) {
		return ""
	}
	return l
}

// herdrTabPlace is the tab's own place in its workspace, 1 when herdr reported
// none.
func herdrTabPlace(tb herdrParsedTab) int {
	if tb.number > 0 {
		return tb.number
	}
	return 1
}

// herdrUnitActive marks the unit the client selected, or — before any
// selection — the pane herdr has focused.
func herdrUnitActive(id string, focused bool, selected string) bool {
	if selected != "" {
		return id == selected
	}
	return focused
}

// paneFolder is a pane record's folder: its live (foreground) folder, else
// where its shell started.
func paneFolder(p rawPaneStatus) string {
	if d := dir(p.ForegroundCwd); d != "" {
		return d
	}
	return dir(p.Cwd)
}

// activeUnitCwd is the folder of the active unit, "" when none is marked.
func activeUnitCwd(units []Tab) string {
	for i := range units {
		if units[i].Active {
			return units[i].paneCwd
		}
	}
	return ""
}

// herdrTabsParseErr reads `herdr tab list`: result.tabs, each with the tab's
// opaque id, its workspace, its label, whether it is focused, and its OSC 7501
// status — its own, folded together with any pane status it carries.
func herdrTabsParseErr(out []byte) ([]herdrParsedTab, error) {
	var got struct {
		Result struct {
			Tabs []herdrTab `json:"tabs"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, err
	}
	var tabs []herdrParsedTab
	for _, tb := range got.Result.Tabs {
		tab := Tab{ID: tb.ID, Title: tb.Label, Workspace: tb.Workspace, Active: tb.Focused}
		stat := tb.status()
		for _, p := range tb.Panes {
			stat = higherStatus(stat, p.status())
		}
		tab.Status = stat
		tabs = append(tabs, herdrParsedTab{tab: tab, number: tb.Number})
	}
	return tabs, nil
}

// herdrPanesParse reads `herdr pane list`: result.panes, each naming the tab
// it belongs to and its OSC 7501 status.
func herdrPanesParse(out []byte) []rawPaneStatus {
	panes, _ := herdrPanesParseErr(out)
	return panes
}

func herdrPanesParseErr(out []byte) ([]rawPaneStatus, error) {
	var got struct {
		Result struct {
			Panes []rawPaneStatus `json:"panes"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, err
	}
	return got.Result.Panes, nil
}

// herdrWorkspacesParse reads `herdr workspace list`: result.workspaces, each
// with its opaque id and its human label. It returns the id → label map,
// skipping entries herdr reports without a label.
func herdrWorkspacesParse(out []byte) map[string]string {
	var got struct {
		Result struct {
			Workspaces []struct {
				ID    string `json:"workspace_id"`
				Label string `json:"label"`
			} `json:"workspaces"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return nil
	}
	labels := make(map[string]string, len(got.Result.Workspaces))
	for _, w := range got.Result.Workspaces {
		if w.ID != "" && w.Label != "" {
			labels[w.ID] = w.Label
		}
	}
	return labels
}

// herdrMergeWorkspaceLabels stamps each tab with its workspace's human label.
// A tab whose workspace the map does not name keeps an empty label.
func herdrMergeWorkspaceLabels(tabs []herdrParsedTab, labels map[string]string) {
	for i := range tabs {
		if l := labels[tabs[i].tab.Workspace]; l != "" {
			tabs[i].tab.WorkspaceLabel = l
		}
	}
}

// herdrFocusWalkMax bounds a walk to the picked pane: a split tree is finite
// and shallow, so a handful of directional steps always suffices.
const herdrFocusWalkMax = 8

// herdrFocusPane moves the focused tab's pane focus to pane, one directional
// step at a time — the only move herdr's CLI offers inside a tab. Each step
// takes the axis with the larger gap between the two rectangles, which is the
// axis a split moves along. A pane the layout no longer lists, a step that
// changes nothing, or an unreadable answer ends the walk: the tab itself is
// focused by then, which is what a pick got before this walk existed.
func herdrFocusPane(ctx context.Context, pane string) {
	layout, ok := herdrLayoutOf(ctx, pane)
	if !ok {
		return
	}
	for i := 0; i < herdrFocusWalkMax; i++ {
		if layout.FocusedPaneID == "" || layout.FocusedPaneID == pane {
			return
		}
		from, okFrom := layout.rectOf(layout.FocusedPaneID)
		to, okTo := layout.rectOf(pane)
		if !okFrom || !okTo {
			return
		}
		dir := herdrFocusDirection(from, to)
		if dir == "" {
			return
		}
		next, moved, ok := herdrFocusStep(ctx, layout.FocusedPaneID, dir)
		if !ok || !moved {
			return
		}
		layout = next
	}
}

// herdrLayout is `herdr pane layout`'s answer: the focused pane of one tab and
// every pane's rectangle within that tab's area.
type herdrLayout struct {
	FocusedPaneID string `json:"focused_pane_id"`
	Panes         []struct {
		PaneID string    `json:"pane_id"`
		Rect   herdrRect `json:"rect"`
	} `json:"panes"`
}

// herdrRect is one pane's rectangle in the layout, in cells.
type herdrRect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"width"`
	H int `json:"height"`
}

// rectOf is the rectangle of one pane, false when the layout does not list it.
func (l herdrLayout) rectOf(paneID string) (herdrRect, bool) {
	for _, p := range l.Panes {
		if p.PaneID == paneID {
			return p.Rect, true
		}
	}
	return herdrRect{}, false
}

// herdrLayoutOf reads the layout of the tab holding pane.
func herdrLayoutOf(ctx context.Context, pane string) (herdrLayout, bool) {
	out, err := runContext(ctx, "herdr", "pane", "layout", "--pane", pane)
	if err != nil {
		return herdrLayout{}, false
	}
	var got struct {
		Result struct {
			Layout herdrLayout `json:"layout"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return herdrLayout{}, false
	}
	return got.Result.Layout, true
}

// herdrFocusStep focuses the neighbour of pane in direction and returns the
// layout herdr reports afterwards, so the walk needs no second read.
func herdrFocusStep(ctx context.Context, pane, direction string) (herdrLayout, bool, bool) {
	out, err := runContext(ctx, "herdr", "pane", "focus", "--pane", pane, "--direction", direction)
	if err != nil {
		return herdrLayout{}, false, false
	}
	var got struct {
		Result struct {
			Focus struct {
				Changed bool        `json:"changed"`
				Layout  herdrLayout `json:"layout"`
			} `json:"focus"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return herdrLayout{}, false, false
	}
	if !got.Result.Focus.Changed || got.Result.Focus.Layout.FocusedPaneID == "" {
		return herdrLayout{}, false, true
	}
	return got.Result.Focus.Layout, true, true
}

// herdrFocusDirection names the step that closes the larger gap between two
// rectangles, or "" when neither axis separates them.
func herdrFocusDirection(from, to herdrRect) string {
	right := to.X - (from.X + from.W)
	left := from.X - (to.X + to.W)
	down := to.Y - (from.Y + from.H)
	up := from.Y - (to.Y + to.H)
	gap, dir := -1, ""
	for _, c := range []struct {
		gap int
		dir string
	}{{right, "right"}, {left, "left"}, {down, "down"}, {up, "up"}} {
		if c.gap > gap {
			gap, dir = c.gap, c.dir
		}
	}
	return dir
}

// herdrCreateTab creates a focused herdr tab and returns the client-visible
// unit id (its root pane's pane id, else its terminal id) of that pane.
// opts.Cwd selects the starting directory (when it names an existing absolute
// directory), and a non-empty opts.Harness is launched in that pane.
func herdrCreateTab(ctx context.Context, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return "", err
	}
	args := []string{"tab", "create", "--focus"}
	if ws := strings.TrimSpace(opts.Workspace); ws != "" {
		args = append(args, "--workspace", ws)
	}
	if d := dir(strings.TrimSpace(opts.Cwd)); d != "" {
		args = append(args, "--cwd", d)
	}
	out, err := runContext(ctx, "herdr", args...)
	if err != nil {
		return "", err
	}
	paneID, terminalID, paneShell := herdrTabRootPane(out)
	if len(argv) > 0 {
		if paneID == "" {
			return "", errors.New("herdr: tab create reported no pane id")
		}
		cmd, err := shellJoinFor(argv, herdrPaneShell(paneShell))
		if err != nil {
			return "", err
		}
		if err := runMuxer(ctx, "herdr", "pane", "run", paneID, cmd); err != nil {
			return "", err
		}
	}
	if paneID == "" {
		paneID = terminalID
	}
	return paneID, nil
}

// herdrPaneShell resolves the target shell dialect for `herdr pane run`.
// An explicit shell reported by herdr wins; otherwise Unix defaults to $SHELL
// (or "sh") while Windows inspects $SHELL (e.g. Git Bash) then $COMSPEC so
// cmd.exe/unknown Windows shells fail closed instead of receiving POSIX quoting.
func herdrPaneShell(paneShell string) string {
	if s := strings.TrimSpace(paneShell); s != "" {
		return s
	}
	if hostGOOS != "windows" {
		if s := strings.TrimSpace(envLookup("SHELL")); s != "" {
			return s
		}
		return "sh"
	}
	if s := strings.TrimSpace(envLookup("SHELL")); s != "" {
		return s
	}
	return strings.TrimSpace(envLookup("COMSPEC"))
}

// herdrTabRootPane is the root pane a `herdr tab create` reply names: its pane
// id (for `pane run`), its terminal id (the attach unit, when reported), and
// its shell (when reported).
func herdrTabRootPane(out []byte) (paneID, terminalID, shell string) {
	var got struct {
		Result struct {
			RootPane struct {
				PaneID     string `json:"pane_id"`
				TerminalID string `json:"terminal_id"`
				Shell      string `json:"shell"`
			} `json:"root_pane"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return "", "", ""
	}
	return got.Result.RootPane.PaneID, got.Result.RootPane.TerminalID, got.Result.RootPane.Shell
}

// ── herdr units: attach handles ─────────────────────────────────────────────

// herdrPanes lists herdr's panes once, for the unit lookups below.
func herdrPanes(ctx context.Context) []rawPaneStatus {
	out, err := runContext(ctx, "herdr", "pane", "list")
	if err != nil {
		return nil
	}
	return herdrPanesParse(out)
}

// herdrUnitID is the client-visible handle of one pane record: its pane id,
// else its terminal id.
func herdrUnitID(p rawPaneStatus) string {
	return firstNonEmpty(p.PaneID, p.TerminalID)
}

// herdrLookupUnit resolves unit against an already-fetched pane list, returning
// its owning tab id and pane id (both "" when unknown).
func herdrLookupUnit(panes []rawPaneStatus, unit string) (tabID, paneID string) {
	for _, p := range panes {
		if herdrUnitID(p) == unit {
			return p.TabID, p.PaneID
		}
	}
	return "", ""
}
