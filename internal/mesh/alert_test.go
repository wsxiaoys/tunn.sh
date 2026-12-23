package mesh

import (
	"context"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

type recordedPush struct {
	ep  push.Endpoint
	env *proto.AlertEnvelope
}

type recordedDismiss struct {
	ep      push.Endpoint
	dismiss *proto.AlertDismiss
}

type fakePushProvider struct {
	ch        chan recordedPush
	dismissCh chan recordedDismiss
	fenceCh   chan struct{}
}

func newFakePushProvider() *fakePushProvider {
	return &fakePushProvider{
		ch:        make(chan recordedPush, 16),
		dismissCh: make(chan recordedDismiss, 16),
		fenceCh:   make(chan struct{}, 1),
	}
}

func (f *fakePushProvider) Push(_ context.Context, ep push.Endpoint, env *proto.AlertEnvelope) error {
	if strings.HasPrefix(ep.Token, "fence-") {
		f.fenceCh <- struct{}{}
		return nil
	}
	f.ch <- recordedPush{ep: ep, env: env}
	return nil
}

// fenceAlertPush drains the node control loop and the single-worker FIFO
// push.Sender so every alert or dismiss enqueued prior to this call has
// already been delivered to the fake push providers.
func fenceAlertPush(t *testing.T, m *Mesh, fn *fakeNode, prov *fakePushProvider) {
	t.Helper()
	w := m.Watch()
	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypeAgents,
		Seq:  1,
		Blob: testBlob("fence-ct", "fence-sig"),
	}); err != nil {
		t.Fatalf("send control loop fence: %v", err)
	}
	select {
	case <-w:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for control loop fence")
	}
	if !m.Push.Enqueue(push.Endpoint{Platform: "ios", Token: "fence-1"}, nil) {
		t.Fatal("failed to enqueue push sender fence")
	}
	select {
	case <-prov.fenceCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for push sender fence")
	}
}

func (f *fakePushProvider) Dismiss(_ context.Context, ep push.Endpoint, d *proto.AlertDismiss) error {
	f.dismissCh <- recordedDismiss{ep: ep, dismiss: d}
	return nil
}

func (f *fakePushProvider) PushLive(context.Context, push.Endpoint, push.LiveSummary) error {
	return nil
}

