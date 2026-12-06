package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"sync"
	"time"

	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/nacl/secretbox"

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

// agentObserver periodically samples the node's muxer tabs, builds the
// filtered proto.Agent snapshot, tracks per-tab since timestamps, and pushes
// TypeAgents messages over the active control stream on initial connect and
// whenever the snapshot changes (debounced).
type agentObserver struct {
	shell    string
	hostPriv ed25519.PrivateKey
	log      io.Writer
	interval time.Duration
	debounce time.Duration
	sample   func(ctx context.Context) ([]Tab, error)
	now      func() time.Time

	ctrlMu     sync.Mutex
	ctrl       *proto.Conn
	roomID     string
	recipients map[string]ed25519.PublicKey

	connectCh chan struct{}

	// Owned exclusively by serve() once running.
	since    map[string]agentSince
	lastSent []proto.Agent
	haveSent bool
	seq      uint64
}

func newAgentObserver(shell string, hostPriv ed25519.PrivateKey, log io.Writer) *agentObserver {
	o := &agentObserver{
		shell:      shell,
		hostPriv:   hostPriv,
		log:        log,
		interval:   agentSampleInterval,
		debounce:   agentDebounce,
		now:        time.Now,
		recipients: map[string]ed25519.PublicKey{},
		connectCh:  make(chan struct{}, 1),
		since:      map[string]agentSince{},
	}
	o.sample = func(ctx context.Context) ([]Tab, error) {
		return sampleMuxerTabs(ctx, o.shell)
	}
	return o
}

// sampleBudget resolves the active muxer's per-poll sampling budget, falling
// back to stateTimeout when no muxer is active or it does not declare one.
func (o *agentObserver) sampleBudget(ctx context.Context) time.Duration {
	m := activeMuxer(ctx, muxQuery{shell: o.shell})
	if m == nil {
		return stateTimeout
	}
	return muxerSampleBudget(m)
}

// sampleMuxerTabs queries the configured muxer's tabs using the existing
// muxer sampling path. Returns nil, nil when the node has no active muxer, and
// a non-nil error when the muxer command failed so the caller skips the
// snapshot instead of dropping live since timestamps.
func sampleMuxerTabs(ctx context.Context, shell string) ([]Tab, error) {
	q := muxQuery{shell: shell, needCwd: false}
	m := activeMuxer(ctx, q)
	if m == nil {
		return nil, nil
	}
	tabs, _, err := muxerTabs(ctx, m, q)
	if err != nil {
		return nil, err
	}
	return tabs, nil
}

// setRoom records the room ID from the node's welcome message so every sealed
// agent snapshot is signed over roomID + ":" + ct.
func (o *agentObserver) setRoom(roomID string) {
	if o == nil {
		return
	}
	o.ctrlMu.Lock()
	o.roomID = roomID
	o.ctrlMu.Unlock()
}

