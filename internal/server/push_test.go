package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

type recordedLiveEvent struct {
	ep      push.Endpoint
	summary push.LiveSummary
}

type fakeLivePushProvider struct {
	liveCh  chan recordedLiveEvent
	fenceCh chan struct{}
}

func (f *fakeLivePushProvider) Push(_ context.Context, ep push.Endpoint, _ *proto.PushEnvelope) error {
	if strings.HasPrefix(ep.Token, "fence-") {
		f.fenceCh <- struct{}{}
	}
	return nil
}

func (f *fakeLivePushProvider) Dismiss(context.Context, push.Endpoint, *proto.PushDismiss) error {
	return nil
}

func (f *fakeLivePushProvider) PushLive(_ context.Context, ep push.Endpoint, summary push.LiveSummary) error {
	f.liveCh <- recordedLiveEvent{ep: ep, summary: summary}
	return nil
}

type observingLiveObserver struct {
	*push.LiveCoordinator
	schedules atomic.Int64
}

func (o *observingLiveObserver) Schedule(roomID string) {
	o.LiveCoordinator.Schedule(roomID)
	o.schedules.Add(1)
}

type pushSSHHarness struct {
	t           *testing.T
	mr          *miniredis.Miniredis
	s           *Server
	addr        string
	room        store.Room
	adminSigner gossh.Signer
	prov        *fakeLivePushProvider
	liveObs     *observingLiveObserver
	fenceSeq    atomic.Int64
}

