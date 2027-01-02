package node

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"

	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/nacl/secretbox"

	"tunn.sh/internal/proto"
	"tunn.sh/pkg/ext"
)

const (
	maxUplinkBodyBytes  = 64 * 1024
	maxPendingPushDism  = 32
	presenceNonceBytes  = 24
	ed25519SealedDEKLen = 32 + box.AnonymousOverhead // 80 bytes
)

type presenceSlot struct {
	ext                 string
	payload             []byte
	onDisconnectPayload []byte
	hasOnDisconnect     bool
	counters            *proto.PresenceCounters
	gen                 uint64
	seq                 uint64
}

type pendingPushDismiss struct {
	id     string
	roomID string
}

type publishOutcome uint8

const (
	publishSkipped publishOutcome = iota
	publishSent
	publishBudget
)

// UplinkHub manages the local-only opaque E2EE room uplink endpoints
// (PUT /v1/presence/{key}, POST /v1/push, DELETE /v1/push/{id}) and
// coordinates caching, re-sealing on TypeKeys / relay reconnect, anti-ghost
// extension disconnect clearing, and POST /_events notifications.
type UplinkHub struct {
	// presenceSendMu serializes TypePresence seq assignment and ctrl.Send so
	// wire delivery order always matches strictly increasing seq.
	// Lock order: presenceSendMu -> mu. Never acquire presenceSendMu under mu.
	presenceSendMu   sync.Mutex
	mu               sync.Mutex
	configGen        uint64
	ctrl             *proto.Conn
	hostPriv         ed25519.PrivateKey
	roomID           string
	nodeName         string
	recipients       map[string]proto.RecipientKey
	liveCounts       bool
	extHost          *ext.Host
	log              io.Writer
	slots            map[string]*presenceSlot
	pendingDismisses []pendingPushDismiss
}

// NewUplinkHub creates a ready-to-use UplinkHub.
func NewUplinkHub() *UplinkHub {
	return &UplinkHub{
		recipients: make(map[string]proto.RecipientKey),
		slots:      make(map[string]*presenceSlot),
	}
}

// SetExtHost attaches the shared extension host used to emit POST /_events
// notifications (uplink_state, presence_budget).
func (u *UplinkHub) SetExtHost(h *ext.Host) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.extHost = h
	u.mu.Unlock()
}

// SetLog configures the optional log writer for uplink publish warnings.
func (u *UplinkHub) SetLog(w io.Writer) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.log = w
	u.mu.Unlock()
}

// SetHostPriv installs the node's Ed25519 host private key used to sign
// presence blobs, push envelopes, and push dismissals.
func (u *UplinkHub) SetHostPriv(priv ed25519.PrivateKey) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.hostPriv = priv
	u.configGen++
	u.mu.Unlock()
}

// SetRoom records the current room ID and node name from TypeWelcome.
func (u *UplinkHub) SetRoom(roomID, nodeName string) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.roomID = strings.TrimSpace(roomID)
	u.nodeName = strings.TrimSpace(nodeName)
	u.configGen++
	u.mu.Unlock()
}

// SetRecipients replaces the authorized recipient public keys. When a control
// stream is attached, all cached presence slots are immediately re-sealed and
// republished, and any queued push dismissals are flushed.
func (u *UplinkHub) SetRecipients(recipients map[string]proto.RecipientKey) {
	if u == nil {
		return
	}
	cp := make(map[string]proto.RecipientKey, len(recipients))
	maps.Copy(cp, recipients)
	u.mu.Lock()
	u.recipients = cp
	u.configGen++
	connected := u.ctrl != nil
	u.mu.Unlock()
	if connected {
		u.republishAllPresence()
		u.flushPendingDismisses()
	}
}

// SetLiveCounts updates whether outgoing TypePresence messages carry
// desensitized PresenceCounters. When toggled while connected, cached presence
// slots are immediately republished.
func (u *UplinkHub) SetLiveCounts(enabled bool) {
	if u == nil {
		return
	}
	u.mu.Lock()
	changed := u.liveCounts != enabled
	if changed {
		u.liveCounts = enabled
		u.configGen++
	}
	connected := u.ctrl != nil
	u.mu.Unlock()
	if changed && connected {
		u.republishAllPresence()
	}
}

// UpdateKeys atomically replaces both authorized recipients and liveCounts
// (used on TypeWelcome / TypeKeys) so liveCounts + recipients changes trigger
// at most one presence republish and dismissal flush.
func (u *UplinkHub) UpdateKeys(recipients map[string]proto.RecipientKey, liveCounts bool) {
	if u == nil {
		return
	}
	cp := make(map[string]proto.RecipientKey, len(recipients))
	maps.Copy(cp, recipients)
	u.mu.Lock()
	u.recipients = cp
	u.liveCounts = liveCounts
	u.configGen++
	connected := u.ctrl != nil
	u.mu.Unlock()
	if connected {
		u.republishAllPresence()
		u.flushPendingDismisses()
	}
}

