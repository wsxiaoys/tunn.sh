package node

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/pushbox"
	"tunn.sh/internal/webproto"
)

const (
	// defaultHeartbeatTTL is how long a client's {"watching":…,"visible":true}
	// heartbeat keeps offline push suppressed for that tab. Clients send at
	// most every 30 s, so 45 s allows network jitter without delaying alerts
	// long after iOS suspends the socket.
	defaultHeartbeatTTL = 45 * time.Second

	// defaultLongTurnThreshold is how long an agent must have been "working"
	// before a transition into "done" triggers an alert under prefs.done="long".
	defaultLongTurnThreshold = 30 * time.Second

	// muxerPushPollInterval is how often a node running a background muxer
	// (herdr / zellij) polls tabs for agent transitions while at least one
	// device is registered for offline push.
	muxerPushPollInterval = 3 * time.Second

	// notifyWriteTimeout bounds opening a StreamNotify stream and writing the
	// single NotifyMsg line to the edge.
	notifyWriteTimeout = 10 * time.Second
)

// pushDeviceIdentity maps an authorized room device's key to its room name and
// X25519 encryption key.
type pushDeviceIdentity struct {
	FP     string
	Name   string
	X25519 [32]byte
}

// pushTarget is one device registered for offline push notifications on this
// node, together with its most recent visibility/watching heartbeat.
type pushTarget struct {
	FP        string
	Name      string
	X25519    [32]byte
	Token     string
	Prefs     webproto.AlertPrefs
	Watching  *string
	Visible   bool
	Heartbeat time.Time
}

// trackedAgentState remembers the last observed agent status for one tab (or ""
// for a plain shell) so offline push fires on transitions only and knows how
// long a "working" turn lasted for prefs.done == "long".
type trackedAgentState struct {
	State        string
	Kind         string
	Msg          string
	Title        string
	WorkingSince time.Time
}

// pushManager tracks registered push devices, liveness heartbeats, and agent
// status transitions on a node, sealing qualifying alerts for each device's
// public key and sending them over a node-opened StreamNotify stream.
//
// It knows nothing about HTTP or APNs.
type pushManager struct {
	mu                sync.Mutex
	room              string
	nodeName          string
	openStream        func() (net.Conn, error)
	now               func() time.Time
	heartbeatTTL      time.Duration
	longTurnThreshold time.Duration
	logf              func(string, ...any)

	devicesByFP     map[string]pushDeviceIdentity
	devicesByX25519 map[[32]byte]pushDeviceIdentity
	targets         map[string]*pushTarget // keyed by device key FP
	tabs            map[string]trackedAgentState
	// syncSend runs stream delivery synchronously when true (tests).
	syncSend bool
}

func newPushManager(logf func(string, ...any)) *pushManager {
	return &pushManager{
		now:               time.Now,
		heartbeatTTL:      defaultHeartbeatTTL,
		longTurnThreshold: defaultLongTurnThreshold,
		logf:              logf,
		devicesByFP:       map[string]pushDeviceIdentity{},
		devicesByX25519:   map[[32]byte]pushDeviceIdentity{},
		targets:           map[string]*pushTarget{},
		tabs:              map[string]trackedAgentState{},
	}
}

// setSession binds the active node → edge tunnel session so qualifying alerts
// can open StreamNotify streams.
func (m *pushManager) setSession(room, nodeName string, open func() (net.Conn, error)) {
	m.mu.Lock()
	m.room = room
	m.nodeName = nodeName
	m.openStream = open
	m.mu.Unlock()
}

// clearSession detaches the node → edge tunnel when it closes.
func (m *pushManager) clearSession() {
	m.mu.Lock()
	m.openStream = nil
	m.mu.Unlock()
}

