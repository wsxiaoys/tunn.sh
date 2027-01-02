package observer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer"
	"tunn.sh/pkg/ext"
)

const (
	defaultSampleInterval = 3 * time.Second
	defaultDebounce       = 400 * time.Millisecond
	defaultCaptureTimeout = 800 * time.Millisecond
	defaultSampleTimeout  = muxer.DefaultSampleBudget

	maxAlertsPerTick    = 3
	maxDismissesPerTick = 5
	maxPendingDismisses = 32

	alertDwell       = 10 * time.Second
	alertDwellActive = 30 * time.Second

	presenceKeyAgents = "agents"
	extNameApp        = "app"
)

var emptyAgentsClearB64 = base64.StdEncoding.EncodeToString([]byte(`{"agents":[]}`))

// Uplink abstracts the ext.Client uplink calls so Observer can be unit-tested
// without a live Unix socket.
type Uplink interface {
	PutPresence(ctx context.Context, key string, req ext.PresenceUpdateRequest) error
	SendPush(ctx context.Context, req ext.PushRequest) (ext.PushResponse, error)
	DismissPush(ctx context.Context, id, roomID string) error
}

// Config configures an Observer.
type Config struct {
	Shell          func() string
	Uplink         Uplink
	Log            io.Writer
	Interval       time.Duration
	Debounce       time.Duration
	CaptureTimeout time.Duration
	Sample         func(ctx context.Context) ([]muxer.Tab, error)
	CaptureSnippet func(ctx context.Context, tabID string) string
	Now            func() time.Time
	HostActive     func() bool
}

type agentSince struct {
	state string
	kind  string
	at    time.Time
}

type cachedSnippet struct {
	tuple   string
	snippet string
}

type emittedAlert struct {
	tuple  string
	id     string
	roomID string
}

type pendingDismiss struct {
	id     string
	roomID string
}

// Observer periodically samples the active muxer's OSC 7501 agent status,
// publishes presence snapshots to PUT /v1/presence/agents, and emits/dismisses
// one-shot alert pushes via POST /v1/push and DELETE /v1/push/{id}.
type Observer struct {
	shell          func() string
	uplink         Uplink
	log            io.Writer
	interval       time.Duration
	debounce       time.Duration
	captureTimeout time.Duration
	sample         func(ctx context.Context) ([]muxer.Tab, error)
	captureSnippet func(ctx context.Context, tabID string) string
	now            func() time.Time
	hostActive     func() bool

	metaMu       sync.Mutex
	metaGen      uint64
	connected    bool
	roomID       string
	nodeName     string
	budgetLimit  int
	budgetSignal bool

	nudgeCh chan struct{}

	// Owned exclusively by Serve() once running.
	since            map[string]agentSince
	snippetCache     map[string]cachedSnippet
	lastSent         []Agent
	haveSent         bool
	seenAlerts       map[string]string
	alertsSeeded     bool
	emittedAlerts    map[string]emittedAlert
	pendingDismisses []pendingDismiss
}

// New creates a new Observer.
func New(cfg Config) *Observer {
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultSampleInterval
	}
	debounce := cfg.Debounce
	if debounce <= 0 {
		debounce = defaultDebounce
	}
	captureTimeout := cfg.CaptureTimeout
	if captureTimeout <= 0 {
		captureTimeout = defaultCaptureTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	hostActiveFn := cfg.HostActive
	if hostActiveFn == nil {
		hostActiveFn = hostActive
	}
	o := &Observer{
		shell:          cfg.Shell,
		uplink:         cfg.Uplink,
		log:            cfg.Log,
		interval:       interval,
		debounce:       debounce,
		captureTimeout: captureTimeout,
		now:            nowFn,
		hostActive:     hostActiveFn,
		nudgeCh:        make(chan struct{}, 1),
		since:          map[string]agentSince{},
		snippetCache:   map[string]cachedSnippet{},
		seenAlerts:     map[string]string{},
		emittedAlerts:  map[string]emittedAlert{},
	}
	if cfg.Sample != nil {
		o.sample = cfg.Sample
	} else {
		o.sample = func(ctx context.Context) ([]muxer.Tab, error) {
			return sampleMuxerTabs(ctx, o.effectiveShell())
		}
	}
	if cfg.CaptureSnippet != nil {
		o.captureSnippet = cfg.CaptureSnippet
	} else {
		o.captureSnippet = func(ctx context.Context, tabID string) string {
			return captureMuxerSnippet(ctx, o.effectiveShell(), tabID, o.captureTimeout)
		}
	}
	return o
}