func newPushSSHHarness(t *testing.T, withLive bool) *pushSSHHarness {
	t.Helper()
	mr := miniredis.RunT(t)
	s := newSSHTestServer(t, Config{RedisURL: "redis://" + mr.Addr()})

	var prov *fakeLivePushProvider
	var liveObs *observingLiveObserver
	if withLive {
		prov = &fakeLivePushProvider{
			liveCh:  make(chan recordedLiveEvent, 8),
			fenceCh: make(chan struct{}, 1),
		}
		reg := s.Mesh.Store.(store.PushRegistry)
		sender := push.NewSender(prov, reg, push.SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
		s.Mesh.Push = sender
		s.LivePush = push.NewLiveCoordinator(s.Mesh.Store, sender, s.Mesh.RoomPresenceCounters, push.LiveOptions{
			Debounce: 20 * time.Millisecond,
		})
		liveObs = &observingLiveObserver{LiveCoordinator: s.LivePush}
		s.Mesh.SetLiveObserver(liveObs)
	}

	ln := listenSSHTest(t, s, false)

	adminSigner, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	return &pushSSHHarness{
		t:           t,
		mr:          mr,
		s:           s,
		addr:        ln.Addr().String(),
		room:        room,
		adminSigner: adminSigner,
		prov:        prov,
		liveObs:     liveObs,
	}
}

// sendAndSyncCounts sends a node's PresenceCounters snapshot, waits until Mesh has
// stored it and scheduled the live observer, then synchronously flushes the
// LiveCoordinator so no debounce timer remains pending.
func (h *pushSSHHarness) sendAndSyncCounts(sendCounts func(string, *proto.PresenceCounters), fp string, counts *proto.PresenceCounters) {
	h.t.Helper()
	schedBefore := h.liveObs.schedules.Load()
	sendCounts(fp, counts)
	want := map[string]int{}
	if counts != nil {
		for k, v := range *counts {
			want[k] = int(v)
		}
	}
	matches := func(got map[string]int) bool {
		for k, v := range want {
			if got[k] != v {
				return false
			}
		}
		for k, v := range got {
			if want[k] != v {
				return false
			}
		}
		return true
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		got, reported := h.s.Mesh.RoomPresenceCounters(h.room.ID)
		if reported && matches(got) && h.liveObs.schedules.Load() > schedBefore {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			h.t.Fatalf("timed out waiting for room counts %+v (last=%+v reported=%v schedules=%d>%d)", want, got, reported, h.liveObs.schedules.Load(), schedBefore)
		}
	}
	h.s.LivePush.Sync(h.room.ID)
}

// assertNoLivePush fences the single-worker FIFO push sender so any live push
// enqueued prior to this call has been delivered to h.prov.liveCh, then fails
// if h.prov.liveCh is non-empty.
func (h *pushSSHHarness) assertNoLivePush(msg string) {
	h.t.Helper()
	tok := fmt.Sprintf("fence-%d", h.fenceSeq.Add(1))
	if !h.s.Mesh.Push.Enqueue(push.Endpoint{Token: tok}, nil) {
		h.t.Fatalf("failed to enqueue push sender fence %q", tok)
	}
	select {
	case <-h.prov.fenceCh:
	case <-time.After(2 * time.Second):
		h.t.Fatalf("timed out waiting for push sender fence %q", tok)
	}
	select {
	case extra := <-h.prov.liveCh:
		h.t.Fatalf("%s: %+v", msg, extra)
	default:
	}
}

func (h *pushSSHHarness) adminClient() *gossh.Client {
	h.t.Helper()
	return dialSSH(h.t, h.addr, h.adminSigner)
}

func (h *pushSSHHarness) addApp(name string) (gossh.Signer, store.Device, *gossh.Client) {
	h.t.Helper()
	signer, key := mintSigner(h.t)
	dev, err := h.s.Mesh.EnrollDevice(h.room.ID, key, name)
	if err != nil {
		h.t.Fatal(err)
	}
	return signer, dev, dialSSH(h.t, h.addr, signer)
}

func (h *pushSSHHarness) connectNode(name string) func(fp string, counts *proto.PresenceCounters) {
	h.t.Helper()
	nodeKey := testKey(h.t)
	if _, err := h.s.Mesh.AddNode(h.room.ID, nodeKey, name); err != nil {
		h.t.Fatal(err)
	}
	_, ctrl := connectNodeTunnel(h.t, h.s, nodeKey, proto.Msg{
		Version:  proto.Version,
		HostKey:  "ssh-ed25519 AAAA",
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	var seq uint64
	return func(fp string, counts *proto.PresenceCounters) {
		h.t.Helper()
		seq++
		if err := ctrl.Send(proto.Msg{
			Type:     proto.TypePresence,
			Key:      "agents",
			Seq:      seq,
			Blob:     &proto.PresenceBlob{CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}},
			Counters: counts,
		}); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *pushSSHHarness) readEP(fp string) store.PushEndpoint {
	h.t.Helper()
	raw, err := h.mr.Get("tunn:push:" + fp)
	if err != nil {
		h.t.Fatalf("mr.Get(tunn:push:%s): %v", fp, err)
	}
	var ep store.PushEndpoint
	if err := json.Unmarshal([]byte(raw), &ep); err != nil {
		h.t.Fatalf("unmarshal %q: %v", raw, err)
	}
	return ep
}

func TestPushRegisterAndUnregister(t *testing.T) {
	t.Parallel()
	h := newPushSSHHarness(t, false)
	appSigner, mem, appClient := h.addApp("app-ios")
	adminClient := h.adminClient()

	wantFP := mem.Fingerprint()
	if wantFP != gossh.FingerprintSHA256(appSigner.PublicKey()) {
		t.Fatalf("member fingerprint %q != signer fingerprint %q", wantFP, gossh.FingerprintSHA256(appSigner.PublicKey()))
	}

	// Valid registration with 64-char mixed-case hex token.
	upperToken := "0123456789ABCDEF0123456789abcdef0123456789ABCDEF0123456789abcdef"
	lowerToken := strings.ToLower(upperToken)
	out, stderr, code := runSSH(t, appClient, "push register --platform ios --env prod --token "+upperToken)
	if code != 0 || out != "" || stderr != "" {
		t.Fatalf("push register = code %d, stdout %q, stderr %q; want 0", code, out, stderr)
	}

	rawKey := "tunn:push:" + wantFP
	ep := h.readEP(wantFP)
	if ep.FP != wantFP || ep.RoomID != h.room.ID || ep.Platform != "ios" || ep.Env != "prod" || ep.Token != lowerToken || ep.UpdatedAt.IsZero() {
		t.Fatalf("stored PushEndpoint = %+v; want fp=%q room=%q ios/prod token=%q", ep, wantFP, h.room.ID, lowerToken)
	}
	if ttl := h.mr.TTL(rawKey); ttl != 0 {
		t.Fatalf("TTL(%q) = %v; want 0", rawKey, ttl)
	}

	// Plain device (room creator) may also register a push endpoint.
	out, stderr, code = runSSH(t, adminClient, "push register --platform ios --env prod --token "+lowerToken)
	if code != 0 || out != "" || stderr != "" {
		t.Fatalf("admin device push register = code %d, stdout %q, stderr %q; want 0", code, out, stderr)
	}

	// Node-only key is refused with exit 1.
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := h.s.Mesh.AddNode(h.room.ID, nodeKey, "node-only"); err != nil {
		t.Fatal(err)
	}
	nodeClient := dialSSH(t, h.addr, nodeSigner)
	_, stderr, code = runSSH(t, nodeClient, "push register --platform ios --env prod --token "+lowerToken)
	if code != 1 || stderr == "" {
		t.Fatalf("node-only push register = code %d, stderr %q; want exit 1", code, stderr)
	}

	// Validation errors exit 2 with a single-line usage on stderr.
	for _, cmd := range []string{
		"push",
		"push nope",
		"push register --platform windows --env prod --token deadbeef",
		"push register --platform ios --env staging --token deadbeef",
		"push register --platform ios --env prod --token not-hex!",
		"push register --platform ios --env prod --token " + strings.Repeat("a", 65),
		"push register --platform ios --env prod --token ''",
		"push register --unknown foo",
		"push unregister extra",
	} {
		_, stderr, code := runSSH(t, appClient, cmd)
		if code != 2 {
			t.Errorf("%q = code %d (stderr %q); want exit 2", cmd, code, stderr)
		}
		if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "usage:") {
			t.Errorf("%q stderr = %q; want single-line usage", cmd, stderr)
		}
	}

	// Unregister removes the record and is idempotent (exits 0 twice).
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("first push unregister = code %d, stderr %q; want 0", code, stderr)
	}
	if h.mr.Exists(rawKey) {
		t.Fatalf("key %q still exists after push unregister", rawKey)
	}
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("second push unregister = code %d, stderr %q; want 0", code, stderr)
	}
}

