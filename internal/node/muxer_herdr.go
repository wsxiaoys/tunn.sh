package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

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

func (herdrMuxer) Cwd(ctx context.Context, _ muxQuery) string {
	return herdrCwd(ctx)
}

// Tabs lists herdr's attach units — one per pane — and (when q.needCwd is
// true) the folder the selected unit is in. A herdr unit is a pane, not a tab:
// `herdr terminal attach` binds one terminal, so a split tab is two units.
// herdr's tabs label the units (their workspace's human label comes from
// `herdr workspace list`); `herdr pane list` names the panes, their terminal
// ids, focus, folder and agent. The folder of the selected (or focused) unit
// wins over `pane current`, which names herdr's own focus rather than the
// attached unit.
func (herdrMuxer) Tabs(ctx context.Context, q muxQuery) ([]Tab, string, error) {
	cwd := ""
	if q.needCwd {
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
	units := herdrUnitsBuild(tabs, panes, herdrPickInFocus(panes, q.unit))
	if q.needCwd {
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

func (herdrMuxer) SelectTab(ctx context.Context, q muxQuery, id string) (string, error) {
	// The client sends a unit id (a pane's pane_id or terminal_id). herdr's
	// CLI focuses a tab, so the unit's owning tab is resolved first; a bare
	// tab id is used as is. Remember the pick when id names a real pane unit.
	unitTab := herdrUnitTab(ctx, id)
	tab := unitTab
	if tab == "" {
		tab = id
	}
	if err := runMuxer(ctx, "herdr", "tab", "focus", tab); err != nil {
		return q.unit, err
	}
	// herdr's CLI focuses a tab but cannot address a pane inside it, while a
	// client picks a unit — one pane. Walk the focused tab's pane focus to the
	// picked one, or a pick inside the tab herdr already has focused would
	// leave the client rendering that tab's old pane.
	if pane := herdrUnitPaneID(ctx, id); pane != "" {
		herdrFocusPane(ctx, pane)
	}
	if unitTab != "" {
		return id, nil
	}
	return q.unit, nil
}

// NewTab creates a tab and focuses it, in the given workspace when one is
// named (else herdr's active workspace). A non-empty harness runs that coding
// agent in the new tab's root pane. Clears any remembered unit pick so herdr's
// focus leads again.
func (herdrMuxer) NewTab(ctx context.Context, q muxQuery, workspace, harness string) (string, error) {
	if _, err := herdrCreateTab(ctx, workspace, harness); err != nil {
		return q.unit, err
	}
	return "", nil
}

// CloseTab closes the picked pane (or bare tab) and clears any remembered unit
// pick so herdr's focus leads again.
func (herdrMuxer) CloseTab(ctx context.Context, q muxQuery, id string) (string, error) {
	var err error
	// A unit id names a pane: herdr closes the tab itself when its last pane
	// goes. A bare tab id falls back to the tab-close verb.
	if pane := herdrUnitPaneID(ctx, id); pane != "" {
		err = runMuxer(ctx, "herdr", "pane", "close", pane)
	} else {
		err = runMuxer(ctx, "herdr", "tab", "close", id)
	}
	if err != nil {
		return q.unit, err
	}
	return "", nil
}

func (herdrMuxer) TabProcs(ctx context.Context, _ muxQuery, tb Tab) (int, []procInfo) {
	return herdrPaneProcessInfo(ctx, tb.nativeID)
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
// on `pane list` when an integration has recorded the pane's transcript path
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

// herdrPaneHarness returns the canonical harness name herdr reported on this
// pane (from `agent` or `agent_session.agent`), or "" when none.
func (p rawPaneStatus) herdrPaneHarness() string {
	if h := normalizeHarness(p.Agent); h != "" {
		return h
	}
	if p.AgentSession != nil {
		return normalizeHarness(p.AgentSession.Agent)
	}
	return ""
}

// herdrSessionPath returns the direct transcript file path when herdr's
// `agent_session` carries one (kind == "path").
func (p rawPaneStatus) herdrSessionPath() string {
	if p.AgentSession != nil && p.AgentSession.Kind == "path" && p.AgentSession.Value != "" {
		return p.AgentSession.Value
	}
	return ""
}

// procID is the pane's process id, in whichever field the listing names it.
func (p rawPaneStatus) procID() int {
	if p.PID > 0 {
		return p.PID
	}
	return p.PanePID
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
// chain names it, the pane supplies the id, folder, status and agent.
func herdrUnitFromPane(tb herdrParsedTab, p rawPaneStatus, idx, nPanes int, selected string) Tab {
	id := firstNonEmpty(p.PaneID, p.TerminalID, tb.tab.ID)
	u := Tab{
		ID:             id,
		Title:          herdrUnitTitle(tb, &p, idx, nPanes),
		Workspace:      tb.tab.Workspace,
		WorkspaceLabel: tb.tab.WorkspaceLabel,
		Active:         herdrUnitActive(id, p.Focused, selected),
		Status:         p.status(),
		Harness:        p.herdrPaneHarness(),
		sessionPath:    p.herdrSessionPath(),
		nativeID:       p.PaneID,
		paneCwd:        paneFolder(p),
	}
	u.panes = appendPanePID(u.panes, p.procID())
	return u
}

// herdrUnitTitle names one attach unit; the title is never empty, so a client
// never falls back to the opaque id. The chain, first non-empty wins: the
// pane's own label; the pane's cleaned terminal title when it names something
// (herdrPaneTitle); the tab's custom label (herdrCustomTabLabel); and finally
// "Tab <place>". A tab holding more than one pane appends the pane's 1-based
// index. Titles are normalized to a single line without truncating length —
// clients truncate to their own available width.
func herdrUnitTitle(tb herdrParsedTab, p *rawPaneStatus, idx, nPanes int) string {
	base := ""
	if p != nil {
		base = strings.TrimSpace(p.Label)
		if base == "" {
			base = herdrPaneTitle(*p)
		}
	}
	if base == "" {
		base = herdrCustomTabLabel(tb)
	}
	if base == "" {
		base = "Tab " + strconv.Itoa(herdrTabPlace(tb))
	}
	base = normalizeTabLabel(base)
	if base == "" {
		base = "Tab " + strconv.Itoa(herdrTabPlace(tb))
	}
	if nPanes > 1 {
		base = fmt.Sprintf("%s · %d", base, idx+1)
	}
	return base
}

// normalizeTabLabel takes the first non-blank line and collapses runs of
// whitespace without truncating the title.
func normalizeTabLabel(text string) string {
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if p := strings.Join(strings.Fields(part), " "); p != "" {
			return p
		}
	}
	return ""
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

// herdrPaneTitle is the pane's terminal title when it names something. The
// cleaned title — a shell's user@host prefix and the agent's glyph and spinner
// stripped — is dropped when it only restates where the pane is: the pane's own
// folder, home, the agent's own command line, or a title made only of the
// agent's and the folder's words (a title like "π" or "π - tunn.sh" names
// nothing).
func herdrPaneTitle(p rawPaneStatus) string {
	raw := firstNonEmpty(p.TerminalTitleStripped, p.TerminalTitle, p.Title)
	title := strings.TrimSpace(stripPaneChrome(raw, p.Agent))
	if title == "" || isHomeTitle(title) {
		return ""
	}
	title = shortPathTitle(title)
	if herdrFolderTitle(title, p) || commandLine(title, p.Agent) || herdrGenericTitle(title, p) {
		return ""
	}
	return title
}

// herdrFolderTitle reports whether a title merely restates the pane's folder
// name, which says nothing a client does not already show.
func herdrFolderTitle(title string, p rawPaneStatus) bool {
	for _, path := range []string{p.ForegroundCwd, p.Cwd} {
		if path != "" && title == folderName(path) {
			return true
		}
	}
	return false
}

// herdrGenericTitle reports whether a title is made only of words the pane
// itself already says: its agent's name, the name herdr displays for it, and
// its folder.
func herdrGenericTitle(title string, p rawPaneStatus) bool {
	named := words(title)
	if len(named) == 0 {
		return true
	}
	said := map[string]bool{}
	agent := words(p.Agent)
	for _, w := range agent {
		said[w] = true
	}
	for _, w := range words(p.DisplayAgent) {
		said[w] = true
	}
	for _, path := range []string{p.Cwd, p.ForegroundCwd} {
		if path == "" {
			continue
		}
		for _, w := range words(folderName(path)) {
			said[w] = true
		}
	}
	for _, w := range named {
		if said[w] {
			continue
		}
		// "Claude Code" against an agent herdr reports as "Claude".
		if w == "code" && containsAny(named, agent) {
			continue
		}
		return false
	}
	return true
}

// containsAny reports whether any of words is one of named.
func containsAny(words, named []string) bool {
	for _, w := range words {
		for _, n := range named {
			if w == n {
				return true
			}
		}
	}
	return false
}

// ── herdr pane names ───────────────────────────────────────────────────────

// The bits herdr draws beside a terminal title and the shapes its own
// shortener drops.
var (
	// A shell's "user@host:" prefix on a terminal title.
	shellPrefixRE = regexp.MustCompile(`^[^:@\s]+@[^:@\s]+:`)
	// Herdr's agent glyph and status spinner ("π ⠋").
	agentChromeRE = regexp.MustCompile(`^π\s*[^\p{L}\p{N}\s]?\s*`)
	// A title that is a path ("/…", "~/…", "C:\…") rather than a name.
	pathTitleRE = regexp.MustCompile(`^(?:~$|~[\\/]|/|[A-Za-z]:[\\/])`)
	// A title that is the home folder written out ("~").
	homeTitleRE = regexp.MustCompile(`^~[\\/]?$`)
	// A run of letters and numbers.
	wordRE = regexp.MustCompile(`[\p{L}\p{N}]+`)
)

// stripPaneChrome removes a shell's user@host prefix and, for an agent pane,
// herdr's glyph and spinner from a terminal title.
func stripPaneChrome(title, agent string) string {
	s := shellPrefixRE.ReplaceAllString(title, "")
	if agent == "" {
		return s
	}
	s = agentChromeRE.ReplaceAllString(s, "")
	if agent == "codex" {
		return codexThreadTitle(s)
	}
	return s
}

// codexThreadTitle drops the folder Codex appends after its thread title
// ("Respond to greeting | api"): the row already says where the pane is, in
// full, so only the thread stays. A title that is only the place is left alone.
func codexThreadTitle(title string) string {
	at := strings.LastIndex(title, " | ")
	if at > 0 && strings.TrimSpace(title[:at]) != "" {
		return title[:at]
	}
	return title
}

// shortPathTitle shows a path title as its last folder ("/work/api" is "api");
// any other title is left alone.
func shortPathTitle(title string) string {
	t := strings.TrimSpace(title)
	if pathTitleRE.MatchString(t) {
		return folderName(t)
	}
	return title
}

// folderName is a path's last folder, split on either platform's separator.
func folderName(path string) string {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return path
	}
	return parts[len(parts)-1]
}

// isHomeTitle reports whether a title is a bare home folder ("~"), which names
// no project.
func isHomeTitle(title string) bool {
	return homeTitleRE.MatchString(strings.TrimSpace(title))
}

// commandLine reports whether a title is the agent's own command line: its
// first word is the agent, or a path to it.
func commandLine(text, agent string) bool {
	if agent == "" {
		return false
	}
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	return fields[0] == agent || strings.HasSuffix(fields[0], "/"+agent)
}

// words is a text's letters and numbers, lower-cased.
func words(text string) []string {
	return wordRE.FindAllString(strings.ToLower(text), -1)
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

// herdrTabsParse reads `herdr tab list`: result.tabs, each with the tab's
// opaque id, its workspace, its label, whether it is focused, and its OSC 7501
// status — its own, folded together with any pane status it carries.
func herdrTabsParse(out []byte) []Tab {
	parsed, _ := herdrTabsParseErr(out)
	if len(parsed) == 0 {
		return nil
	}
	tabs := make([]Tab, len(parsed))
	for i, p := range parsed {
		tabs[i] = p.tab
	}
	return tabs
}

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
			tab.panes = appendPanePID(tab.panes, p.procID())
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

// herdrPaneProcessInfo queries `herdr pane process-info --pane <id>` for a
// pane's shell pid and foreground processes when herdr did not already attach
// a direct agent_session path.
func herdrPaneProcessInfo(ctx context.Context, paneID string) (shellPID int, fg []procInfo) {
	if paneID == "" {
		return 0, nil
	}
	out, err := runContext(ctx, "herdr", "pane", "process-info", "--pane", paneID)
	if err != nil {
		return 0, nil
	}
	var got struct {
		Result struct {
			ProcessInfo struct {
				ShellPID            int `json:"shell_pid"`
				ForegroundProcesses []struct {
					PID   int    `json:"pid"`
					Name  string `json:"name"`
					Argv0 string `json:"argv0"`
					Cwd   string `json:"cwd"`
				} `json:"foreground_processes"`
			} `json:"process_info"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return 0, nil
	}
	pi := got.Result.ProcessInfo
	for _, fp := range pi.ForegroundProcesses {
		var argv []string
		if fp.Argv0 != "" {
			argv = append(argv, fp.Argv0)
		}
		fg = append(fg, procInfo{PID: fp.PID, Exe: fp.Name, Argv: argv, Cwd: fp.Cwd})
	}
	return pi.ShellPID, fg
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
// unit id (its root pane's pane id, else its terminal id) of that pane. A
// non-empty harness is launched in that pane.
func herdrCreateTab(ctx context.Context, workspace, harness string) (string, error) {
	cmd, err := harnessCommand(harness)
	if err != nil {
		return "", err
	}
	args := []string{"tab", "create", "--focus"}
	if workspace != "" {
		args = append(args, "--workspace", workspace)
	}
	out, err := runContext(ctx, "herdr", args...)
	if err != nil {
		return "", err
	}
	paneID, terminalID := herdrTabRootPane(out)
	if cmd != "" {
		if paneID == "" {
			return "", errors.New("herdr: tab create reported no pane id")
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

// herdrTabRootPane is the root pane a `herdr tab create` reply names: its pane
// id (for `pane run`) and its terminal id (the attach unit, when reported).
func herdrTabRootPane(out []byte) (paneID, terminalID string) {
	var got struct {
		Result struct {
			RootPane struct {
				PaneID     string `json:"pane_id"`
				TerminalID string `json:"terminal_id"`
			} `json:"root_pane"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &got) != nil {
		return "", ""
	}
	return got.Result.RootPane.PaneID, got.Result.RootPane.TerminalID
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

// herdrUnitTab is the tab a unit belongs to, "" when the unit is unknown.
func herdrUnitTab(ctx context.Context, unit string) string {
	for _, p := range herdrPanes(ctx) {
		if herdrUnitID(p) == unit {
			return p.TabID
		}
	}
	return ""
}

// herdrUnitPaneID is the herdr pane id a unit names, "" when unknown.
func herdrUnitPaneID(ctx context.Context, unit string) string {
	for _, p := range herdrPanes(ctx) {
		if herdrUnitID(p) == unit {
			return p.PaneID
		}
	}
	return ""
}
