package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// relayAddr is a fake net.Addr for the caller's observed TCP source IP.
type relayAddr string

func (a relayAddr) Network() string { return "tcp" }
func (a relayAddr) String() string  { return string(a) }

// relaySession is an ssh.Session whose stdin carries the caller's RelayReq and
// whose stdout captures the RelayResp; RemoteAddr is its observed source.
type relaySession struct {
	ssh.Session
	pk   ssh.PublicKey
	addr net.Addr
	in   bytes.Buffer
	out  bytes.Buffer
	err  bytes.Buffer
}

func (f *relaySession) Read(p []byte) (int, error)  { return f.in.Read(p) }
func (f *relaySession) Write(p []byte) (int, error) { return f.out.Write(p) }
func (f *relaySession) Stderr() io.ReadWriter       { return &f.err }
func (f *relaySession) PublicKey() ssh.PublicKey    { return f.pk }
func (f *relaySession) RemoteAddr() net.Addr        { return f.addr }
func (f *relaySession) Close() error                { return nil }

// relayHello is a node hello advertising the relay kind with one srflx
// candidate, as a direct-listener node reports.
func relayHello(port int) proto.Msg {
	return proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64", HostKey: fakeNodeHostKey,
		Streams:    []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: port}}}
}

// serveRelayNode answers every StreamRelay with RelayControlResp{OK:true} and
// reports each RelayControl it read on ctrls (dropped when nil).
func serveRelayNode(sess *yamux.Session, ctrls chan<- proto.RelayControl) {
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			h, err := proto.ReadStreamHeader(st)
			if err != nil || h.Kind != proto.StreamRelay {
				st.Close()
				continue
			}
			var c proto.RelayControl
			if err := proto.ReadRelayLine(st, &c); err != nil {
				st.Close()
				continue
			}
			if ctrls != nil {
				select {
				case ctrls <- c:
				default:
				}
			}
			_ = proto.WriteRelayLine(st, proto.RelayControlResp{OK: true})
			st.Close()
		}
	}()
}

// readRelayResp decodes the one JSON line the caller captured.
func readRelayResp(t *testing.T, f *relaySession) proto.RelayResp {
	t.Helper()
	var resp proto.RelayResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(f.out.String())), &resp); err != nil {
		t.Fatalf("relay response %q: %v", f.out.String(), err)
	}
	return resp
}

