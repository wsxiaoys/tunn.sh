package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
)

func TestHappyEyeballs_MixedFamilyStaggersIPv4(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"launchWANDirect", "directTrack"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			pub := key.Public().(ed25519.PublicKey)
			r := newProbeRunner(t, 0)

			var (
				mu       sync.Mutex
				starts   = map[string]time.Time{}
				v6Called = make(chan struct{})
				v4Called = make(chan struct{})
			)
			r.dialFn = func(ctx context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
				ua := addr.(*net.UDPAddr)
				host := ua.IP.String()
				mu.Lock()
				starts[host] = time.Now()
				mu.Unlock()
				if ua.IP.To4() == nil {
					close(v6Called)
					// Hold IPv6 open longer than happyEyeballsDelay so IPv4 fires via timer.
					<-ctx.Done()
					return nil, ctx.Err()
				}
				close(v4Called)
				return nil, errors.New("probe done")
			}

			cands := []proto.Candidate{
				{Type: "host", Host: "2001:db8::1", Port: 4433},
				{Type: "host", Host: "198.51.100.1", Port: 4433},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			tlsx := pinTLSDirect(pub, "tok-he", 0)
			run := r.newRace()
			ch := make(chan *winner, 2)

			if mode == "launchWANDirect" {
				cnt := newCounter()
				r.launchWANDirect(ctx, cands, ch, "tok-he", tlsx, cnt, run)
			} else {
				carry := make(chan *winner, 1)
				go r.directTrack(ctx, cands, "tok-he", tlsx, run, ch, carry, nil)
			}

			select {
			case <-v6Called:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("IPv6 probe did not start immediately")
			}
			select {
			case <-v4Called:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("IPv4 probe did not start after Happy Eyeballs delay")
			}
			cancel()

			mu.Lock()
			t6 := starts["2001:db8::1"]
			t4 := starts["198.51.100.1"]
			mu.Unlock()
			diff := t4.Sub(t6)
			// Allow slight timer jitter below 50ms on loaded CI, but ensure IPv4
			// clearly waited for the stagger window rather than starting at t=0.
			if diff < happyEyeballsDelay-15*time.Millisecond {
				t.Fatalf("IPv4 started too early after IPv6: diff=%v (want ~%v)", diff, happyEyeballsDelay)
			}
		})
	}
}

func TestHappyEyeballs_FastIPv6FailureCancelsStagger(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"launchWANDirect", "directTrack"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			pub := key.Public().(ed25519.PublicKey)
			r := newProbeRunner(t, 0)

			var (
				mu       sync.Mutex
				starts   = map[string]time.Time{}
				v4Called = make(chan struct{})
			)
			r.dialFn = func(ctx context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
				ua := addr.(*net.UDPAddr)
				host := ua.IP.String()
				mu.Lock()
				starts[host] = time.Now()
				mu.Unlock()
				if ua.IP.To4() == nil {
					// Simulate immediate ENETUNREACH on IPv6.
					return nil, syscall.ENETUNREACH
				}
				close(v4Called)
				return nil, errors.New("probe done")
			}

			cands := []proto.Candidate{
				{Type: "host", Host: "2001:db8::2", Port: 4433},
				{Type: "host", Host: "198.51.100.2", Port: 4433},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			tlsx := pinTLSDirect(pub, "tok-he-fast", 0)
			run := r.newRace()
			ch := make(chan *winner, 2)

			if mode == "launchWANDirect" {
				cnt := newCounter()
				r.launchWANDirect(ctx, cands, ch, "tok-he-fast", tlsx, cnt, run)
			} else {
				carry := make(chan *winner, 1)
				go r.directTrack(ctx, cands, "tok-he-fast", tlsx, run, ch, carry, nil)
			}

			select {
			case <-v4Called:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("IPv4 probe did not start after fast IPv6 failure")
			}
			cancel()

			mu.Lock()
			t6 := starts["2001:db8::2"]
			t4 := starts["198.51.100.2"]
			mu.Unlock()
			diff := t4.Sub(t6)
			if diff >= happyEyeballsDelay-10*time.Millisecond {
				t.Fatalf("IPv4 waited for stagger despite immediate IPv6 failure: diff=%v (stagger=%v)", diff, happyEyeballsDelay)
			}
		})
	}
}

func TestHappyEyeballs_IPv4OnlyZeroStagger(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"launchWANDirect", "directTrack"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			pub := key.Public().(ed25519.PublicKey)
			r := newProbeRunner(t, 0)

			v4Called := make(chan time.Time, 1)
			r.dialFn = func(ctx context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
				v4Called <- time.Now()
				return nil, errors.New("probe done")
			}

			cands := []proto.Candidate{
				{Type: "host", Host: "198.51.100.3", Port: 4433},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			tlsx := pinTLSDirect(pub, "tok-he-v4", 0)
			run := r.newRace()
			ch := make(chan *winner, 2)

			start := time.Now()
			if mode == "launchWANDirect" {
				cnt := newCounter()
				r.launchWANDirect(ctx, cands, ch, "tok-he-v4", tlsx, cnt, run)
			} else {
				carry := make(chan *winner, 1)
				go r.directTrack(ctx, cands, "tok-he-v4", tlsx, run, ch, carry, nil)
			}

			select {
			case t4 := <-v4Called:
				if elapsed := t4.Sub(start); elapsed >= happyEyeballsDelay-10*time.Millisecond {
					t.Fatalf("IPv4-only list was staggered: elapsed=%v", elapsed)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("IPv4 probe did not start")
			}
		})
	}
}