func TestPushRegisterAndUnregisterAndroid(t *testing.T) {
	t.Parallel()
	h := newPushSSHHarness(t, false)
	_, mem, appClient := h.addApp("app-android")
	wantFP := mem.Fingerprint()

	// Realistic FCM registration token with mixed case, colon, hyphen, and underscore.
	fcmToken := "fCm_Token-123:APA91bH-9_0aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789"
	out, stderr, code := runSSH(t, appClient, "push register --platform android --env prod --token "+fcmToken)
	if code != 0 || out != "" || stderr != "" {
		t.Fatalf("android push register = code %d, stdout %q, stderr %q; want 0", code, out, stderr)
	}

	rawKey := "tunn:push:" + wantFP
	ep := h.readEP(wantFP)
	if ep.FP != wantFP || ep.RoomID != h.room.ID || ep.Platform != "android" || ep.Env != "prod" || ep.Token != fcmToken || ep.UpdatedAt.IsZero() {
		t.Fatalf("stored PushEndpoint = %+v; want fp=%q room=%q android/prod token=%q", ep, wantFP, h.room.ID, fcmToken)
	}
	if ttl := h.mr.TTL(rawKey); ttl != 0 {
		t.Fatalf("TTL(%q) = %v; want 0", rawKey, ttl)
	}

	// Maximum length (512 chars) with sandbox env succeeds and preserves exact case.
	maxToken := "Aa1:_-_" + strings.Repeat("Zz", 252) + "9"
	if len(maxToken) != 512 {
		t.Fatalf("maxToken len = %d, want 512", len(maxToken))
	}
	if out, stderr, code := runSSH(t, appClient, "push register --platform android --env sandbox --token "+maxToken); code != 0 || out != "" || stderr != "" {
		t.Fatalf("android 512-char register = code %d, stdout %q, stderr %q; want 0", code, out, stderr)
	}
	ep = h.readEP(wantFP)
	if ep.Platform != "android" || ep.Env != "sandbox" || ep.Token != maxToken {
		t.Fatalf("stored 512-char PushEndpoint = %+v; want android/sandbox token len 512", ep)
	}

	// Smoke-test SSH exit-2 usage errors (detailed token validation is unit-tested in TestNormalizePushToken).
	for _, cmd := range []string{
		"push register --platform android --env prod --token 'abc!def'",
		"push register --platform android --env staging --token " + fcmToken,
	} {
		_, stderr, code := runSSH(t, appClient, cmd)
		if code != 2 {
			t.Errorf("%q = code %d (stderr %q); want exit 2", cmd, code, stderr)
		}
		if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "usage:") {
			t.Errorf("%q stderr = %q; want single-line usage", cmd, stderr)
		}
	}

	// Unregister removes the Android record and is idempotent.
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("first android push unregister = code %d, stderr %q; want 0", code, stderr)
	}
	if h.mr.Exists(rawKey) {
		t.Fatalf("key %q still exists after android push unregister", rawKey)
	}
	if _, stderr, code := runSSH(t, appClient, "push unregister"); code != 0 || stderr != "" {
		t.Fatalf("second android push unregister = code %d, stderr %q; want 0", code, stderr)
	}
}

