package node

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"sync"
	"time"

	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/nacl/secretbox"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/proto"
)

const (
	// agentSampleInterval is how often the node polls its muxer for agent
	// state changes to publish over the control stream.
	agentSampleInterval = 3 * time.Second
	// agentDebounce coalesces rapid state transitions before publishing a
	// TypeAgents snapshot over the control stream.
	agentDebounce = 400 * time.Millisecond
)

// agentSince tracks when a tab entered its current (state, kind) pair so
// proto.Agent.Since stays stable across unchanged polls.
type agentSince struct {
	state string
	kind  string
	at    time.Time
}

// cachedSnippet caches the bounded screen-tail snippet captured for a tab in a
// given (state, since) alertTuple so live TypeAgents snapshots and delayed
// TypeAlert pushes share a single capture per transition.
type cachedSnippet struct {
	tuple   string
	snippet string
}

// agentObserver periodically samples the node's muxer tabs, builds the
// filtered proto.Agent snapshot, tracks per-tab since timestamps, and pushes
// TypeAgents messages over the active control stream on initial connect and
// whenever the snapshot changes (debounced).
type agentObserver struct {
	shell          string
	hostPriv       ed25519.PrivateKey
	log            io.Writer
	interval       time.Duration
	debounce       time.Duration
	captureTimeout time.Duration
	sample         func(ctx context.Context) ([]Tab, error)
	captureSnippet func(ctx context.Context, tabID string) string
	now            func() time.Time
	hostActive     func() bool

	ctrlMu     sync.Mutex
	ctrl       *proto.Conn
	roomID     string
	nodeName   string
	recipients map[string]proto.RecipientKey
	liveCounts bool

	connectCh chan struct{}

	// Owned exclusively by serve() once running.
	since            map[string]agentSince
	snippetCache     map[string]cachedSnippet
	lastSent         []proto.Agent
	haveSent         bool
	seq              uint64
	seenAlerts       map[string]string
	alertsSeeded     bool
	emittedAlerts    map[string]emittedAlert
	pendingDismisses []pendingDismiss
}

func newAgentObserver(shell string, hostPriv ed25519.PrivateKey, log io.Writer) *agentObserver {
	o := &agentObserver{
		shell:          shell,
		hostPriv:       hostPriv,
		log:            log,
		interval:       agentSampleInterval,
		debounce:       agentDebounce,
		captureTimeout: alertCaptureTimeout,
		now:            time.Now,
		hostActive:     hostActive,
		recipients:     map[string]proto.RecipientKey{},
		connectCh:      make(chan struct{}, 1),
		since:          map[string]agentSince{},
		snippetCache:   map[string]cachedSnippet{},
		seenAlerts:     map[string]string{},
		emittedAlerts:  map[string]emittedAlert{},
	}
	o.sample = func(ctx context.Context) ([]Tab, error) {
		return sampleMuxerTabs(ctx, o.shell)
	}
	o.captureSnippet = func(ctx context.Context, tabID string) string {
		return captureMuxerSnippet(ctx, o.shell, tabID)
	}
	return o
}

// sampleBudget resolves the active muxer's per-poll sampling budget, falling
// back to stateTimeout when no muxer is active or it does not declare one.
func (o *agentObserver) sampleBudget(ctx context.Context) time.Duration {
	return muxer.ActiveProvider(ctx, muxer.Query{Shell: o.shell}).EffectiveSampleBudget(stateTimeout)
}

