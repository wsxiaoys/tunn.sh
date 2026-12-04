package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

type recordingPush struct {
	mu    sync.Mutex
	calls []pushCall
	ch    chan pushCall
}

type pushCall struct {
	token   string
	payload string
}

func (r *recordingPush) Send(_ context.Context, token, payload string) error {
	c := pushCall{token: token, payload: payload}
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.mu.Unlock()
	if r.ch != nil {
		r.ch <- c
	}
	return nil
}

func genTestKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return store.KeyString(pk)
}

func connectPipeNode(t *testing.T, s *Server, nodeKey string) *yamux.Session {
	t.Helper()
	a, b := net.Pipe()
	go func() { _ = s.Mesh.Serve(a, nodeKey, "") }()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	ctrlSt, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(ctrlSt)
	if err := ctrl.Send(proto.Msg{
		Type:    proto.TypeHello,
		Streams: []string{proto.StreamSSH, proto.StreamNotify},
	}); err != nil {
		t.Fatal(err)
	}
	w, err := ctrl.Recv()
	if err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome = %+v, err=%v", w, err)
	}
	return sess
}

func sendNotifyStream(t *testing.T, sess *yamux.Session, msg proto.NotifyMsg) {
	t.Helper()
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteStreamHeader(st, proto.StreamNotify); err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteNotifyLine(st, msg); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
}

func TestServerNotifyForwardsOpaqueBoxAndValidatesDevice(t *testing.T) {
	rec := &recordingPush{ch: make(chan pushCall, 4)}
	s, err := New(Config{
		Addr:        "127.0.0.1:0",
		HostKeyPath: t.TempDir() + "/host",
		Push:        rec,
	})
	if err != nil {
		t.Fatal(err)
	}

	adminKey := genTestKey(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	nodeKey := genTestKey(t)
	if _, err := s.Mesh.AddMember(room.ID, nodeKey, "workstation-a", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	iphoneKey := genTestKey(t)
	iphone, err := s.Mesh.AddDevice(room.ID, iphoneKey, "iphone")
	if err != nil {
		t.Fatal(err)
	}

	// Second room with a different device — node in room 1 must not target it.
	otherAdmin := genTestKey(t)
	otherRoom, err := s.Mesh.Store.CreateRoom(otherAdmin)
	if err != nil {
		t.Fatal(err)
	}
	otherDev, err := s.Mesh.AddDevice(otherRoom.ID, genTestKey(t), "other-phone")
	if err != nil {
		t.Fatal(err)
	}

	sess := connectPipeNode(t, s, nodeKey)

	// 1. Cross-room device is rejected.
	sendNotifyStream(t, sess, proto.NotifyMsg{
		Op:      proto.NotifyOp,
		Device:  otherDev.Name,
		Token:   "00112233",
		Payload: "b3RoZXI=",
	})

	// 2. Node-only member (not a device) is rejected.
	sendNotifyStream(t, sess, proto.NotifyMsg{
		Op:      proto.NotifyOp,
		Device:  "workstation-a",
		Token:   "00112233",
		Payload: "bm9kZQ==",
	})

	// 3. Valid device in the same room is forwarded verbatim without parsing Payload.
	const opaqueBox = "not-even-json-just-opaque-sealed-box-ciphertext=="
	sendNotifyStream(t, sess, proto.NotifyMsg{
		Op:      proto.NotifyOp,
		Device:  iphone.Name,
		Token:   "aabbccdd",
		Payload: opaqueBox,
	})

	select {
	case got := <-rec.ch:
		if got.token != "aabbccdd" || got.payload != opaqueBox {
			t.Fatalf("forwarded = %+v, want token=aabbccdd payload=%q", got, opaqueBox)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for forwarded push")
	}

	// Ensure neither rejected notify reached PushSender.
	rec.mu.Lock()
	count := len(rec.calls)
	rec.mu.Unlock()
	if count != 1 {
		t.Fatalf("push calls = %d, want 1", count)
	}
}

func TestServerNotifyInertWhenUnconfigured(t *testing.T) {
	s, err := New(Config{
		Addr:        "127.0.0.1:0",
		HostKeyPath: t.TempDir() + "/host",
	})
	if err != nil {
		t.Fatal(err)
	}
	adminKey := genTestKey(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	nodeKey := genTestKey(t)
	if _, err := s.Mesh.AddMember(room.ID, nodeKey, "workstation-a", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	iphone, err := s.Mesh.AddDevice(room.ID, genTestKey(t), "iphone")
	if err != nil {
		t.Fatal(err)
	}

	sess := connectPipeNode(t, s, nodeKey)
	// Must not panic when APNs is unconfigured.
	sendNotifyStream(t, sess, proto.NotifyMsg{
		Op:      proto.NotifyOp,
		Device:  iphone.Name,
		Token:   "aabbccdd",
		Payload: "c2VhbGVk",
	})
	// Give the handler a moment to finish cleanly.
	time.Sleep(50 * time.Millisecond)
}