// setDevices updates the room's authorized devices from welcome or keys. Any
// previously registered push target whose key was removed is pruned at once.
func (m *pushManager) setDevices(devs []proto.Device) {
	byFP := make(map[string]pushDeviceIdentity, len(devs))
	byX := make(map[[32]byte]pushDeviceIdentity, len(devs))
	for _, d := range devs {
		pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(d.Key))
		if err != nil {
			continue
		}
		xpub, err := pushbox.X25519PublicFromSSHKey(pk)
		if err != nil {
			continue
		}
		id := pushDeviceIdentity{
			FP:     ssh.FingerprintSHA256(pk),
			Name:   d.Name,
			X25519: xpub,
		}
		byFP[id.FP] = id
		byX[id.X25519] = id
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devicesByFP = byFP
	m.devicesByX25519 = byX
	for fp, t := range m.targets {
		if id, ok := byFP[fp]; ok {
			t.Name = id.Name
			t.X25519 = id.X25519
		} else if len(byFP) > 0 {
			delete(m.targets, fp)
		}
	}
}

// revokeMissing drops any registered target whose SSH fingerprint is no longer
// in authorizedFPs (called from setKeys when a device is revoked).
func (m *pushManager) revokeMissing(authorizedFPs map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for fp := range m.targets {
		if !authorizedFPs[fp] {
			delete(m.targets, fp)
		}
	}
}

// hasTargets reports whether at least one device has registered a push token.
func (m *pushManager) hasTargets() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.targets {
		if t.Token != "" {
			return true
		}
	}
	return false
}

