package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// signalSession is an ssh.Session whose stdin carries pipelined SignalReq lines
// and whose stdout captures the SignalResp lines. RemoteAddr and Context are
// stubbed so cmdSignal can read the caller's IP and session context.
type signalSession struct {
	ssh.Session
	pk   ssh.PublicKey
	in   bytes.Buffer
	out  bytes.Buffer
	err  bytes.Buffer
	addr net.Addr
}

func (f *signalSession) Read(p []byte) (int, error)  { return f.in.Read(p) }
func (f *signalSession) Write(p []byte) (int, error) { return f.out.Write(p) }
func (f *signalSession) Stderr() io.ReadWriter       { return &f.err }
func (f *signalSession) PublicKey() ssh.PublicKey    { return f.pk }
func (f *signalSession) RemoteAddr() net.Addr        { return f.addr }
func (f *signalSession) Close() error                { return nil }

// writeSignalReq appends one request line to the session's stdin.
func (f *signalSession) writeSignalReq(t *testing.T, req proto.SignalReq) {
	t.Helper()
	if err := proto.WriteSignalReq(&f.in, req); err != nil {
		t.Fatal(err)
	}
}

// readSignalResps decodes every response line the session wrote.
func (f *signalSession) readSignalResps(t *testing.T) []proto.SignalResp {
	t.Helper()
	var out []proto.SignalResp
	r := bytes.NewReader(f.out.Bytes())
	for {
		var resp proto.SignalResp
		err := proto.ReadSignalResp(r, &resp)
		if err != nil {
			break
		}
		out = append(out, resp)
	}
	return out
}

// serveSlowPunchNode answers each punch stream after delay, so a test can prove
// cmdSignal runs two pipelined punches concurrently (one delay total) rather
// than serially (two).
func serveSlowPunchNode(sess *yamux.Session, delay time.Duration) {
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			// Answer each stream in its own goroutine: the node serves the
			// relay's concurrent punches in parallel, so a serial sleep here
			// would measure the fake, not the relay.
			go func(st net.Conn) {
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamPunch {
					st.Close()
					return
				}
				var req proto.PunchReq
				if err := proto.ReadPunchLine(st, &req); err != nil {
					st.Close()
					return
				}
				time.Sleep(delay)
				_ = proto.WritePunchLine(st, proto.PunchResp{OK: true, HostKey: fakeNodeHostKey})
				st.Close()
			}(st)
		}
	}()
}

// cmdSignal serves a multiplexed session: two pipelined punches run concurrently
// (the whole exchange costs ~one node delay, not two), a resolve returns the
// node's metadata, a relay with no eligible relay answers the fast application
// error, and an unknown op is rejected — all matched by id.
func TestCmdSignalMultiplexes(t *testing.T) {
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddMember(room, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	nodeSess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey})
	const delay = 200 * time.Millisecond
	serveSlowPunchNode(nodeSess, delay)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	caller := &signalSession{pk: adminPK}
	punchPayload, _ := json.Marshal(proto.PunchReq{Token: "tok", Version: 1})
	relayPayload, _ := json.Marshal(proto.RelayReq{})
	caller.writeSignalReq(t, proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	caller.writeSignalReq(t, proto.SignalReq{ID: 2, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	caller.writeSignalReq(t, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"})
	caller.writeSignalReq(t, proto.SignalReq{ID: 4, Op: proto.SignalOpRelay, Target: "gpu", Payload: relayPayload})
	caller.writeSignalReq(t, proto.SignalReq{ID: 5, Op: "bogus", Target: "gpu"})

	start := time.Now()
	if code := s.cmdSignalWith(context.Background(), caller); code != 0 {
		t.Fatalf("cmdSignal = %d, stderr %s", code, caller.err.String())
	}
	elapsed := time.Since(start)
	if elapsed > delay*17/10 {
		t.Fatalf("two pipelined punches took %v; want ~one node delay (%v), i.e. concurrent not serial", elapsed, delay)
	}

	resps := caller.readSignalResps(t)
	byID := map[uint64]proto.SignalResp{}
	for _, r := range resps {
		byID[r.ID] = r
	}
	if len(byID) != 5 {
		t.Fatalf("got %d responses, want 5: %+v", len(byID), resps)
	}
	for _, id := range []uint64{1, 2} {
		if r, ok := byID[id]; !ok || !r.OK {
			t.Fatalf("punch %d response = %+v", id, r)
		} else {
			var pr proto.PunchResp
			if err := json.Unmarshal(r.Payload, &pr); err != nil || !pr.OK || pr.HostKey != fakeNodeHostKey {
				t.Fatalf("punch %d payload = %s (%v)", id, r.Payload, err)
			}
		}
	}
	if r := byID[3]; !r.OK {
		t.Fatalf("resolve response = %+v", r)
	} else {
		var info proto.ResolveInfo
		if err := json.Unmarshal(r.Payload, &info); err != nil || info.Name != "gpu" {
			t.Fatalf("resolve payload = %s (%v)", r.Payload, err)
		}
	}
	if r := byID[4]; !r.OK {
		t.Fatalf("relay response = %+v", r)
	} else {
		var rr proto.RelayResp
		if err := json.Unmarshal(r.Payload, &rr); err != nil || rr.OK || !strings.Contains(rr.Error, "no peer relay available") {
			t.Fatalf("relay payload = %s (%v)", r.Payload, err)
		}
	}
	if r := byID[5]; r.OK || !strings.Contains(r.Error, "unknown signal op") {
		t.Fatalf("unknown op response = %+v", r)
	}
}

// An unknown target is an application error on its own id, leaving the session
// usable for a following good request.
func TestCmdSignalAppErrorIsPerRequest(t *testing.T) {
	s, _, adminPK := punchServer(t)
	caller := &signalSession{pk: adminPK}
	caller.writeSignalReq(t, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "nope"})
	caller.writeSignalReq(t, proto.SignalReq{ID: 2, Op: "bogus"})
	if code := s.cmdSignalWith(context.Background(), caller); code != 0 {
		t.Fatalf("cmdSignal = %d", code)
	}
	resps := caller.readSignalResps(t)
	if len(resps) != 2 {
		t.Fatalf("got %d responses", len(resps))
	}
	for _, r := range resps {
		if r.OK || r.Error == "" {
			t.Fatalf("response %d = %+v, want a per-request error", r.ID, r)
		}
	}
}

// Closing the caller's stdin (EOF) ends the signal session cleanly.
func TestCmdSignalEOFExits(t *testing.T) {
	s, _, adminPK := punchServer(t)
	caller := &signalSession{pk: adminPK}
	// No requests: an immediately-EOF session returns 0.
	done := make(chan int, 1)
	go func() { done <- s.cmdSignalWith(context.Background(), caller) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("cmdSignal = %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("cmdSignal did not return on EOF")
	}
}
