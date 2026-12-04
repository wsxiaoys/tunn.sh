package mesh

import (
	"net"
	"slices"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func TestNodeOpenedNotifyStreamDispatch(t *testing.T) {
	f := newFixture(t)
	type gotNotify struct {
		room, nodeKey string
		msg           proto.NotifyMsg
	}
	ch := make(chan gotNotify, 1)
	f.m.Notify = func(roomID, nodeKey string, st net.Conn) {
		defer st.Close()
		msg, err := proto.ReadNotifyLine(st)
		if err != nil {
			t.Errorf("ReadNotifyLine: %v", err)
			return
		}
		ch <- gotNotify{room: roomID, nodeKey: nodeKey, msg: msg}
	}

	n := connectHello(t, f.m, f.mac, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamNotify, "bogus"},
	})
	waitOnline(t, f.m, f.room, 1)

	// cleanStreams keeps StreamNotify and drops unknown kinds.
	online := f.m.Online(f.room)
	if len(online) != 1 || !slices.Contains(online[0].Kinds, proto.StreamNotify) {
		t.Fatalf("online kinds = %v, want %q kept", online[0].Kinds, proto.StreamNotify)
	}
	if slices.Contains(online[0].Kinds, "bogus") {
		t.Fatalf("online kinds kept bogus: %v", online[0].Kinds)
	}

	// welcome carries room devices (at least the room creator).
	if len(n.w.Devices) != 1 || n.w.Devices[0].Key != f.admin {
		t.Fatalf("welcome devices = %+v, want creator device", n.w.Devices)
	}

	// Adding an app device pushes updated Devices on the control stream.
	appKey := newKey(t)
	appMem, err := f.m.AddDevice(f.room, appKey, "iphone")
	if err != nil {
		t.Fatal(err)
	}
	keysMsg, err := n.ctrl.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if keysMsg.Type != proto.TypeKeys || len(keysMsg.Devices) != 2 {
		t.Fatalf("keys msg devices = %+v, want 2 devices", keysMsg.Devices)
	}

	// Node opens a StreamNotify stream and writes one NotifyMsg line.
	st, err := n.sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	want := proto.NotifyMsg{
		Op:      proto.NotifyOp,
		Device:  appMem.Name,
		Token:   "deadbeef01",
		Payload: "c2VhbGVk",
	}
	if err := proto.WriteStreamHeader(st, proto.StreamNotify); err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteNotifyLine(st, want); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	select {
	case got := <-ch:
		if got.room != f.room || got.nodeKey != f.mac || got.msg != want {
			t.Fatalf("notify = %+v, want room=%q node=%q msg=%+v", got, f.room, f.mac, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Notify seam")
	}

	// An unknown node-opened stream kind is closed cleanly without dropping the tunnel.
	bad, err := n.sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	_ = proto.WriteStreamHeader(bad, "unknown-kind")
	buf := make([]byte, 1)
	_ = bad.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := bad.Read(buf); err == nil {
		t.Fatal("expected unknown stream kind to be closed")
	}
	_ = bad.Close()

	// Removing the device drops it from Devices in the next keys push.
	if err := f.m.RemoveMember(f.room, appMem.Name); err != nil {
		t.Fatal(err)
	}
	keysMsg, err = n.ctrl.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if len(keysMsg.Devices) != 1 || keysMsg.Devices[0].Key != f.admin {
		t.Fatalf("devices after revoke = %+v", keysMsg.Devices)
	}
	_ = store.KindApp
}