// SetControl attaches or clears the live relay control stream. On connect,
// cached presence slots are re-sealed and republished, queued dismissals are
// flushed, and an uplink_state event is broadcast to yamux extensions.
func (u *UplinkHub) SetControl(ctrl *proto.Conn) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.ctrl = ctrl
	u.configGen++
	extHost := u.extHost
	roomID := u.roomID
	nodeName := u.nodeName
	u.mu.Unlock()

	if extHost != nil {
		ev := ext.Event{
			Type:      ext.EventUplinkState,
			Connected: ctrl != nil,
			Room:      roomID,
			Node:      nodeName,
		}
		go extHost.BroadcastEvent(context.Background(), ev)
	}
	if ctrl != nil {
		u.republishAllPresence()
		u.flushPendingDismisses()
	}
}

// OnExtConnect pushes the current uplink_state event to a newly registered
// yamux extension so extensions starting after relay connect still receive
// live room/node state.
func (u *UplinkHub) OnExtConnect(name string, entry ext.StatusEntry) {
	if u == nil || entry.Transport != ext.TransportYamux {
		return
	}
	u.mu.Lock()
	extHost := u.extHost
	connected := u.ctrl != nil
	roomID := u.roomID
	nodeName := u.nodeName
	u.mu.Unlock()
	if extHost == nil {
		return
	}
	ev := ext.Event{
		Type:      ext.EventUplinkState,
		Connected: connected,
		Room:      roomID,
		Node:      nodeName,
	}
	go func() {
		_ = extHost.SendEvent(context.Background(), name, ev)
	}()
}

// OnExtDisconnect handles extension disconnect/crash by atomically overwriting
// cached {payload, counters} with {on_disconnect_payload, nil} BEFORE attempting
// immediate publish, preventing ghost resurrection if the relay was offline at
// crash time. Slots without an on_disconnect_payload are removed from the cache.
func (u *UplinkHub) OnExtDisconnect(name string) {
	if u == nil || name == "" {
		return
	}
	type disconnectTarget struct {
		key  string
		slot *presenceSlot
		gen  uint64
	}
	u.mu.Lock()
	var toPublish []disconnectTarget
	for key, slot := range u.slots {
		if slot.ext != name {
			continue
		}
		slot.gen++
		if slot.hasOnDisconnect {
			slot.payload = append([]byte(nil), slot.onDisconnectPayload...)
			slot.onDisconnectPayload = nil
			slot.hasOnDisconnect = false
			slot.counters = nil
			toPublish = append(toPublish, disconnectTarget{key: key, slot: slot, gen: slot.gen})
		} else {
			delete(u.slots, key)
		}
	}
	u.mu.Unlock()

	for _, target := range toPublish {
		u.publishSlot(target.key, target.slot, target.gen, false)
	}
}