func TestNormalizePushToken(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		platform string
		raw      string
		want     string
		wantOK   bool
	}{
		{"ios hex lowercased", "ios", "  DeAdBeEf09  ", "deadbeef09", true},
		{"ios max 64", "ios", strings.Repeat("AB", 32), strings.Repeat("ab", 32), true},
		{"ios 65 rejected", "ios", strings.Repeat("a", 65), "", false},
		{"ios non-hex rejected", "ios", "dead:beef", "", false},
		{"android preserves case and symbols", "android", " \tAbC:123_xYz-9\n ", "AbC:123_xYz-9", true},
		{"android max 512", "android", strings.Repeat("Ab", 256), strings.Repeat("Ab", 256), true},
		{"android 513 rejected", "android", strings.Repeat("A", 513), "", false},
		{"android empty rejected", "android", "   ", "", false},
		{"android embedded space rejected", "android", "abc def", "", false},
		{"android embedded tab rejected", "android", "abc\tdef", "", false},
		{"android embedded newline rejected", "android", "abc\ndef", "", false},
		{"android control char rejected", "android", "abc\x00def", "", false},
		{"android bad punctuation rejected", "android", "abc.def", "", false},
		{"android non-ascii rejected", "android", "abcédef", "", false},
		{"unknown platform rejected", "web", "deadbeef", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := normalizePushToken(tc.platform, tc.raw)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("normalizePushToken(%q, %q) = (%q, %v), want (%q, %v)", tc.platform, tc.raw, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestPushLocalStoreUnavailable(t *testing.T) {
	t.Parallel()
	d := newDeviceServer(t)
	c := d.client(t)

	_, stderr, code := d.run(t, c, "push register --platform ios --env sandbox --token deadbeef")
	if code != 1 || stderr == "" {
		t.Fatalf("local push register = code %d, stderr %q; want exit 1", code, stderr)
	}
	_, stderr, code = d.run(t, c, "push unregister")
	if code != 1 || stderr == "" {
		t.Fatalf("local push unregister = code %d, stderr %q; want exit 1", code, stderr)
	}
	_, stderr, code = d.run(t, c, "push live --enabled true --platform ios --env sandbox")
	if code != 1 || stderr == "" {
		t.Fatalf("local push live = code %d, stderr %q; want exit 1", code, stderr)
	}
}

func TestPushLiveIOSAndroidAndRegisterPreservation(t *testing.T) {
	t.Parallel()
	h := newPushSSHHarness(t, false)
	_, iosMem, iosClient := h.addApp("app-ios")
	_, androidMem, androidClient := h.addApp("app-android")

	// Node-only key is refused with exit 1.
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := h.s.Mesh.AddNode(h.room.ID, nodeKey, "node-only-live"); err != nil {
		t.Fatal(err)
	}
	nodeClient := dialSSH(t, h.addr, nodeSigner)
	if _, stderr, code := runSSH(t, nodeClient, "push live --enabled true --platform ios --env prod"); code != 1 || stderr == "" {
		t.Fatalf("node-only push live = code %d, stderr %q; want exit 1", code, stderr)
	}

	// Disabling when no endpoint exists is idempotent (exit 0, creates nothing).
	if out, stderr, code := runSSH(t, iosClient, "push live --enabled false"); code != 0 || out != "" || stderr != "" {
		t.Fatalf("push live --enabled false (missing) = code %d, out %q, err %q; want 0", code, out, stderr)
	}
	if h.mr.Exists("tunn:push:" + iosMem.Fingerprint()) {
		t.Fatal("push live --enabled false created an endpoint when none existed")
	}

	// Enabling without an existing endpoint requires --platform and --env.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true"); code != 2 || !strings.Contains(stderr, "usage:") {
		t.Fatalf("push live missing platform/env = code %d, stderr %q; want exit 2", code, stderr)
	}

	// Enable iOS live with platform/env and mixed-case start-token (no prior register).
	if out, stderr, code := runSSH(t, iosClient, "push live --enabled=true --platform ios --env sandbox --start-token DeAdBeEf01"); code != 0 || out != "" || stderr != "" {
		t.Fatalf("ios push live enable = code %d, out %q, err %q; want 0", code, out, stderr)
	}
	ep := h.readEP(iosMem.Fingerprint())
	if !ep.LiveEnabled || ep.Platform != "ios" || ep.Env != "sandbox" || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "" {
		t.Fatalf("stored iOS live EP = %+v", ep)
	}
	if !h.s.Mesh.HasLiveSubscriber(h.room.ID) {
		t.Fatal("HasLiveSubscriber = false after enable, want true")
	}

	claimer := h.s.Mesh.Store.(store.LiveStartClaimer)
	claimKey := "tunn:push:live-start:" + iosMem.Fingerprint()
	seedClaim := func() {
		t.Helper()
		if ok, err := claimer.ClaimLiveStart(iosMem.Fingerprint(), "deadbeef01", time.Minute); err != nil || !ok {
			t.Fatalf("seed ClaimLiveStart = (%v, %v)", ok, err)
		}
	}

	// Re-sending the same start-token without update/clear keeps an active claim.
	seedClaim()
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true --start-token deadbeef01"); code != 0 || stderr != "" {
		t.Fatalf("ios same start-token = code %d, stderr %q; want 0", code, stderr)
	}
	if !h.mr.Exists(claimKey) {
		t.Fatal("same start-token unexpectedly released live-start claim")
	}

	// Upload update-token without repeating platform/env or start-token -> preserves start-token and keeps live-start claim.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true --update-token CAFEBABE02"); code != 0 || stderr != "" {
		t.Fatalf("ios push live update-token = code %d, stderr %q; want 0", code, stderr)
	}
	if !h.mr.Exists(claimKey) {
		t.Fatal("update-token upload unexpectedly released live-start claim")
	}
	ep = h.readEP(iosMem.Fingerprint())
	if !ep.LiveEnabled || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "cafebabe02" || ep.Platform != "ios" || ep.Env != "sandbox" {
		t.Fatalf("after update-token EP = %+v", ep)
	}

	// Routine `push register` for the same (roomID, platform) preserves LiveEnabled & live tokens.
	if _, stderr, code := runSSH(t, iosClient, "push register --platform ios --env prod --token 0123456789abcdef"); code != 0 || stderr != "" {
		t.Fatalf("ios push register refresh = code %d, stderr %q; want 0", code, stderr)
	}
	ep = h.readEP(iosMem.Fingerprint())
	if ep.Token != "0123456789abcdef" || ep.Env != "prod" || !ep.LiveEnabled || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "cafebabe02" {
		t.Fatalf("push register wiped live fields: %+v", ep)
	}

	// Clear update-token while preserving start-token and LiveEnabled, and releases live-start claim.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true --clear-update-token"); code != 0 || stderr != "" {
		t.Fatalf("ios clear-update-token = code %d, stderr %q; want 0", code, stderr)
	}
	if h.mr.Exists(claimKey) {
		t.Fatal("clear-update-token did not release live-start claim")
	}
	ep = h.readEP(iosMem.Fingerprint())
	if !ep.LiveEnabled || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "" {
		t.Fatalf("after clear-update-token EP = %+v", ep)
	}

	// Rotating start-token releases any prior live-start claim.
	seedClaim()
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled true --start-token feedface09"); code != 0 || stderr != "" {
		t.Fatalf("ios rotated start-token = code %d, stderr %q; want 0", code, stderr)
	}
	if h.mr.Exists(claimKey) {
		t.Fatal("rotated start-token did not release live-start claim")
	}

	// Disable iOS live clears LiveEnabled, LiveStartToken, LiveUpdateToken, and live-start claim, while keeping device Token.
	seedClaim()
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled false"); code != 0 || stderr != "" {
		t.Fatalf("ios disable live = code %d, stderr %q; want 0", code, stderr)
	}
	if h.mr.Exists(claimKey) {
		t.Fatal("push live --enabled false did not release live-start claim")
	}
	ep = h.readEP(iosMem.Fingerprint())
	if ep.LiveEnabled || ep.LiveStartToken != "" || ep.LiveUpdateToken != "" || ep.Token != "0123456789abcdef" {
		t.Fatalf("after disable EP = %+v", ep)
	}
	if h.s.Mesh.HasLiveSubscriber(h.room.ID) {
		t.Fatal("HasLiveSubscriber = true after disable, want false")
	}

	// Android register + enable live (reusing existing platform/env).
	if _, stderr, code := runSSH(t, androidClient, "push register --platform android --env prod --token fcm_tok:123"); code != 0 || stderr != "" {
		t.Fatalf("android register = code %d, stderr %q; want 0", code, stderr)
	}
	if _, stderr, code := runSSH(t, androidClient, "push live --enabled true"); code != 0 || stderr != "" {
		t.Fatalf("android enable live = code %d, stderr %q; want 0", code, stderr)
	}
	aep := h.readEP(androidMem.Fingerprint())
	if !aep.LiveEnabled || aep.Platform != "android" || aep.Token != "fcm_tok:123" {
		t.Fatalf("android live EP = %+v", aep)
	}

	// Validation errors exit 2 with single-line usage.
	for _, tc := range []struct {
		client *gossh.Client
		cmd    string
	}{
		{iosClient, "push live"},
		{iosClient, "push live --enabled maybe"},
		{iosClient, "push live --enabled true --start-token not-hex!"},
		{iosClient, "push live --enabled true --start-token " + strings.Repeat("a", 513)},
		{iosClient, "push live --enabled true --update-token zz"},
		{iosClient, "push live --enabled true --update-token abcd --clear-update-token"},
		{iosClient, "push live --enabled false --start-token abcd"},
		{iosClient, "push live --enabled false --armed true"},
		{iosClient, "push live --enabled true --armed maybe"},
		{iosClient, "push live --enabled true extra"},
		{androidClient, "push live --enabled true --start-token deadbeef"},
		{androidClient, "push live --enabled true --update-token deadbeef"},
		{androidClient, "push live --enabled true --clear-update-token"},
		{androidClient, "push live --enabled true --armed true"},
	} {
		_, stderr, code := runSSH(t, tc.client, tc.cmd)
		if code != 2 {
			t.Errorf("%q = code %d (stderr %q); want exit 2", tc.cmd, code, stderr)
		}
		if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], "usage:") {
			t.Errorf("%q stderr = %q; want single-line usage", tc.cmd, stderr)
		}
	}
}

