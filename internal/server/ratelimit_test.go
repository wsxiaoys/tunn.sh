package server

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
)

// Config's NodeRate and NodeBurst shape a node's data streams in
// aggregate: the burst passes at once, a second session to the same node
// shares the depleted bucket, a different node has its own bucket, and closing
// one stream mid-transfer ends promptly without affecting another stream on
// the same node.
func TestNodeRateFromConfig(t *testing.T) {
	t.Parallel()
	const bytesPerSec, burst, payload = 200_000, 10_000, 60_000
	s, err := New(Config{HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh",
		NodeRate: bytesPerSec, NodeBurst: burst})
	if err != nil {
		t.Fatal(err)
	}
	if s.Mesh.NodeRate != bytesPerSec || s.Mesh.NodeBurst != burst {
		t.Fatalf("mesh rate/burst = %d/%d; want %d/%d", s.Mesh.NodeRate, s.Mesh.NodeBurst, bytesPerSec, burst)
	}
	admin, gpu, box := testKey(t), testKey(t), testKey(t)
	room, err := s.Mesh.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, gpu, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, box, "box"); err != nil {
		t.Fatal(err)
	}
	gpuNode := connectFakeNode(t, s, gpu)
	boxNode := connectFakeNode(t, s, box)
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })

	serveNode := func(node *yamux.Session) (received chan int64, burstSeen, firstRead chan struct{}) {
		received = make(chan int64, 8)
		burstSeen = make(chan struct{}, 8)
		firstRead = make(chan struct{}, 16)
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
					readSignalled := false
					buf := make([]byte, 4096)
					for {
						k, err := st.Read(buf)
						if k > 0 {
							if !readSignalled {
								readSignalled = true
								select {
								case firstRead <- struct{}{}:
								default:
								}
							}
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
		return received, burstSeen, firstRead
	}
	gpuRecv, gpuBurst, gpuRead := serveNode(gpuNode)
	boxRecv, _, _ := serveNode(boxNode)

	relayTo := func(host string) (caller net.Conn, ended chan struct{}) {
		tg, err := s.Mesh.Resolve(admin, mesh.TargetHost(host))
		if err != nil {
			t.Fatal(err)
		}
		st, err := s.Mesh.Open(context.Background(), tg, proto.StreamSSH)
		if err != nil {
			t.Fatal(err)
		}
		caller, edge := net.Pipe()
		ended = make(chan struct{})
		go func() { st.Relay(edge, nil); close(ended) }()
		return caller, ended
	}

	// 1. First session to gpu spends the burst immediately, then paces at bytesPerSec.
	caller, _ := relayTo("gpu")
	start := time.Now()
	if _, err := caller.Write(make([]byte, payload)); err != nil {
		t.Fatal(err)
	}
	caller.Close()
	if n := <-gpuRecv; n != payload {
		t.Fatalf("gpu received %d bytes; want %d", n, payload)
	}
	<-gpuBurst
	d := time.Since(start)
	want := time.Duration(payload-burst) * time.Second / bytesPerSec
	t.Logf("gpu session 1: %d bytes in %s (want ≈ %s)", payload, d.Round(time.Millisecond), want)
	if d < want*8/10 || d > want*4 {
		t.Fatalf("gpu session 1 took %s; want ≈ %s", d, want)
	}

	// 2. Second session to gpu immediately after shares the depleted bucket
	// (no fresh burst): sending payload takes payload/bytesPerSec, not (payload-burst)/bytesPerSec.
	caller2, _ := relayTo("gpu")
	start = time.Now()
	if _, err := caller2.Write(make([]byte, payload)); err != nil {
		t.Fatal(err)
	}
	caller2.Close()
	if n := <-gpuRecv; n != payload {
		t.Fatalf("gpu session 2 received %d bytes; want %d", n, payload)
	}
	<-gpuBurst
	d2 := time.Since(start)
	wantFull := time.Duration(payload) * time.Second / bytesPerSec
	t.Logf("gpu session 2 (depleted): %d bytes in %s (want ≈ %s)", payload, d2.Round(time.Millisecond), wantFull)
	if d2 < wantFull*8/10 || d2 > wantFull*4 {
		t.Fatalf("gpu session 2 took %s; want ≈ %s (shared depleted bucket)", d2, wantFull)
	}

	// 3. A session to a different node (box) has its own fresh bucket even while
	// gpu's bucket is depleted.
	boxCaller, _ := relayTo("box")
	start = time.Now()
	if _, err := boxCaller.Write(make([]byte, burst)); err != nil {
		t.Fatal(err)
	}
	boxCaller.Close()
	if n := <-boxRecv; n != burst {
		t.Fatalf("box received %d bytes; want %d", n, burst)
	}
	if db := time.Since(start); db > 100*time.Millisecond {
		t.Fatalf("box burst-sized write took %s; want own unshaped bucket", db)
	}

	// 4. Closing one stream mid-transfer on gpu ends promptly without affecting
	// another active stream on gpu.
	for len(gpuRead) > 0 {
		<-gpuRead
	}
	cA, endedA := relayTo("gpu")
	cB, endedB := relayTo("gpu")
	go cA.Write(make([]byte, payload*4)) // ~1.2s at this rate
	errB := make(chan error, 1)
	go func() {
		_, err := cB.Write(make([]byte, payload/2))
		cB.Close()
		errB <- err
	}()
	select {
	case <-gpuRead:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gpu stream to begin transferring")
	}
	start = time.Now()
	cA.Close()
	select {
	case <-endedA:
		t.Logf("closed stream A ended %s after caller closed", time.Since(start).Round(time.Millisecond))
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("stream A still waiting on limiter %s after caller closed", time.Since(start))
	}
	if err := <-errB; err != nil {
		t.Fatalf("sibling stream B write failed after stream A closed: %v", err)
	}
	select {
	case <-endedB:
	case <-time.After(2 * time.Second):
		t.Fatal("sibling stream B did not finish")
	}
	// Drain the two gpuRecv values (stream A partial + stream B full).
	gotA, gotB := <-gpuRecv, <-gpuRecv
	if gotA != payload/2 && gotB != payload/2 {
		t.Fatalf("neither stream delivered full stream B payload (%d, %d; want one == %d)", gotA, gotB, payload/2)
	}
}
