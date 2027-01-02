package muxer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	hcWorkspaceLabelKey     = "workspace"
	hcHerdrSpaceLabelKey    = "herdr.space"
	hcHerdrTabLabelKey      = "herdr.tab"
	hcOvisWorkspaceLabelKey = "ovis.workspace"
	hcWhereLabelKey         = "where"
	hcDefaultWorkspace      = "main"
)

// hcValidWorkspace returns a trimmed non-empty native workspace identifier
// matching Flutter's isNativeTerminalWorkspace contract, or "" if raw is empty
// or path-like ("/...", "~", "~/...").
func hcValidWorkspace(raw string) string {
	ws := strings.TrimSpace(raw)
	if ws == "" || strings.HasPrefix(ws, "/") || ws == "~" || strings.HasPrefix(ws, "~/") {
		return ""
	}
	return ws
}

// hcTerminalResolvedSpace returns t's sanitized space/workspace identifier and
// whether it came from labels["herdr.space"] (true) rather than
// labels["workspace"] (false). Unlabeled terminals return ("", false) and stay
// hidden as background workers.
func hcTerminalResolvedSpace(t *hcTerminal) (id string, isHerdrSpace bool) {
	if t == nil || len(t.Labels) == 0 {
		return "", false
	}
	if sp := hcValidWorkspace(t.Labels[hcHerdrSpaceLabelKey]); sp != "" {
		return sp, true
	}
	if ws := hcValidWorkspace(t.Labels[hcWorkspaceLabelKey]); ws != "" {
		return ws, false
	}
	return "", false
}

// hcTerminalVisible reports whether t is a live local terminal opted into a
// space or workspace (labels["herdr.space"] or labels["workspace"]).
func hcTerminalVisible(t *hcTerminal) bool {
	if !hcTerminalLive(t) {
		return false
	}
	wsID, _ := hcTerminalResolvedSpace(t)
	return wsID != ""
}

