package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
)

func TestFormatHostKeyRoundTrip(t *testing.T) {
	t.Parallel()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	line := formatHostKey(pub)
	if !strings.HasPrefix(line, "ssh-ed25519 ") {
		t.Fatalf("formatHostKey = %q, want ssh-ed25519 prefix", line)
	}
	got, err := parseHostKey(line)
	if err != nil {
		t.Fatalf("parseHostKey(%q): %v", line, err)
	}
	if !got.Equal(pub) {
		t.Fatalf("round-trip mismatch: got %x, want %x", got, pub)
	}
	if bad := formatHostKey(ed25519.PublicKey{1, 2, 3}); bad != "" {
		t.Errorf("formatHostKey(short) = %q, want empty", bad)
	}
}

func TestOnHostKeyColdPunch(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := punchRespJSON(node.HostKeyLine, "host", "127.0.0.1", node.Port)
	tr := newFakeRelayTransport(resp, true)

	var gotKey atomic.Value
	var firedBeforeDialReturn atomic.Bool
	conn, err := Dial(context.Background(), Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		RelayTransport: tr,
		OnHostKey: func(hostKey string) {
			gotKey.Store(hostKey)
			firedBeforeDialReturn.Store(true)
		},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if !firedBeforeDialReturn.Load() {
		t.Fatal("OnHostKey did not fire synchronously before Dial returned")
	}
	want := strings.TrimSpace(node.HostKeyLine)
	if got, _ := gotKey.Load().(string); got != want {
		t.Fatalf("OnHostKey = %q, want %q", got, want)
	}
}

func TestOnHostKeyWarmPeerCache(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	var ticketKey [32]byte
	_, _ = rand.Read(ticketKey[:])
	sim := startWarmSim(t, key, ticketKey, echoBackend)

	wantKey := formatHostKey(key.Public().(ed25519.PublicKey))
	resp := punchRespJSON(wantKey, "host", "127.0.0.1", sim.port)
	cache := newMemCacheStore()

	// Cold dial seeds both the peer cache and the TLS session ticket cache.
	tr1 := newFakeRelayTransport(resp, true)
	c1, err := Dial(context.Background(), Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		Cache:          cache,
		RelayTransport: tr1,
	})
	if err != nil {
		t.Fatalf("cold Dial: %v", err)
	}
	// Do a small round-trip so the server sends the NewSessionTicket.
	if _, err := c1.Write([]byte("hi\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 3)
	if _, err := io.ReadFull(c1, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	_ = c1.Close()

	// Warm dial with a slow/blocked relay punch should win via warm LAN ticket
	// and still fire OnHostKey synchronously before Dial returns.
	tr2 := newFakeRelayTransport(resp, true)
	var gotKey atomic.Value
	c2, err := Dial(context.Background(), Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		Cache:          cache,
		RelayTransport: tr2,
		OnHostKey: func(hostKey string) {
			gotKey.Store(hostKey)
		},
	})
	if err != nil {
		t.Fatalf("warm Dial: %v", err)
	}
	defer c2.Close()

	if got, _ := gotKey.Load().(string); got != wantKey {
		t.Fatalf("warm OnHostKey = %q, want %q", got, wantKey)
	}
}

func TestOnHostKeyNotFiredWhenPunchHasNoKey(t *testing.T) {
	t.Parallel()
	// Punch fails (empty response) and falls back to relay without a host key.
	tr := newFakeRelayTransport("", true)
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := Dial(ctx, Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      20 * time.Millisecond,
		RelayTransport: tr,
		OnHostKey: func(hostKey string) {
			calls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if n := calls.Load(); n != 0 {
		t.Fatalf("OnHostKey fired %d time(s) when punch returned no host key, want 0", n)
	}
}

func TestOnHostKeyNotFiredForUntrustedMDNS(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	pub, err := parseHostKey(node.HostKeyLine)
	if err != nil {
		t.Fatalf("parseHostKey: %v", err)
	}
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := Dial(ctx, Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		RelayTransport: newFakeRelayTransport("", true),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				cands:            []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
				hostPub:          pub,
				untrustedHostKey: true,
			}, nil
		},
		OnHostKey: func(hostKey string) {
			calls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if n := calls.Load(); n != 0 {
		t.Fatalf("OnHostKey fired %d time(s) for untrusted mDNS host key, want 0", n)
	}
}
