package mesh

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

type recordedPush struct {
	ep  push.Endpoint
	env *proto.PushEnvelope
}

type recordedDismiss struct {
	ep      push.Endpoint
	dismiss *proto.PushDismiss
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

func (f *fakePushProvider) Push(_ context.Context, ep push.Endpoint, env *proto.PushEnvelope) error {
	if strings.HasPrefix(ep.Token, "fence-") {
		f.fenceCh <- struct{}{}
		return nil
	}
	f.ch <- recordedPush{ep: ep, env: env}
	return nil
}

func (f *fakePushProvider) Dismiss(_ context.Context, ep push.Endpoint, d *proto.PushDismiss) error {
	f.dismissCh <- recordedDismiss{ep: ep, dismiss: d}
	return nil
}

func (f *fakePushProvider) PushLive(context.Context, push.Endpoint, push.LiveSummary) error {
	return nil
}

var alertFenceSeq atomic.Uint64

// fenceAlertPush drains the node control loop and single-worker FIFO push.Sender.
func fenceAlertPush(t *testing.T, m *Mesh, fn *fakeNode, prov *fakePushProvider) {
	t.Helper()
	w := m.Watch()
	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypePresence,
		Key:  "agents",
		Seq:  alertFenceSeq.Add(1),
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
		Type: proto.TypePush,
		Push: &proto.PushEnvelope{
			ID: "oversized-id", CT: strings.Repeat("A", proto.MaxPushEnvelopeBytes+1), Sig: "sig",
			Keys: map[string]string{r.app1.Fingerprint(): "dek-1"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Valid alert addressed to app1, app2, androidApp, liveOnly (empty token), and plain (not appUnauth).
	if err := fn.ctrl.Send(proto.Msg{
		Type: proto.TypePush,
		Push: &proto.PushEnvelope{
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
		{Type: proto.TypePush, Push: &proto.PushEnvelope{ID: "alert-ignored", CT: "ct", Sig: "sig", Keys: map[string]string{"SHA256:app": "dek"}}},
		{Type: proto.TypePushDismiss, Dismiss: &proto.PushDismiss{ID: "alert-ignored", Sig: "sig"}},
	} {
		if err := fn.ctrl.Send(msg); err != nil {
			t.Fatal(err)
		}
	}

	w := f.m.Watch()
	if err := fn.ctrl.Send(proto.Msg{Type: proto.TypePresence, Key: "agents", Seq: 1, Blob: testBlob("ct-after-alert", "sig-after-alert")}); err != nil {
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
	for _, d := range []*proto.PushDismiss{
		{ID: "id-bad", Sig: strings.Repeat("A", proto.MaxPushDismissBytes)},
		{ID: "id-nosig", Sig: ""},
		{ID: "alert-42", Sig: "c2ln"},
	} {
		if err := fn.ctrl.Send(proto.Msg{Type: proto.TypePushDismiss, Dismiss: d}); err != nil {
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

type serialOnlyPushStore struct {
	store.Store
	store.PushRegistry
	getCalls atomic.Int64
}

func (s *serialOnlyPushStore) GetPushEndpoint(fp string) (store.PushEndpoint, bool, error) {
	s.getCalls.Add(1)
	return s.PushRegistry.GetPushEndpoint(fp)
}

type batchCountingPushStore struct {
	*serialOnlyPushStore
	batch      store.PushBatchReader
	batchCalls atomic.Int64
	batchErr   atomic.Pointer[error]
}

func (s *batchCountingPushStore) GetPushEndpoints(fps []string) (map[string]store.PushEndpoint, error) {
	s.batchCalls.Add(1)
	if ep := s.batchErr.Load(); ep != nil && *ep != nil {
		return nil, *ep
	}
	return s.batch.GetPushEndpoints(fps)
}

func TestAlertAndDismissUseBatchPushReaderAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("batch_reader_single_call_and_error_skip", func(t *testing.T) {
		t.Parallel()
		r := newAlertPushRig(t)
		baseStore := r.m.Store
		baseReg := baseStore.(store.PushRegistry)
		baseBatch := baseStore.(store.PushBatchReader)
		cs := &batchCountingPushStore{
			serialOnlyPushStore: &serialOnlyPushStore{Store: baseStore, PushRegistry: baseReg},
			batch:               baseBatch,
		}
		r.m.Store = cs

		fn := r.connectGPU(t)
		// Reset counters after connectGPU (which invokes hasLiveSubscriberInRoom).
		cs.getCalls.Store(0)
		cs.batchCalls.Store(0)

		env := &proto.PushEnvelope{
			ID:  "alert-batch-1",
			CT:  "ct-batch",
			Sig: "sig-batch",
			Keys: map[string]string{
				r.app1.Fingerprint():       "dek-1",
				r.app2.Fingerprint():       "dek-2",
				r.androidApp.Fingerprint(): "dek-3",
			},
		}
		if err := fn.ctrl.Send(proto.Msg{Type: proto.TypePush, Push: env}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			select {
			case <-r.iosProv.ch:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for iOS batch alert")
			}
		}
		select {
		case <-r.androidProv.ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Android batch alert")
		}
		fenceAlertPush(t, r.m, fn, r.iosProv)
		if gotGet, gotBatch := cs.getCalls.Load(), cs.batchCalls.Load(); gotGet != 0 || gotBatch != 1 {
			t.Fatalf("handleAlert lookups: GetPushEndpoint=%d GetPushEndpoints=%d, want 0 and 1", gotGet, gotBatch)
		}

		cs.getCalls.Store(0)
		cs.batchCalls.Store(0)
		if err := fn.ctrl.Send(proto.Msg{
			Type:    proto.TypePushDismiss,
			Dismiss: &proto.PushDismiss{ID: "alert-batch-1", Sig: "sig-dismiss"},
		}); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			select {
			case <-r.iosProv.dismissCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for iOS batch dismiss")
			}
		}
		select {
		case <-r.androidProv.dismissCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Android batch dismiss")
		}
		fenceAlertPush(t, r.m, fn, r.iosProv)
		if gotGet, gotBatch := cs.getCalls.Load(), cs.batchCalls.Load(); gotGet != 0 || gotBatch != 1 {
			t.Fatalf("handleAlertDismiss lookups: GetPushEndpoint=%d GetPushEndpoints=%d, want 0 and 1", gotGet, gotBatch)
		}

		// Batch error skips cleanly without enqueuing pushes or wedging the control loop.
		boom := errors.New("redis mget boom")
		cs.batchErr.Store(&boom)
		cs.getCalls.Store(0)
		cs.batchCalls.Store(0)
		if err := fn.ctrl.Send(proto.Msg{Type: proto.TypePush, Push: env}); err != nil {
			t.Fatal(err)
		}
		if err := fn.ctrl.Send(proto.Msg{
			Type:    proto.TypePushDismiss,
			Dismiss: &proto.PushDismiss{ID: "alert-batch-1", Sig: "sig-dismiss"},
		}); err != nil {
			t.Fatal(err)
		}
		fenceAlertPush(t, r.m, fn, r.iosProv)
		if gotGet, gotBatch := cs.getCalls.Load(), cs.batchCalls.Load(); gotGet != 0 || gotBatch != 2 {
			t.Fatalf("error-path lookups: GetPushEndpoint=%d GetPushEndpoints=%d, want 0 and 2", gotGet, gotBatch)
		}
		select {
		case extra := <-r.iosProv.ch:
			t.Fatalf("unexpected iOS alert on batch error: %+v", extra)
		case extra := <-r.androidProv.ch:
			t.Fatalf("unexpected Android alert on batch error: %+v", extra)
		case extra := <-r.iosProv.dismissCh:
			t.Fatalf("unexpected iOS dismiss on batch error: %+v", extra)
		case extra := <-r.androidProv.dismissCh:
			t.Fatalf("unexpected Android dismiss on batch error: %+v", extra)
		default:
		}
	})

	t.Run("serial_fallback_when_store_omits_batch_reader", func(t *testing.T) {
		t.Parallel()
		r := newAlertPushRig(t)
		baseStore := r.m.Store
		baseReg := baseStore.(store.PushRegistry)
		ss := &serialOnlyPushStore{Store: baseStore, PushRegistry: baseReg}
		if _, ok := any(ss).(store.PushBatchReader); ok {
			t.Fatal("serialOnlyPushStore unexpectedly implements PushBatchReader")
		}
		r.m.Store = ss

		fn := r.connectGPU(t)
		ss.getCalls.Store(0)

		env := &proto.PushEnvelope{
			ID:  "alert-serial-1",
			CT:  "ct-serial",
			Sig: "sig-serial",
			Keys: map[string]string{
				r.app1.Fingerprint():       "dek-1",
				r.androidApp.Fingerprint(): "dek-3",
			},
		}
		if err := fn.ctrl.Send(proto.Msg{Type: proto.TypePush, Push: env}); err != nil {
			t.Fatal(err)
		}
		select {
		case rec := <-r.iosProv.ch:
			if rec.ep.FP != r.app1.Fingerprint() || len(rec.env.Keys) != 1 || rec.env.Keys[r.app1.Fingerprint()] != "dek-1" {
				t.Fatalf("unexpected serial iOS alert: %+v", rec)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for serial iOS alert")
		}
		select {
		case rec := <-r.androidProv.ch:
			if rec.ep.FP != r.androidApp.Fingerprint() || len(rec.env.Keys) != 1 || rec.env.Keys[r.androidApp.Fingerprint()] != "dek-3" {
				t.Fatalf("unexpected serial Android alert: %+v", rec)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for serial Android alert")
		}
		fenceAlertPush(t, r.m, fn, r.iosProv)
		if got := ss.getCalls.Load(); got != 2 {
			t.Fatalf("serial handleAlert GetPushEndpoint calls = %d, want 2", got)
		}

		ss.getCalls.Store(0)
		if err := fn.ctrl.Send(proto.Msg{
			Type:    proto.TypePushDismiss,
			Dismiss: &proto.PushDismiss{ID: "alert-serial-1", Sig: "sig-dismiss"},
		}); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			select {
			case <-r.iosProv.dismissCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for serial iOS dismiss")
			}
		}
		select {
		case <-r.androidProv.dismissCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for serial Android dismiss")
		}
		fenceAlertPush(t, r.m, fn, r.iosProv)
		if got := ss.getCalls.Load(); got < 4 {
			t.Fatalf("serial handleAlertDismiss GetPushEndpoint calls = %d, want >= 4", got)
		}
	})
}
