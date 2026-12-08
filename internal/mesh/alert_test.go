package mesh

import (
	"context"
	"strings"
	"sync"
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

type recordedLive struct {
	ep      push.Endpoint
	summary push.LiveSummary
}

type fakePushProvider struct {
	mu           sync.Mutex
	calls        []recordedPush
	dismissCalls []recordedDismiss
	liveCalls    []recordedLive
	ch           chan recordedPush
	dismissCh    chan recordedDismiss
	liveCh       chan recordedLive
}

func newFakePushProvider() *fakePushProvider {
	return &fakePushProvider{
		ch:        make(chan recordedPush, 16),
		dismissCh: make(chan recordedDismiss, 16),
		liveCh:    make(chan recordedLive, 32),
	}
}

func (f *fakePushProvider) Push(_ context.Context, ep push.Endpoint, env *proto.AlertEnvelope) error {
	rec := recordedPush{ep: ep, env: env}
	f.mu.Lock()
	f.calls = append(f.calls, rec)
	f.mu.Unlock()
	f.ch <- rec
	return nil
}

func (f *fakePushProvider) Dismiss(_ context.Context, ep push.Endpoint, d *proto.AlertDismiss) error {
	rec := recordedDismiss{ep: ep, dismiss: d}
	f.mu.Lock()
	f.dismissCalls = append(f.dismissCalls, rec)
	f.mu.Unlock()
	f.dismissCh <- rec
	return nil
}

func (f *fakePushProvider) PushLive(_ context.Context, ep push.Endpoint, summary push.LiveSummary) error {
	rec := recordedLive{ep: ep, summary: summary}
	f.mu.Lock()
	f.liveCalls = append(f.liveCalls, rec)
	f.mu.Unlock()
	f.liveCh <- rec
	return nil
}

func (f *fakePushProvider) snapshot() []recordedPush {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedPush, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestAlertFanOut(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	reg := m.Store.(store.PushRegistry)

	prov := newFakePushProvider()
	m.Push = push.NewSender(prov, reg, push.SenderOptions{Workers: 2, QueueSize: 16})
	t.Cleanup(m.Push.Close)

	// Add a node, three paired apps, and an extra SSH device.
	nodeKey := newKey(t)
	if _, err := m.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	app1, err := m.Store.AddDevice(f.room, newKey(t), "iphone-1")
	if err != nil {
		t.Fatal(err)
	}
	app2, err := m.Store.AddDevice(f.room, newKey(t), "iphone-2")
	if err != nil {
		t.Fatal(err)
	}
	appUnauth, err := m.Store.AddDevice(f.room, newKey(t), "iphone-unauth")
	if err != nil {
		t.Fatal(err)
	}
	sshDev, err := m.AddMember(f.room, newKey(t), "laptop", store.Access{Kind: store.KindSSH})
	if err != nil {
		t.Fatal(err)
	}

	// Register push endpoints for all three apps (and even seed one for sshDev to
	// prove KindSSH is still excluded).
	for _, item := range []struct {
		mem   store.Member
		token string
		env   string
	}{
		{app1, "aaaa1111", "prod"},
		{app2, "bbbb2222", "sandbox"},
		{appUnauth, "cccc3333", "prod"},
		{sshDev, "dddd4444", "prod"},
	} {
		if err := reg.PutPushEndpoint(store.PushEndpoint{
			FP:        item.mem.Fingerprint(),
			RoomID:    f.room,
			Platform:  "ios",
			Env:       item.env,
			Token:     item.token,
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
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

	// Valid alert addressed to app1, app2, and sshDev (not appUnauth).
	env := &proto.AlertEnvelope{
		ID:  "alert-42",
		CT:  "Y2lwaGVydGV4dA==",
		Sig: "c2ln",
		Keys: map[string]string{
			app1.Fingerprint():   "dek-app1",
			app2.Fingerprint():   "dek-app2",
			sshDev.Fingerprint(): "dek-ssh",
		},
	}
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAlert, Alert: env}); err != nil {
		t.Fatal(err)
	}

	got := map[string]recordedPush{}
	for range 2 {
		select {
		case rec := <-prov.ch:
			got[rec.ep.FP] = rec
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for 2 fan-out pushes; got %d", len(got))
		}
	}

	// Ensure no extra pushes arrive (oversized, appUnauth, sshDev must be skipped).
	select {
	case extra := <-prov.ch:
		t.Fatalf("unexpected extra push: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	// Verify app1 delivery: trimmed to only app1's DEK, node metadata populated.
	r1, ok := got[app1.Fingerprint()]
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
	r2, ok := got[app2.Fingerprint()]
	if !ok {
		t.Fatalf("missing push for app2 (%s)", app2.Fingerprint())
	}
	if r2.ep.Token != "bbbb2222" || r2.ep.Env != "sandbox" {
		t.Fatalf("app2 endpoint = %+v", r2.ep)
	}
	if len(r2.env.Keys) != 1 || r2.env.Keys[app2.Fingerprint()] != "dek-app2" {
		t.Fatalf("app2 envelope keys = %+v, want only app2 DEK", r2.env.Keys)
	}
}

func TestAlertFanOutMixedPlatformsRouter(t *testing.T) {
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
	m.Push = push.NewSender(router, reg, push.SenderOptions{Workers: 2, QueueSize: 16})
	t.Cleanup(m.Push.Close)

	nodeKey := newKey(t)
	if _, err := m.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	iosApp, err := m.Store.AddDevice(f.room, newKey(t), "iphone-1")
	if err != nil {
		t.Fatal(err)
	}
	androidApp, err := m.Store.AddDevice(f.room, newKey(t), "pixel-9")
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:        iosApp.Fingerprint(),
		RoomID:    f.room,
		Platform:  "ios",
		Env:       "prod",
		Token:     "deadbeef01",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	const fcmTok = "fCm_Token-99:APA91bMixedCase"
	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:        androidApp.Fingerprint(),
		RoomID:    f.room,
		Platform:  "android",
		Env:       "prod",
		Token:     fcmTok,
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	const nodeHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey"
	fn := connectHello(t, m, nodeKey, proto.Msg{
		Type:     proto.TypeHello,
		HostKey:  nodeHostKey,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	waitFor(t, "gpu online", func() bool { return len(m.Online(f.room)) == 1 })

	env := &proto.AlertEnvelope{
		ID:  "alert-mixed-1",
		CT:  "Y2lwaGVydGV4dA==",
		Sig: "c2ln",
		Keys: map[string]string{
			iosApp.Fingerprint():     "dek-ios",
			androidApp.Fingerprint(): "dek-android",
		},
	}
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypeAlert, Alert: env}); err != nil {
		t.Fatal(err)
	}

	select {
	case rec := <-iosProv.ch:
		if rec.ep.Platform != "ios" || rec.ep.Token != "deadbeef01" || rec.env.Keys[iosApp.Fingerprint()] != "dek-ios" {
			t.Fatalf("unexpected ios push: %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ios push")
	}

	select {
	case rec := <-androidProv.ch:
		if rec.ep.Platform != "android" || rec.ep.Token != fcmTok || rec.ep.Room != f.room || rec.ep.Node != "gpu" || rec.ep.HostEd25519 != nodeHostKey {
			t.Fatalf("unexpected android endpoint: %+v", rec.ep)
		}
		if len(rec.env.Keys) != 1 || rec.env.Keys[androidApp.Fingerprint()] != "dek-android" {
			t.Fatalf("unexpected android envelope keys: %+v", rec.env.Keys)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for android push")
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
	if _, err := m.AddMember(room.ID, nodeKey, "gpu", store.Access{Node: true}); err != nil {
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

	prov := newFakePushProvider()
	m.Push = push.NewSender(prov, reg, push.SenderOptions{Workers: 2, QueueSize: 16})
	t.Cleanup(m.Push.Close)

	nodeKey := newKey(t)
	nodeMem, err := m.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true})
	if err != nil {
		t.Fatal(err)
	}
	peerNodeMem, err := m.AddMember(f.room, newKey(t), "cpu", store.Access{Node: true})
	if err != nil {
		t.Fatal(err)
	}
	app1, err := m.Store.AddDevice(f.room, newKey(t), "iphone-1")
	if err != nil {
		t.Fatal(err)
	}
	app2, err := m.Store.AddDevice(f.room, newKey(t), "iphone-2")
	if err != nil {
		t.Fatal(err)
	}
	// Unregistered app (KindApp without a push endpoint) must be skipped.
	if _, err := m.Store.AddDevice(f.room, newKey(t), "iphone-unreg"); err != nil {
		t.Fatal(err)
	}
	// Another room's app with a registered push endpoint must not receive this room's dismiss.
	otherRoom, err := m.Store.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	otherRoomApp, err := m.Store.AddDevice(otherRoom.ID, newKey(t), "iphone-other-room")
	if err != nil {
		t.Fatal(err)
	}
	sshDev, err := m.AddMember(f.room, newKey(t), "laptop", store.Access{Kind: store.KindSSH})
	if err != nil {
		t.Fatal(err)
	}

	for _, item := range []struct {
		mem    store.Member
		roomID string
		token  string
		env    string
	}{
		{app1, f.room, "aaaa1111", "prod"},
		{app2, f.room, "bbbb2222", "sandbox"},
		{otherRoomApp, otherRoom.ID, "cccc3333", "prod"},
		{sshDev, f.room, "dddd4444", "prod"},
		{nodeMem, f.room, "eeee5555", "prod"},
		{peerNodeMem, f.room, "ffff6666", "prod"},
	} {
		if err := reg.PutPushEndpoint(store.PushEndpoint{
			FP:        item.mem.Fingerprint(),
			RoomID:    item.roomID,
			Platform:  "ios",
			Env:       item.env,
			Token:     item.token,
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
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

	// Valid dismiss must reach only authorized KindApp members (app1 and app2).
	if err := fn.ctrl.Send(proto.Msg{
		Type:    proto.TypeAlertDismiss,
		Dismiss: &proto.AlertDismiss{ID: "alert-42", Sig: "c2ln"},
	}); err != nil {
		t.Fatal(err)
	}

	got := map[string]recordedDismiss{}
	for range 2 {
		select {
		case rec := <-prov.dismissCh:
			got[rec.ep.FP] = rec
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for 2 fan-out dismisses; got %d", len(got))
		}
	}

	select {
	case extra := <-prov.dismissCh:
		t.Fatalf("unexpected extra dismiss: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	r1, ok := got[app1.Fingerprint()]
	if !ok {
		t.Fatalf("missing dismiss for app1 (%s)", app1.Fingerprint())
	}
	if r1.ep.Token != "aaaa1111" || r1.ep.Env != "prod" || r1.ep.Room != f.room || r1.ep.Node != "gpu" ||
		r1.dismiss.ID != "alert-42" || r1.dismiss.Sig != "c2ln" {
		t.Fatalf("app1 dismiss = %+v", r1)
	}

	r2, ok := got[app2.Fingerprint()]
	if !ok {
		t.Fatalf("missing dismiss for app2 (%s)", app2.Fingerprint())
	}
	if r2.ep.Token != "bbbb2222" || r2.ep.Env != "sandbox" || r2.dismiss.ID != "alert-42" {
		t.Fatalf("app2 dismiss = %+v", r2)
	}
}

func TestAlertDismissFanOutMixedPlatformsRouter(t *testing.T) {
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
	m.Push = push.NewSender(router, reg, push.SenderOptions{Workers: 2, QueueSize: 16})
	t.Cleanup(m.Push.Close)

	nodeKey := newKey(t)
	if _, err := m.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	iosApp, err := m.Store.AddDevice(f.room, newKey(t), "iphone-1")
	if err != nil {
		t.Fatal(err)
	}
	androidApp, err := m.Store.AddDevice(f.room, newKey(t), "pixel-9")
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:        iosApp.Fingerprint(),
		RoomID:    f.room,
		Platform:  "ios",
		Env:       "prod",
		Token:     "deadbeef01",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	const fcmTok = "fCm_Token-99:APA91bMixedCase"
	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:        androidApp.Fingerprint(),
		RoomID:    f.room,
		Platform:  "android",
		Env:       "prod",
		Token:     fcmTok,
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	const nodeHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey"
	fn := connectHello(t, m, nodeKey, proto.Msg{
		Type:     proto.TypeHello,
		HostKey:  nodeHostKey,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	waitFor(t, "gpu online", func() bool { return len(m.Online(f.room)) == 1 })

	if err := fn.ctrl.Send(proto.Msg{
		Type:    proto.TypeAlertDismiss,
		Dismiss: &proto.AlertDismiss{ID: "alert-mixed-dismiss-1", Sig: "c2ln"},
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case rec := <-iosProv.dismissCh:
		if rec.ep.FP != iosApp.Fingerprint() || rec.ep.Platform != "ios" || rec.ep.Token != "deadbeef01" ||
			rec.ep.Room != f.room || rec.ep.Node != "gpu" ||
			rec.dismiss.ID != "alert-mixed-dismiss-1" || rec.dismiss.Sig != "c2ln" {
			t.Fatalf("unexpected ios dismiss: %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ios dismiss")
	}

	select {
	case rec := <-androidProv.dismissCh:
		if rec.ep.FP != androidApp.Fingerprint() || rec.ep.Platform != "android" || rec.ep.Token != fcmTok ||
			rec.ep.Room != f.room || rec.ep.Node != "gpu" ||
			rec.dismiss.ID != "alert-mixed-dismiss-1" || rec.dismiss.Sig != "c2ln" {
			t.Fatalf("unexpected android dismiss: %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for android dismiss")
	}

	// Ensure no extra pushes or dismisses arrive on either provider.
	select {
	case extra := <-iosProv.dismissCh:
		t.Fatalf("unexpected extra ios dismiss: %+v", extra)
	case extra := <-androidProv.dismissCh:
		t.Fatalf("unexpected extra android dismiss: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestAlertAndDismissSkipEmptyDeviceToken(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	m := f.edge(t, "edge-a")
	reg := m.Store.(store.PushRegistry)

	prov := newFakePushProvider()
	m.Push = push.NewSender(prov, reg, push.SenderOptions{Workers: 2, QueueSize: 16})
	t.Cleanup(m.Push.Close)

	nodeKey := newKey(t)
	if _, err := m.AddMember(f.room, nodeKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	liveOnlyApp, err := m.Store.AddDevice(f.room, newKey(t), "iphone-live-only")
	if err != nil {
		t.Fatal(err)
	}
	regApp, err := m.Store.AddDevice(f.room, newKey(t), "iphone-registered")
	if err != nil {
		t.Fatal(err)
	}

	// App enabled Live Activity before calling `push register`: Token is "".
	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:             liveOnlyApp.Fingerprint(),
		RoomID:         f.room,
		Platform:       "ios",
		Env:            "prod",
		Token:          "",
		LiveEnabled:    true,
		LiveStartToken: "aabbccdd",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.PutPushEndpoint(store.PushEndpoint{
		FP:        regApp.Fingerprint(),
		RoomID:    f.room,
		Platform:  "ios",
		Env:       "prod",
		Token:     "deadbeef01",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	fn := connectHello(t, m, nodeKey, proto.Msg{
		Type:     proto.TypeHello,
		HostKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey",
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	waitFor(t, "gpu online", func() bool { return len(m.Online(f.room)) == 1 })

	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypeAlert,
		Alert: &proto.AlertEnvelope{
			ID:  "alert-empty-tok",
			CT:  "Y2lwaGVydGV4dA==",
			Sig: "c2ln",
			Keys: map[string]string{
				liveOnlyApp.Fingerprint(): "dek-live-only",
				regApp.Fingerprint():      "dek-reg",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-prov.ch:
		if rec.ep.FP != regApp.Fingerprint() || rec.ep.Token != "deadbeef01" {
			t.Fatalf("unexpected alert push: %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for registered app alert")
	}
	select {
	case extra := <-prov.ch:
		t.Fatalf("empty-token endpoint unexpectedly received alert: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	if err := fn.ctrl.Send(proto.Msg{
		Type:    proto.TypeAlertDismiss,
		Dismiss: &proto.AlertDismiss{ID: "alert-empty-tok", Sig: "c2ln"},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-prov.dismissCh:
		if rec.ep.FP != regApp.Fingerprint() || rec.ep.Token != "deadbeef01" {
			t.Fatalf("unexpected dismiss push: %+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for registered app dismiss")
	}
	select {
	case extra := <-prov.dismissCh:
		t.Fatalf("empty-token endpoint unexpectedly received dismiss: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}
