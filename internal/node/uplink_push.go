package node

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"

	"tunn.sh/internal/proto"
	"tunn.sh/pkg/ext"
)

// HandlePush serves POST /v1/push (local Unix socket only).
func (u *UplinkHub) HandlePush(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodPost, "push uplink") {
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

	var req ext.PushRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeControlJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	if req.ID == "" || len(req.ID) > proto.MaxPushIDBytes {
		writeControlJSONError(w, http.StatusBadRequest, "invalid push id")
		return
	}
	req.RoomID = strings.TrimSpace(req.RoomID)
	if req.RoomID == "" {
		writeControlJSONError(w, http.StatusBadRequest, "room_id is required")
		return
	}
	payload, err := base64.StdEncoding.DecodeString(req.PayloadB64)
	if err != nil {
		writeControlJSONError(w, http.StatusBadRequest, "invalid payload_b64")
		return
	}

	u.mu.Lock()
	ctrl := u.ctrl
	hostPriv := u.hostPriv
	roomID := u.roomID
	recips := make(map[string]proto.RecipientKey, len(u.recipients))
	maps.Copy(recips, u.recipients)
	u.mu.Unlock()

	if ctrl == nil || len(hostPriv) != ed25519.PrivateKeySize {
		writeControlJSONError(w, http.StatusServiceUnavailable, "relay uplink unavailable")
		return
	}
	if req.RoomID != roomID {
		writeControlJSONError(w, http.StatusConflict, "room_id does not match current relay room")
		return
	}

	maxBytes := pushMaxPayloadBytes(req.ID, recips)
	if len(payload) > maxBytes {
		writeBudgetExceeded(w, maxBytes)
		return
	}

	env, err := sealOpaquePushEnvelope(req.ID, payload, hostPriv, roomID, recips, rand.Reader)
	if err != nil {
		writeControlJSONError(w, http.StatusInternalServerError, fmt.Sprintf("seal push: %v", err))
		return
	}
	if !proto.PushEnvelopeWithinCap(env) {
		writeBudgetExceeded(w, maxBytes)
		return
	}

	u.unqueueDismiss(req.ID)

	if len(env.Keys) == 0 {
		writeControlJSON(w, http.StatusOK, ext.PushResponse{
			Recipients: 0,
		})
		return
	}

	if err := ctrl.Send(proto.Msg{
		Type: proto.TypePush,
		Push: env,
	}); err != nil {
		u.logf("push publish (%s): %v", req.ID, err)
		writeControlJSONError(w, http.StatusServiceUnavailable, "relay uplink send failed")
		return
	}

	writeControlJSON(w, http.StatusOK, ext.PushResponse{
		Recipients: len(env.Keys),
	})
}

