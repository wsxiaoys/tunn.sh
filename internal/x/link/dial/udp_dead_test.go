package dial

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

func TestUDPTransportDetectsAsyncCloseAndRebinds(t *testing.T) {
	t.Parallel()

	t.Run("transportDead-on-async-socket-close", func(t *testing.T) {
		t.Parallel()
		r := &runner{
			cfg: Config{Log: io.Discard},
			udpTransport: udpTransport{
				newSocket: func() (net.PacketConn, error) {
					return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				},
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		if r.transportDead() {
			t.Fatal("freshly initialized transport reported dead")
		}

		// Simulate OS invalidating the UDP socket (e.g. ENOTCONN) while ctx is live.
		_ = r.packetConn().Close()

		eventually(t, 2*time.Second, "transportDead becomes true after async socket close", r.transportDead)

		// Rebinding must install a live transport and clear transportDead.
		r.rebind(ctx)
		if r.transportDead() {
			t.Fatal("rebound transport still reported dead")
		}
	})

	t.Run("probeUpgrade-rebinds-dead-transport-on-relay", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		node := startTestNode(t, key, "", echoBackend)

		var binds atomic.Int32
		r := &runner{
			cfg: Config{
				Target:        "x",
				Log:           io.Discard,
				HeadStart:     100 * time.Millisecond,
				UpgradeWindow: 2 * time.Second,
				learnPeer: func(context.Context) (peer, error) {
					return peer{
						hostPub: pub,
						cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
					}, nil
				},
			},
			udpTransport: udpTransport{
				newSocket: func() (net.PacketConn, error) {
					binds.Add(1)
					return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				},
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()
		r.setPathTier(pathRelay)

		// Kill the underlying socket asynchronously (rebindNeeded stays false).
		_ = r.packetConn().Close()
		eventually(t, 2*time.Second, "transportDead after socket close", r.transportDead)

		w, err := r.probeUpgrade(ctx, false)
		if err != nil {
			t.Fatalf("probeUpgrade failed after dead transport: %v", err)
		}
		defer w.rw.Close()
		if w.kind != "direct" {
			t.Fatalf("probeUpgrade kind = %q, want direct", w.kind)
		}
		if got := binds.Load(); got < 2 {
			t.Fatalf("socket binds = %d, want >= 2 (rebound before racing)", got)
		}
	})

	t.Run("redial-rebinds-transport-that-died-during-learn", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		node := startTestNode(t, key, "", echoBackend)

		var binds atomic.Int32
		var r *runner
		r = &runner{
			transport: &prTransport{resp: proto.RelayResp{Error: "no peer relay"}},
			cfg: Config{
				Target:       "x",
				Log:          io.Discard,
				HeadStart:    100 * time.Millisecond,
				startRelayFn: func(context.Context, chan<- *winner) {},
				learnPeer: func(context.Context) (peer, error) {
					// Simulate the freshly-bound UDP socket dying while learn() is in flight.
					if pc := r.packetConn(); pc != nil {
						_ = pc.Close()
					}
					deadline := time.Now().Add(time.Second)
					for !r.transportDead() && time.Now().Before(deadline) {
						time.Sleep(5 * time.Millisecond)
					}
					return peer{
						hostPub: pub,
						cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}},
					}, nil
				},
			},
			udpTransport: udpTransport{
				newSocket: func() (net.PacketConn, error) {
					binds.Add(1)
					return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				},
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		conn, err := r.redial(ctx)
		if err != nil {
			t.Fatalf("redial failed after socket died during learn: %v", err)
		}
		defer conn.Close()
		// initUDP (1) + redial initial rebind (2) + rebind after learn (3).
		if got := binds.Load(); got < 3 {
			t.Fatalf("socket binds = %d, want >= 3 (rebound after dying during learn)", got)
		}
	})
}
