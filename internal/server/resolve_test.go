package server

import (
	"encoding/json"
	"strings"
	"testing"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

// TestResolveInfo verifies `signal` resolve: authorized candidate resolution
// (bare and `.tunn` suffix, empty candidate list, legacy plus-form rejection),
// access denial (self-resolve and stranger key), offline/unknown node errors,
// and empty-target rejection.
func TestResolveInfo(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	_, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}
	_, gpuKey := sessionKeyPair(t)
	boxKey := testKey(t)
	for _, n := range []struct{ key, name string }{
		{gpuKey, "gpu"},
		{boxKey, "box"},
		{testKey(t), "cpu"}, // stays offline
	} {
		if _, err := s.Mesh.AddNode(room.ID, n.key, n.name); err != nil {
			t.Fatal(err)
		}
	}
	connectNodeHello(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch},
		HostKey:    "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGpuHostKeyForTests",
		NAT:        "cone",
		Candidates: []link.Candidate{{Type: "host", Host: "192.168.1.20", Port: 2222}}})
	connectNodeHello(t, s, boxKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })

	resolve := func(key, target string) proto.SignalResp {
		return s.handleSignalOne(t.Context(), key, "", proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: target})
	}

	t.Run("authorized", func(t *testing.T) {
		resp := resolve(adminKey, "gpu")
		if !resp.OK {
			t.Fatalf("resolve gpu = %+v", resp)
		}
		var out resolveOutput
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			t.Fatal(err)
		}
		if out.Name != "gpu" || out.HostKey != "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGpuHostKeyForTests" ||
			out.NAT != "cone" || len(out.Streams) != 2 || out.Streams[0] != proto.StreamSSH || out.Streams[1] != proto.StreamPunch ||
			len(out.Candidates) != 1 ||
			out.Candidates[0] != (link.Candidate{Type: "host", Host: "192.168.1.20", Port: 2222}) {
			t.Fatalf("resolve gpu = %+v", out)
		}

		// The `.tunn` suffixed form answers the same.
		resp = resolve(adminKey, "gpu.tunn")
		if !resp.OK || !strings.Contains(string(resp.Payload), `"name":"gpu"`) || !strings.Contains(string(resp.Payload), `192.168.1.20`) {
			t.Fatalf("suffixed resolve = %+v, payload = %s", resp, resp.Payload)
		}

		// Legacy plus-prefixed forms are rejected.
		for _, bad := range []string{"tunn.sh+gpu", "node+gpu"} {
			if r := resolve(adminKey, bad); r.OK || r.Code != link.ErrCodeBadTarget {
				t.Fatalf("resolve %q = %+v, want bad_target error", bad, r)
			}
		}

		// A node reporting no candidates encodes an empty list, not null, with served streams.
		resp = resolve(adminKey, "box")
		if !resp.OK {
			t.Fatalf("resolve box = %+v", resp)
		}
		wantBox := `{"name":"box","candidates":[],"streams":["ssh"],"caller_fp":"` + store.KeyFingerprint(adminKey) + `"}`
		if got := string(resp.Payload); got != wantBox {
			t.Fatalf("empty candidates output = %s, want %s", got, wantBox)
		}
	})

	t.Run("denied", func(t *testing.T) {
		if r := resolve(gpuKey, "gpu"); r.OK || !strings.Contains(r.Error, mesh.ErrDenied.Error()) {
			t.Fatalf("self-resolve = %+v, want denied", r)
		}

		_, strangerKey := sessionKeyPair(t)
		if r := resolve(strangerKey, "gpu"); r.OK || r.Code != link.ErrCodeDenied {
			t.Fatalf("stranger resolve = %+v, want denied", r)
		}
	})

	t.Run("offline_and_unknown", func(t *testing.T) {
		if r := resolve(adminKey, "cpu"); r.OK || !strings.Contains(r.Error, mesh.ErrOffline.Error()) {
			t.Fatalf("offline resolve = %+v, want offline", r)
		}

		if r := resolve(adminKey, "nope"); r.OK || !strings.Contains(r.Error, mesh.ErrUnknownNode.Error()) {
			t.Fatalf("unknown resolve = %+v, want unknown", r)
		}
	})

	t.Run("empty_target", func(t *testing.T) {
		if r := resolve(adminKey, ""); r.OK || r.Code != link.ErrCodeBadTarget {
			t.Fatalf("resolve empty target = %+v, want bad_target", r)
		}
	})
}