func (o *Observer) effectiveShell() string {
	if o.shell == nil {
		return ""
	}
	return strings.TrimSpace(o.shell())
}

// HandleEvent processes host-to-extension POST /_events notifications
// (uplink_state and presence_budget).
func (o *Observer) HandleEvent(_ context.Context, ev ext.Event) {
	if o == nil {
		return
	}
	switch ev.Type {
	case ext.EventUplinkState:
		o.SetUplinkState(ev.Connected, ev.Room, ev.Node)
	case ext.EventPresenceBudget:
		if ev.Key != "" && ev.Key != presenceKeyAgents {
			return
		}
		o.metaMu.Lock()
		o.budgetLimit = ev.MaxPayloadBytes
		o.budgetSignal = true
		o.metaMu.Unlock()
		o.nudge()
	}
}

// SetUplinkState updates the live room/node/connection metadata (from
// POST /_events uplink_state or disconnect) and nudges the loop when connected
// or when room/node changes.
func (o *Observer) SetUplinkState(connected bool, roomID, nodeName string) {
	if o == nil {
		return
	}
	o.metaMu.Lock()
	o.metaGen++
	changed := o.applyUplinkStateLocked(connected, roomID, nodeName)
	o.metaMu.Unlock()
	if connected && changed {
		o.nudge()
	}
}

func (o *Observer) applyUplinkStateLocked(connected bool, roomID, nodeName string) bool {
	changed := o.connected != connected || o.roomID != roomID || o.nodeName != nodeName
	o.connected = connected
	if roomID != "" || !connected {
		o.roomID = roomID
	}
	if nodeName != "" || !connected {
		o.nodeName = nodeName
	}
	if !connected {
		o.budgetLimit = 0
		o.budgetSignal = false
	}
	return changed
}

func (o *Observer) currentMetaGen() uint64 {
	o.metaMu.Lock()
	gen := o.metaGen
	o.metaMu.Unlock()
	return gen
}

// SeedStatusFromSocket queries GET /v1/status on daemon.sock to seed initial
// connected/room/node state upon connecting to the host. If a newer
// SetUplinkState arrived while the HTTP request was in flight, the stale seed
// is discarded.
func (o *Observer) SeedStatusFromSocket(ctx context.Context, sockPath string) {
	if o == nil || strings.TrimSpace(sockPath) == "" {
		return
	}
	o.seedStatusFromSocketWithGen(ctx, sockPath, o.currentMetaGen())
}

// SeedStatusFromSocketAsync snapshots metaGen synchronously on the caller
// goroutine (e.g. ext.ClientConfig.OnConnected before /_events or
// OnDisconnected can run) and performs the bounded GET /v1/status seed in a
// background goroutine.
func (o *Observer) SeedStatusFromSocketAsync(ctx context.Context, sockPath string) {
	if o == nil || strings.TrimSpace(sockPath) == "" {
		return
	}
	gen := o.currentMetaGen()
	go func() {
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		o.seedStatusFromSocketWithGen(sctx, sockPath, gen)
	}()
}

func (o *Observer) seedStatusFromSocketWithGen(ctx context.Context, sockPath string, gen uint64) {
	connected, room, nodeName, err := FetchDaemonStatus(ctx, sockPath)
	if err != nil {
		return
	}
	if !connected && room == "" && nodeName == "" {
		return
	}
	o.metaMu.Lock()
	if o.metaGen != gen {
		o.metaMu.Unlock()
		return
	}
	o.metaGen++
	changed := o.applyUplinkStateLocked(connected, room, nodeName)
	o.metaMu.Unlock()
	if connected && changed {
		o.nudge()
	}
}