// An authorized caller relays to a same-edge target through a same-edge relay:
// the server signals both R and B over StreamRelay and returns one offer whose
// token is the one R armed for the caller.
func TestCmdRelaySameEdge(t *testing.T) {
	s, room, adminPK := punchServer(t)
	targetKey, relayKey := testKey(t), testKey(t)
	if _, err := s.Mesh.AddMember(room, targetKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddMember(room, relayKey, "relay", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	sessB, _ := connectNodeTunnel(t, s, targetKey, relayHello(40001))
	sessR, _ := connectNodeTunnel(t, s, relayKey, relayHello(40002))
	bCtrls, rCtrls := make(chan proto.RelayControl, 4), make(chan proto.RelayControl, 4)
	serveRelayNode(sessB, bCtrls)
	serveRelayNode(sessR, rCtrls)
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	caller := &relaySession{pk: adminPK, addr: relayAddr("198.51.100.5:50000")}
	if err := proto.WriteRelayLine(&caller.in, proto.RelayReq{Version: 1,
		Candidates: []proto.Candidate{{Type: "srflx", Host: "198.51.100.5", Port: 51000}}}); err != nil {
		t.Fatal(err)
	}
	if code := s.cmdRelay(caller, []string{"gpu"}); code != 0 {
		t.Fatalf("cmdRelay = %d, stderr %s", code, caller.err.String())
	}
	resp := readRelayResp(t, caller)
	if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" || resp.Relays[0].Token == "" {
		t.Fatalf("RelayResp = %+v", resp)
	}
	if resp.Relays[0].HostKey != fakeNodeHostKey || len(resp.Relays[0].Candidates) != 1 {
		t.Fatalf("offer = %+v; want the relay's host key and candidates", resp.Relays[0])
	}

	rCtrl := <-rCtrls
	if rCtrl.Role != "relay" || rCtrl.TokenA != resp.Relays[0].Token || rCtrl.TokenB == "" ||
		len(rCtrl.PeerACands) != 1 || len(rCtrl.PeerBCands) != 1 {
		t.Fatalf("R control = %+v", rCtrl)
	}
	bCtrl := <-bCtrls
	if bCtrl.Role != "target" || bCtrl.Token != rCtrl.TokenB || bCtrl.RelayHostKey != fakeNodeHostKey || len(bCtrl.RelayCands) != 1 {
		t.Fatalf("B control = %+v", bCtrl)
	}
}

// A caller on one edge relays through a relay and target another edge holds:
// both StreamRelay streams are spliced across the inter-edge path.
func TestCmdRelayCrossEdge(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := newRedisServer(t, mr, freeEdgeAddr(t)), newRedisServer(t, mr, freeEdgeAddr(t))
	adminPK, adminKey := sessionKeyPair(t)
	room, err := a.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	targetKey, relayKey := testKey(t), testKey(t)
	if _, err := a.Mesh.AddMember(room.ID, targetKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Mesh.AddMember(room.ID, relayKey, "relay", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	sessB, _ := connectNodeTunnel(t, a, targetKey, relayHello(40001))
	sessR, _ := connectNodeTunnel(t, a, relayKey, relayHello(40002))
	bCtrls, rCtrls := make(chan proto.RelayControl, 4), make(chan proto.RelayControl, 4)
	serveRelayNode(sessB, bCtrls)
	serveRelayNode(sessR, rCtrls)
	waitFor(t, "leases registered", func() bool {
		return leaseIn(t, mr, relayKey)["edge_id"] != nil && leaseIn(t, mr, targetKey)["edge_id"] != nil
	})
	// B's presence view must show both of A's nodes before a pick can see them.
	waitFor(t, "b sees the nodes", func() bool { return len(b.Mesh.Online(room.ID)) == 2 })

	caller := &relaySession{pk: adminPK, addr: relayAddr("198.51.100.5:50000")}
	if err := proto.WriteRelayLine(&caller.in, proto.RelayReq{Version: 1}); err != nil {
		t.Fatal(err)
	}
	if code := b.cmdRelay(caller, []string{"gpu"}); code != 0 {
		t.Fatalf("cmdRelay = %d, stderr %s", code, caller.err.String())
	}
	resp := readRelayResp(t, caller)
	if !resp.OK || len(resp.Relays) != 1 || resp.Relays[0].Name != "relay" || resp.Relays[0].Token == "" {
		t.Fatalf("cross-edge RelayResp = %+v", resp)
	}
	if rCtrl := <-rCtrls; rCtrl.Role != "relay" || rCtrl.TokenA != resp.Relays[0].Token {
		t.Fatalf("R control = %+v", rCtrl)
	}
	if bCtrl := <-bCtrls; bCtrl.Role != "target" {
		t.Fatalf("B control = %+v", bCtrl)
	}
}

// relay fails cleanly — a non-zero exit for an unauthorized caller and a
// missing argument, a fast OK:false for a room with no eligible relay.
func TestCmdRelayErrors(t *testing.T) {
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddMember(room, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	// The only node serves ssh, not relay: nothing to pick.
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	caller := &relaySession{pk: adminPK, addr: relayAddr("198.51.100.5:50000")}
	if err := proto.WriteRelayLine(&caller.in, proto.RelayReq{}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if code := s.cmdRelay(caller, []string{"gpu"}); code != 0 {
		t.Fatalf("cmdRelay = %d, stderr %s", code, caller.err.String())
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("no in-room relay room took %v; want a fast error", d)
	}
	if resp := readRelayResp(t, caller); resp.OK || !strings.Contains(resp.Error, "no peer relay available") {
		t.Fatalf("no in-room relay RelayResp = %+v", resp)
	}

	strangerPK, _ := sessionKeyPair(t)
	stranger := &relaySession{pk: strangerPK, addr: relayAddr("198.51.100.6:50001")}
	if code := s.cmdRelay(stranger, []string{"gpu"}); code == 0 {
		t.Fatal("relay by a key in no room succeeded")
	}
	if !strings.Contains(stranger.err.String(), mesh.ErrDenied.Error()) {
		t.Fatalf("denied stderr = %q", stranger.err.String())
	}

	if code := s.cmdRelay(caller, nil); code != 2 {
		t.Fatalf("relay with no args = %d, want 2", code)
	}
}

// A relay node that accepts the stream and never answers does not pin it: the
// exchange is bounded by relayTimeout and the node stream is torn down.
func TestCmdRelayTimeoutCleanup(t *testing.T) {
	old := relayTimeout
	relayTimeout = 100 * time.Millisecond
	defer func() { relayTimeout = old }()

	s, room, adminPK := punchServer(t)
	targetKey, relayKey := testKey(t), testKey(t)
	if _, err := s.Mesh.AddMember(room, targetKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddMember(room, relayKey, "relay", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, targetKey, relayHello(40001))
	sessR, _ := connectNodeTunnel(t, s, relayKey, relayHello(40002))

	tornDown := make(chan struct{})
	go func() {
		st, err := sessR.AcceptStream()
		if err != nil {
			close(tornDown)
			return
		}
		if _, err := proto.ReadStreamHeader(st); err != nil {
			st.Close()
			close(tornDown)
			return
		}
		var c proto.RelayControl
		_ = proto.ReadRelayLine(st, &c)
		_, _ = io.Copy(io.Discard, st) // read the control, never answer
		close(tornDown)
	}()
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	caller := &relaySession{pk: adminPK, addr: relayAddr("198.51.100.5:50000")}
	if err := proto.WriteRelayLine(&caller.in, proto.RelayReq{}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if code := s.cmdRelay(caller, []string{"gpu"}); code != 0 {
		t.Fatalf("cmdRelay = %d, stderr %s", code, caller.err.String())
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("cmdRelay blocked %v; want it bounded by relayTimeout", d)
	}
	if resp := readRelayResp(t, caller); resp.OK {
		t.Fatalf("RelayResp = %+v; want not ok after a silent relay", resp)
	}
	select {
	case <-tornDown:
	case <-time.After(time.Second):
		t.Fatal("the node's relay stream was not torn down on timeout")
	}
}
