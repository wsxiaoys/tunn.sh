package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRedisPushEndpointRegistry(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	reg, ok := s.(PushRegistry)
	if !ok {
		t.Fatal("Redis store does not implement PushRegistry")
	}

	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	appKey := newKey(t)
	mem, err := s.AddDevice(room.ID, appKey, "iphone")
	if err != nil {
		t.Fatal(err)
	}
	fp := mem.Fingerprint()
	if fp == "" {
		t.Fatal("app member fingerprint is empty")
	}

	// Missing key returns ok=false, nil err.
	if _, ok, err := reg.GetPushEndpoint(fp); err != nil || ok {
		t.Fatalf("missing GetPushEndpoint = (%v, %v); want (false, nil)", ok, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	want := PushEndpoint{
		FP:        fp,
		RoomID:    room.ID,
		Platform:  "ios",
		Env:       "prod",
		Token:     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		UpdatedAt: now,
	}
	if err := reg.PutPushEndpoint(want); err != nil {
		t.Fatalf("PutPushEndpoint: %v", err)
	}

	// Reads back with the same FP and fields.
	got, ok, err := reg.GetPushEndpoint(fp)
	if err != nil || !ok {
		t.Fatalf("GetPushEndpoint = (%+v, %v, %v); want ok", got, ok, err)
	}
	if got.FP != want.FP || got.RoomID != want.RoomID || got.Platform != want.Platform ||
		got.Env != want.Env || got.Token != want.Token || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("GetPushEndpoint = %+v; want %+v", got, want)
	}

	// Raw Redis key holds JSON and has no TTL.
	rawKey := "tunn:push:" + fp
	raw, err := mr.Get(rawKey)
	if err != nil {
		t.Fatalf("mr.Get(%q): %v", rawKey, err)
	}
	var decoded PushEndpoint
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("raw value is not PushEndpoint JSON: %v (%q)", err, raw)
	}
	if decoded.FP != fp || decoded.Token != want.Token {
		t.Fatalf("decoded raw JSON = %+v; want %+v", decoded, want)
	}
	if ttl := mr.TTL(rawKey); ttl != 0 {
		t.Fatalf("TTL(%q) = %v; want 0 (no expiry)", rawKey, ttl)
	}

	// Survives reload via a second Store on the same miniredis.
	s2 := openRedis(t, mr)
	reg2, ok := s2.(PushRegistry)
	if !ok {
		t.Fatal("reloaded Redis store does not implement PushRegistry")
	}
	got2, ok, err := reg2.GetPushEndpoint(fp)
	if err != nil || !ok || got2.FP != fp || got2.Token != want.Token {
		t.Fatalf("reloaded GetPushEndpoint = (%+v, %v, %v)", got2, ok, err)
	}

	// DeletePushEndpoint removes it and is idempotent.
	if err := reg2.DeletePushEndpoint(fp); err != nil {
		t.Fatalf("DeletePushEndpoint: %v", err)
	}
	if mr.Exists(rawKey) {
		t.Fatalf("key %q still exists after DeletePushEndpoint", rawKey)
	}
	if _, ok, err := reg2.GetPushEndpoint(fp); err != nil || ok {
		t.Fatalf("after delete GetPushEndpoint = (%v, %v); want (false, nil)", ok, err)
	}
	if err := reg2.DeletePushEndpoint(fp); err != nil {
		t.Fatalf("second DeletePushEndpoint (idempotent): %v", err)
	}
}