func TestPushRegisterTriggersLiveWhenAlreadyEnabled(t *testing.T) {
	t.Parallel()
	h := newPushSSHHarness(t, true)
	_, androidMem, androidClient := h.addApp("pixel")
	sendCounts := h.connectNode("gpu")
	h.sendAndSyncCounts(sendCounts, androidMem.Fingerprint(), &proto.PresenceCounters{"working": 2})

	// Step 1: Android enables live BEFORE registering its FCM token -> no push yet.
	if _, stderr, code := runSSH(t, androidClient, "push live --enabled true --platform android --env prod"); code != 0 || stderr != "" {
		t.Fatalf("android push live before register = code %d, stderr %q", code, stderr)
	}
	h.s.LivePush.Sync(h.room.ID)
	h.assertNoLivePush("unexpected live push before FCM token registered")

	// Step 2: Android registers its FCM token -> preserves LiveEnabled=true AND
	// schedules an immediate live summary sync.
	const fcmTok = "fcm_tok:late_register_123"
	if _, stderr, code := runSSH(t, androidClient, "push register --platform android --env prod --token "+fcmTok); code != 0 || stderr != "" {
		t.Fatalf("android push register = code %d, stderr %q", code, stderr)
	}
	select {
	case got := <-h.prov.liveCh:
		if got.ep.FP != androidMem.Fingerprint() || got.ep.Token != fcmTok ||
			got.summary.Event != push.LiveEventUpdate || got.summary.Working != 2 {
			t.Fatalf("unexpected live push after late register: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live push triggered by push register when LiveEnabled is already true")
	}
}

func TestPushLiveClearUpdateTokenAllowsRestart(t *testing.T) {
	t.Parallel()
	h := newPushSSHHarness(t, true)
	_, iosMem, iosClient := h.addApp("iphone")
	iosFP := iosMem.Fingerprint()
	sendCounts := h.connectNode("gpu")

	// 1. Enable iOS live with start-token (no update-token) while an agent is working.
	sendCounts(iosFP, &proto.PresenceCounters{"working": 1})
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --platform ios --env prod --start-token deadbeef01 --armed=true"); code != 0 || stderr != "" {
		t.Fatalf("ios push live enable = code %d, stderr %q", code, stderr)
	}
	select {
	case got := <-h.prov.liveCh:
		if got.ep.FP != iosFP || got.ep.Token != "deadbeef01" ||
			got.ep.TokenKind != push.TokenKindLiveStart ||
			got.summary.Event != push.LiveEventStart || got.summary.Working != 1 {
			t.Fatalf("unexpected initial live start: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial LiveEventStart")
	}

	claimKey := "tunn:push:live-start:" + iosFP
	if !h.mr.Exists(claimKey) {
		t.Fatalf("expected live-start claim key %q to exist after LiveEventStart", claimKey)
	}

	// 2. Idle -> active cycle without uploading LiveUpdateToken must NOT send a duplicate LiveEventStart.
	h.sendAndSyncCounts(sendCounts, iosFP, &proto.PresenceCounters{"done": 1})
	h.sendAndSyncCounts(sendCounts, iosFP, &proto.PresenceCounters{"working": 1})
	h.assertNoLivePush("unexpected duplicate live push across idle->active cycle")

	// 3. Drop to idle, then run `push live --enabled=true --clear-update-token`.
	// This must release the Redis start claim and clear local subscriber state.
	h.sendAndSyncCounts(sendCounts, iosFP, &proto.PresenceCounters{"done": 1})
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --clear-update-token"); code != 0 || stderr != "" {
		t.Fatalf("ios clear-update-token = code %d, stderr %q", code, stderr)
	}
	if h.mr.Exists(claimKey) {
		t.Fatalf("expected live-start claim key %q to be released by --clear-update-token", claimKey)
	}
	h.s.LivePush.Sync(h.room.ID)
	h.assertNoLivePush("unexpected live push while idle after --clear-update-token")

	// 4. Next active cycle must now send a fresh LiveEventStart.
	sendCounts(iosFP, &proto.PresenceCounters{"working": 1})
	select {
	case got := <-h.prov.liveCh:
		if got.ep.FP != iosFP || got.ep.Token != "deadbeef01" ||
			got.ep.TokenKind != push.TokenKindLiveStart ||
			got.summary.Event != push.LiveEventStart || got.summary.Working != 1 {
			t.Fatalf("unexpected live start after --clear-update-token: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for LiveEventStart after --clear-update-token")
	}
}

func TestPushLiveArmedRoundTripAndRegisterPreservation(t *testing.T) {
	t.Parallel()
	h := newPushSSHHarness(t, false)
	_, iosMem, iosClient := h.addApp("iphone-armed")
	iosFP := iosMem.Fingerprint()

	// 1. Initial enable without --armed defaults to fail-closed (false).
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --platform ios --env prod --start-token deadbeef01"); code != 0 || stderr != "" {
		t.Fatalf("ios push live enable = code %d, stderr %q; want 0", code, stderr)
	}
	ep := h.readEP(iosFP)
	if !ep.LiveEnabled || ep.PushToStartArmed || ep.LiveStartToken != "deadbeef01" {
		t.Fatalf("initial EP = %+v; want LiveEnabled=true PushToStartArmed=false", ep)
	}

	// 2. Explicit --armed=false keeps PushToStartArmed=false.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --armed=false"); code != 0 || stderr != "" {
		t.Fatalf("ios push live --armed=false = code %d, stderr %q; want 0", code, stderr)
	}
	ep = h.readEP(iosFP)
	if !ep.LiveEnabled || ep.PushToStartArmed || ep.LiveStartToken != "deadbeef01" {
		t.Fatalf("after --armed=false EP = %+v; want PushToStartArmed=false", ep)
	}

	// 3. Explicit --armed=true sets PushToStartArmed=true without disturbing start token or claim.
	claimer := h.s.Mesh.Store.(store.LiveStartClaimer)
	claimKey := "tunn:push:live-start:" + iosFP
	if ok, err := claimer.ClaimLiveStart(iosFP, "deadbeef01", time.Minute); err != nil || !ok {
		t.Fatalf("seed ClaimLiveStart = (%v, %v)", ok, err)
	}
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --armed=true"); code != 0 || stderr != "" {
		t.Fatalf("ios push live --armed=true = code %d, stderr %q; want 0", code, stderr)
	}
	ep = h.readEP(iosFP)
	if !ep.LiveEnabled || !ep.PushToStartArmed || ep.LiveStartToken != "deadbeef01" {
		t.Fatalf("after --armed=true EP = %+v; want PushToStartArmed=true", ep)
	}
	if !h.mr.Exists(claimKey) {
		t.Fatal("pure --armed=true flip unexpectedly released live-start claim")
	}

	// 4. Omitting --armed on a subsequent push live call preserves PushToStartArmed=true.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --update-token cafebabe02"); code != 0 || stderr != "" {
		t.Fatalf("ios push live --update-token = code %d, stderr %q; want 0", code, stderr)
	}
	ep = h.readEP(iosFP)
	if !ep.PushToStartArmed || ep.LiveUpdateToken != "cafebabe02" {
		t.Fatalf("omitting --armed wiped PushToStartArmed: %+v", ep)
	}

	// 5. Routine push register token refresh preserves PushToStartArmed=true.
	if _, stderr, code := runSSH(t, iosClient, "push register --platform ios --env prod --token 0123456789abcdef"); code != 0 || stderr != "" {
		t.Fatalf("ios push register refresh = code %d, stderr %q; want 0", code, stderr)
	}
	ep = h.readEP(iosFP)
	if ep.Token != "0123456789abcdef" || !ep.LiveEnabled || !ep.PushToStartArmed || ep.LiveStartToken != "deadbeef01" || ep.LiveUpdateToken != "cafebabe02" {
		t.Fatalf("push register wiped PushToStartArmed or live fields: %+v", ep)
	}

	// 6. Disabling live resets PushToStartArmed to false.
	if _, stderr, code := runSSH(t, iosClient, "push live --enabled=false"); code != 0 || stderr != "" {
		t.Fatalf("ios push live --enabled=false = code %d, stderr %q; want 0", code, stderr)
	}
	ep = h.readEP(iosFP)
	if ep.LiveEnabled || ep.PushToStartArmed || ep.LiveStartToken != "" || ep.LiveUpdateToken != "" {
		t.Fatalf("after disable EP = %+v; want LiveEnabled=false PushToStartArmed=false", ep)
	}
}

