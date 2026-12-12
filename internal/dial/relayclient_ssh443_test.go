package dial

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// newSSH443RelayHarness builds the shared :443-vs-:22 fixture: a fake relay,
// a room in a fresh store, an edgehttp WebSocket server counting :443 hits,
// the dialSSH443 env wired at it, and a RelayClient in the given mode dialing
// relayAddr (when relayAddr is "", it dials the fake relay's own address;
// dialTCP may be nil). The WebSocket server and client are Closed at cleanup.
func newSSH443RelayHarness(t *testing.T, mode, relayAddr string, dialTCP func(context.Context, string) (net.Conn, error)) (*fakeRelay, *atomic.Int32, *RelayClient) {
	t.Helper()
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	key := testSigner(t)

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	if _, err := st.CreateRoom(store.KeyString(key.PublicKey())); err != nil {
		t.Fatal(err)
	}
	var wsHits atomic.Int32
	baseHandler := edgehttp.New(edgehttp.Config{Mesh: m, HandleSSH: dialAndSplice(fr.addr)}).Handler()
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsHits.Add(1)
		baseHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(webSrv.Close)

	t.Setenv(dialSSH443Env, mode)
	t.Setenv(dialSSH443URLEnv, "ws"+strings.TrimPrefix(webSrv.URL, "http"))

	if relayAddr == "" {
		relayAddr = fr.addr
	}
	c := NewRelayClient(RelayClientConfig{
		Relay:   relayAddr,
		Target:  "gpu.tunn",
		Port:    "22",
		Signer:  key,
		HostKey: ssh.FixedHostKey(fr.pub),
		Pool:    newTestPool(t),
		dialTCP: dialTCP,
	})
	t.Cleanup(func() { _ = c.Close() })
	return fr, &wsHits, c
}

// TestRelayClientFallsBackToSSH443: the in-process transport (the embedded
// app's caller) reaches the relay over the :443 WebSocket endpoint when its
// configured :22 is dead, running the real punch session on the far side.
func TestRelayClientFallsBackToSSH443(t *testing.T) {
	fr, _, c := newSSH443RelayHarness(t, "always", deadPort(t), nil)

	p, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch over :443: %v", err)
	}
	defer p.Close()
	// StartPunch is async, so the session opens in the background: drive the
	// exchange (which waits for it) before checking the relay saw it.
	if _, err := p.Exchange(proto.PunchReq{Token: "t"}); err != nil {
		t.Fatalf("Exchange over :443: %v", err)
	}
	if fr.session.Load() == 0 {
		t.Fatal("the relay saw no session: the punch did not run over :443")
	}
}

// TestRelayClientAutoFallsBackWhen22Blackholed verifies that in auto mode, a
// silently blackholed :22 (drops SYN without RST, blocking until ctx.Done) does
// not starve the :443 WebSocket fallback for the full relaySetupTimeout (5s).
func TestRelayClientAutoFallsBackWhen22Blackholed(t *testing.T) {
	var tcpCancelled atomic.Bool
	fr, wsHits, c := newSSH443RelayHarness(t, "auto", "", func(ctx context.Context, _ string) (net.Conn, error) {
		<-ctx.Done()
		tcpCancelled.Store(true)
		return nil, ctx.Err()
	})

	start := time.Now()
	p, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer p.Close()

	if _, err := p.Exchange(proto.PunchReq{Token: "t"}); err != nil {
		t.Fatalf("Exchange over :443 fallback when :22 blackholed: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 2*time.Second {
		t.Fatalf("fallback took %s, want well under relaySetupTimeout (%s)", elapsed, relaySetupTimeout)
	}
	if wsHits.Load() == 0 {
		t.Fatal("expected :443 WebSocket server to be dialed")
	}
	if fr.session.Load() == 0 {
		t.Fatal("the relay saw no session")
	}
	// Verify the losing :22 dial context was cancelled promptly.
	deadline := time.Now().Add(time.Second)
	for !tcpCancelled.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !tcpCancelled.Load() {
		t.Fatal("losing :22 dial context was not cancelled after :443 won")
	}
}

// TestRelayClientAutoPrefers22WhenPrompt verifies that in auto mode, when TCP
// :22 connects promptly, :22 wins and :443 WebSocket is not dialed.
func TestRelayClientAutoPrefers22WhenPrompt(t *testing.T) {
	fr, wsHits, c := newSSH443RelayHarness(t, "auto", "", nil)

	p, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer p.Close()

	if _, err := p.Exchange(proto.PunchReq{Token: "t"}); err != nil {
		t.Fatalf("Exchange over direct :22: %v", err)
	}
	if wsHits.Load() != 0 {
		t.Fatalf(":443 WebSocket was unexpectedly dialed %d time(s) when :22 connected promptly", wsHits.Load())
	}
	if fr.session.Load() == 0 {
		t.Fatal("the relay saw no session")
	}
}