func hcWhereSpacePrefix(raw string) string {
	before, _, ok := strings.Cut(raw, " / ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(before)
}

func newHerdrID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

func newHerdrSpaceID() string { return newHerdrID("sp") }
func newHerdrTabID() string   { return newHerdrID("tb") }

func (h *hcHub) orderedVisibleTermsLocked() []*hcTerminal {
	visible := make([]*hcTerminal, 0, len(h.order))
	for _, addr := range h.order {
		if t := h.terms[addr]; hcTerminalVisible(t) {
			visible = append(visible, t)
		}
	}
	if len(visible) == 0 || len(h.herdrSpaceOrder) == 0 {
		return visible
	}
	byDocSpace := make(map[string][]*hcTerminal, len(h.herdrSpaceOrder))
	inDoc := make(map[string]bool, len(h.herdrSpaceOrder))
	for _, sp := range h.herdrSpaceOrder {
		inDoc[sp] = true
	}
	var rest []*hcTerminal
	hasDocTerm := false
	for _, t := range visible {
		if sp, isHerdr := hcTerminalResolvedSpace(t); isHerdr && inDoc[sp] {
			byDocSpace[sp] = append(byDocSpace[sp], t)
			hasDocTerm = true
		} else {
			rest = append(rest, t)
		}
	}
	if !hasDocTerm {
		return visible
	}
	ordered := make([]*hcTerminal, 0, len(visible))
	for _, sp := range h.herdrSpaceOrder {
		ordered = append(ordered, byDocSpace[sp]...)
	}
	ordered = append(ordered, rest...)
	return ordered
}

func (h *hcHub) resolveHerdrSpaceLabelLocked(spaceID, firstOvisWorkspace, firstCwd, firstWhere, home string) string {
	if sp, ok := h.herdrSpaces[spaceID]; ok && sp.Name != "" {
		return sp.Name
	}
	if firstOvisWorkspace != "" {
		return firstOvisWorkspace
	}
	if lbl := workspaceLabelForDir(firstCwd, home); lbl != "" {
		return lbl
	}
	if sp, ok := h.herdrSpaces[spaceID]; ok {
		if lbl := workspaceLabelForDir(sp.Folder, home); lbl != "" {
			return lbl
		}
	}
	if firstWhere != "" {
		return firstWhere
	}
	return spaceID
}

func (h *hcHub) herdrSpaceOvisWorkspaceLocked(spaceID string) string {
	if spaceID == "" {
		return ""
	}
	for _, addr := range h.order {
		t := h.terms[addr]
		if !hcTerminalLive(t) {
			continue
		}
		if sp, isHerdr := hcTerminalResolvedSpace(t); isHerdr && sp == spaceID {
			if name := strings.TrimSpace(t.Labels[hcOvisWorkspaceLabelKey]); name != "" {
				return name
			}
		}
	}
	return ""
}

func (h *hcHub) knownHerdrSpaceIDsLocked() []string {
	var ids []string
	seen := make(map[string]bool)
	add := func(raw string) {
		id := hcValidWorkspace(raw)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for _, id := range h.herdrSpaceOrder {
		add(id)
	}
	for _, addr := range h.order {
		t := h.terms[addr]
		if !hcTerminalLive(t) {
			continue
		}
		if sp, isHerdr := hcTerminalResolvedSpace(t); isHerdr {
			add(sp)
		}
	}
	return ids
}

func (h *hcHub) neighbourUnitLocked(id string) string {
	if t := h.terms[id]; t != nil && hcTerminalLocal(t.Address) {
		if targetWS, _ := hcTerminalResolvedSpace(t); targetWS != "" {
			sameWS := make([]string, 0, len(h.order))
			for _, addr := range h.order {
				if addr == id {
					sameWS = append(sameWS, addr)
					continue
				}
				if other := h.terms[addr]; hcTerminalVisible(other) {
					if otherWS, _ := hcTerminalResolvedSpace(other); otherWS == targetWS {
						sameWS = append(sameWS, other.Address)
					}
				}
			}
			if next := neighbourUnit(sameWS, id); next != "" {
				return next
			}
		}
	}
	return neighbourUnit(h.visibleIDsLocked(), id)
}

// Tabs returns the cached visible live local hc terminals (those carrying a
// valid labels["herdr.space"] or labels["workspace"] label) as Tab units,
// synced with any queued server events. Unlabeled background workers and
// remote-machine mirror addresses are excluded. Herdr.app space labels resolve
// from the read-only cached "herdr-app" doc, live labels["ovis.workspace"],
// first live cwd, doc folder, "where" label prefix, or raw space ID.
func (h *hcHub) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return nil, "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	defer h.mu.Unlock()

	visibleTerms := h.orderedVisibleTermsLocked()
	if len(visibleTerms) == 0 {
		return nil, "", nil
	}

	var firstOvisWorkspaceBySpace map[string]string
	var firstCwdBySpace map[string]string
	var firstWhereBySpace map[string]string
	for _, t := range visibleTerms {
		ws, isHerdr := hcTerminalResolvedSpace(t)
		if !isHerdr {
			continue
		}
		if firstCwdBySpace == nil {
			firstOvisWorkspaceBySpace = make(map[string]string)
			firstCwdBySpace = make(map[string]string)
			firstWhereBySpace = make(map[string]string)
		}
		if _, ok := firstOvisWorkspaceBySpace[ws]; !ok {
			if name := strings.TrimSpace(t.Labels[hcOvisWorkspaceLabelKey]); name != "" {
				firstOvisWorkspaceBySpace[ws] = name
			}
		}
		if _, ok := firstCwdBySpace[ws]; !ok {
			if c := hcTerminalCwd(t); c != "" {
				firstCwdBySpace[ws] = c
			}
		}
		if _, ok := firstWhereBySpace[ws]; !ok {
			if w := hcWhereSpacePrefix(t.Labels[hcWhereLabelKey]); w != "" {
				firstWhereBySpace[ws] = w
			}
		}
	}

	home := homeDir()
	tabs := make([]Tab, 0, len(visibleTerms))
	cwd := ""
	activeUnit := firstNonEmpty(q.Unit, h.lastUnit)
	for _, t := range visibleTerms {
		active := activeUnit != "" && t.Address == activeUnit
		paneCwd := hcTerminalCwd(t)
		status, statusTitle, statusApp := hcTerminalStatusDetails(t)
		labelIn := hcTerminalLabelInput(t, statusTitle, statusApp)
		ws, isHerdr := hcTerminalResolvedSpace(t)
		wsLabel := ws
		if isHerdr {
			wsLabel = h.resolveHerdrSpaceLabelLocked(ws, firstOvisWorkspaceBySpace[ws], firstCwdBySpace[ws], firstWhereBySpace[ws], home)
		}
		var cols, rows int
		if t.Cols > 0 && t.Rows > 0 {
			cols, rows = int(t.Cols), int(t.Rows)
		}
		tabs = append(tabs, Tab{
			ID:             t.Address,
			Title:          resolveTabTitle(labelIn),
			App:            resolveTabApp(labelIn),
			Workspace:      ws,
			WorkspaceLabel: wsLabel,
			Active:         active,
			Status:         status,
			Cols:           cols,
			Rows:           rows,
			Foreground:     hcTerminalForeground(t),
			paneCwd:        paneCwd,
		})
		if q.NeedCwd && active {
			cwd = paneCwd
		}
	}
	return tabs, cwd, nil
}

// NoteActive remembers id as the most recently active terminal address for
// cold-start default attaches when no explicit unit is requested.
func (h *hcHub) NoteActive(id string) {
	if id == "" {
		return
	}
	h.mu.Lock()
	h.lastUnit = id
	h.mu.Unlock()
}

// TerminalSize returns the cached (or freshly synced) grid dimensions for
// terminal id, or (0, 0) when unknown.
func (h *hcHub) TerminalSize(ctx context.Context, id string) (uint16, uint16) {
	if id == "" {
		return 0, 0
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return 0, 0
	}
	hc.syncEvents(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.terms[id]; t != nil && t.Cols > 0 && t.Rows > 0 {
		return t.Cols, t.Rows
	}
	return 0, 0
}

// DefaultAttachID returns the last active terminal address if it is still
// visible and live in the hub cache, falling back to the first visible live
// terminal address (or "").
func (h *hcHub) DefaultAttachID(ctx context.Context) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	ids := h.visibleIDsLocked()
	last := h.lastUnit
	h.mu.Unlock()
	if last != "" && slices.Contains(ids, last) {
		return last, nil
	}
	if len(ids) > 0 {
		return ids[0], nil
	}
	return "", nil
}

// FirstLiveID returns the first visible live terminal address from the hub cache.
func (h *hcHub) FirstLiveID(ctx context.Context) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	ids := h.visibleIDsLocked()
	h.mu.Unlock()
	if len(ids) > 0 {
		return ids[0], nil
	}
	return "", nil
}

