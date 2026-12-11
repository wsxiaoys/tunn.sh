package muxer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

var hcHubs = newHubRegistry(func(h *hcHub) { h.close() })

// hcHubFor returns the shared persistent framed hub for sockPath, creating it
// lazily on first use.
func hcHubFor(sockPath string) *hcHub {
	return hcHubs.forKey(sockPath, newHCHub)
}

// closeHCHub closes and removes the cached hub for sockPath (used in tests).
func closeHCHub(sockPath string) {
	hcHubs.closeKey(sockPath)
}

// resetHCHubs closes and clears every cached hcHub (used in tests).
func resetHCHubs() {
	hcHubs.reset()
}

// hcStatus is one OSC 7501 status record from herdr-core's Terminal API.
type hcStatus struct {
	State    string `json:"state"`
	Kind     string `json:"kind"`
	Msg      string `json:"msg"`
	App      string `json:"app"`
	Title    string `json:"title"`
	Progress *uint8 `json:"progress"`
}

// hcForeground is the live foreground process metadata reported by herdr-core.
type hcForeground struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}

// hcTerminal mirrors herdr-core's Terminal object returned by events.subscribe,
// terminal.list, terminal.get, terminal.run, and terminal.attach.
type hcTerminal struct {
	Address    string              `json:"address"`
	Name       string              `json:"name"`
	Title      string              `json:"title"`
	Agent      string              `json:"agent"`
	Template   string              `json:"template"`
	Argv       []string            `json:"argv"`
	Cwd        string              `json:"cwd"`
	State      string              `json:"state"`
	Keep       bool                `json:"keep"`
	Labels     map[string]string   `json:"labels"`
	Cols       uint16              `json:"cols"`
	Rows       uint16              `json:"rows"`
	PID        *uint32             `json:"pid"`
	Reason     string              `json:"reason"`
	ExitCode   *int32              `json:"exit_code"`
	Signal     *int32              `json:"signal"`
	Turn       uint64              `json:"turn"`
	Reported   bool                `json:"reported"`
	Status     *hcStatus           `json:"status"`
	StatusMs   *uint64             `json:"status_ms"`
	Records    map[string]hcStatus `json:"records"`
	Foreground *hcForeground       `json:"foreground"`
}

func cloneHCTerminal(t *hcTerminal) *hcTerminal {
	if t == nil {
		return nil
	}
	cp := *t
	if len(t.Argv) > 0 {
		cp.Argv = append([]string(nil), t.Argv...)
	}
	if len(t.Labels) > 0 {
		cp.Labels = make(map[string]string, len(t.Labels))
		for k, v := range t.Labels {
			cp.Labels[k] = v
		}
	}
	if t.PID != nil {
		v := *t.PID
		cp.PID = &v
	}
	if t.ExitCode != nil {
		v := *t.ExitCode
		cp.ExitCode = &v
	}
	if t.Signal != nil {
		v := *t.Signal
		cp.Signal = &v
	}
	if t.Status != nil {
		st := *t.Status
		if t.Status.Progress != nil {
			p := *t.Status.Progress
			st.Progress = &p
		}
		cp.Status = &st
	}
	if t.StatusMs != nil {
		v := *t.StatusMs
		cp.StatusMs = &v
	}
	if len(t.Records) > 0 {
		cp.Records = make(map[string]hcStatus, len(t.Records))
		for k, v := range t.Records {
			if v.Progress != nil {
				p := *v.Progress
				v.Progress = &p
			}
			cp.Records[k] = v
		}
	}
	if t.Foreground != nil {
		fg := *t.Foreground
		if len(t.Foreground.Argv) > 0 {
			fg.Argv = append([]string(nil), t.Foreground.Argv...)
		}
		cp.Foreground = &fg
	}
	return &cp
}

func hcTerminalLive(t *hcTerminal) bool {
	return t != nil && t.Address != "" && (t.State == "" || t.State == "live")
}