// HandlePushDismiss serves DELETE /v1/push/{id}?room_id=... (local Unix socket only).
func (u *UplinkHub) HandlePushDismiss(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodDelete, "push dismiss uplink") {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" || len(id) > proto.MaxPushIDBytes {
		writeControlJSONError(w, http.StatusBadRequest, "invalid push id")
		return
	}
	roomID := strings.TrimSpace(r.URL.Query().Get("room_id"))

	u.mu.Lock()
	if roomID != "" && u.roomID != "" && roomID != u.roomID {
		u.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if u.ctrl == nil || len(u.hostPriv) != ed25519.PrivateKeySize {
		u.queueDismissLocked(id, roomID)
		u.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		return
	}
	ctrl := u.ctrl
	hostPriv := u.hostPriv
	curRoomID := u.roomID
	numRecips := len(u.recipients)
	u.mu.Unlock()

	if numRecips == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	dismiss, ok := sealOpaquePushDismiss(id, hostPriv, curRoomID)
	if !ok {
		writeControlJSONError(w, http.StatusBadRequest, "cannot sign push dismiss")
		return
	}
	if err := ctrl.Send(proto.Msg{
		Type:    proto.TypePushDismiss,
		Dismiss: dismiss,
	}); err != nil {
		u.logf("push dismiss publish (%s): %v", id, err)
		u.mu.Lock()
		u.queueDismissLocked(id, roomID)
		u.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (u *UplinkHub) queueDismissLocked(id, roomID string) {
	if id == "" {
		return
	}
	for _, existing := range u.pendingDismisses {
		if existing.id == id {
			return
		}
	}
	if len(u.pendingDismisses) >= maxPendingPushDism {
		u.pendingDismisses = u.pendingDismisses[len(u.pendingDismisses)-maxPendingPushDism+1:]
	}
	u.pendingDismisses = append(u.pendingDismisses, pendingPushDismiss{
		id:     id,
		roomID: roomID,
	})
}

func (u *UplinkHub) unqueueDismiss(id string) {
	if id == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.pendingDismisses) == 0 {
		return
	}
	n := 0
	for _, d := range u.pendingDismisses {
		if d.id == id {
			continue
		}
		u.pendingDismisses[n] = d
		n++
	}
	u.pendingDismisses = u.pendingDismisses[:n]
}

func (u *UplinkHub) flushPendingDismisses() {
	u.mu.Lock()
	if len(u.pendingDismisses) == 0 || u.ctrl == nil || len(u.hostPriv) != ed25519.PrivateKeySize {
		u.mu.Unlock()
		return
	}
	if len(u.recipients) == 0 {
		u.pendingDismisses = nil
		u.mu.Unlock()
		return
	}
	ctrl := u.ctrl
	hostPriv := u.hostPriv
	curRoomID := u.roomID
	queued := append([]pendingPushDismiss(nil), u.pendingDismisses...)
	u.pendingDismisses = nil
	u.mu.Unlock()

	for i, item := range queued {
		if item.roomID != "" && curRoomID != "" && item.roomID != curRoomID {
			continue
		}
		dismiss, ok := sealOpaquePushDismiss(item.id, hostPriv, curRoomID)
		if !ok {
			continue
		}
		if err := ctrl.Send(proto.Msg{
			Type:    proto.TypePushDismiss,
			Dismiss: dismiss,
		}); err != nil {
			u.logf("push dismiss flush (%s): %v", item.id, err)
			u.mu.Lock()
			for _, rem := range queued[i:] {
				u.queueDismissLocked(rem.id, rem.roomID)
			}
			u.mu.Unlock()
			return
		}
	}
}

func sealOpaquePushEnvelope(id string, payload []byte, hostPriv ed25519.PrivateKey, roomID string, recipients map[string]proto.RecipientKey, rng io.Reader) (*proto.PushEnvelope, error) {
	if len(hostPriv) != ed25519.PrivateKeySize {
		return nil, errors.New("missing ed25519 host key")
	}
	var dek [chacha20poly1305.KeySize]byte
	if _, err := io.ReadFull(rng, dek[:]); err != nil {
		return nil, err
	}
	var nonce [chacha20poly1305.NonceSize]byte
	if _, err := io.ReadFull(rng, nonce[:]); err != nil {
		return nil, err
	}
	payloadAEAD, err := chacha20poly1305.New(dek[:])
	if err != nil {
		return nil, err
	}
	aad := []byte(proto.PushDomainPrefix + roomID + ":" + id)
	ctRaw := make([]byte, len(nonce), len(nonce)+len(payload)+payloadAEAD.Overhead())
	copy(ctRaw, nonce[:])
	ctRaw = payloadAEAD.Seal(ctRaw, nonce[:], payload, aad)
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
				return nil, err
			}
			ephPub, err := curve25519.X25519(ephPriv[:], curve25519.Basepoint)
			if err != nil {
				return nil, err
			}
			shared, err := curve25519.X25519(ephPriv[:], recipXPub[:])
			if err != nil {
				continue
			}
			salt := make([]byte, 0, 64)
			salt = append(salt, ephPub...)
			salt = append(salt, recipXPub[:]...)
			wrapKey, err := hkdf.Key(sha256.New, shared, salt, proto.PushDEKInfoX25519, chacha20poly1305.KeySize)
			if err != nil {
				return nil, err
			}
			wrapAEAD, err := chacha20poly1305.New(wrapKey)
			if err != nil {
				return nil, err
			}
			var wrapNonce [chacha20poly1305.NonceSize]byte
			if _, err := io.ReadFull(rng, wrapNonce[:]); err != nil {
				return nil, err
			}
			wrapped := make([]byte, 0, proto.X25519PushWrappedDEKSize)
			wrapped = append(wrapped, ephPub...)
			wrapped = append(wrapped, wrapNonce[:]...)
			wrapped = wrapAEAD.Seal(wrapped, wrapNonce[:], dek[:], nil)
			keys[fp] = base64.StdEncoding.EncodeToString(wrapped)

		case recip.P256 != nil && recip.P256.Curve() == ecdh.P256() && len(recip.Ed25519) == 0:
			wrapped, err := proto.WrapDEKP256(dek[:], recip.P256, rng)
			if err != nil {
				return nil, err
			}
			keys[fp] = base64.StdEncoding.EncodeToString(wrapped)
		}
	}

	sigRaw := ed25519.Sign(hostPriv, []byte(proto.PushDomainPrefix+roomID+":"+id+":"+ct))
	sig := base64.StdEncoding.EncodeToString(sigRaw)
	return &proto.PushEnvelope{
		ID:   id,
		CT:   ct,
		Sig:  sig,
		Keys: keys,
	}, nil
}

func sealOpaquePushDismiss(id string, hostPriv ed25519.PrivateKey, roomID string) (*proto.PushDismiss, bool) {
	if id == "" || len(id) > proto.MaxPushIDBytes || len(hostPriv) != ed25519.PrivateKeySize {
		return nil, false
	}
	sigRaw := ed25519.Sign(hostPriv, []byte(proto.PushDismissDomainPrefix+roomID+":"+id))
	d := &proto.PushDismiss{
		ID:  id,
		Sig: base64.StdEncoding.EncodeToString(sigRaw),
	}
	if !proto.PushDismissWithinCap(d) {
		return nil, false
	}
	return d, true
}

func pushMaxPayloadBytes(id string, recipients map[string]proto.RecipientKey) int {
	skeletonKeys := make(map[string]string, len(recipients))
	edDummy := strings.Repeat("A", base64.StdEncoding.EncodedLen(proto.X25519PushWrappedDEKSize))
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
	skeleton := &proto.PushEnvelope{
		ID:   id,
		CT:   "",
		Sig:  strings.Repeat("A", base64.StdEncoding.EncodedLen(ed25519.SignatureSize)),
		Keys: skeletonKeys,
	}
	raw, err := json.Marshal(skeleton)
	if err != nil {
		return 0
	}
	availB64 := proto.MaxPushEnvelopeBytes - len(raw)
	if availB64 <= 0 {
		return 0
	}
	maxRawCT := (availB64 / 4) * 3
	maxPlain := maxRawCT - chacha20poly1305.NonceSize - chacha20poly1305.Overhead
	if maxPlain < 0 {
		return 0
	}
	return maxPlain
}