func TestAlertFanOut(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	reg := m.Store.(store.PushRegistry)

	iosProv := newFakePushProvider()
	androidProv := newFakePushProvider()
	router := push.NewRouter(map[string]push.Provider{
		"ios":     iosProv,
		"android": androidProv,
	})
	m.Push = push.NewSender(router, reg, push.SenderOptions{Workers: 1, QueueSize: 16})
	t.Cleanup(m.Push.Close)

	// Add a node and devices (2 iOS, 1 Android, 1 unaddressed, 1 live-only with empty token, 1 explicit AddDevice).
	nodeKey := newKey(t)
	if _, err := m.AddNode(f.room, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	app1, err := m.Store.EnrollDevice(f.room, newKey(t), "iphone-1")
	if err != nil {
		t.Fatal(err)
	}
	app2, err := m.Store.EnrollDevice(f.room, newKey(t), "iphone-2")
	if err != nil {
		t.Fatal(err)
	}
	androidApp, err := m.Store.EnrollDevice(f.room, newKey(t), "pixel-9")
	if err != nil {
		t.Fatal(err)
	}
	liveOnlyApp, err := m.Store.EnrollDevice(f.room, newKey(t), "iphone-live-only")
	if err != nil {
		t.Fatal(err)
	}
	appUnauth, err := m.Store.EnrollDevice(f.room, newKey(t), "iphone-unauth")
	if err != nil {
		t.Fatal(err)
	}
	plainDev, err := m.AddDevice(f.room, newKey(t), "laptop")
	if err != nil {
		t.Fatal(err)
	}

	const fcmTok = "fCm_Token-99:APA91bMixedCase"
	for _, ep := range []store.PushEndpoint{
		{FP: app1.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "aaaa1111"},
		{FP: app2.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "sandbox", Token: "bbbb2222"},
		{FP: androidApp.Fingerprint(), RoomID: f.room, Platform: "android", Env: "prod", Token: fcmTok},
		{FP: liveOnlyApp.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "", LiveEnabled: true, LiveStartToken: "aabbccdd"},
		{FP: appUnauth.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "cccc3333"},
		{FP: plainDev.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "dddd4444"},
	} {
		ep.UpdatedAt = time.Now().UTC()
		if err := reg.PutPushEndpoint(ep); err != nil {
			t.Fatal(err)
		}
	}

	const nodeHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey"
	fn := connectHello(t, m, nodeKey, proto.Msg{
		Type:     proto.TypeHello,
		HostKey:  nodeHostKey,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	waitFor(t, "gpu online", func() bool { return len(m.Online(f.room)) == 1 })

	// Oversized envelope must be dropped without fanning out.
	oversized := &proto.AlertEnvelope{
		ID:   "oversized-id",
		CT:   strings.Repeat("A", proto.MaxAlertEnvelopeBytes+1),
		Sig:  "sig",
		Keys: map[string]string{app1.Fingerprint(): "dek-1"},
	}
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAlert, Alert: oversized}); err != nil {
		t.Fatal(err)
	}

	// Valid alert addressed to app1, app2, androidApp, liveOnlyApp (empty token), and plainDev (not appUnauth).
	env := &proto.AlertEnvelope{
		ID:  "alert-42",
		CT:  "Y2lwaGVydGV4dA==",
		Sig: "c2ln",
		Keys: map[string]string{
			app1.Fingerprint():        "dek-app1",
			app2.Fingerprint():        "dek-app2",
			androidApp.Fingerprint():  "dek-android",
			liveOnlyApp.Fingerprint(): "dek-live-only",
			plainDev.Fingerprint():    "dek-plain",
		},
	}
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAlert, Alert: env}); err != nil {
		t.Fatal(err)
	}

	iosGot := map[string]recordedPush{}
	for range 3 {
		select {
		case rec := <-iosProv.ch:
			iosGot[rec.ep.FP] = rec
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for 3 iOS fan-out pushes; got %d", len(iosGot))
		}
	}
	var andRec recordedPush
	select {
	case andRec = <-androidProv.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Android fan-out push")
	}

	// Ensure no extra pushes arrive (oversized, appUnauth, liveOnlyApp must be skipped).
	fenceAlertPush(t, m, fn, iosProv)
	select {
	case extra := <-iosProv.ch:
		t.Fatalf("unexpected extra iOS push: %+v", extra)
	case extra := <-androidProv.ch:
		t.Fatalf("unexpected extra Android push: %+v", extra)
	default:
	}

	// Verify plainDev delivery (plain AddDevice receives push fan-out when registered).
	rPlain, ok := iosGot[plainDev.Fingerprint()]
	if !ok {
		t.Fatalf("missing push for plainDev (%s)", plainDev.Fingerprint())
	}
	if rPlain.ep.Token != "dddd4444" || len(rPlain.env.Keys) != 1 || rPlain.env.Keys[plainDev.Fingerprint()] != "dek-plain" {
		t.Fatalf("plainDev push = %+v", rPlain)
	}

	// Verify app1 delivery: trimmed to only app1's DEK, node metadata populated.
	r1, ok := iosGot[app1.Fingerprint()]
	if !ok {
		t.Fatalf("missing push for app1 (%s)", app1.Fingerprint())
	}
	if r1.ep.Token != "aaaa1111" || r1.ep.Env != "prod" || r1.ep.Platform != "ios" ||
		r1.ep.Room != f.room || r1.ep.Node != "gpu" || r1.ep.HostEd25519 != nodeHostKey {
		t.Fatalf("app1 endpoint = %+v", r1.ep)
	}
	if len(r1.env.Keys) != 1 || r1.env.Keys[app1.Fingerprint()] != "dek-app1" {
		t.Fatalf("app1 envelope keys = %+v, want only app1 DEK", r1.env.Keys)
	}

	// Verify app2 delivery: trimmed to only app2's DEK.
	r2, ok := iosGot[app2.Fingerprint()]
	if !ok {
		t.Fatalf("missing push for app2 (%s)", app2.Fingerprint())
	}
	if r2.ep.Token != "bbbb2222" || r2.ep.Env != "sandbox" {
		t.Fatalf("app2 endpoint = %+v", r2.ep)
	}
	if len(r2.env.Keys) != 1 || r2.env.Keys[app2.Fingerprint()] != "dek-app2" {
		t.Fatalf("app2 envelope keys = %+v, want only app2 DEK", r2.env.Keys)
	}

	// Verify Android delivery via Router: trimmed DEK + node metadata.
	if andRec.ep.FP != androidApp.Fingerprint() || andRec.ep.Platform != "android" || andRec.ep.Token != fcmTok ||
		andRec.ep.Room != f.room || andRec.ep.Node != "gpu" || andRec.ep.HostEd25519 != nodeHostKey {
		t.Fatalf("unexpected android endpoint: %+v", andRec.ep)
	}
	if len(andRec.env.Keys) != 1 || andRec.env.Keys[androidApp.Fingerprint()] != "dek-android" {
		t.Fatalf("unexpected android envelope keys: %+v", andRec.env.Keys)
	}
}