// register records or updates a device's APNs token and alert preferences.
// fallbackName and fallbackX25519 are used only when the device was not yet
// named in a room welcome/keys message (e.g. standalone unit tests).
func (m *pushManager) register(fp, fallbackName string, fallbackX25519 [32]byte, reg webproto.PushRegister) error {
	tok := strings.TrimSpace(reg.Token)
	if tok == "" {
		return errors.New("missing push token")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id, known := m.devicesByFP[fp]
	name := fallbackName
	xpub := fallbackX25519
	if known {
		name = id.Name
		xpub = id.X25519
	}
	if xpub == ([32]byte{}) {
		return errors.New("device key does not support sealed push")
	}
	t := m.targets[fp]
	if t == nil {
		t = &pushTarget{FP: fp}
		m.targets[fp] = t
	}
	t.Name = name
	t.X25519 = xpub
	t.Token = tok
	t.Prefs = reg.Prefs.Normalize()
	return nil
}

// registerByX25519 registers a device authenticated by its Noise X25519 key.
func (m *pushManager) registerByX25519(peer [32]byte, reg webproto.PushRegister) error {
	m.mu.Lock()
	id, ok := m.devicesByX25519[peer]
	m.mu.Unlock()
	fp := id.FP
	name := id.Name
	if !ok {
		fp = "x25519:" + hex.EncodeToString(peer[:])
	}
	return m.register(fp, name, peer, reg)
}

// heartbeat records a client's liveness/visibility heartbeat.
func (m *pushManager) heartbeat(fp string, hb webproto.WatchingHeartbeat) {
	if fp == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.targets[fp]
	if t == nil {
		t = &pushTarget{FP: fp}
		if id, ok := m.devicesByFP[fp]; ok {
			t.Name = id.Name
			t.X25519 = id.X25519
		}
		m.targets[fp] = t
	}
	if hb.Watching != nil {
		w := *hb.Watching
		t.Watching = &w
	} else {
		t.Watching = nil
	}
	t.Visible = hb.Visible
	t.Heartbeat = m.now()
}

// heartbeatByX25519 records a heartbeat for a Noise-authenticated web client.
func (m *pushManager) heartbeatByX25519(peer [32]byte, hb webproto.WatchingHeartbeat) {
	m.mu.Lock()
	id, ok := m.devicesByX25519[peer]
	m.mu.Unlock()
	fp := id.FP
	if !ok {
		fp = "x25519:" + hex.EncodeToString(peer[:])
	}
	m.heartbeat(fp, hb)
}

// observeTabs diffs a muxer's current tab snapshot against prior tab states
// and dispatches alerts for any qualifying transitions.
func (m *pushManager) observeTabs(tabs []Tab) {
	seen := make(map[string]bool, len(tabs))
	for _, tab := range tabs {
		seen[tab.ID] = true
		m.observeStatus(tab.ID, tab.Title, tab.Status)
	}
	m.mu.Lock()
	for id := range m.tabs {
		if id != "" && !seen[id] {
			delete(m.tabs, id)
		}
	}
	m.mu.Unlock()
}

// observeStatus evaluates one tab's (or plain shell's, when tabID == "") new
// AgentStatus and sends sealed offline pushes to every qualifying device.
func (m *pushManager) observeStatus(tabID, tabTitle string, st *AgentStatus) {
	type delivery struct {
		msg proto.NotifyMsg
	}

	m.mu.Lock()
	now := m.now()
	prev := m.tabs[tabID]
	next := trackedAgentState{Title: tabTitle}
	if st != nil {
		next.State = st.State
		next.Kind = st.Kind
		next.Msg = st.Msg
		if st.State == "working" {
			if prev.State == "working" && !prev.WorkingSince.IsZero() {
				next.WorkingSince = prev.WorkingSince
			} else {
				next.WorkingSince = now
			}
		}
	}
	m.tabs[tabID] = next

	if st == nil {
		m.mu.Unlock()
		return
	}

	kind, ok := transitionNotifyKind(prev, *st)
	if !ok {
		m.mu.Unlock()
		return
	}
	var turnDur time.Duration
	if prev.State == "working" && !prev.WorkingSince.IsZero() {
		turnDur = now.Sub(prev.WorkingSince)
	}

	open := m.openStream
	if open == nil || len(m.targets) == 0 {
		m.mu.Unlock()
		return
	}

	payload := proto.NotifyPayload{
		Room:  m.room,
		Node:  m.nodeName,
		Tab:   tabID,
		Kind:  kind,
		Title: formatNotifyTitle(m.nodeName, tabTitle),
		Body:  formatNotifyBody(kind, st.Msg),
		TS:    now.Unix(),
	}

	var deliveries []delivery
	for _, t := range m.targets {
		if t.Token == "" || t.Name == "" {
			continue
		}
		if m.isWatchingLocked(t, tabID, now) {
			continue
		}
		if !alertPrefsAllow(t.Prefs, tabID, kind, turnDur, m.longTurnThreshold) {
			continue
		}
		sealed, err := pushbox.SealPayload(t.X25519, payload)
		if err != nil {
			m.log("push: seal for %s: %v", t.Name, err)
			continue
		}
		deliveries = append(deliveries, delivery{
			msg: proto.NotifyMsg{
				Op:      proto.NotifyOp,
				Device:  t.Name,
				Token:   t.Token,
				Payload: sealed,
			},
		})
	}
	syncSend := m.syncSend
	m.mu.Unlock()

	for _, d := range deliveries {
		if syncSend {
			m.sendNotify(open, d.msg)
		} else {
			go m.sendNotify(open, d.msg)
		}
	}
}

func (m *pushManager) sendNotify(open func() (net.Conn, error), msg proto.NotifyMsg) {
	st, err := open()
	if err != nil {
		m.log("push: open notify stream: %v", err)
		return
	}
	defer st.Close()
	_ = st.SetWriteDeadline(time.Now().Add(notifyWriteTimeout))
	if err := proto.WriteStreamHeader(st, proto.StreamNotify); err != nil {
		m.log("push: write notify header: %v", err)
		return
	}
	if err := proto.WriteNotifyLine(st, msg); err != nil {
		m.log("push: write notify line: %v", err)
		return
	}
}

func (m *pushManager) log(format string, args ...any) {
	if m.logf != nil {
		m.logf(format, args...)
	}
}

// isWatchingLocked reports whether device t has a fresh heartbeat showing it
// is visibly watching tabID.
func (m *pushManager) isWatchingLocked(t *pushTarget, tabID string, now time.Time) bool {
	if t.Heartbeat.IsZero() || now.Sub(t.Heartbeat) > m.heartbeatTTL {
		return false
	}
	if !t.Visible || t.Watching == nil {
		return false
	}
	return *t.Watching == tabID
}

// transitionNotifyKind maps a status change into a NotifyPayload.Kind, or
// ok=false when the status did not transition into an alertable state.
func transitionNotifyKind(prev trackedAgentState, cur AgentStatus) (string, bool) {
	switch cur.State {
	case "blocked":
		if prev.State == "blocked" && prev.Kind == cur.Kind && prev.Msg == cur.Msg {
			return "", false
		}
		if cur.Kind == "permission" {
			return proto.NotifyKindPermission, true
		}
		return proto.NotifyKindInput, true
	case "done":
		if prev.State == "done" {
			return "", false
		}
		return proto.NotifyKindDone, true
	case "error":
		if prev.State == "error" && prev.Msg == cur.Msg {
			return "", false
		}
		return proto.NotifyKindError, true
	default:
		return "", false
	}
}

// alertPrefsAllow decides whether prefs permit sending an alert of kind on
// tabID, given the preceding working turn duration and long-turn threshold.
func alertPrefsAllow(prefs webproto.AlertPrefs, tabID, kind string, turnDur, longThreshold time.Duration) bool {
	if tabID != "" && slices.Contains(prefs.Muted, tabID) {
		return false
	}
	switch kind {
	case proto.NotifyKindInput:
		return prefs.Input
	case proto.NotifyKindPermission:
		return prefs.Permission
	case proto.NotifyKindError:
		return prefs.Error
	case proto.NotifyKindDone:
		switch prefs.Done {
		case webproto.DoneAlways:
			return true
		case webproto.DoneLong:
			return turnDur >= longThreshold
		default:
			return false
		}
	case proto.NotifyKindEnded:
		return prefs.Done != webproto.DoneOff
	default:
		return false
	}
}

func formatNotifyTitle(nodeName, tabTitle string) string {
	switch {
	case nodeName != "" && tabTitle != "":
		return nodeName + " · " + tabTitle
	case nodeName != "":
		return nodeName
	case tabTitle != "":
		return tabTitle
	default:
		return "tunn.sh"
	}
}

func formatNotifyBody(kind, msg string) string {
	if msg != "" {
		return msg
	}
	switch kind {
	case proto.NotifyKindPermission:
		return "Waiting for permission"
	case proto.NotifyKindInput:
		return "Waiting for input"
	case proto.NotifyKindDone:
		return "Finished"
	case proto.NotifyKindEnded:
		return "Session ended"
	case proto.NotifyKindError:
		return "Encountered an error"
	default:
		return "Agent update"
	}
}

// watchMuxerPush polls the node's configured muxer (herdr / zellij) for tab
// agent-status transitions while at least one device is registered for offline
// push, so alerts still fire after every client has backgrounded or dropped.
func (s *innerServer) watchMuxerPush(ctx context.Context) {
	m := muxerByShell(s.shell)
	if m == nil || m.tabs == nil || m.name == "tmux" {
		return
	}
	ticker := time.NewTicker(muxerPushPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.push.hasTargets() {
				continue
			}
			qctx, cancel := context.WithTimeout(ctx, stateTimeout)
			tabs, _ := m.tabs(qctx, term{shell: s.shell})
			cancel()
			if len(tabs) > 0 {
				s.push.observeTabs(tabs)
			}
		}
	}
}

// muxerByShell returns the muxer named by shell (--shell), or nil for a plain
// shell.
func muxerByShell(shell string) *muxer {
	name := programName(shell)
	if name == "" {
		return nil
	}
	for i := range muxers {
		if muxers[i].name == name {
			return &muxers[i]
		}
	}
	return nil
}