// NewTab starts a new terminal via `terminal.run` RPC and returns its address.
// Known Herdr.app spaces and default/empty/"main" workspace targets always
// launch with keep=true and labels["herdr.space"] + labels["herdr.tab"] (joining
// q.Unit's space, an existing known space, or minting a fresh space ID),
// inheriting labels["ovis.workspace"] from live terminals in the target space
// when present. Non-Herdr.app custom workspaces (e.g. "fct-jobs") are forwarded
// as labels["workspace"].
func (h *hcHub) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.Unit, err
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.Unit, err
	}
	hc.syncEvents(ctx)

	params := map[string]any{}
	if d := dir(strings.TrimSpace(opts.Cwd)); d != "" {
		params["cwd"] = d
	} else if home := homeDir(); home != "" {
		params["cwd"] = home
	}
	if len(argv) > 0 {
		params["argv"] = argv
	}

	ws := hcValidWorkspace(opts.Workspace)
	h.mu.Lock()
	knownHerdr := h.knownHerdrSpaceIDsLocked()
	activeHerdrSpace := ""
	if q.Unit != "" {
		if t := h.terms[q.Unit]; hcTerminalLive(t) {
			if sp, isHerdr := hcTerminalResolvedSpace(t); isHerdr {
				activeHerdrSpace = sp
			}
		}
	}
	isCustomWS := ws != "" && ws != hcDefaultWorkspace && !slices.Contains(knownHerdr, ws)
	spaceID := ""
	ovisWorkspace := ""
	if !isCustomWS {
		switch {
		case ws != "" && ws != hcDefaultWorkspace:
			spaceID = ws
		case activeHerdrSpace != "":
			spaceID = activeHerdrSpace
		case len(knownHerdr) > 0:
			spaceID = knownHerdr[0]
		}
		if spaceID != "" {
			ovisWorkspace = h.herdrSpaceOvisWorkspaceLocked(spaceID)
		}
	}
	h.mu.Unlock()

	if isCustomWS {
		params["labels"] = map[string]string{hcWorkspaceLabelKey: ws}
	} else {
		if spaceID == "" {
			spaceID = newHerdrSpaceID()
		}
		labels := map[string]string{
			hcHerdrSpaceLabelKey: spaceID,
			hcHerdrTabLabelKey:   newHerdrTabID(),
		}
		if ovisWorkspace != "" {
			labels[hcOvisWorkspaceLabelKey] = ovisWorkspace
		}
		params["keep"] = true
		params["labels"] = labels
	}

	raw, err := hc.client.Call(ctx, "terminal.run", params)
	if err != nil {
		return q.Unit, err
	}
	var created hcTerminal
	if json.Unmarshal(raw, &created) == nil && created.Address != "" {
		if created.State == "" {
			created.State = "live"
		}
		h.mu.Lock()
		h.upsertTerminalLocked(&created)
		h.lastUnit = created.Address
		h.mu.Unlock()
		return created.Address, nil
	}
	return q.Unit, nil
}