// HandlePresence serves PUT /v1/presence/{key} (local Unix socket only).
func (u *UplinkHub) HandlePresence(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodPut, "presence uplink") {
		return
	}
	key := strings.TrimSpace(r.PathValue("key"))
	if !proto.ValidPresenceKey(key) {
		writeControlJSONError(w, http.StatusBadRequest, "invalid presence key")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxUplinkBodyBytes+1))
	if err != nil {
		writeControlJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(rawBody) > maxUplinkBodyBytes {
		writeControlJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}

	var req ext.PresenceUpdateRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeControlJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if !ext.ValidName(req.Ext) {
		writeControlJSONError(w, http.StatusBadRequest, "invalid ext name")
		return
	}
	payload, err := base64.StdEncoding.DecodeString(req.PayloadB64)
	if err != nil {
		writeControlJSONError(w, http.StatusBadRequest, "invalid payload_b64")
		return
	}
	var onDisconnect []byte
	hasOnDisconnect := false
	if req.OnDisconnectPayloadB64 != "" {
		onDisconnect, err = base64.StdEncoding.DecodeString(req.OnDisconnectPayloadB64)
		if err != nil {
			writeControlJSONError(w, http.StatusBadRequest, "invalid on_disconnect_payload_b64")
			return
		}
		hasOnDisconnect = true
	}
	var counters *proto.PresenceCounters
	if req.Counters != nil {
		c := proto.PresenceCounters(maps.Clone(req.Counters))
		if !c.Valid() {
			writeControlJSONError(w, http.StatusBadRequest, "invalid presence counters")
			return
		}
		counters = &c
	}

	// Validate key cap and byte budget against current recipients before
	// mutating cache, retrying if configGen changes between check and commit.
	var (
		targetSlot *presenceSlot
		targetGen  uint64
	)
	for {
		u.mu.Lock()
		if _, exists := u.slots[key]; !exists && len(u.slots) >= proto.MaxPresenceKeysPerNode {
			u.mu.Unlock()
			writeControlJSONError(w, http.StatusTooManyRequests, "presence key limit exceeded")
			return
		}
		recips := make(map[string]proto.RecipientKey, len(u.recipients))
		maps.Copy(recips, u.recipients)
		snapConfigGen := u.configGen
		u.mu.Unlock()

		maxBytes := presenceMaxPayloadBytes(recips)
		if len(payload) > maxBytes {
			writeBudgetExceeded(w, maxBytes)
			return
		}

		u.mu.Lock()
		if u.configGen != snapConfigGen {
			u.mu.Unlock()
			continue
		}
		slot := u.slots[key]
		if slot == nil {
			if len(u.slots) >= proto.MaxPresenceKeysPerNode {
				u.mu.Unlock()
				writeControlJSONError(w, http.StatusTooManyRequests, "presence key limit exceeded")
				return
			}
			slot = &presenceSlot{}
			u.slots[key] = slot
		}
		slot.ext = req.Ext
		slot.payload = append([]byte(nil), payload...)
		if hasOnDisconnect {
			slot.onDisconnectPayload = append([]byte(nil), onDisconnect...)
			slot.hasOnDisconnect = true
		} else {
			slot.onDisconnectPayload = nil
			slot.hasOnDisconnect = false
		}
		slot.counters = counters.Clone()
		slot.gen++
		targetSlot = slot
		targetGen = slot.gen
		u.mu.Unlock()
		break
	}

	outcome, seq, maxBytes := u.publishSlot(key, targetSlot, targetGen, true)
	switch outcome {
	case publishSent:
		writeControlJSON(w, http.StatusOK, map[string]any{
			"cached":    true,
			"published": true,
			"seq":       seq,
		})
	case publishBudget:
		writeBudgetExceeded(w, maxBytes)
	default:
		writeControlJSON(w, http.StatusAccepted, map[string]any{
			"cached":    true,
			"published": false,
		})
	}
}

func (u *UplinkHub) republishAllPresence() {
	u.mu.Lock()
	keys := make([]string, 0, len(u.slots))
	for k := range u.slots {
		keys = append(keys, k)
	}
	u.mu.Unlock()

	for _, key := range keys {
		u.publishSlot(key, nil, 0, true)
	}
}

func (u *UplinkHub) publishSlot(key string, targetSlot *presenceSlot, targetGen uint64, emitBudgetEvent bool) (publishOutcome, uint64, int) {
	for {
		u.mu.Lock()
		slot := u.slots[key]
		if slot == nil || u.ctrl == nil || len(u.hostPriv) != ed25519.PrivateKeySize {
			u.mu.Unlock()
			return publishSkipped, 0, 0
		}
		if targetSlot != nil && (slot != targetSlot || slot.gen != targetGen) {
			u.mu.Unlock()
			return publishSkipped, 0, 0
		}
		snapSlot := slot
		snapSlotGen := slot.gen
		snapConfigGen := u.configGen
		ctrl := u.ctrl
		hostPriv := u.hostPriv
		roomID := u.roomID
		liveCounts := u.liveCounts
		extHost := u.extHost
		extName := slot.ext
		payload := append([]byte(nil), slot.payload...)
		var wireCounters *proto.PresenceCounters
		if liveCounts && slot.counters != nil {
			wireCounters = slot.counters.Clone()
		}
		recips := make(map[string]proto.RecipientKey, len(u.recipients))
		maps.Copy(recips, u.recipients)
		u.mu.Unlock()

		maxBytes := presenceMaxPayloadBytes(recips)
		if len(payload) > maxBytes {
			if emitBudgetEvent && extHost != nil && extName != "" {
				go func(h *ext.Host, name, k string, mb int) {
					_ = h.SendEvent(context.Background(), name, ext.Event{
						Type:            ext.EventPresenceBudget,
						Key:             k,
						MaxPayloadBytes: mb,
					})
				}(extHost, extName, key, maxBytes)
			}
			return publishBudget, 0, maxBytes
		}

		blob, size, err := sealOpaquePresenceBlob(payload, hostPriv, roomID, recips, rand.Reader)
		if err != nil {
			u.logf("presence seal (%s): %v", key, err)
			return publishSkipped, 0, 0
		}
		if size > proto.MaxPresenceBlobBytes {
			if emitBudgetEvent && extHost != nil && extName != "" {
				go func(h *ext.Host, name, k string, mb int) {
					_ = h.SendEvent(context.Background(), name, ext.Event{
						Type:            ext.EventPresenceBudget,
						Key:             k,
						MaxPayloadBytes: mb,
					})
				}(extHost, extName, key, maxBytes)
			}
			return publishBudget, 0, maxBytes
		}

		// Serialize seq assignment + ctrl.Send so wire order always matches
		// strictly increasing seq. Lock order: presenceSendMu -> mu.
		u.presenceSendMu.Lock()
		u.mu.Lock()
		cur := u.slots[key]
		if cur != snapSlot || cur.gen != snapSlotGen || u.ctrl != ctrl {
			u.mu.Unlock()
			u.presenceSendMu.Unlock()
			return publishSkipped, 0, 0
		}
		if u.configGen != snapConfigGen {
			u.mu.Unlock()
			u.presenceSendMu.Unlock()
			continue
		}
		cur.seq++
		seq := cur.seq
		u.mu.Unlock()

		err = ctrl.Send(proto.Msg{
			Type:     proto.TypePresence,
			Key:      key,
			Seq:      seq,
			Blob:     blob,
			Counters: wireCounters,
		})
		u.presenceSendMu.Unlock()

		if err != nil {
			u.logf("presence publish (%s): %v", key, err)
			return publishSkipped, 0, 0
		}
		return publishSent, seq, 0
	}
}