func hcTerminalLabelInput(t *hcTerminal, statusTitle, statusApp string) tabLabelInput {
	if t == nil {
		return tabLabelInput{}
	}
	fgName := ""
	fgCwd := ""
	if t.Foreground != nil {
		fgName = normalizeTabLabel(strings.TrimPrefix(strings.TrimSpace(t.Foreground.Name), "-"))
		fgCwd = strings.TrimSpace(t.Foreground.Cwd)
	}
	argvName := ""
	if len(t.Argv) > 0 {
		if a := strings.TrimPrefix(strings.TrimSpace(t.Argv[0]), "-"); a != "" {
			if prog := strings.TrimPrefix(ProgramName(a), "-"); prog != "" && prog != "." && prog != "/" {
				argvName = normalizeTabLabel(prog)
			}
		}
	}
	rawCwd := firstNonEmpty(fgCwd, strings.TrimSpace(t.Cwd))
	home := homeDir()
	return tabLabelInput{
		ExplicitName:   t.Name,
		StatusTitle:    statusTitle,
		TerminalTitle:  t.Title,
		Agent:          firstNonEmpty(statusApp, t.Agent, t.Template),
		Foreground:     fgName,
		Shell:          argvName,
		Cwd:            rawCwd,
		AltCwd:         strings.TrimSpace(t.Cwd),
		WorkspaceLabel: workspaceLabelForDir(rawCwd, home),
		HomeDir:        home,
		Fallback:       t.Address,
	}
}

// hcTerminalTitle chooses a human-readable tab title for an hc terminal via
// the shared label pipeline: explicit user name, cleaned OSC 7501 status title,
// cleaned meaningful OSC title, canonical agent or foreground/argv[0] process
// name, and finally the terminal address.
func hcTerminalTitle(t *hcTerminal) string {
	if t == nil {
		return ""
	}
	_, statusTitle, statusApp := hcTerminalStatusDetails(t)
	return resolveTabTitle(hcTerminalLabelInput(t, statusTitle, statusApp))
}

// hcTerminalCwd prefers the live foreground process cwd over the initial cwd.
func hcTerminalCwd(t *hcTerminal) string {
	if t == nil {
		return ""
	}
	if t.Foreground != nil {
		if d := dir(t.Foreground.Cwd); d != "" {
			return d
		}
	}
	return dir(t.Cwd)
}

// hcTerminalStatusDetails folds both the root OSC 7501 status and all keyed
// records via higherStatus, preserving full state, kind, msg, progress,
// StatusMs -> Since, plus the winning status title and app.
func hcTerminalStatusDetails(t *hcTerminal) (*AgentStatus, string, string) {
	if t == nil {
		return nil, "", ""
	}
	var (
		best        *AgentStatus
		statusTitle string
		statusApp   string
	)
	fold := func(src hcStatus) {
		recTitle := strings.TrimSpace(src.Title)
		recApp := strings.TrimSpace(src.App)
		if st, ok := newAgentStatus(src.State, src.Kind, src.Msg); ok {
			st.Progress = normalizeProgress(src.Progress)
			next := higherStatus(best, &st)
			if next != best {
				if recTitle != "" {
					statusTitle = recTitle
				}
				if recApp != "" {
					statusApp = recApp
				}
			} else {
				if statusTitle == "" && recTitle != "" {
					statusTitle = recTitle
				}
				if statusApp == "" && recApp != "" {
					statusApp = recApp
				}
			}
			best = next
		} else {
			if statusTitle == "" && recTitle != "" {
				statusTitle = recTitle
			}
			if statusApp == "" && recApp != "" {
				statusApp = recApp
			}
		}
	}
	if t.Status != nil {
		fold(*t.Status)
	}
	if len(t.Records) > 0 {
		keys := make([]string, 0, len(t.Records))
		for k := range t.Records {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fold(t.Records[k])
		}
	}
	if best != nil && t.StatusMs != nil && *t.StatusMs > 0 {
		best.Since = time.UnixMilli(int64(*t.StatusMs)).UTC().Format(time.RFC3339)
	}
	return best, statusTitle, statusApp
}

// hcTerminalAgentStatus folds both the root OSC 7501 status and all keyed
// records via higherStatus, preserving full state, kind, msg, progress, and
// native StatusMs timestamp.
func hcTerminalAgentStatus(t *hcTerminal) *AgentStatus {
	best, _, _ := hcTerminalStatusDetails(t)
	return best
}

type hcNotification struct {
	method string
	params json.RawMessage
}

// hcHub maintains a single persistent, auto-reconnecting framed hcConn to one
// local herdr-core socket, caching live terminal metadata incrementally from
// `events.subscribe` notifications and recovering cleanly on `missed` or drop.
type hcHub struct {
	sockPath string
	hubConnSlot[hcHubConn]

	seq      uint64
	order    []string
	terms    map[string]*hcTerminal
	lastUnit string
}

type hcHubConn struct {
	hub       *hcHub
	client    *hcConn
	eventChan uint32
	creditCh  chan struct{}
	hubEventLoop[hcNotification]

	// lineBuf is touched only from the hcConn channel callback (serialized per
	// channel by hcChannelEntry.mu). pendingCredit accumulates bytes consumed on
	// eventChan so run() sends CREDIT frames off the readLoop goroutine.
	lineBuf       []byte
	pendingCredit atomic.Uint32
}

