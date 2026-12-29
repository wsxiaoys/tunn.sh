package mesh

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

type lookupHookStore struct {
	store.Store
	mu    sync.Mutex
	hooks map[string]func()
}

func (s *lookupHookStore) setOnce(key string, fn func()) {
	s.mu.Lock()
	if s.hooks == nil {
		s.hooks = map[string]func(){}
	}
	s.hooks[key] = fn
	s.mu.Unlock()
}

func (s *lookupHookStore) Lookup(key string) (store.LookupResult, bool, error) {
	res, ok, err := s.Store.Lookup(key)
	s.mu.Lock()
	fn := s.hooks[key]
	delete(s.hooks, key)
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
	return res, ok, err
}

func TestMeshServeLookupToRegisterTOCTOU(t *testing.T) {
	t.Parallel()

	openTestNode := func(t *testing.T, m *Mesh, nodeKey string) (*yamux.Session, *yamux.Stream, *proto.Conn, <-chan error) {
		t.Helper()
		srvConn, cliConn := net.Pipe()
		serveDone := make(chan error, 1)
		go func() { serveDone <- m.Serve(srvConn, nodeKey, "") }()

		sess, err := yamux.Client(cliConn, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		st, err := sess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		ctrl := proto.NewConn(st)
		if err := ctrl.Send(proto.Msg{
			Type: proto.TypeHello, Version: proto.Version,
			Platform: "linux/amd64", Streams: []string{proto.StreamSSH},
		}); err != nil {
			t.Fatal(err)
		}
		return sess, st, ctrl, serveDone
	}

	t.Run("caller_revoked_between_lookup_and_register", func(t *testing.T) {
		t.Parallel()
		base, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		ownerKey, devBKey, nodeKey := newKey(t), newKey(t), newKey(t)
		room, err := base.CreateRoom(ownerKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := base.AddDevice(room.ID, devBKey, "dev-b"); err != nil {
			t.Fatal(err)
		}
		if _, err := base.AddNode(room.ID, nodeKey, "gpu"); err != nil {
			t.Fatal(err)
		}

		hs := &lookupHookStore{Store: base}
		m := New(hs)
		hs.setOnce(nodeKey, func() {
			if err := m.RemoveDevice(room.ID, "dev-b"); err != nil {
				t.Errorf("RemoveDevice: %v", err)
			}
		})

		sess, st, ctrl, serveDone := openTestNode(t, m, nodeKey)
		w, err := ctrl.Recv()
		if err != nil || w.Type != proto.TypeWelcome {
			t.Fatalf("Recv welcome = (%+v, %v)", w, err)
		}
		keys := w.AuthorizedKeys
		_ = st.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		for {
			msg, err := ctrl.Recv()
			if err != nil {
				break
			}
			if msg.Type == proto.TypeKeys {
				keys = msg.AuthorizedKeys
			}
		}
		if slices.ContainsFunc(keys, func(k string) bool { return strings.HasPrefix(k, devBKey) }) {
			t.Fatalf("revoked dev-b key remained in node AuthorizedKeys after Lookup->register TOCTOU")
		}
		_ = sess.Close()
		<-serveDone
	})

	t.Run("node_deleted_between_lookup_and_register", func(t *testing.T) {
		t.Parallel()
		base, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		ownerKey, nodeKey := newKey(t), newKey(t)
		room, err := base.CreateRoom(ownerKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := base.AddNode(room.ID, nodeKey, "gpu"); err != nil {
			t.Fatal(err)
		}

		hs := &lookupHookStore{Store: base}
		m := New(hs)
		hs.setOnce(nodeKey, func() {
			if err := m.RemoveNode(room.ID, "gpu"); err != nil {
				t.Errorf("RemoveNode: %v", err)
			}
		})

		_, st, ctrl, serveDone := openTestNode(t, m, nodeKey)
		_ = st.SetReadDeadline(time.Now().Add(2 * time.Second))
		msg, err := ctrl.Recv()
		if err == nil && msg.Type == proto.TypeWelcome {
			t.Fatalf("deleted node received TypeWelcome and became a zombie (HoldsNode=%v)", m.HoldsNode(room.ID, nodeKey))
		}
		if err == nil && msg.Type != proto.TypeError {
			t.Fatalf("deleted node received unexpected msg %+v", msg)
		}
		select {
		case serr := <-serveDone:
			if !errors.Is(serr, ErrMemberRevoke) {
				t.Fatalf("Serve err = %v, want ErrMemberRevoke", serr)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Serve did not terminate for deleted node (HoldsNode=%v)", m.HoldsNode(room.ID, nodeKey))
		}
		if m.HoldsNode(room.ID, nodeKey) {
			t.Fatal("deleted node still held in mesh")
		}
	})

	t.Run("room_closed_between_lookup_and_register", func(t *testing.T) {
		t.Parallel()
		base, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		ownerKey, nodeKey := newKey(t), newKey(t)
		room, err := base.CreateRoom(ownerKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := base.AddNode(room.ID, nodeKey, "gpu"); err != nil {
			t.Fatal(err)
		}

		hs := &lookupHookStore{Store: base}
		m := New(hs)
		hs.setOnce(nodeKey, func() {
			if err := m.CloseRoom(room.ID); err != nil {
				t.Errorf("CloseRoom: %v", err)
			}
		})

		_, st, ctrl, serveDone := openTestNode(t, m, nodeKey)
		_ = st.SetReadDeadline(time.Now().Add(2 * time.Second))
		msg, err := ctrl.Recv()
		if err == nil && msg.Type == proto.TypeWelcome {
			t.Fatalf("node in closed room received TypeWelcome")
		}
		select {
		case serr := <-serveDone:
			if !errors.Is(serr, ErrRoomClosed) {
				t.Fatalf("Serve err = %v, want ErrRoomClosed", serr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Serve did not terminate for closed room")
		}
		if m.HoldsNode(room.ID, nodeKey) {
			t.Fatal("node in closed room still held in mesh")
		}
	})

	t.Run("node_restricted_between_lookup_and_register", func(t *testing.T) {
		t.Parallel()
		base, err := store.Open("")
		if err != nil {
			t.Fatal(err)
		}
		ownerKey, nodeKey := newKey(t), newKey(t)
		room, err := base.CreateRoom(ownerKey)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := base.AddNode(room.ID, nodeKey, "gpu"); err != nil {
			t.Fatal(err)
		}

		hs := &lookupHookStore{Store: base}
		m := New(hs)
		m.SetSignalHandler(func(_ context.Context, _, _ string, _ io.ReadWriteCloser) {})
		hs.setOnce(nodeKey, func() {
			if _, err := m.SetNodeRestricted(room.ID, "gpu", true); err != nil {
				t.Errorf("SetNodeRestricted: %v", err)
			}
		})

		sess, _, ctrl, serveDone := openTestNode(t, m, nodeKey)
		w, err := ctrl.Recv()
		if err != nil || w.Type != proto.TypeWelcome {
			t.Fatalf("Recv welcome = (%+v, %v)", w, err)
		}
		if w.SignalStream {
			t.Fatal("restricted node got SignalStream=true after Lookup->register TOCTOU")
		}
		if w.SelfRestricted == nil || !*w.SelfRestricted {
			t.Fatalf("restricted node got SelfRestricted=%v, want true", w.SelfRestricted)
		}
		_ = sess.Close()
		<-serveDone
	})
}
