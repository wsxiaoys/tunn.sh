package server

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// Config's SessionRate and SessionBurst shape a session's node stream: the
// burst passes at once, the rest at the rate, and a session closed while
// it waits on its limiter ends at once.
func TestSessionRateFromConfig(t *testing.T) {
	t.Parallel()
	const bytesPerSec, burst, payload = 200_000, 4_000, 54_000
	s, err := New(Config{HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh",
		SessionRate: bytesPerSec, SessionBurst: burst})
	if err != nil {
		t.Fatal(err)
	}
	if s.Mesh.SessionRate != bytesPerSec || s.Mesh.SessionBurst != burst {
		t.Fatalf("mesh rate/burst = %d/%d; want %d/%d", s.Mesh.SessionRate, s.Mesh.SessionBurst, bytesPerSec, burst)
	}
	admin, gpu := testKey(t), testKey(t)
	room, err := s.Mesh.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddMember(room.ID, gpu, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	node := connectFakeNode(t, s, gpu)
	waitFor(t, "node online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })
	received := make(chan int64, 2)
	burstSeen := make(chan struct{}, 2)
	go func() {
		for {
			st, err := node.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				if _, err := proto.ReadStreamHeader(st); err != nil {
					return
				}
				var n int64
				signalled := false
				buf := make([]byte, 4096)
				for {
					k, err := st.Read(buf)
					if k > 0 {
						n += int64(k)
						if !signalled && n >= burst {
							signalled = true
							burstSeen <- struct{}{}
						}
					}
					if err != nil {
						break
					}
				}
				received <- n
				st.Close()
			}()
		}
	}()
	relay := func() (caller net.Conn, ended chan struct{}) {
		tg, err := s.Mesh.Resolve(admin, mesh.TargetHost("gpu"))
		if err != nil {
			t.Fatal(err)
		}
		st, err := s.Mesh.Open(tg, proto.StreamSSH)
		if err != nil {
			t.Fatal(err)
		}
		caller, edge := net.Pipe()
		ended = make(chan struct{})
		go func() { st.Relay(edge, nil); close(ended) }()
		return caller, ended
	}

	caller, _ := relay()
	start := time.Now()
	if _, err := caller.Write(make([]byte, payload)); err != nil {
		t.Fatal(err)
	}
	caller.Close()
	if n := <-received; n != payload {
		t.Fatalf("node received %d bytes; want %d", n, payload)
	}
	<-burstSeen
	d := time.Since(start)
	want := time.Duration(payload-burst) * time.Second / bytesPerSec
	t.Logf("%d bytes in %s at %d B/s after a %d byte burst (want ≈ %s)", payload, d.Round(time.Millisecond), bytesPerSec, burst, want)
	if d < want*8/10 || d > want*4 {
		t.Fatalf("%d bytes took %s; want ≈ %s", payload, d, want)
	}

	// A session closed mid-transfer, waiting on its empty bucket, ends at once.
	caller, ended := relay()
	go caller.Write(make([]byte, payload*2)) // ~500 ms at this rate
	select {
	case <-burstSeen:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for burst bytes on node")
	}
	start = time.Now()
	caller.Close()
	select {
	case <-ended:
		t.Logf("relay ended %s after the caller closed", time.Since(start).Round(time.Millisecond))
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("relay still waiting on its limiter %s after the caller closed", time.Since(start))
	}
}