// CloseTab kills terminal id via `terminal.kill` RPC, preserving q.Unit when
// closing a non-active terminal or returning the surviving visible neighbour
// (preferring the same resolved space/workspace) when closing the active
// terminal.
func (h *hcHub) CloseTab(ctx context.Context, q Query, id string) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.Unit, err
	}
	hc.syncEvents(ctx)

	closingActive := q.Unit == "" || id == q.Unit
	nextUnit := ""
	if closingActive {
		h.mu.Lock()
		nextUnit = h.neighbourUnitLocked(id)
		h.mu.Unlock()
	}

	if _, err := hc.client.Call(ctx, "terminal.kill", map[string]any{
		"terminal": id,
	}); err != nil {
		if hcIsNotFoundErr(err) {
			return q.Unit, fmt.Errorf("%w: %w", ErrTabNotFound, err)
		}
		return q.Unit, err
	}

	h.mu.Lock()
	if t, ok := h.terms[id]; ok {
		t.State = "finished"
		t.PID = nil
		t.Foreground = nil
		t.Status = nil
		t.Records = nil
	}
	if closingActive {
		h.lastUnit = nextUnit
	} else if h.lastUnit == id {
		h.lastUnit = q.Unit
	}
	h.mu.Unlock()

	if !closingActive {
		return q.Unit, nil
	}
	return nextUnit, nil
}

