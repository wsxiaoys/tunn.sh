package node

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/proto"
)

const (
	// alertDomainPrefix prefixes both the payload AEAD AAD and the host
	// Ed25519 signature input for v1 sealed alert envelopes.
	alertDomainPrefix = proto.PushDomainPrefix
	// alertDismissDomainPrefix prefixes the host Ed25519 signature input for
	// v1 alert dismissals.
	alertDismissDomainPrefix = proto.PushDismissDomainPrefix
	// alertDEKInfo is the HKDF-SHA256 info string for per-recipient DEK wraps.
	alertDEKInfo = proto.PushDEKInfoX25519
	// maxAlertsPerTick bounds how many alerts one sample tick can emit so a
	// burst of simultaneous transitions stays coalesced.
	maxAlertsPerTick = 3
	// maxDismissesPerTick bounds how many alert dismissals one sample tick can
	// emit.
	maxDismissesPerTick = 5
	// maxPendingDismisses caps queued dismissals while disconnected or
	// rate-limited.
	maxPendingDismisses = 32
	// alertCaptureTimeout bounds read-only screen capture per emitted alert so
	// a slow or stuck muxer never delays or drops a push notification.
	alertCaptureTimeout = 800 * time.Millisecond
	// alertDwell is the minimum time a newly alertable state must persist before
	// emitting a TypeAlert push, absorbing quick approvals at the keyboard.
	alertDwell = 10 * time.Second
	// alertDwellActive extends the dwell window while the host console shows
	// recent human input.
	alertDwellActive = 30 * time.Second
)

type emittedAlert struct {
	tuple  string
	id     string
	roomID string
}

type pendingDismiss struct {
	id     string
	roomID string
}

// isAlertableState reports whether an agent state triggers a one-shot TypeAlert
// push notification. Push notifications remain blocked and error only, while
// Flutter's InAppAlertController also surfaces in-app banners for done agents.
func isAlertableState(state string) bool {
	return state == "blocked" || state == "error"
}

// isSnippetState reports whether an agent state carries a live screen-tail
// snippet in TypeAgents snapshots (blocked and error only).
func isSnippetState(state string) bool {
	return state == "blocked" || state == "error"
}

func alertTuple(state, since string) string {
	return state + "\x00" + since
}