func TestPushSingleLivePubSubEvent(t *testing.T) {
	t.Parallel()
	h := newPushSSHHarness(t, true)
	_, iosMem, iosClient := h.addApp("iphone-pubsub")
	iosFP := iosMem.Fingerprint()

	c, err := store.ConnectRedis("redis://" + h.mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sub := c.Subscribe(ctx, store.RedisEvents)
	t.Cleanup(func() { _ = sub.Close() })
	if _, err := sub.Receive(ctx); err != nil {
		t.Fatal(err)
	}
	msgCh := sub.Channel()

	type liveEvt struct {
		Type string `json:"type"`
		Room string `json:"room"`
		Key  string `json:"key"`
	}
	collectLiveEvents := func(step string, run func(), wantKey string) {
		t.Helper()
		run()
		// Publish a sentinel event on the same channel so we can drain without
		// relying on a blind sleep to detect duplicate publishes.
		sentinel := "sentinel-" + step
		if err := c.Publish(ctx, store.RedisEvents, fmt.Sprintf(`{"type":%q}`, sentinel)).Err(); err != nil {
			t.Fatal(err)
		}
		var got []liveEvt
		deadline := time.After(2 * time.Second)
		for {
			select {
			case m := <-msgCh:
				var e liveEvt
				if err := json.Unmarshal([]byte(m.Payload), &e); err != nil {
					continue
				}
				if e.Type == sentinel {
					if len(got) != 1 || got[0].Room != h.room.ID || got[0].Key != wantKey {
						t.Fatalf("%s: live events = %+v, want 1 event with room=%q key=%q", step, got, h.room.ID, wantKey)
					}
					return
				}
				if e.Type == "live" {
					got = append(got, e)
				}
			case <-deadline:
				t.Fatalf("%s: timed out waiting for sentinel (got %+v)", step, got)
			}
		}
	}

	collectLiveEvents("enable", func() {
		if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --platform ios --env prod --start-token deadbeef01 --update-token cafebabe02 --armed=true"); code != 0 || stderr != "" {
			t.Fatalf("enable = (%d, %q)", code, stderr)
		}
	}, "")

	collectLiveEvents("clear-update-token", func() {
		if _, stderr, code := runSSH(t, iosClient, "push live --enabled=true --clear-update-token"); code != 0 || stderr != "" {
			t.Fatalf("clear-update-token = (%d, %q)", code, stderr)
		}
	}, iosFP)

	collectLiveEvents("disable", func() {
		if _, stderr, code := runSSH(t, iosClient, "push live --enabled=false"); code != 0 || stderr != "" {
			t.Fatalf("disable = (%d, %q)", code, stderr)
		}
	}, iosFP)

	collectLiveEvents("unregister", func() {
		if _, stderr, code := runSSH(t, iosClient, "push unregister"); code != 0 || stderr != "" {
			t.Fatalf("unregister = (%d, %q)", code, stderr)
		}
	}, iosFP)
}