// EnsureAttachUnit ensures at least one visible live local terminal exists
// before an interactive proto attach, creating one via `terminal.run` with
// keep=true and labels["herdr.space"] + labels["herdr.tab"] when none exist
// (ignoring unlabeled background workers).
func (h *hcHub) EnsureAttachUnit(ctx context.Context, _ Query) error {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	hasVisible := len(h.visibleIDsLocked()) > 0
	spaceID := ""
	if !hasVisible {
		if known := h.knownHerdrSpaceIDsLocked(); len(known) > 0 {
			spaceID = known[0]
		}
	}
	h.mu.Unlock()
	if hasVisible {
		return nil
	}
	if spaceID == "" {
		spaceID = newHerdrSpaceID()
	}

	params := map[string]any{
		"keep": true,
		"labels": map[string]string{
			hcHerdrSpaceLabelKey: spaceID,
			hcHerdrTabLabelKey:   newHerdrTabID(),
		},
	}
	if home := homeDir(); home != "" {
		params["cwd"] = home
	}
	raw, err := hc.client.Call(ctx, "terminal.run", params)
	if err != nil {
		return err
	}
	var created hcTerminal
	if json.Unmarshal(raw, &created) == nil && created.Address != "" {
		if created.State == "" {
			created.State = "live"
		}
		h.mu.Lock()
		h.upsertTerminalLocked(&created)
		h.lastUnit = created.Address
		h.mu.Unlock()
	}
	return nil
}

// fallbackUnit picks a surviving visible neighbour terminal address (preferring
// the same resolved space/workspace) after closedUnit exits.
func (h *hcHub) fallbackUnit(ctx context.Context, _ Query, closedUnit string) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	next := h.neighbourUnitLocked(closedUnit)
	h.mu.Unlock()
	return next, nil
}

// ReadScreen reads the visible screen text of terminal id via OpenRPC
// `terminal.read` with `lines: 0` (read-only screen capture, zero subprocesses).
func (h *hcHub) ReadScreen(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("hc: terminal id required")
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	raw, err := hc.client.Call(ctx, "terminal.read", map[string]any{
		"terminal": id,
		"lines":    0,
	})
	if err != nil {
		if hcIsNotFoundErr(err) {
			return "", fmt.Errorf("%w: %w", ErrTabNotFound, err)
		}
		return "", err
	}
	var resp struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("hc: decode terminal.read: %w", err)
	}
	return resp.Text, nil
}

// SendInput delivers programmatic input to terminal id via hc OpenRPC
// (`terminal.interrupt`, `terminal.send`, `terminal.keys`).
// Note: herdr-core's `terminal.send` pastes text and submits with Enter
// automatically, so when Text is non-empty and Keys is empty, Submit does not
// issue a redundant extra Enter key press.
func (h *hcHub) SendInput(ctx context.Context, id string, req InputRequest) error {
	if id == "" {
		return fmt.Errorf("hc: terminal id required")
	}
	if err := ValidateInputRequest(req); err != nil {
		return err
	}
	hcKeys := make([]string, 0, len(req.Keys)+1)
	for _, k := range req.Keys {
		spec, _ := lookupInputKey(k)
		hcKeys = append(hcKeys, spec.hc)
	}
	// If Submit is requested without Text (or after explicit Keys), append Enter.
	if req.Submit && (req.Text == "" || len(hcKeys) > 0) {
		hcKeys = append(hcKeys, "enter")
	}

	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return err
	}

	wrapErr := func(err error) error {
		if hcIsNotFoundErr(err) {
			return fmt.Errorf("%w: %w", ErrTabNotFound, err)
		}
		return err
	}

	if req.Interrupt {
		if _, err := hc.client.Call(ctx, "terminal.interrupt", map[string]any{
			"terminal": id,
		}); err != nil {
			return wrapErr(err)
		}
	}
	if req.Text != "" {
		if _, err := hc.client.Call(ctx, "terminal.send", map[string]any{
			"terminal": id,
			"text":     req.Text,
			"force":    true,
		}); err != nil {
			return wrapErr(err)
		}
	}
	if len(hcKeys) > 0 {
		if _, err := hc.client.Call(ctx, "terminal.keys", map[string]any{
			"terminal": id,
			"keys":     hcKeys,
		}); err != nil {
			return wrapErr(err)
		}
	}
	return nil
}
