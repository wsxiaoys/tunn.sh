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

func (f *fakePushProvider) Dismiss(_ context.Context, ep push.Endpoint, d *proto.AlertDismiss) error {
	f.dismissCh <- recordedDismiss{ep: ep, dismiss: d}
	return nil
}

func (f *fakePushProvider) PushLive(context.Context, push.Endpoint, push.LiveSummary) error {
	return nil
}

// fenceAlertPush drains the node control loop and single-worker FIFO push.Sender.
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

const testAlertFCMToken = "fCm_Token-99:APA91bMixedCase"

type alertPushRig struct {
	f                                       *redisFleet
	m                                       *Mesh
	reg                                     store.PushRegistry
	iosProv, androidProv                    *fakePushProvider
	nodeKey                                 string
	nodeMem                                 store.Node
	app1, app2, androidApp, liveOnly, plain store.Device
}

func newAlertPushRig(t *testing.T) *alertPushRig {
	t.Helper()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	reg := m.Store.(store.PushRegistry)

	iosProv := newFakePushProvider()
	androidProv := newFakePushProvider()
	router := push.NewRouter(map[string]push.Provider{"ios": iosProv, "android": androidProv})
	m.Push = push.NewSender(router, reg, push.SenderOptions{Workers: 1, QueueSize: 16})
	t.Cleanup(m.Push.Close)

	enroll := func(name string) store.Device {
		t.Helper()
		d, err := m.Store.EnrollDevice(f.room, newKey(t), name)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	nodeKey := newKey(t)
	nodeMem, err := m.AddNode(f.room, nodeKey, "gpu")
	if err != nil {
		t.Fatal(err)
	}
	app1 := enroll("iphone-1")
	app2 := enroll("iphone-2")
	androidApp := enroll("pixel-9")
	liveOnly := enroll("iphone-live-only")
	plain, err := m.AddDevice(f.room, newKey(t), "laptop")
	if err != nil {
		t.Fatal(err)
	}

	r := &alertPushRig{
		f: f, m: m, reg: reg, iosProv: iosProv, androidProv: androidProv,
		nodeKey: nodeKey, nodeMem: nodeMem,
		app1: app1, app2: app2, androidApp: androidApp, liveOnly: liveOnly, plain: plain,
	}
	r.putEndpoints(t,
		store.PushEndpoint{FP: app1.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "aaaa1111"},
		store.PushEndpoint{FP: app2.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "sandbox", Token: "bbbb2222"},
		store.PushEndpoint{FP: androidApp.Fingerprint(), RoomID: f.room, Platform: "android", Env: "prod", Token: testAlertFCMToken},
		store.PushEndpoint{FP: liveOnly.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "", LiveEnabled: true, LiveStartToken: "aabbccdd"},
		store.PushEndpoint{FP: plain.Fingerprint(), RoomID: f.room, Platform: "ios", Env: "prod", Token: "dddd4444"},
	)
	return r
}

func (r *alertPushRig) putEndpoints(t *testing.T, eps ...store.PushEndpoint) {
	t.Helper()
	for _, ep := range eps {
		ep.UpdatedAt = time.Now().UTC()
		if err := r.reg.PutPushEndpoint(ep); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *alertPushRig) connectGPU(t *testing.T) *fakeNode {
	t.Helper()
	fn := connectHello(t, r.m, r.nodeKey, proto.Msg{
		Type:     proto.TypeHello,
		HostKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey",
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	waitOnline(t, r.m, r.f.room, 1)
	return fn
}

func TestAlertFanOut(t *testing.T) {
	t.Parallel()
	r := newAlertPushRig(t)
	appUnauth, err := r.m.Store.EnrollDevice(r.f.room, newKey(t), "iphone-unauth")
	if err != nil {
		t.Fatal(err)
	}
	r.putEndpoints(t, store.PushEndpoint{FP: appUnauth.Fingerprint(), RoomID: r.f.room, Platform: "ios", Env: "prod", Token: "cccc3333"})
	fn := r.connectGPU(t)

	// Oversized envelope must be dropped without fanning out.
	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypeAlert,
		Alert: &proto.AlertEnvelope{
			ID: "oversized-id", CT: strings.Repeat("A", proto.MaxAlertEnvelopeBytes+1), Sig: "sig",
			Keys: map[string]string{r.app1.Fingerprint(): "dek-1"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Valid alert addressed to app1, app2, androidApp, liveOnly (empty token), and plain (not appUnauth).
	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypeAlert,
		Alert: &proto.AlertEnvelope{
			ID: "alert-42", CT: "Y2lwaGVydGV4dA==", Sig: "c2ln",
			Keys: map[string]string{
				r.app1.Fingerprint():       "dek-app1",
				r.app2.Fingerprint():       "dek-app2",
				r.androidApp.Fingerprint(): "dek-android",
				r.liveOnly.Fingerprint():   "dek-live-only",
				r.plain.Fingerprint():      "dek-plain",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	iosGot := map[string]recordedPush{}
	for range 3 {
		select {
		case rec := <-r.iosProv.ch:
			iosGot[rec.ep.FP] = rec
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for 3 iOS fan-out pushes; got %d", len(iosGot))
		}
	}
	var andRec recordedPush
	select {
	case andRec = <-r.androidProv.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Android fan-out push")
	}

	fenceAlertPush(t, r.m, fn, r.iosProv)
	select {
	case extra := <-r.iosProv.ch:
		t.Fatalf("unexpected extra iOS push: %+v", extra)
	case extra := <-r.androidProv.ch:
		t.Fatalf("unexpected extra Android push: %+v", extra)
	default:
	}

	for _, tc := range []struct {
		name, fp, tok, env, dek string
	}{
		{"plain", r.plain.Fingerprint(), "dddd4444", "prod", "dek-plain"},
		{"app1", r.app1.Fingerprint(), "aaaa1111", "prod", "dek-app1"},
		{"app2", r.app2.Fingerprint(), "bbbb2222", "sandbox", "dek-app2"},
	} {
		rec, ok := iosGot[tc.fp]
		if !ok || rec.ep.Token != tc.tok || rec.ep.Env != tc.env || rec.ep.Platform != "ios" ||
			rec.ep.Room != r.f.room || rec.ep.Node != "gpu" ||
			len(rec.env.Keys) != 1 || rec.env.Keys[tc.fp] != tc.dek {
			t.Fatalf("%s push = (%+v, ok=%v), want tok=%s env=%s dek=%s", tc.name, rec, ok, tc.tok, tc.env, tc.dek)
		}
	}
	if andRec.ep.FP != r.androidApp.Fingerprint() || andRec.ep.Platform != "android" || andRec.ep.Token != testAlertFCMToken ||
		andRec.ep.Room != r.f.room || andRec.ep.Node != "gpu" ||
		len(andRec.env.Keys) != 1 || andRec.env.Keys[r.androidApp.Fingerprint()] != "dek-android" {
		t.Fatalf("unexpected android push: %+v", andRec)
	}
}

func TestAlertNilPushIgnored(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if f.m.Push != nil {
		t.Fatalf("default Mesh.Push = %#v, want nil", f.m.Push)
	}
	fn := connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)

	for _, msg := range []proto.Msg{
		{Type: proto.TypeAlert, Alert: &proto.AlertEnvelope{ID: "alert-ignored", CT: "ct", Sig: "sig", Keys: map[string]string{"SHA256:app": "dek"}}},
		{Type: proto.TypeAlertDismiss, Dismiss: &proto.AlertDismiss{ID: "alert-ignored", Sig: "sig"}},
	} {
		if err := fn.ctrl.Send(msg); err != nil {
			t.Fatal(err)
		}
	}

	w := f.m.Watch()
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAgents, Seq: 1, Blob: testBlob("ct-after-alert", "sig-after-alert")}); err != nil {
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
	r := newAlertPushRig(t)
	peerNodeMem, err := r.m.AddNode(r.f.room, newKey(t), "cpu")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Store.EnrollDevice(r.f.room, newKey(t), "iphone-unreg"); err != nil {
		t.Fatal(err)
	}
	otherRoom, err := r.m.Store.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	otherRoomApp, err := r.m.Store.EnrollDevice(otherRoom.ID, newKey(t), "iphone-other-room")
	if err != nil {
		t.Fatal(err)
	}
	r.putEndpoints(t,
		store.PushEndpoint{FP: otherRoomApp.Fingerprint(), RoomID: otherRoom.ID, Platform: "ios", Env: "prod", Token: "cccc3333"},
		store.PushEndpoint{FP: r.nodeMem.Fingerprint(), RoomID: r.f.room, Platform: "ios", Env: "prod", Token: "eeee5555"},
		store.PushEndpoint{FP: peerNodeMem.Fingerprint(), RoomID: r.f.room, Platform: "ios", Env: "prod", Token: "ffff6666"},
	)
	fn := r.connectGPU(t)

	// Oversized or invalid dismisses must be dropped; valid dismiss reaches authorized devices only.
	for _, d := range []*proto.AlertDismiss{
		{ID: "id-bad", Sig: strings.Repeat("A", proto.MaxAlertDismissBytes)},
		{ID: "id-nosig", Sig: ""},
		{ID: "alert-42", Sig: "c2ln"},
	} {
		if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAlertDismiss, Dismiss: d}); err != nil {
			t.Fatal(err)
		}
	}

	iosGot := map[string]recordedDismiss{}
	for range 3 {
		select {
		case rec := <-r.iosProv.dismissCh:
			iosGot[rec.ep.FP] = rec
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for 3 iOS fan-out dismisses; got %d", len(iosGot))
		}
	}
	var andRec recordedDismiss
	select {
	case andRec = <-r.androidProv.dismissCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Android fan-out dismiss")
	}

	fenceAlertPush(t, r.m, fn, r.iosProv)
	select {
	case extra := <-r.iosProv.dismissCh:
		t.Fatalf("unexpected extra iOS dismiss: %+v", extra)
	case extra := <-r.androidProv.dismissCh:
		t.Fatalf("unexpected extra Android dismiss: %+v", extra)
	default:
	}

	for _, tc := range []struct{ name, fp, tok, env string }{
		{"app1", r.app1.Fingerprint(), "aaaa1111", "prod"},
		{"app2", r.app2.Fingerprint(), "bbbb2222", "sandbox"},
		{"plain", r.plain.Fingerprint(), "dddd4444", "prod"},
	} {
		rec, ok := iosGot[tc.fp]
		if !ok || rec.ep.Token != tc.tok || rec.ep.Env != tc.env || rec.ep.Room != r.f.room || rec.ep.Node != "gpu" ||
			rec.dismiss.ID != "alert-42" || rec.dismiss.Sig != "c2ln" {
			t.Fatalf("%s dismiss = (%+v, ok=%v), want tok=%s env=%s alert-42", tc.name, rec, ok, tc.tok, tc.env)
		}
	}
	if andRec.ep.FP != r.androidApp.Fingerprint() || andRec.ep.Platform != "android" || andRec.ep.Token != testAlertFCMToken ||
		andRec.ep.Room != r.f.room || andRec.ep.Node != "gpu" ||
		andRec.dismiss.ID != "alert-42" || andRec.dismiss.Sig != "c2ln" {
		t.Fatalf("unexpected android dismiss: %+v", andRec)
	}
}