// sampleMuxerTabs queries the configured muxer's tabs using the existing
// muxer sampling path. Returns nil, nil when the node has no active muxer or
// the active provider does not emit OSC 7501 agent status (e.g. tmux), and a
// non-nil error when the muxer command failed so the caller skips the snapshot
// instead of dropping live since timestamps.
func sampleMuxerTabs(ctx context.Context, shell string) ([]Tab, error) {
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

// setRoom records the room ID and node name from the node's welcome message so
// sealed agent snapshots and one-shot alerts bind to them.
func (o *agentObserver) setRoom(roomID, nodeName string) {
	if o == nil {
		return
	}
	o.ctrlMu.Lock()
	o.roomID = roomID
	o.nodeName = nodeName
	o.ctrlMu.Unlock()
}

// setRecipients replaces the Ed25519 recipient public keys (keyed by SSH
// SHA256 fingerprint) that each agent snapshot is sealed to. When a control
// stream is already attached (i.e. a live TypeKeys update), it nudges the
// publish loop so a new frame with an incremented seq is sent immediately.
func (o *agentObserver) setRecipients(recipients map[string]proto.RecipientKey) {
	if o == nil {
		return
	}
	cp := make(map[string]proto.RecipientKey, len(recipients))
	maps.Copy(cp, recipients)
	o.ctrlMu.Lock()
	o.recipients = cp
	connected := o.ctrl != nil
	o.ctrlMu.Unlock()
	if connected {
		o.nudge()
	}
}

// setLiveCounts toggles whether outgoing TypeAgents messages include
// desensitized AgentCounts. When toggled while a control stream is attached,
// it nudges the publish loop so the relay immediately receives counts (or nil
// counts when disabled).
func (o *agentObserver) setLiveCounts(enabled bool) {
	if o == nil {
		return
	}
	o.ctrlMu.Lock()
	changed := o.liveCounts != enabled
	o.liveCounts = enabled
	connected := o.ctrl != nil
	o.ctrlMu.Unlock()
	if changed && connected {
		o.nudge()
	}
}

func (o *agentObserver) nudge() {
	select {
	case o.connectCh <- struct{}{}:
	default:
	}
}

// setControl attaches the active control stream (or clears it on disconnect).
// Attaching a non-nil stream triggers an immediate initial snapshot send.
func (o *agentObserver) setControl(c *proto.Conn) {
	if o == nil {
		return
	}
	o.ctrlMu.Lock()
	o.ctrl = c
	o.ctrlMu.Unlock()
	if c != nil {
		o.nudge()
	}
}

func (o *agentObserver) control() *proto.Conn {
	o.ctrlMu.Lock()
	defer o.ctrlMu.Unlock()
	return o.ctrl
}

func (o *agentObserver) snapshotMeta() (*proto.Conn, string, string, map[string]proto.RecipientKey, bool) {
	o.ctrlMu.Lock()
	defer o.ctrlMu.Unlock()
	if o.ctrl == nil {
		return nil, "", "", nil, false
	}
	cp := make(map[string]proto.RecipientKey, len(o.recipients))
	maps.Copy(cp, o.recipients)
	return o.ctrl, o.roomID, o.nodeName, cp, o.liveCounts
}

// ed25519PubToX25519 delegates to proto.Ed25519PubToX25519.
func ed25519PubToX25519(pub ed25519.PublicKey) ([32]byte, bool) {
	return proto.Ed25519PubToX25519(pub)
}

// sealAgentsBlob sanitizes snap, marshals {"agents": sanitized}, seals it with
// a fresh DEK and nonce, wraps the DEK to each valid Ed25519 recipient via
// NaCl sealed boxes, and signs roomID + ":" + ct with hostPriv.
//
// The returned blob is guaranteed to marshal within proto.MaxPresenceBlobBytes:
// proto.SanitizeAgents sorts agents by attention urgency before capping to
// MaxAgentsPerNode. If the full sanitized list still exceeds the byte cap,
// optional Snippet fields are stripped tail-first before any agent is dropped
// from the tail, so snippets never push out live tabs. If even an empty agent
// list cannot fit (e.g. too many recipients), a non-nil error is returned so
// the caller logs and retries later instead of marking sent.
// Returns ok=false, err=nil if SanitizeAgents rejects snap (caller drops the frame).
func sealAgentsBlob(snap []proto.Agent, hostPriv ed25519.PrivateKey, roomID string, recipients map[string]proto.RecipientKey) (*proto.PresenceBlob, bool, error) {
	return sealAgentsBlobWithRand(snap, hostPriv, roomID, recipients, rand.Reader)
}

func sealAgentsBlobWithRand(snap []proto.Agent, hostPriv ed25519.PrivateKey, roomID string, recipients map[string]proto.RecipientKey, rng io.Reader) (*proto.PresenceBlob, bool, error) {
	sanitized, ok := proto.SanitizeAgents(snap)
	if !ok {
		return nil, false, nil
	}
	var dek [32]byte
	if _, err := io.ReadFull(rng, dek[:]); err != nil {
		return nil, false, err
	}

	keys := make(map[string]string, len(recipients))
	for fp, recip := range recipients {
		switch {
		case len(recip.Ed25519) == ed25519.PublicKeySize && recip.P256 == nil:
			xPub, ok := ed25519PubToX25519(recip.Ed25519)
			if !ok {
				continue
			}
			sealed, err := box.SealAnonymous(nil, dek[:], &xPub, rng)
			if err != nil {
				return nil, false, err
			}
			keys[fp] = base64.StdEncoding.EncodeToString(sealed)
		case recip.P256 != nil && recip.P256.Curve() == ecdh.P256() && len(recip.Ed25519) == 0:
			wrapped, err := proto.WrapDEKP256(dek[:], recip.P256, rng)
			if err != nil {
				return nil, false, err
			}
			keys[fp] = base64.StdEncoding.EncodeToString(wrapped)
		}
	}

	trySeal := func(agents []proto.Agent) (*proto.PresenceBlob, int, error) {
		payload, err := json.Marshal(struct {
			Agents []proto.Agent `json:"agents"`
		}{Agents: agents})
		if err != nil {
			return nil, 0, err
		}
		var nonce [24]byte
		if _, err := io.ReadFull(rng, nonce[:]); err != nil {
			return nil, 0, err
		}
		ctRaw := make([]byte, len(nonce), len(nonce)+len(payload)+secretbox.Overhead)
		copy(ctRaw, nonce[:])
		ctRaw = secretbox.Seal(ctRaw, payload, &nonce, &dek)
		ct := base64.StdEncoding.EncodeToString(ctRaw)

		sigRaw := ed25519.Sign(hostPriv, []byte(roomID+":"+ct))
		sig := base64.StdEncoding.EncodeToString(sigRaw)
		blob := &proto.PresenceBlob{
			CT:   ct,
			Sig:  sig,
			Keys: keys,
		}
		raw, err := json.Marshal(blob)
		if err != nil {
			return nil, 0, err
		}
		return blob, len(raw), nil
	}

	blob, size, err := trySeal(sanitized)
	if err != nil {
		return nil, false, err
	}
	if size <= proto.MaxPresenceBlobBytes {
		return blob, true, nil
	}
	if len(sanitized) == 0 {
		return nil, false, fmt.Errorf("agents blob %d bytes exceeds %d cap (%d recipients)", size, proto.MaxPresenceBlobBytes, len(keys))
	}

	// Strip optional Snippet fields tail-first before dropping any agent so
	// snippets never push out live tabs.
	for i := len(sanitized) - 1; i >= 0; i-- {
		if sanitized[i].Snippet == "" {
			continue
		}
		sanitized[i].Snippet = ""
		blob, size, err = trySeal(sanitized)
		if err != nil {
			return nil, false, err
		}
		if size <= proto.MaxPresenceBlobBytes {
			return blob, true, nil
		}
	}

	for n := len(sanitized) - 1; n >= 0; n-- {
		blob, size, err = trySeal(sanitized[:n])
		if err != nil {
			return nil, false, err
		}
		if size <= proto.MaxPresenceBlobBytes {
			return blob, true, nil
		}
		if n == 0 {
			return nil, false, fmt.Errorf("agents blob %d bytes exceeds %d cap (%d recipients)", size, proto.MaxPresenceBlobBytes, len(keys))
		}
	}
	return nil, false, fmt.Errorf("agents blob exceeds %d cap", proto.MaxPresenceBlobBytes)
}

// buildSnapshot converts sampled muxer tabs into the contract's proto.Agent
// slice: every tab with a non-nil OSC 7501 status (including idle). Prefers
// tb.Status.Since when valid RFC3339 (native muxer or tabStatusMemory
// timestamp), falling back to per-tab o.since tracking when absent.
func (o *agentObserver) buildSnapshot(tabs []Tab) []proto.Agent {
	now := o.now().UTC()
	out := make([]proto.Agent, 0)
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

		out = append(out, proto.Agent{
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

func cloneAgents(in []proto.Agent) []proto.Agent {
	if in == nil {
		return nil
	}
	out := make([]proto.Agent, len(in))
	copy(out, in)
	for i := range out {
		out[i].Progress = muxer.CloneUint8(out[i].Progress)
	}
	return out
}

// serve runs the sampling and debounced publishing loop until ctx is cancelled.
func (o *agentObserver) serve(ctx context.Context) {
	if o == nil {
		return
	}
	ticker := time.NewTicker(o.interval)
	defer ticker.Stop()

	var (
		debounceTimer *time.Timer
		debounceC     <-chan time.Time
		pending       []proto.Agent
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

	budget := o.sampleBudget(ctx)
	poll := func() ([]proto.Agent, bool) {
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

	send := func(snap []proto.Agent) {
		ctrl, roomID, _, recipients, liveCounts := o.snapshotMeta()
		if ctrl == nil || len(o.hostPriv) != ed25519.PrivateKeySize {
			return
		}
		if snap == nil {
			snap = []proto.Agent{}
		}
		sanitized, ok := proto.SanitizeAgents(snap)
		if !ok {
			return
		}
		blob, ok, err := sealAgentsBlob(sanitized, o.hostPriv, roomID, recipients)
		if err != nil {
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn.sh: agents seal: %v\n", err)
			}
			return
		}
		if !ok {
			return
		}
		var counters *proto.PresenceCounters
		if liveCounts {
			c := proto.CountAgents(sanitized)
			counters = &c
		}
		o.seq++
		if err := ctrl.Send(proto.Msg{
			Type:     proto.TypePresence,
			Key:      "agents",
			Seq:      o.seq,
			Blob:     blob,
			Counters: counters,
		}); err != nil {
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn.sh: agents publish: %v\n", err)
			}
			return
		}
		o.lastSent = cloneAgents(snap)
		o.haveSent = true
	}

	for {
		select {
		case <-ctx.Done():
			return

		case <-o.connectCh:
			// New control stream attached: send the initial full snapshot
			// immediately without waiting for debounce. If this poll fails
			// transiently, clear haveSent so the next successful tick sends.
			stopDebounce()
			o.haveSent = false
			if o.control() == nil {
				continue
			}
			if snap, ok := poll(); ok {
				send(snap)
				alerts := o.collectAlerts(snap)
				o.sendDismisses()
				o.sendAlerts(ctx, alerts)
			}

		case <-ticker.C:
			if o.control() == nil {
				continue
			}
			snap, ok := poll()
			if !ok {
				continue
			}
			alerts := o.collectAlerts(snap)
			o.sendDismisses()
			o.sendAlerts(ctx, alerts)
			if o.haveSent && proto.AgentsEqual(snap, o.lastSent) {
				// Snapshot reverted to what was last sent: cancel any pending
				// debounced publish.
				stopDebounce()
				continue
			}
			if hasPending && proto.AgentsEqual(snap, pending) {
				// Already scheduled to publish this exact snapshot; let the
				// debounce timer fire without pushing it back.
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
			if o.haveSent && proto.AgentsEqual(snap, o.lastSent) {
				continue
			}
			send(snap)
		}
	}
}
