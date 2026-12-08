package dial

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// TestRelayClientFallsBackToSSH443: the in-process transport (the embedded
// app's caller) reaches the relay over the :443 WebSocket endpoint when its
// configured :22 is dead, running the real punch session on the far side.
func TestRelayClientFallsBackToSSH443(t *testing.T) {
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
	webSrv := httptest.NewServer(edgehttp.New(edgehttp.Config{Mesh: m, SSHAddr: fr.addr}).Handler())
	t.Cleanup(webSrv.Close)

	t.Setenv(dialSSH443Env, "always")
	t.Setenv(dialSSH443URLEnv, "ws"+strings.TrimPrefix(webSrv.URL, "http"))

	c := NewRelayClient(RelayClientConfig{
		Relay:   deadPort(t),
		Target:  "gpu.tunn",
		Port:    "22",
		Signer:  key,
		HostKey: ssh.FixedHostKey(fr.pub),
		Pool:    newTestPool(t),
	})
	t.Cleanup(func() { _ = c.Close() })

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