func (u *UplinkHub) logf(format string, args ...any) {
	u.mu.Lock()
	w := u.log
	u.mu.Unlock()
	if w != nil {
		fmt.Fprintf(w, "tunn.sh: "+format+"\n", args...)
	}
}

func writeBudgetExceeded(w http.ResponseWriter, maxPayloadBytes int) {
	writeControlJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
		"error":             "payload too large",
		"max_payload_bytes": maxPayloadBytes,
	})
}

func sealOpaquePresenceBlob(payload []byte, hostPriv ed25519.PrivateKey, roomID string, recipients map[string]proto.RecipientKey, rng io.Reader) (*proto.PresenceBlob, int, error) {
	if len(hostPriv) != ed25519.PrivateKeySize {
		return nil, 0, errors.New("missing ed25519 host key")
	}
	var dek [32]byte
	if _, err := io.ReadFull(rng, dek[:]); err != nil {
		return nil, 0, err
	}
	keys := make(map[string]string, len(recipients))
	for fp, recip := range recipients {
		switch {
		case len(recip.Ed25519) == ed25519.PublicKeySize && recip.P256 == nil:
			xPub, ok := proto.Ed25519PubToX25519(recip.Ed25519)
			if !ok {
				continue
			}
			sealed, err := box.SealAnonymous(nil, dek[:], &xPub, rng)
			if err != nil {
				return nil, 0, err
			}
			keys[fp] = base64.StdEncoding.EncodeToString(sealed)
		case recip.P256 != nil && recip.P256.Curve() == ecdh.P256() && len(recip.Ed25519) == 0:
			wrapped, err := proto.WrapDEKP256(dek[:], recip.P256, rng)
			if err != nil {
				return nil, 0, err
			}
			keys[fp] = base64.StdEncoding.EncodeToString(wrapped)
		}
	}

	var nonce [presenceNonceBytes]byte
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

// presenceMaxPayloadBytes computes the exact maximum raw plaintext byte length
// whose sealed PresenceBlob fits within proto.MaxPresenceBlobBytes for recipients.
func presenceMaxPayloadBytes(recipients map[string]proto.RecipientKey) int {
	skeletonKeys := make(map[string]string, len(recipients))
	edDummy := strings.Repeat("A", base64.StdEncoding.EncodedLen(ed25519SealedDEKLen))
	p256Dummy := strings.Repeat("A", base64.StdEncoding.EncodedLen(proto.P256WrappedDEKSize))
	for fp, recip := range recipients {
		switch {
		case len(recip.Ed25519) == ed25519.PublicKeySize && recip.P256 == nil:
			if _, ok := proto.Ed25519PubToX25519(recip.Ed25519); ok {
				skeletonKeys[fp] = edDummy
			}
		case recip.P256 != nil && recip.P256.Curve() == ecdh.P256() && len(recip.Ed25519) == 0:
			skeletonKeys[fp] = p256Dummy
		}
	}
	skeleton := &proto.PresenceBlob{
		CT:   "",
		Sig:  strings.Repeat("A", base64.StdEncoding.EncodedLen(ed25519.SignatureSize)),
		Keys: skeletonKeys,
	}
	raw, err := json.Marshal(skeleton)
	if err != nil {
		return 0
	}
	availB64 := proto.MaxPresenceBlobBytes - len(raw)
	if availB64 <= 0 {
		return 0
	}
	maxRawCT := (availB64 / 4) * 3
	maxPlain := maxRawCT - presenceNonceBytes - secretbox.Overhead
	if maxPlain < 0 {
		return 0
	}
	return maxPlain
}