func newHCHub(sockPath string) *hcHub {
	return &hcHub{
		sockPath: sockPath,
		terms:    map[string]*hcTerminal{},
	}
}

func (h *hcHub) close() {
	h.closeConn(func(hc *hcHubConn) {
		_ = hc.client.Close()
		<-hc.done
	})
}

func (hc *hcHubConn) enqueueNotification(method string, params json.RawMessage) {
	cp := append(json.RawMessage(nil), params...)
	hc.enqueue(hcNotification{method: method, params: cp})
}

func (hc *hcHubConn) handleEventChannelFrame(kind uint8, payload []byte) {
	switch kind {
	case hcFrameData:
		if len(payload) == 0 {
			return
		}
		hc.lineBuf = append(hc.lineBuf, payload...)
		for {
			idx := bytes.IndexByte(hc.lineBuf, '\n')
			if idx < 0 {
				break
			}
			line := bytes.TrimSpace(hc.lineBuf[:idx])
			hc.lineBuf = hc.lineBuf[idx+1:]
			if len(line) == 0 {
				continue
			}
			var msg struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &msg) == nil && msg.Method != "" {
				hc.enqueueNotification(msg.Method, msg.Params)
			}
		}
		if len(hc.lineBuf) == 0 {
			hc.lineBuf = hc.lineBuf[:0]
		}
		if hc.pendingCredit.Add(uint32(len(payload))) >= hcCreditBatchBytes {
			select {
			case hc.creditCh <- struct{}{}:
			default:
			}
		}

	case hcFrameClose:
		// Event stream ended; close client so the next operation reconnects.
		go func() { _ = hc.client.Close() }()
	}
}

func (hc *hcHubConn) run() {
	hc.hubEventLoop.run(
		hc.client.Done(),
		hc.creditCh,
		func() {
			if n := hc.pendingCredit.Swap(0); n > 0 && hc.eventChan > 0 {
				_ = hc.client.SendCredit(hc.eventChan, n)
			}
		},
		hc.hub.applyNotification,
		func() {
			rctx, cancel := context.WithTimeout(context.Background(), hcRPCTimeout)
			_ = hc.hub.fullRefresh(rctx, hc.client)
			cancel()
		},
		func() {
			hc.hub.clear(hc)
		},
	)
}

func (h *hcHub) ensureConnected(ctx context.Context) (*hcHubConn, error) {
	return h.ensure(
		func(hc *hcHubConn) <-chan struct{} { return hc.client.Done() },
		func() (*hcHubConn, error) {
			hc := &hcHubConn{
				hub:          h,
				creditCh:     make(chan struct{}, 1),
				hubEventLoop: newHubEventLoop[hcNotification](),
			}
			client, err := hcConnect(ctx, h.sockPath, hc.enqueueNotification)
			if err != nil {
				return nil, err
			}
			hc.client = client

			raw, err := client.Call(ctx, "events.subscribe", map[string]any{})
			if err != nil {
				_ = client.Close()
				return nil, err
			}
			var sub struct {
				Channel   *uint32      `json:"channel"`
				Seq       uint64       `json:"seq"`
				Terminals []hcTerminal `json:"terminals"`
			}
			if err := json.Unmarshal(raw, &sub); err != nil {
				_ = client.Close()
				return nil, fmt.Errorf("hc: decode events.subscribe: %w", err)
			}

			h.replaceSnapshot(sub.Seq, sub.Terminals)

			if sub.Channel != nil && *sub.Channel > 0 {
				hc.eventChan = *sub.Channel
				client.RegisterChannel(*sub.Channel, hcChannelHandler{
					onFrame: hc.handleEventChannelFrame,
				})
			}
			return hc, nil
		},
		func(hc *hcHubConn) { go hc.run() },
	)
}