// setRecipients replaces the Ed25519 recipient public keys (keyed by SSH
// SHA256 fingerprint) that each agent snapshot is sealed to. When a control
// stream is already attached (i.e. a live TypeKeys update), it nudges the
// publish loop so a new frame with an incremented seq is sent immediately.
func (o *agentObserver) setRecipients(recipients map[string]ed25519.PublicKey) {
	if o == nil {
		return
	}
	cp := make(map[string]ed25519.PublicKey, len(recipients))
	maps.Copy(cp, recipients)
	o.ctrlMu.Lock()
	o.recipients = cp
	connected := o.ctrl != nil
	o.ctrlMu.Unlock()
	if connected {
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

func (o *agentObserver) snapshotMeta() (*proto.Conn, string, map[string]ed25519.PublicKey) {
	o.ctrlMu.Lock()
	defer o.ctrlMu.Unlock()
	if o.ctrl == nil {
		return nil, "", nil
	}
	cp := make(map[string]ed25519.PublicKey, len(o.recipients))
	maps.Copy(cp, o.recipients)
	return o.ctrl, o.roomID, cp
}

var (
	// curve25519P is the Curve25519 prime 2^255 - 19.
	curve25519P = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	bigOne      = big.NewInt(1)
)

// ed25519PubToX25519 converts an Ed25519 public key to its birationally
// equivalent Curve25519 (X25519) public key via u = (1 + y) / (1 - y) mod p.
// Returns false for invalid lengths or degenerate/low-order keys (y ≡ 1 mod p,
// where 1 - y has no modular inverse) instead of panicking.
func ed25519PubToX25519(pub ed25519.PublicKey) ([32]byte, bool) {
	if len(pub) != ed25519.PublicKeySize {
		return [32]byte{}, false
	}
	var yLE [32]byte
	copy(yLE[:], pub)
	yLE[31] &^= 0x80 // clear sign bit

	var yBE [32]byte
	for i := range 32 {
		yBE[i] = yLE[31-i]
	}
	y := new(big.Int).SetBytes(yBE[:])

	den := new(big.Int).Sub(bigOne, y)
	den.Mod(den, curve25519P)
	inv := new(big.Int).ModInverse(den, curve25519P)
	if inv == nil {
		return [32]byte{}, false
	}
	num := new(big.Int).Add(bigOne, y)
	num.Mod(num, curve25519P)

	u := new(big.Int).Mul(num, inv)
	u.Mod(u, curve25519P)

	var uBE, uLE [32]byte
	u.FillBytes(uBE[:])
	for i := range 32 {
		uLE[i] = uBE[31-i]
	}
	return uLE, true
}

// sealAgentsBlob sanitizes snap, marshals {"agents": sanitized}, seals it with
// a fresh DEK and nonce, wraps the DEK to each valid Ed25519 recipient via
// NaCl sealed boxes, and signs roomID + ":" + ct with hostPriv.
//
// The returned blob is guaranteed to marshal within proto.MaxAgentsBlobBytes:
// proto.SanitizeAgents sorts agents by attention urgency before capping to
// MaxAgentsPerNode, so if the full sanitized list still exceeds the byte cap,
// trimming from the end drops the least urgent agents first while preserving
// blocked/error/done entries at the front. If even an empty agent list cannot
// fit (e.g. too many recipients), a non-nil error is returned so the caller
// logs and retries later instead of marking sent.
// Returns ok=false, err=nil if SanitizeAgents rejects snap (caller drops the frame).
func sealAgentsBlob(snap []proto.Agent, hostPriv ed25519.PrivateKey, roomID string, recipients map[string]ed25519.PublicKey) (*proto.AgentsBlob, bool, error) {
	sanitized, ok := proto.SanitizeAgents(snap)
	if !ok {
		return nil, false, nil
	}
	var dek [32]byte
	if _, err := io.ReadFull(rand.Reader, dek[:]); err != nil {
		return nil, false, err
	}

	keys := make(map[string]string, len(recipients))
	for fp, edPub := range recipients {
		xPub, ok := ed25519PubToX25519(edPub)
		if !ok {
			continue
		}
		sealed, err := box.SealAnonymous(nil, dek[:], &xPub, rand.Reader)
		if err != nil {
			return nil, false, err
		}
		keys[fp] = base64.StdEncoding.EncodeToString(sealed)
	}

	for n := len(sanitized); n >= 0; n-- {
		payload, err := json.Marshal(struct {
			Agents []proto.Agent `json:"agents"`
		}{Agents: sanitized[:n]})
		if err != nil {
			return nil, false, err
		}
		var nonce [24]byte
		if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
			return nil, false, err
		}
		ctRaw := make([]byte, len(nonce), len(nonce)+len(payload)+secretbox.Overhead)
		copy(ctRaw, nonce[:])
		ctRaw = secretbox.Seal(ctRaw, payload, &nonce, &dek)
		ct := base64.StdEncoding.EncodeToString(ctRaw)

		sigRaw := ed25519.Sign(hostPriv, []byte(roomID+":"+ct))
		sig := base64.StdEncoding.EncodeToString(sigRaw)
		blob := &proto.AgentsBlob{
			CT:   ct,
			Sig:  sig,
			Keys: keys,
		}
		raw, err := json.Marshal(blob)
		if err != nil {
			return nil, false, err
		}
		if len(raw) <= proto.MaxAgentsBlobBytes {
			return blob, true, nil
		}
		if n == 0 {
			return nil, false, fmt.Errorf("agents blob %d bytes exceeds %d cap (%d recipients)", len(raw), proto.MaxAgentsBlobBytes, len(keys))
		}
	}
	return nil, false, fmt.Errorf("agents blob exceeds %d cap", proto.MaxAgentsBlobBytes)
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
		if native := normalizeStatusSince(tb.Status.Since); native != "" {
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
			CwdLabel:       tb.CwdLabel,
			State:          state,
			Kind:           kind,
			Msg:            tb.Status.Msg,
			PrevMsg:        tb.Status.PrevMsg,
			Progress:       cloneUint8(tb.Status.Progress),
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
		out[i].Progress = cloneUint8(out[i].Progress)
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
		return o.buildSnapshot(tabs), true
	}

	send := func(snap []proto.Agent) {
		ctrl, roomID, recipients := o.snapshotMeta()
		if ctrl == nil || len(o.hostPriv) != ed25519.PrivateKeySize {
			return
		}
		if snap == nil {
			snap = []proto.Agent{}
		}
		blob, ok, err := sealAgentsBlob(snap, o.hostPriv, roomID, recipients)
		if err != nil {
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn.sh: agents seal: %v\n", err)
			}
			return
		}
		if !ok {
			return
		}
		o.seq++
		if err := ctrl.Send(proto.Msg{
			Type: proto.TypeAgents,
			Seq:  o.seq,
			Blob: blob,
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
			if snap, ok := poll(); ok {
				send(snap)
			}

		case <-ticker.C:
			if o.control() == nil {
				continue
			}
			snap, ok := poll()
			if !ok {
				continue
			}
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