// FetchDaemonStatus reads GET /v1/status over daemon.sock and returns whether
// the node is connected plus its current room ID and node name.
func FetchDaemonStatus(ctx context.Context, sockPath string) (connected bool, room, nodeName string, err error) {
	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dctx, "unix", sockPath)
		},
		DisableCompression: true,
	}
	defer tr.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://daemon/v1/status", nil)
	if err != nil {
		return false, "", "", err
	}
	resp, err := (&http.Client{Transport: tr, Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return false, "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, "", "", fmt.Errorf("status http %d", resp.StatusCode)
	}
	var payload struct {
		State string `json:"state"`
		Room  string `json:"room"`
		Node  string `json:"node"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&payload); err != nil {
		return false, "", "", err
	}
	return payload.State == "connected", payload.Room, payload.Node, nil
}

func (o *Observer) nudge() {
	select {
	case o.nudgeCh <- struct{}{}:
	default:
	}
}

func (o *Observer) snapshotConnectionMeta() (connected bool, roomID, nodeName string) {
	o.metaMu.Lock()
	defer o.metaMu.Unlock()
	return o.connected, o.roomID, o.nodeName
}

func (o *Observer) snapshotMeta() (connected bool, roomID, nodeName string, budgetLimit int, budgetSignal bool) {
	o.metaMu.Lock()
	defer o.metaMu.Unlock()
	connected = o.connected
	roomID = o.roomID
	nodeName = o.nodeName
	budgetLimit = o.budgetLimit
	budgetSignal = o.budgetSignal
	o.budgetLimit = 0
	o.budgetSignal = false
	return
}

func (o *Observer) sampleBudget(ctx context.Context) time.Duration {
	return muxer.ActiveProvider(ctx, muxer.Query{Shell: o.effectiveShell()}).EffectiveSampleBudget(defaultSampleTimeout)
}

func sampleMuxerTabs(ctx context.Context, shell string) ([]muxer.Tab, error) {
	q := muxer.Query{Shell: shell, NeedCwd: false}
	p := muxer.ActiveProvider(ctx, q)
	if p == nil || !p.SupportsAgentStatus() {
		return nil, nil
	}
	tabs, _, err := muxer.Tabs(ctx, p.Muxer, q)
	if err != nil {
		return nil, err
	}
	return tabs, nil
}

func captureMuxerSnippet(ctx context.Context, shell, tabID string, timeout time.Duration) string {
	if tabID == "" {
		return ""
	}
	q := muxer.Query{Shell: shell, NeedCwd: false}
	m := muxer.Active(ctx, q)
	sc, ok := m.(muxer.ScreenCapturer)
	if !ok {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := sc.CaptureScreen(cctx, q, tabID)
	if err != nil || raw == "" {
		return ""
	}
	return muxer.CleanScreenSnippet(raw, MaxAlertSnippetLines, MaxAlertSnippetBytes)
}

func isAlertableState(state string) bool {
	return state == "blocked" || state == "error"
}

func isSnippetState(state string) bool {
	return state == "blocked" || state == "error"
}

func alertTuple(state, since string) string {
	return state + "\x00" + since
}

func cloneAgents(in []Agent) []Agent {
	if in == nil {
		return nil
	}
	out := make([]Agent, len(in))
	copy(out, in)
	for i := range out {
		out[i].Progress = muxer.CloneUint8(out[i].Progress)
	}
	return out
}

func (o *Observer) buildSnapshot(tabs []muxer.Tab) []Agent {
	now := o.now().UTC()
	out := make([]Agent, 0)
	seen := make(map[string]bool, len(tabs))

	for _, tb := range tabs {
		if tb.Status == nil {
			continue
		}
		state := tb.Status.State
		kind := ""
		if state == "blocked" {
			kind = tb.Status.Kind
		}
		seen[tb.ID] = true

		since := ""
		if native := muxer.NormalizeStatusSince(tb.Status.Since); native != "" {
			since = native
			if t, err := time.Parse(time.RFC3339, native); err == nil {
				o.since[tb.ID] = agentSince{state: state, kind: kind, at: t.UTC()}
			}
		} else {
			prev, ok := o.since[tb.ID]
			at := now
			if ok && prev.state == state && prev.kind == kind {
				at = prev.at
			} else {
				o.since[tb.ID] = agentSince{state: state, kind: kind, at: at}
			}
			since = at.Format(time.RFC3339)
		}

		out = append(out, Agent{
			Tab:            tb.ID,
			Title:          tb.Title,
			App:            tb.App,
			Workspace:      tb.Workspace,
			WorkspaceLabel: tb.WorkspaceLabel,
			Cwd:            tb.Cwd,
			CwdLabel:       tb.CwdLabel,
			State:          state,
			Kind:           kind,
			Msg:            tb.Status.Msg,
			PrevMsg:        tb.Status.PrevMsg,
			Progress:       muxer.CloneUint8(tb.Status.Progress),
			Since:          since,
		})
	}
	for id := range o.since {
		if !seen[id] {
			delete(o.since, id)
		}
	}
	return out
}

func (o *Observer) attachSnippets(ctx context.Context, snap []Agent) {
	if o.snippetCache == nil {
		o.snippetCache = map[string]cachedSnippet{}
	}
	live := make(map[string]bool, len(snap))
	captures := 0
	for i := range snap {
		a := &snap[i]
		if !isSnippetState(a.State) || a.Tab == "" {
			continue
		}
		live[a.Tab] = true
		tuple := alertTuple(a.State, a.Since)
		if cached, ok := o.snippetCache[a.Tab]; ok && cached.tuple == tuple {
			a.Snippet = cached.snippet
			continue
		}
		if o.captureSnippet == nil || captures >= maxAlertsPerTick {
			delete(o.snippetCache, a.Tab)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, o.captureTimeout)
		snippet := CleanAlertSnippet(
			o.captureSnippet(cctx, a.Tab),
			MaxAlertSnippetLines,
			MaxAlertSnippetBytes,
		)
		cancel()
		o.snippetCache[a.Tab] = cachedSnippet{
			tuple:   tuple,
			snippet: snippet,
		}
		a.Snippet = snippet
		captures++
	}
	for tab := range o.snippetCache {
		if !live[tab] {
			delete(o.snippetCache, tab)
		}
	}
}

func marshalAgentsPayload(agents []Agent) ([]byte, error) {
	if agents == nil {
		agents = []Agent{}
	}
	return json.Marshal(struct {
		Agents []Agent `json:"agents"`
	}{Agents: agents})
}

// trimAgentsToBudget trims optional Snippet fields tail-first, then drops tail
// agents, until the marshaled {"agents":[...]} payload fits within maxBytes
// (if maxBytes > 0). Returns the trimmed agents slice and marshaled bytes.
func trimAgentsToBudget(agents []Agent, maxBytes int) ([]Agent, []byte, bool) {
	work := cloneAgents(agents)
	if work == nil {
		work = []Agent{}
	}
	raw, err := marshalAgentsPayload(work)
	if err != nil {
		return nil, nil, false
	}
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return work, raw, true
	}
	// Strip snippets tail-first before dropping any agent.
	for i := len(work) - 1; i >= 0; i-- {
		if work[i].Snippet == "" {
			continue
		}
		work[i].Snippet = ""
		raw, err = marshalAgentsPayload(work)
		if err != nil {
			return nil, nil, false
		}
		if len(raw) <= maxBytes {
			return work, raw, true
		}
	}
	// Drop tail agents until payload fits (down to empty list).
	for n := len(work) - 1; n >= 0; n-- {
		raw, err = marshalAgentsPayload(work[:n])
		if err != nil {
			return nil, nil, false
		}
		if len(raw) <= maxBytes {
			return work[:n], raw, true
		}
	}
	return nil, nil, false
}

// stepDownAgents removes one trailing snippet (tail-first), or drops one tail
// agent when no snippets remain. Used when a 413 response reports no explicit
// max_payload_bytes.
func stepDownAgents(agents []Agent) ([]Agent, bool) {
	work := cloneAgents(agents)
	for i := len(work) - 1; i >= 0; i-- {
		if work[i].Snippet != "" {
			work[i].Snippet = ""
			return work, true
		}
	}
	if len(work) > 0 {
		return work[:len(work)-1], true
	}
	return nil, false
}

func (o *Observer) publishPresence(ctx context.Context, snap []Agent, initialBudget int) {
	if o.uplink == nil {
		return
	}
	if snap == nil {
		snap = []Agent{}
	}
	sanitized, ok := SanitizeAgents(snap)
	if !ok {
		return
	}

	cur := sanitized
	var raw []byte
	if initialBudget > 0 {
		var fits bool
		cur, raw, fits = trimAgentsToBudget(cur, initialBudget)
		if !fits {
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn-app: presence payload cannot fit within %d bytes\n", initialBudget)
			}
			return
		}
	} else {
		var err error
		raw, err = marshalAgentsPayload(cur)
		if err != nil {
			return
		}
	}

	for attempt := 0; attempt <= len(sanitized)*2+2; attempt++ {
		err := o.uplink.PutPresence(ctx, presenceKeyAgents, ext.PresenceUpdateRequest{
			Ext:                    extNameApp,
			PayloadB64:             base64.StdEncoding.EncodeToString(raw),
			OnDisconnectPayloadB64: emptyAgentsClearB64,
			Counters:               CountAgents(cur),
		})
		if err == nil {
			o.lastSent = cloneAgents(snap)
			o.haveSent = true
			return
		}
		var budgetErr *ext.BudgetError
		if errors.As(err, &budgetErr) {
			if budgetErr.MaxPayloadBytes > 0 {
				next, nextRaw, fits := trimAgentsToBudget(cur, budgetErr.MaxPayloadBytes)
				if !fits || (len(nextRaw) == len(raw) && len(next) == len(cur)) {
					if o.log != nil {
						fmt.Fprintf(o.log, "tunn-app: presence 413 cannot trim further (budget=%d): %v\n", budgetErr.MaxPayloadBytes, err)
					}
					return
				}
				cur, raw = next, nextRaw
				continue
			}
			next, stepped := stepDownAgents(cur)
			if !stepped {
				return
			}
			nextRaw, merr := marshalAgentsPayload(next)
			if merr != nil {
				return
			}
			cur, raw = next, nextRaw
			continue
		}
		if o.log != nil {
			fmt.Fprintf(o.log, "tunn-app: presence publish: %v\n", err)
		}
		return
	}
}

func (o *Observer) collectAlerts(snap []Agent) []Agent {
	if o.seenAlerts == nil {
		o.seenAlerts = map[string]string{}
	}
	if !o.alertsSeeded {
		for _, a := range snap {
			if !isAlertableState(a.State) || a.Since == "" {
				continue
			}
			san, ok := SanitizeAgents([]Agent{a})
			if !ok || len(san) != 1 {
				continue
			}
			a = san[0]
			o.seenAlerts[a.Tab] = alertTuple(a.State, a.Since)
		}
		o.alertsSeeded = true
		return nil
	}

	live := make(map[string]string, len(snap))
	var candidates []Agent
	for _, a := range snap {
		if !isAlertableState(a.State) || a.Since == "" {
			continue
		}
		san, ok := SanitizeAgents([]Agent{a})
		if !ok || len(san) != 1 {
			continue
		}
		a = san[0]
		tuple := alertTuple(a.State, a.Since)
		live[a.Tab] = tuple
		if o.seenAlerts[a.Tab] != tuple {
			candidates = append(candidates, a)
		}
	}
	for tab := range o.seenAlerts {
		if _, ok := live[tab]; !ok {
			delete(o.seenAlerts, tab)
		}
	}
	if len(o.emittedAlerts) > 0 {
		tabs := make([]string, 0, len(o.emittedAlerts))
		for tab := range o.emittedAlerts {
			tabs = append(tabs, tab)
		}
		slices.Sort(tabs)
		for _, tab := range tabs {
			em := o.emittedAlerts[tab]
			if curTuple, ok := live[tab]; !ok || curTuple != em.tuple {
				o.queueDismiss(em.id, em.roomID)
				delete(o.emittedAlerts, tab)
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	now := o.now()
	elapsed := make([]time.Duration, len(candidates))
	hasTime := make([]bool, len(candidates))
	needsProbe := false
	for i, a := range candidates {
		if since, ok := agentSinceTime(a.Since); ok {
			d := now.Sub(since)
			elapsed[i] = d
			hasTime[i] = true
			if d >= alertDwell && d < alertDwellActive {
				needsProbe = true
			}
		}
	}

	dwell := alertDwell
	if needsProbe && o.hostActive != nil && o.hostActive() {
		dwell = alertDwellActive
	}

	ready := make([]Agent, 0, len(candidates))
	for i, a := range candidates {
		if hasTime[i] && elapsed[i] < dwell {
			continue
		}
		ready = append(ready, a)
	}
	if len(ready) == 0 {
		return nil
	}

	ordered, ok := SanitizeAgents(ready)
	if !ok || len(ordered) == 0 {
		return nil
	}
	if len(ordered) > maxAlertsPerTick {
		ordered = ordered[:maxAlertsPerTick]
	}
	for _, a := range ordered {
		o.seenAlerts[a.Tab] = alertTuple(a.State, a.Since)
	}
	return ordered
}

func (o *Observer) forgetAlerts(alerts []Agent) {
	for _, a := range alerts {
		if o.seenAlerts[a.Tab] == alertTuple(a.State, a.Since) {
			delete(o.seenAlerts, a.Tab)
		}
	}
}

func (o *Observer) queueDismiss(id, roomID string) {
	if id == "" {
		return
	}
	for _, existing := range o.pendingDismisses {
		if existing.id == id {
			return
		}
	}
	if len(o.pendingDismisses) >= maxPendingDismisses {
		o.pendingDismisses = o.pendingDismisses[len(o.pendingDismisses)-maxPendingDismisses+1:]
	}
	o.pendingDismisses = append(o.pendingDismisses, pendingDismiss{
		id:     id,
		roomID: roomID,
	})
}

func (o *Observer) unqueueDismiss(id string) {
	if id == "" || len(o.pendingDismisses) == 0 {
		return
	}
	n := 0
	for _, d := range o.pendingDismisses {
		if d.id == id {
			continue
		}
		o.pendingDismisses[n] = d
		n++
	}
	o.pendingDismisses = o.pendingDismisses[:n]
}

func (o *Observer) sendDismisses(ctx context.Context, connected bool, roomID string) {
	if len(o.pendingDismisses) == 0 || o.uplink == nil || !connected {
		return
	}
	sent := 0
	processed := 0
	for i, d := range o.pendingDismisses {
		if d.roomID != "" && roomID != "" && d.roomID != roomID {
			processed = i + 1
			continue
		}
		targetRoom := d.roomID
		if targetRoom == "" {
			targetRoom = roomID
		}
		if err := o.uplink.DismissPush(ctx, d.id, targetRoom); err != nil {
			o.pendingDismisses = append([]pendingDismiss(nil), o.pendingDismisses[i:]...)
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn-app: alert dismiss: %v\n", err)
			}
			return
		}
		processed = i + 1
		sent++
		if sent >= maxDismissesPerTick {
			break
		}
	}
	if processed >= len(o.pendingDismisses) {
		o.pendingDismisses = nil
	} else {
		o.pendingDismisses = append([]pendingDismiss(nil), o.pendingDismisses[processed:]...)
	}
}

func (o *Observer) sendAlerts(ctx context.Context, alerts []Agent, connected bool, roomID, nodeName string) {
	if len(alerts) == 0 {
		return
	}
	if o.uplink == nil || !connected || roomID == "" {
		o.forgetAlerts(alerts)
		return
	}
	for i, agent := range alerts {
		tuple := alertTuple(agent.State, agent.Since)
		snippet := ""
		if cached, ok := o.snippetCache[agent.Tab]; ok && cached.tuple == tuple {
			snippet = cached.snippet
		} else if agent.Snippet != "" {
			snippet = agent.Snippet
		} else if o.captureSnippet != nil {
			cctx, cancel := context.WithTimeout(ctx, o.captureTimeout)
			snippet = CleanAlertSnippet(
				o.captureSnippet(cctx, agent.Tab),
				MaxAlertSnippetLines,
				MaxAlertSnippetBytes,
			)
			cancel()
			if o.snippetCache == nil {
				o.snippetCache = map[string]cachedSnippet{}
			}
			o.snippetCache[agent.Tab] = cachedSnippet{
				tuple:   tuple,
				snippet: snippet,
			}
		}

		sendOnce := func(snip string) (string, ext.PushResponse, error) {
			payload, ok := SanitizeAlertPayload(AlertPayload{
				V:       AlertPayloadVersion,
				Agent:   agent,
				Snippet: snip,
			})
			if !ok {
				return "", ext.PushResponse{}, errors.New("invalid alert payload")
			}
			plain, err := json.Marshal(payload)
			if err != nil {
				return "", ext.PushResponse{}, err
			}
			id := AlertID(roomID, nodeName, payload.Agent.Tab, payload.Agent.State, payload.Agent.Since)
			resp, err := o.uplink.SendPush(ctx, ext.PushRequest{
				ID:         id,
				RoomID:     roomID,
				PayloadB64: base64.StdEncoding.EncodeToString(plain),
			})
			return id, resp, err
		}

		id, resp, err := sendOnce(snippet)
		var budgetErr *ext.BudgetError
		if err != nil && errors.As(err, &budgetErr) && snippet != "" {
			// Retry once without the optional snippet on 413 Payload Too Large.
			id, resp, err = sendOnce("")
		}
		if err != nil {
			var statusErr *ext.StatusError
			if errors.As(err, &statusErr) && (statusErr.StatusCode == http.StatusServiceUnavailable || statusErr.StatusCode == http.StatusConflict) {
				o.forgetAlerts(alerts[i:])
				return
			}
			if !errors.As(err, &budgetErr) && !errors.As(err, &statusErr) {
				// Transport error: roll back remaining alerts for retry.
				o.forgetAlerts(alerts[i:])
				if o.log != nil {
					fmt.Fprintf(o.log, "tunn-app: alert publish: %v\n", err)
				}
				return
			}
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn-app: alert publish: %v\n", err)
			}
			continue
		}
		if resp.Recipients > 0 {
			o.unqueueDismiss(id)
			if o.emittedAlerts == nil {
				o.emittedAlerts = map[string]emittedAlert{}
			}
			o.emittedAlerts[agent.Tab] = emittedAlert{
				tuple:  tuple,
				id:     id,
				roomID: roomID,
			}
		}
	}
}

// Serve runs the background agent polling, debounced presence publishing, and
// alert/dismissal loop until ctx is cancelled.
func (o *Observer) Serve(ctx context.Context) {
	if o == nil {
		return
	}
	ticker := time.NewTicker(o.interval)
	defer ticker.Stop()

	var (
		debounceTimer *time.Timer
		debounceC     <-chan time.Time
		pending       []Agent
		hasPending    bool
	)
	stopDebounce := func() {
		if debounceTimer != nil {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceTimer = nil
			debounceC = nil
		}
		hasPending = false
		pending = nil
	}
	defer stopDebounce()

	poll := func() ([]Agent, bool) {
		budget := o.sampleBudget(ctx)
		sctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		tabs, err := o.sample(sctx)
		if err != nil {
			return nil, false
		}
		snap := o.buildSnapshot(tabs)
		o.attachSnippets(ctx, snap)
		return snap, true
	}

	for {
		select {
		case <-ctx.Done():
			return

		case <-o.nudgeCh:
			stopDebounce()
			connected, roomID, nodeName, budgetLimit, budgetSignal := o.snapshotMeta()
			if budgetSignal && o.haveSent && o.lastSent != nil {
				o.publishPresence(ctx, o.lastSent, budgetLimit)
				continue
			}
			o.haveSent = false
			if snap, ok := poll(); ok {
				o.publishPresence(ctx, snap, budgetLimit)
				alerts := o.collectAlerts(snap)
				o.sendDismisses(ctx, connected, roomID)
				o.sendAlerts(ctx, alerts, connected, roomID, nodeName)
			}

		case <-ticker.C:
			connected, roomID, nodeName := o.snapshotConnectionMeta()
			snap, ok := poll()
			if !ok {
				continue
			}
			alerts := o.collectAlerts(snap)
			o.sendDismisses(ctx, connected, roomID)
			o.sendAlerts(ctx, alerts, connected, roomID, nodeName)
			if o.haveSent && AgentsEqual(snap, o.lastSent) {
				stopDebounce()
				continue
			}
			if hasPending && AgentsEqual(snap, pending) {
				continue
			}
			pending = snap
			hasPending = true
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(o.debounce)
				debounceC = debounceTimer.C
			} else {
				if !debounceTimer.Stop() {
					select {
					case <-debounceTimer.C:
					default:
					}
				}
				debounceTimer.Reset(o.debounce)
			}

		case <-debounceC:
			debounceTimer = nil
			debounceC = nil
			if !hasPending {
				continue
			}
			snap := pending
			pending = nil
			hasPending = false
			if o.haveSent && AgentsEqual(snap, o.lastSent) {
				continue
			}
			_, _, _, budgetLimit, _ := o.snapshotMeta()
			o.publishPresence(ctx, snap, budgetLimit)
		}
	}
}