func (h *hcHub) fullRefresh(ctx context.Context, client *hcConn) error {
	raw, err := client.Call(ctx, "terminal.list", map[string]any{})
	if err != nil {
		return err
	}
	var resp struct {
		Terminals []hcTerminal `json:"terminals"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("hc: decode terminal.list: %w", err)
	}
	h.mu.Lock()
	h.replaceSnapshotLocked(h.seq, resp.Terminals)
	h.mu.Unlock()
	return nil
}

func (h *hcHub) replaceSnapshot(seq uint64, terminals []hcTerminal) {
	h.mu.Lock()
	h.replaceSnapshotLocked(seq, terminals)
	h.mu.Unlock()
}

func (h *hcHub) replaceSnapshotLocked(seq uint64, terminals []hcTerminal) {
	newOrder := make([]string, 0, len(terminals))
	newTerms := make(map[string]*hcTerminal, len(terminals))
	for i := range terminals {
		t := cloneHCTerminal(&terminals[i])
		if t.Address == "" {
			continue
		}
		if _, dup := newTerms[t.Address]; !dup {
			newOrder = append(newOrder, t.Address)
		}
		newTerms[t.Address] = t
	}
	h.seq = seq
	h.order = newOrder
	h.terms = newTerms
}

func (h *hcHub) upsertTerminalLocked(t *hcTerminal) {
	if t == nil || t.Address == "" {
		return
	}
	cp := cloneHCTerminal(t)
	if _, exists := h.terms[cp.Address]; !exists {
		h.order = append(h.order, cp.Address)
	}
	h.terms[cp.Address] = cp
}

func (h *hcHub) removeTerminalLocked(address string) {
	if _, exists := h.terms[address]; !exists {
		return
	}
	delete(h.terms, address)
	h.order = slices.DeleteFunc(h.order, func(a string) bool { return a == address })
}

func (h *hcHub) applyNotification(note hcNotification) {
	switch note.method {
	case "heartbeat":
		return

	case "missed":
		var p struct {
			Seq       uint64       `json:"seq"`
			Terminals []hcTerminal `json:"terminals"`
		}
		if json.Unmarshal(note.params, &p) != nil {
			return
		}
		h.replaceSnapshot(p.Seq, p.Terminals)

	case "event":
		var ev struct {
			Seq      uint64          `json:"seq"`
			Type     string          `json:"type"`
			Terminal string          `json:"terminal"`
			Data     json.RawMessage `json:"data"`
		}
		if json.Unmarshal(note.params, &ev) != nil {
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if ev.Seq > 0 {
			if ev.Seq <= h.seq {
				return
			}
			h.seq = ev.Seq
		}
		h.applyEventLocked(ev.Type, ev.Terminal, ev.Data)
	}
}

func (h *hcHub) applyEventLocked(evType, terminal string, data json.RawMessage) {
	switch evType {
	case "created", "restarted":
		var t hcTerminal
		if json.Unmarshal(data, &t) != nil {
			return
		}
		if t.Address == "" {
			t.Address = terminal
		}
		h.upsertTerminalLocked(&t)

	case "lost":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Reason   string `json:"reason"`
			ExitCode *int32 `json:"exit_code"`
			Signal   *int32 `json:"signal"`
		}
		if json.Unmarshal(data, &p) != nil {
			return
		}
		t.Reason = p.Reason
		t.ExitCode = p.ExitCode
		t.Signal = p.Signal
		t.PID = nil
		t.Foreground = nil

	case "keep":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Keep bool `json:"keep"`
		}
		if json.Unmarshal(data, &p) == nil {
			t.Keep = p.Keep
		}

	case "finished":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Reason   string `json:"reason"`
			ExitCode *int32 `json:"exit_code"`
			Signal   *int32 `json:"signal"`
		}
		_ = json.Unmarshal(data, &p)
		t.State = "finished"
		t.Reason = p.Reason
		t.ExitCode = p.ExitCode
		t.Signal = p.Signal
		t.PID = nil
		t.Foreground = nil
		t.Status = nil
		t.Records = nil

	case "removed":
		h.removeTerminalLocked(terminal)

	case "status":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Status   *hcStatus           `json:"status"`
			Records  map[string]hcStatus `json:"records"`
			Reported bool                `json:"reported"`
			StatusMs *uint64             `json:"status_ms"`
		}
		if json.Unmarshal(data, &p) != nil {
			return
		}
		t.Status = p.Status
		t.Records = p.Records
		t.Reported = p.Reported
		t.StatusMs = p.StatusMs

	case "turn":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Turn uint64 `json:"turn"`
		}
		if json.Unmarshal(data, &p) == nil {
			t.Turn = p.Turn
		}

	case "title":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(data, &p) == nil {
			t.Title = p.Title
		}

	case "labels":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var wrapped struct {
			Labels map[string]string `json:"labels"`
		}
		if json.Unmarshal(data, &wrapped) == nil && wrapped.Labels != nil {
			t.Labels = wrapped.Labels
			return
		}
		var raw map[string]string
		if json.Unmarshal(data, &raw) == nil {
			t.Labels = raw
		}

	case "size":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		var p struct {
			Cols uint16 `json:"cols"`
			Rows uint16 `json:"rows"`
		}
		if json.Unmarshal(data, &p) == nil {
			t.Cols = p.Cols
			t.Rows = p.Rows
		}

	case "foreground":
		t, ok := h.terms[terminal]
		if !ok {
			return
		}
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			t.Foreground = nil
			return
		}
		// Support both direct Foreground object (observed in hc 0.1.23) and
		// {"foreground": ...} wrapper without false-matching argv strings.
		var fields map[string]json.RawMessage
		if json.Unmarshal(trimmed, &fields) != nil {
			return
		}
		if rawFG, hasKey := fields["foreground"]; hasKey {
			if len(bytes.TrimSpace(rawFG)) == 0 || bytes.Equal(bytes.TrimSpace(rawFG), []byte("null")) {
				t.Foreground = nil
				return
			}
			var fg hcForeground
			if json.Unmarshal(rawFG, &fg) == nil {
				t.Foreground = &fg
			}
			return
		}
		var fg hcForeground
		if json.Unmarshal(trimmed, &fg) == nil {
			t.Foreground = &fg
		}
	}
}

func (h *hcHub) liveIDsLocked() []string {
	ids := make([]string, 0, len(h.order))
	for _, addr := range h.order {
		if t := h.terms[addr]; hcTerminalLive(t) {
			ids = append(ids, t.Address)
		}
	}
	return ids
}

// Tabs returns the cached live hc terminals as flat Tab units, synced with any
// queued server events.
func (h *hcHub) Tabs(ctx context.Context, q Query) ([]Tab, string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return nil, "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	defer h.mu.Unlock()

	var tabs []Tab
	cwd := ""
	activeUnit := firstNonEmpty(q.Unit, h.lastUnit)
	for _, addr := range h.order {
		t := h.terms[addr]
		if !hcTerminalLive(t) {
			continue
		}
		active := activeUnit != "" && t.Address == activeUnit
		paneCwd := hcTerminalCwd(t)
		status, statusTitle, statusApp := hcTerminalStatusDetails(t)
		labelIn := hcTerminalLabelInput(t, statusTitle, statusApp)
		tabs = append(tabs, Tab{
			ID:      t.Address,
			Title:   resolveTabTitle(labelIn),
			App:     resolveTabApp(labelIn),
			Active:  active,
			Status:  status,
			paneCwd: paneCwd,
		})
		if q.NeedCwd && active {
			cwd = paneCwd
		}
	}
	if len(tabs) == 0 {
		return nil, "", nil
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

// DefaultAttachID returns the last active terminal address if it is still live
// in the hub cache, falling back to the first live terminal address (or "").
func (h *hcHub) DefaultAttachID(ctx context.Context) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	ids := h.liveIDsLocked()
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

// FirstLiveID returns the first live terminal address from the hub cache.
func (h *hcHub) FirstLiveID(ctx context.Context) (string, error) {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return "", err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	ids := h.liveIDsLocked()
	h.mu.Unlock()
	if len(ids) > 0 {
		return ids[0], nil
	}
	return "", nil
}

// NewTab starts a new terminal via `terminal.run` RPC and returns its address.
func (h *hcHub) NewTab(ctx context.Context, q Query, opts NewTabOpts) (string, error) {
	argv, err := harnessCommand(opts.Harness, opts.Prompt)
	if err != nil {
		return q.Unit, err
	}
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return q.Unit, err
	}

	params := map[string]any{}
	if d := dir(strings.TrimSpace(opts.Cwd)); d != "" {
		params["cwd"] = d
	} else if home := homeDir(); home != "" {
		params["cwd"] = home
	}
	if len(argv) > 0 {
		params["argv"] = argv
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
// closing a non-active terminal or returning the surviving neighbour when
// closing the active terminal.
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
		nextUnit = neighbourUnit(h.liveIDsLocked(), id)
		h.mu.Unlock()
	}

	if _, err := hc.client.Call(ctx, "terminal.kill", map[string]any{
		"terminal": id,
	}); err != nil {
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

// EnsureAttachUnit ensures at least one live terminal exists before an
// interactive proto attach, creating one via `terminal.run` when empty.
func (h *hcHub) EnsureAttachUnit(ctx context.Context, _ Query) error {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return err
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	hasLive := len(h.liveIDsLocked()) > 0
	h.mu.Unlock()
	if hasLive {
		return nil
	}

	params := map[string]any{}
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

// FallbackUnit picks a surviving neighbour terminal address after closedUnit
// exits.
func (h *hcHub) FallbackUnit(ctx context.Context, _ Query, closedUnit string) string {
	hc, err := h.ensureConnected(ctx)
	if err != nil {
		return ""
	}
	hc.syncEvents(ctx)

	h.mu.Lock()
	ids := h.liveIDsLocked()
	h.mu.Unlock()
	return neighbourUnit(ids, closedUnit)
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