func TestAlertNilPushIgnored(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	room, err := st.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	m := New(st)
	if m.Push != nil {
		t.Fatalf("default Mesh.Push = %#v, want nil", m.Push)
	}
	nodeKey := newKey(t)
	if _, err := m.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	fn := connectNode(t, m, nodeKey)
	waitFor(t, "online", func() bool { return len(m.Online(room.ID)) == 1 })

	// Sending TypeAlert with m.Push == nil must not panic or break the control loop.
	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypeAlert,
		Alert: &proto.AlertEnvelope{
			ID:   "alert-ignored",
			CT:   "ct",
			Sig:  "sig",
			Keys: map[string]string{"SHA256:app": "dek"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Sending TypeAlertDismiss with m.Push == nil must also be safely ignored.
	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypeAlertDismiss,
		Dismiss: &proto.AlertDismiss{
			ID:  "alert-ignored",
			Sig: "sig",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Prove control loop is still alive by following with a TypeAgents update.
	w := m.Watch()
	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypeAgents,
		Seq:  1,
		Blob: testBlob("ct-after-alert", "sig-after-alert"),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w:
	case <-time.After(time.Second):
		t.Fatal("control loop did not process TypeAgents after ignored TypeAlert/TypeAlertDismiss")
	}
}

func TestAlertDismissFanOut(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	reg := m.Store.(store.PushRegistry)

	iosProv := newFakePushProvider()
	androidProv := newFakePushProvider()
	router := push.NewRouter(map[string]push.Provider{
		"ios":     iosProv,
		"android": androidProv,
	})
	m.Push = push.NewSender(router, reg, push.SenderOptions{Workers: 1, QueueSize: 16})
	t.Cleanup(m.Push.Close)

	nodeKey := newKey(t)
	nodeMem, err := m.AddNode(f.room, nodeKey, "gpu")
	if err != nil {
		t.Fatal(err)
	}
	peerNodeMem, err := m.AddNode(f.room, newKey(t), "cpu")
	if err != nil {
		t.Fatal(err)
	}
	app1, err := m.Store.EnrollDevice(f.room, newKey(t), "iphone-1")
	if err != nil {
		t.Fatal(err)
	}
	app2, err := m.Store.EnrollDevice(f.room, newKey(t), "iphone-2")
	if err != nil {
		t.Fatal(err)
	}
	androidApp, err := m.Store.EnrollDevice(f.room, newKey(t), "pixel-9")
	if err != nil {
		t.Fatal(err)
	}
	liveOnlyApp, err := m.Store.EnrollDevice(f.room, newKey(t), "iphone-live-only")
	if err != nil {
		t.Fatal(err)
	}
	// Unregistered device (without a push endpoint) must be skipped.
	if _, err := m.Store.EnrollDevice(f.room, newKey(t), "iphone-unreg"); err != nil {
		t.Fatal(err)
	}
	// Another room's device with a registered push endpoint must not receive this room's dismiss.
	otherRoom, err := m.Store.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	otherRoomApp, err := m.Store.EnrollDevice(otherRoom.ID, newKey(t), "iphone-other-room")
	if err != nil {
		t.Fatal(err)
	}
	plainDev, err := m.AddDevice(f.room, newKey(t), "laptop")
	if err != nil {
		t.Fatal(err)
	}

	const fcmTok = "fCm_Token-99:APA91bMixedCase"
	for _, ep := range []store.PushEndpoint{
		{FP: app1.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "aaaa1111"},
		{FP: app2.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "sandbox", Token: "bbbb2222"},
		{FP: androidApp.Fingerprint(), RoomID: f.room, Platform: "android", Env: "prod", Token: fcmTok},
		{FP: liveOnlyApp.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "", LiveEnabled: true, LiveStartToken: "aabbccdd"},
		{FP: otherRoomApp.Fingerprint(), RoomID: otherRoom.ID, Platform: "ios", Env: "prod", Token: "cccc3333"},
		{FP: plainDev.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "dddd4444"},
		{FP: nodeMem.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "eeee5555"},
		{FP: peerNodeMem.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "ffff6666"},
	} {
		ep.UpdatedAt = time.Now().UTC()
		if err := reg.PutPushEndpoint(ep); err != nil {
			t.Fatal(err)
		}
	}

	const nodeHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey"
	fn := connectHello(t, m, nodeKey, proto.Msg{
		Type:     proto.TypeHello,
		HostKey:  nodeHostKey,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	waitFor(t, "gpu online", func() bool { return len(m.Online(f.room)) == 1 })

	// Oversized or invalid dismisses must be dropped.
	if err := fn.ctrl.Send(proto.Msg{
		Type:    proto.TypeAlertDismiss,
		Dismiss: &proto.AlertDismiss{ID: "id-bad", Sig: strings.Repeat("A", proto.MaxAlertDismissBytes)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := fn.ctrl.Send(proto.Msg{
		Type:    proto.TypeAlertDismiss,
		Dismiss: &proto.AlertDismiss{ID: "id-nosig", Sig: ""},
	}); err != nil {
		t.Fatal(err)
	}

	// Valid dismiss must reach only authorized devices with non-empty device tokens (app1, app2, plainDev, androidApp).
	if err := fn.ctrl.Send(proto.Msg{
		Type:    proto.TypeAlertDismiss,
		Dismiss: &proto.AlertDismiss{ID: "alert-42", Sig: "c2ln"},
	}); err != nil {
		t.Fatal(err)
	}

	iosGot := map[string]recordedDismiss{}
	for range 3 {
		select {
		case rec := <-iosProv.dismissCh:
			iosGot[rec.ep.FP] = rec
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for 3 iOS fan-out dismisses; got %d", len(iosGot))
		}
	}
	var andRec recordedDismiss
	select {
	case andRec = <-androidProv.dismissCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Android fan-out dismiss")
	}

	fenceAlertPush(t, m, fn, iosProv)
	select {
	case extra := <-iosProv.dismissCh:
		t.Fatalf("unexpected extra iOS dismiss: %+v", extra)
	case extra := <-androidProv.dismissCh:
		t.Fatalf("unexpected extra Android dismiss: %+v", extra)
	default:
	}

	r1, ok := iosGot[app1.Fingerprint()]
	if !ok {
		t.Fatalf("missing dismiss for app1 (%s)", app1.Fingerprint())
	}
	if r1.ep.Token != "aaaa1111" || r1.ep.Env != "prod" || r1.ep.Room != f.room || r1.ep.Node != "gpu" ||
		r1.dismiss.ID != "alert-42" || r1.dismiss.Sig != "c2ln" {
		t.Fatalf("app1 dismiss = %+v", r1)
	}

	r2, ok := iosGot[app2.Fingerprint()]
	if !ok {
		t.Fatalf("missing dismiss for app2 (%s)", app2.Fingerprint())
	}
	if r2.ep.Token != "bbbb2222" || r2.ep.Env != "sandbox" || r2.dismiss.ID != "alert-42" {
		t.Fatalf("app2 dismiss = %+v", r2)
	}

	rPlain, ok := iosGot[plainDev.Fingerprint()]
	if !ok {
		t.Fatalf("missing dismiss for plainDev (%s)", plainDev.Fingerprint())
	}
	if rPlain.ep.Token != "dddd4444" || rPlain.dismiss.ID != "alert-42" {
		t.Fatalf("plainDev dismiss = %+v", rPlain)
	}

	if andRec.ep.FP != androidApp.Fingerprint() || andRec.ep.Platform != "android" || andRec.ep.Token != fcmTok ||
		andRec.ep.Room != f.room || andRec.ep.Node != "gpu" ||
		andRec.dismiss.ID != "alert-42" || andRec.dismiss.Sig != "c2ln" {
		t.Fatalf("unexpected android dismiss: %+v", andRec)
	}
}
