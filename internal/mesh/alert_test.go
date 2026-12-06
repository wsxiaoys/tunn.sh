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

type fakePushProvider struct {
	mu    sync.Mutex
	calls []recordedPush
	ch    chan recordedPush
}

func newFakePushProvider() *fakePushProvider {
	return &fakePushProvider{ch: make(chan recordedPush, 16)}
}

func (f *fakePushProvider) Push(_ context.Context, ep push.Endpoint, env *proto.AlertEnvelope) error {
	rec := recordedPush{ep: ep, env: env}
	f.mu.Lock()
	f.calls = append(f.calls, rec)
	f.mu.Unlock()
	f.ch <- rec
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

func TestAlertNilPushIgnored(t *testing.T) {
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
		t.Fatal("control loop did not process TypeAgents after ignored TypeAlert")
	}
}