func TestRedisRemoveMemberCleansUpPushEndpoint(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	reg := s.(PushRegistry)

	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	mem, err := s.AddDevice(room.ID, newKey(t), "iphone")
	if err != nil {
		t.Fatal(err)
	}
	fp := mem.Fingerprint()
	if err := reg.PutPushEndpoint(PushEndpoint{
		FP:        fp,
		RoomID:    room.ID,
		Platform:  "ios",
		Env:       "sandbox",
		Token:     "deadbeef",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	rawKey := "tunn:push:" + fp
	if !mr.Exists(rawKey) {
		t.Fatalf("expected %q to exist before RemoveMember", rawKey)
	}

	if _, err := s.RemoveMember(room.ID, mem.Name); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	if mr.Exists(rawKey) {
		t.Fatalf("key %q still exists after RemoveMember of app", rawKey)
	}
}

func TestRedisCloseRoomCleansUpPushEndpoints(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	reg := s.(PushRegistry)
	claimer := s.(LiveStartClaimer)

	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	app1, err := s.AddDevice(room.ID, newKey(t), "iphone")
	if err != nil {
		t.Fatal(err)
	}
	app2, err := s.AddDevice(room.ID, newKey(t), "ipad")
	if err != nil {
		t.Fatal(err)
	}
	for _, mem := range []Member{app1, app2} {
		fp := mem.Fingerprint()
		if err := reg.PutPushEndpoint(PushEndpoint{
			FP:        fp,
			RoomID:    room.ID,
			Platform:  "ios",
			Env:       "prod",
			Token:     "cafebabe",
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		if ok, err := claimer.ClaimLiveStart(fp, "start-"+mem.Name, time.Minute); err != nil || !ok {
			t.Fatalf("ClaimLiveStart(%s) = (%v, %v)", fp, ok, err)
		}
		if !mr.Exists(redisPushKey(fp)) || !mr.Exists(redisLiveStartKey(fp)) {
			t.Fatalf("expected push and live-start keys for %s before CloseRoom", fp)
		}
	}

	if _, err := s.CloseRoom(room.ID); err != nil {
		t.Fatalf("CloseRoom: %v", err)
	}
	for _, mem := range []Member{app1, app2} {
		fp := mem.Fingerprint()
		if mr.Exists(redisPushKey(fp)) {
			t.Fatalf("key %q still exists after CloseRoom", redisPushKey(fp))
		}
		if mr.Exists(redisLiveStartKey(fp)) {
			t.Fatalf("key %q still exists after CloseRoom", redisLiveStartKey(fp))
		}
	}
}

func TestLocalStoreHasNoPushRegistry(t *testing.T) {
	t.Parallel()
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.(PushRegistry); ok {
		t.Fatal("Local store must not implement PushRegistry")
	}
}

func TestRedisPushEndpointLiveFieldsRoundTrip(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	reg := s.(PushRegistry)

	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	mem, err := s.AddDevice(room.ID, newKey(t), "iphone")
	if err != nil {
		t.Fatal(err)
	}
	fp := mem.Fingerprint()
	now := time.Now().UTC().Truncate(time.Second)

	// Disabled endpoint omits live fields in JSON.
	base := PushEndpoint{
		FP:        fp,
		RoomID:    room.ID,
		Platform:  "ios",
		Env:       "prod",
		Token:     "deadbeef",
		UpdatedAt: now,
	}
	if err := reg.PutPushEndpoint(base); err != nil {
		t.Fatalf("PutPushEndpoint(base): %v", err)
	}
	raw, err := mr.Get("tunn:push:" + fp)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"live_enabled", "live_start_token", "live_update_token"} {
		if strings.Contains(raw, field) {
			t.Fatalf("disabled endpoint JSON should omit %q: %s", field, raw)
		}
	}

	// Enabled endpoint with start and update tokens round-trips cleanly.
	withLive := base
	withLive.LiveEnabled = true
	withLive.LiveStartToken = "aabbccdd01"
	withLive.LiveUpdateToken = "11223344ee"
	if err := reg.PutPushEndpoint(withLive); err != nil {
		t.Fatalf("PutPushEndpoint(withLive): %v", err)
	}
	got, ok, err := reg.GetPushEndpoint(fp)
	if err != nil || !ok {
		t.Fatalf("GetPushEndpoint = (%+v, %v, %v); want ok", got, ok, err)
	}
	if !got.LiveEnabled || got.LiveStartToken != withLive.LiveStartToken || got.LiveUpdateToken != withLive.LiveUpdateToken {
		t.Fatalf("GetPushEndpoint live fields = %+v; want %+v", got, withLive)
	}
}

func TestRedisLiveStartClaimerAndDeleteCleanup(t *testing.T) {
	t.Parallel()
	mr, s := newRedis(t)
	claimer, ok := s.(LiveStartClaimer)
	if !ok {
		t.Fatal("Redis store does not implement LiveStartClaimer")
	}
	reg := s.(PushRegistry)

	// Cache wrapping Redis also implements LiveStartClaimer.
	if _, ok := Store(NewCache(s.(*Redis))).(LiveStartClaimer); !ok {
		t.Fatal("Cache wrapping Redis must implement LiveStartClaimer")
	}
	// Local store does not implement LiveStartClaimer.
	local, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := local.(LiveStartClaimer); ok {
		t.Fatal("Local store must not implement LiveStartClaimer")
	}

	const fp = "SHA256:app-live-claim"
	const startTok = "aabbccdd01"
	const claimKey = "tunn:push:live-start:" + fp

	// Validation rejects empty fp, empty startToken, or non-positive ttl.
	for _, tc := range []struct {
		fp, tok string
		ttl     time.Duration
	}{
		{"", startTok, time.Minute},
		{fp, "", time.Minute},
		{fp, startTok, 0},
		{fp, startTok, -time.Second},
	} {
		if ok, err := claimer.ClaimLiveStart(tc.fp, tc.tok, tc.ttl); err == nil || ok {
			t.Fatalf("ClaimLiveStart(%q, %q, %v) = (%v, %v), want error", tc.fp, tc.tok, tc.ttl, ok, err)
		}
	}

	// First claim succeeds and writes tunn:push:live-start:<fp> with TTL.
	ok, err = claimer.ClaimLiveStart(fp, startTok, 2*time.Minute)
	if err != nil || !ok {
		t.Fatalf("first ClaimLiveStart = (%v, %v), want (true, nil)", ok, err)
	}
	if val, err := mr.Get(claimKey); err != nil || val != startTok {
		t.Fatalf("mr.Get(%q) = (%q, %v), want %q", claimKey, val, err, startTok)
	}
	if ttl := mr.TTL(claimKey); ttl <= 0 || ttl > 2*time.Minute {
		t.Fatalf("TTL(%q) = %v, want (0, 2m]", claimKey, ttl)
	}

	// Second claim while active fails cleanly with (false, nil).
	ok, err = claimer.ClaimLiveStart(fp, startTok, 2*time.Minute)
	if err != nil || ok {
		t.Fatalf("second ClaimLiveStart = (%v, %v), want (false, nil)", ok, err)
	}

	// ReleaseLiveStart removes the key and allows immediate re-claim.
	if err := claimer.ReleaseLiveStart(""); err != nil {
		t.Fatalf("ReleaseLiveStart empty: %v", err)
	}
	if err := claimer.ReleaseLiveStart(fp); err != nil {
		t.Fatalf("ReleaseLiveStart: %v", err)
	}
	if mr.Exists(claimKey) {
		t.Fatalf("key %q still exists after ReleaseLiveStart", claimKey)
	}
	ok, err = claimer.ClaimLiveStart(fp, startTok, 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("ClaimLiveStart after release = (%v, %v), want (true, nil)", ok, err)
	}

	// Expiry allows a fresh claim.
	mr.FastForward(31 * time.Second)
	ok, err = claimer.ClaimLiveStart(fp, startTok, 2*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimLiveStart after TTL expiry = (%v, %v), want (true, nil)", ok, err)
	}

	// DeletePushEndpoint cleans up BOTH tunn:push:<fp> and tunn:push:live-start:<fp>.
	if err := reg.PutPushEndpoint(PushEndpoint{
		FP:             fp,
		RoomID:         "room-1",
		Platform:       "ios",
		Env:            "prod",
		Token:          "devtok",
		LiveEnabled:    true,
		LiveStartToken: startTok,
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if !mr.Exists("tunn:push:"+fp) || !mr.Exists(claimKey) {
		t.Fatal("expected both push endpoint and live-start claim keys before DeletePushEndpoint")
	}
	if err := reg.DeletePushEndpoint(fp); err != nil {
		t.Fatalf("DeletePushEndpoint: %v", err)
	}
	if mr.Exists("tunn:push:"+fp) || mr.Exists(claimKey) {
		t.Fatalf("DeletePushEndpoint left keys behind: push=%v claim=%v",
			mr.Exists("tunn:push:"+fp), mr.Exists(claimKey))
	}
}