type lookupCountingPushStore struct {
	store.Store
	store.PushRegistry
	lookups atomic.Int64
}

func (s *lookupCountingPushStore) Lookup(key string) (store.LookupResult, bool, error) {
	s.lookups.Add(1)
	return s.Store.Lookup(key)
}

func TestPushAndWatchInfoNoRedundantLookup(t *testing.T) {
	t.Parallel()
	h := newPushSSHHarness(t, false)
	_, _, iosClient := h.addApp("iphone-lookup")

	counting := &lookupCountingPushStore{
		Store:        h.s.Mesh.Store,
		PushRegistry: h.s.Mesh.Store.(store.PushRegistry),
	}
	h.s.Mesh.Store = counting

	// 1. `push register` through handleSession must use the door Lookup without a
	// second Store.Lookup inside cmdPush.
	counting.lookups.Store(0)
	if _, stderr, code := runSSH(t, iosClient, "push register --platform ios --env prod --token 0123456789abcdef"); code != 0 || stderr != "" {
		t.Fatalf("push register = (%d, %q)", code, stderr)
	}
	if got := counting.lookups.Load(); got != 1 {
		t.Fatalf("push register Store.Lookup calls = %d, want 1", got)
	}

	// 2. `info --watch` through handleSession must do 1 door Lookup + 1
	// post-subscribe TOCTOU Lookup before printing the initial snapshot (no
	// redundant pre-subscribe Lookup).
	counting.lookups.Store(0)
	sess, err := iosClient.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("info --watch"); err != nil {
		t.Fatal(err)
	}
	lineCh := make(chan string, 1)
	go func() {
		buf := make([]byte, 0, 4096)
		b := make([]byte, 1)
		for {
			n, rerr := stdout.Read(b)
			if n > 0 {
				if b[0] == '\n' {
					lineCh <- string(buf)
					return
				}
				buf = append(buf, b[0])
			}
			if rerr != nil {
				return
			}
		}
	}()
	select {
	case line := <-lineCh:
		var out infoOutput
		if err := json.Unmarshal([]byte(line), &out); err != nil || out.Room != h.room.ID {
			t.Fatalf("initial watch line = %q (err=%v)", line, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial info --watch line")
	}
	if got := counting.lookups.Load(); got != 2 {
		t.Fatalf("info --watch initial Store.Lookup calls = %d, want 2 (door + post-subscribe)", got)
	}
	_ = sess.Close()
}