// attachSnippets populates Agent.Snippet on every agent in snap whose state is
// in isSnippetState, using a per-tab cache keyed by (state, since) so each
// transition captures at most once and TypeAlert pushes can reuse the same
// snippet. At most maxAlertsPerTick new captures are performed per poll tick;
// deferred tabs remain uncached so the next tick captures them. Cache entries
// for tabs no longer present or no longer in isSnippetState are pruned.
func (o *agentObserver) attachSnippets(ctx context.Context, snap []proto.Agent) {
	if o.snippetCache == nil {
		o.snippetCache = map[string]cachedSnippet{}
	}
	timeout := o.captureTimeout
	if timeout <= 0 {
		timeout = alertCaptureTimeout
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
		if o.captureSnippet == nil {
			delete(o.snippetCache, a.Tab)
			continue
		}
		if captures >= maxAlertsPerTick {
			delete(o.snippetCache, a.Tab)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		snippet := proto.CleanAlertSnippet(
			o.captureSnippet(cctx, a.Tab),
			proto.MaxAlertSnippetLines,
			proto.MaxAlertSnippetBytes,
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

// captureMuxerSnippet performs a single read-only screen capture for tabID on
// the active muxer and cleans it into a bounded plain-text tail snippet.
// Returns "" silently on unsupported muxers, errors, or timeouts so an alert
// push is never delayed or dropped.
func captureMuxerSnippet(ctx context.Context, shell, tabID string) string {
	if tabID == "" {
		return ""
	}
	q := muxer.Query{Shell: shell, NeedCwd: false}
	m := muxer.Active(ctx, q)
	sc, ok := m.(muxer.ScreenCapturer)
	if !ok {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, alertCaptureTimeout)
	defer cancel()
	raw, err := sc.CaptureScreen(cctx, q, tabID)
	if err != nil || raw == "" {
		return ""
	}
	return muxer.CleanScreenSnippet(raw, proto.MaxAlertSnippetLines, proto.MaxAlertSnippetBytes)
}

// sealAlertEnvelope sanitizes agent and snippet into a v1 AlertPayload,
// encrypts it with a fresh ChaCha20-Poly1305 DEK under AAD
// "tunn-alert-v1:"+roomID+":"+id, wraps the DEK to each valid Ed25519 recipient
// via ephemeral X25519 + HKDF-SHA256 + ChaCha20-Poly1305, and signs
// "tunn-alert-v1:"+roomID+":"+id+":"+ct with hostPriv.
//
// Returns ok=false, err=nil if SanitizeAlertPayload rejects agent.
func sealAlertEnvelope(agent proto.Agent, snippet string, hostPriv ed25519.PrivateKey, roomID, nodeName string, recipients map[string]proto.RecipientKey) (*proto.PushEnvelope, bool, error) {
	return sealAlertEnvelopeWithRand(agent, snippet, hostPriv, roomID, nodeName, recipients, rand.Reader)
}

func sealAlertEnvelopeWithRand(agent proto.Agent, snippet string, hostPriv ed25519.PrivateKey, roomID, nodeName string, recipients map[string]proto.RecipientKey, rng io.Reader) (*proto.PushEnvelope, bool, error) {
	payload, ok := proto.SanitizeAlertPayload(proto.AlertPayload{
		V:       proto.AlertPayloadVersion,
		Agent:   agent,
		Snippet: snippet,
	})
	if !ok {
		return nil, false, nil
	}

	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, false, err
	}

	id := proto.AlertID(roomID, nodeName, payload.Agent.Tab, payload.Agent.State, payload.Agent.Since)

	var dek [chacha20poly1305.KeySize]byte
	if _, err := io.ReadFull(rng, dek[:]); err != nil {
		return nil, false, err
	}
	var nonce [chacha20poly1305.NonceSize]byte
	if _, err := io.ReadFull(rng, nonce[:]); err != nil {
		return nil, false, err
	}

	payloadAEAD, err := chacha20poly1305.New(dek[:])
	if err != nil {
		return nil, false, err
	}
	aad := []byte(alertDomainPrefix + roomID + ":" + id)
	ctRaw := make([]byte, len(nonce), len(nonce)+len(plain)+payloadAEAD.Overhead())
	copy(ctRaw, nonce[:])
	ctRaw = payloadAEAD.Seal(ctRaw, nonce[:], plain, aad)
	ct := base64.StdEncoding.EncodeToString(ctRaw)

	keys := make(map[string]string, len(recipients))
	for fp, recip := range recipients {
		switch {
		case len(recip.Ed25519) == ed25519.PublicKeySize && recip.P256 == nil:
			recipXPub, ok := proto.Ed25519PubToX25519(recip.Ed25519)
			if !ok {
				continue
			}
			var ephPriv [32]byte
			if _, err := io.ReadFull(rng, ephPriv[:]); err != nil {
				return nil, false, err
			}
			ephPub, err := curve25519.X25519(ephPriv[:], curve25519.Basepoint)
			if err != nil {
				return nil, false, err
			}
			shared, err := curve25519.X25519(ephPriv[:], recipXPub[:])
			if err != nil {
				continue
			}

			salt := make([]byte, 0, 64)
			salt = append(salt, ephPub...)
			salt = append(salt, recipXPub[:]...)
			wrapKey, err := hkdf.Key(sha256.New, shared, salt, alertDEKInfo, chacha20poly1305.KeySize)
			if err != nil {
				return nil, false, err
			}
			wrapAEAD, err := chacha20poly1305.New(wrapKey)
			if err != nil {
				return nil, false, err
			}

			var wrapNonce [chacha20poly1305.NonceSize]byte
			if _, err := io.ReadFull(rng, wrapNonce[:]); err != nil {
				return nil, false, err
			}
			wrapped := make([]byte, 0, 32+chacha20poly1305.NonceSize+len(dek)+wrapAEAD.Overhead())
			wrapped = append(wrapped, ephPub...)
			wrapped = append(wrapped, wrapNonce[:]...)
			wrapped = wrapAEAD.Seal(wrapped, wrapNonce[:], dek[:], nil)
			keys[fp] = base64.StdEncoding.EncodeToString(wrapped)

		case recip.P256 != nil && recip.P256.Curve() == ecdh.P256() && len(recip.Ed25519) == 0:
			wrapped, err := proto.WrapDEKP256(dek[:], recip.P256, rng)
			if err != nil {
				return nil, false, err
			}
			keys[fp] = base64.StdEncoding.EncodeToString(wrapped)
		}
	}

	sigRaw := ed25519.Sign(hostPriv, []byte(alertDomainPrefix+roomID+":"+id+":"+ct))
	sig := base64.StdEncoding.EncodeToString(sigRaw)

	env := &proto.PushEnvelope{
		ID:   id,
		CT:   ct,
		Sig:  sig,
		Keys: keys,
	}
	if !proto.PushEnvelopeWithinCap(env) {
		return nil, false, fmt.Errorf("alert envelope exceeds %d cap (%d recipients)", proto.MaxPushEnvelopeBytes, len(keys))
	}
	return env, true, nil
}

// sealAlertDismiss signs "tunn-alert-dismiss-v1:"+roomID+":"+id with hostPriv
// and returns a bounded proto.PushDismiss.
func sealAlertDismiss(id string, hostPriv ed25519.PrivateKey, roomID string) (*proto.PushDismiss, bool) {
	if id == "" || len(id) > proto.MaxPushIDBytes || len(hostPriv) != ed25519.PrivateKeySize {
		return nil, false
	}
	sigRaw := ed25519.Sign(hostPriv, []byte(alertDismissDomainPrefix+roomID+":"+id))
	d := &proto.PushDismiss{
		ID:  id,
		Sig: base64.StdEncoding.EncodeToString(sigRaw),
	}
	if !proto.PushDismissWithinCap(d) {
		return nil, false
	}
	return d, true
}

// collectAlerts updates the observer's per-tab alert deduplication state from
// snap and returns up to maxAlertsPerTick newly alertable agents, ordered
// blocked (oldest first) before error.
//
// Each candidate must dwell for at least alertDwell (or alertDwellActive when
// the host console recently saw input) before it is emitted. Held candidates
// are omitted without updating seenAlerts or consuming the maxAlertsPerTick
// budget so subsequent ticks re-evaluate them from scratch. The host-activity
// probe is consulted at most once per call and only when a candidate's elapsed
// time could be affected by the extended window.
//
// The first call after observer start seeds seenAlerts silently and returns
// nil so restarts or self-updates never storm push alerts. Reconnects do not
// reset seenAlerts or alertsSeeded.
func (o *agentObserver) collectAlerts(snap []proto.Agent) []proto.Agent {
	if o.seenAlerts == nil {
		o.seenAlerts = map[string]string{}
	}
	if !o.alertsSeeded {
		for _, a := range snap {
			if !isAlertableState(a.State) || a.Since == "" {
				continue
			}
			san, ok := proto.SanitizeAgents([]proto.Agent{a})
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
	var candidates []proto.Agent
	for _, a := range snap {
		if !isAlertableState(a.State) || a.Since == "" {
			continue
		}
		san, ok := proto.SanitizeAgents([]proto.Agent{a})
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
	// Clear markers for tabs that disappeared, left an alertable state, or
	// no longer have a Since timestamp.
	for tab := range o.seenAlerts {
		if _, ok := live[tab]; !ok {
			delete(o.seenAlerts, tab)
		}
	}
	// Queue dismissals for any previously emitted alert whose tab disappeared,
	// left an alertable state, or moved to a different (state, since) tuple.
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

	nowFn := o.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	elapsed := make([]time.Duration, len(candidates))
	hasTime := make([]bool, len(candidates))
	needsProbe := false
	for i, a := range candidates {
		if since, ok := proto.AgentSinceTime(a.Since); ok {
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

	ready := make([]proto.Agent, 0, len(candidates))
	for i, a := range candidates {
		if hasTime[i] && elapsed[i] < dwell {
			continue
		}
		ready = append(ready, a)
	}
	if len(ready) == 0 {
		return nil
	}

	ordered, ok := proto.SanitizeAgents(ready)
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

// forgetAlerts rolls back the seenAlerts markers for alerts that were not
// published, so the next collectAlerts re-emits them once the control stream is
// healthy again. Only the marker matching the exact tuple is removed.
func (o *agentObserver) forgetAlerts(alerts []proto.Agent) {
	for _, a := range alerts {
		if o.seenAlerts[a.Tab] == alertTuple(a.State, a.Since) {
			delete(o.seenAlerts, a.Tab)
		}
	}
}

func (o *agentObserver) queueDismiss(id, roomID string) {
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

func (o *agentObserver) unqueueDismiss(id string) {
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

// sendDismisses flushes up to maxDismissesPerTick queued alert dismissals as
// TypeAlertDismiss frames on the active control stream. Unsent entries stay
// queued across transient disconnects and reconnects.
func (o *agentObserver) sendDismisses() {
	if len(o.pendingDismisses) == 0 {
		return
	}
	ctrl, roomID, _, recipients, _ := o.snapshotMeta()
	if ctrl == nil || len(o.hostPriv) != ed25519.PrivateKeySize {
		return
	}
	if len(recipients) == 0 {
		o.pendingDismisses = nil
		return
	}
	sent := 0
	processed := 0
	for i, d := range o.pendingDismisses {
		if d.roomID != "" && roomID != "" && d.roomID != roomID {
			processed = i + 1
			continue
		}
		dismiss, ok := sealAlertDismiss(d.id, o.hostPriv, roomID)
		if !ok {
			processed = i + 1
			continue
		}
		if err := ctrl.Send(proto.Msg{
			Type:    proto.TypePushDismiss,
			Dismiss: dismiss,
		}); err != nil {
			o.pendingDismisses = append([]pendingDismiss(nil), o.pendingDismisses[i:]...)
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn.sh: alert dismiss publish: %v\n", err)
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

// sendAlerts captures an optional bounded screen-tail snippet, seals, and
// sends each alert in alerts as a TypeAlert frame on the active control stream.
// Capture only runs for newly emitted alerts (already capped at
// maxAlertsPerTick) under a short per-alert timeout, and silently degrades to
// an empty snippet on error, timeout, or envelope size cap overflow.
func (o *agentObserver) sendAlerts(ctx context.Context, alerts []proto.Agent) {
	if len(alerts) == 0 {
		return
	}
	ctrl, roomID, nodeName, recipients, _ := o.snapshotMeta()
	if ctrl == nil || len(o.hostPriv) != ed25519.PrivateKeySize {
		o.forgetAlerts(alerts)
		return
	}
	timeout := o.captureTimeout
	if timeout <= 0 {
		timeout = alertCaptureTimeout
	}
	for i, agent := range alerts {
		tuple := alertTuple(agent.State, agent.Since)
		snippet := ""
		if cached, ok := o.snippetCache[agent.Tab]; ok && cached.tuple == tuple {
			snippet = cached.snippet
		} else if agent.Snippet != "" {
			snippet = agent.Snippet
		} else if o.captureSnippet != nil {
			cctx, cancel := context.WithTimeout(ctx, timeout)
			snippet = proto.CleanAlertSnippet(
				o.captureSnippet(cctx, agent.Tab),
				proto.MaxAlertSnippetLines,
				proto.MaxAlertSnippetBytes,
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
		env, ok, err := sealAlertEnvelope(agent, snippet, o.hostPriv, roomID, nodeName, recipients)
		if err != nil && snippet != "" {
			// Never let an optional snippet push an alert envelope over
			// MaxAlertEnvelopeBytes: retry once without the snippet.
			env, ok, err = sealAlertEnvelope(agent, "", o.hostPriv, roomID, nodeName, recipients)
		}
		if err != nil {
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn.sh: alert seal: %v\n", err)
			}
			continue
		}
		if !ok {
			continue
		}
		if err := ctrl.Send(proto.Msg{
			Type: proto.TypePush,
			Push: env,
		}); err != nil {
			o.forgetAlerts(alerts[i:])
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn.sh: alert publish: %v\n", err)
			}
			return
		}
		if len(env.Keys) > 0 {
			o.unqueueDismiss(env.ID)
			if o.emittedAlerts == nil {
				o.emittedAlerts = map[string]emittedAlert{}
			}
			o.emittedAlerts[agent.Tab] = emittedAlert{
				tuple:  alertTuple(agent.State, agent.Since),
				id:     env.ID,
				roomID: roomID,
			}
		}
	}
}
