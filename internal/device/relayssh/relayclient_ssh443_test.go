package relayssh

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
)

// newSSH443RelayHarness builds the shared :443-vs-:22 fixture: a fake relay,
// an edgehttp WebSocket server counting :443 hits, the dialSSH443 env wired at
// it, and a RelayClient configured for mode/relayAddr/dialTCP.
func newSSH443RelayHarness(t *testing.T, mode, relayAddr string, dialTCP func(context.Context, string) (net.Conn, error)) (*fakeRelay, *atomic.Int32, *RelayClient) {
	t.Helper()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	key := testSigner(t)

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRoom(store.KeyString(key.PublicKey())); err != nil {
		t.Fatal(err)
	}
	var wsHits atomic.Int32
	baseHandler := edgehttp.New(edgehttp.Config{Mesh: mesh.New(st), HandleSSH: dialAndSplice(fr.addr)}).Handler()
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsHits.Add(1)
		baseHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(webSrv.Close)

	t.Setenv(ssh443.SSH443Env, mode)
	t.Setenv(ssh443.SSH443URLEnv, "ws"+strings.TrimPrefix(webSrv.URL, "http"))

	cfg := fr.cfg(t, nil)
	if relayAddr != "" {
		cfg.Relay = relayAddr
	}
	cfg.Signer = key
	cfg.dialTCP = dialTCP
	c := NewRelayClient(cfg)
	t.Cleanup(func() { _ = c.Close() })
	return fr, &wsHits, c
}

// TestRelayClientSSH443 verifies the :443 WebSocket fallback modes (always when
// :22 is dead, auto fallback when :22 is silently blackholed, and auto
// preferring :22 when prompt). Kept serial because subtests call t.Setenv.
func TestRelayClientSSH443(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mode          string
		dead22        bool
		blackhole22   bool
		l7Blackhole22 bool
		captivePortal bool
		wantWS        bool
		maxElapsed    time.Duration
	}{
		{name: "always_fallback_when_22_dead", mode: "always", dead22: true, wantWS: true},
		{name: "auto_fallback_when_22_blackholed", mode: "auto", blackhole22: true, wantWS: true, maxElapsed: 2 * time.Second},
		{name: "auto_fallback_when_22_l7_blackholed", mode: "auto", l7Blackhole22: true, wantWS: true, maxElapsed: 2 * time.Second},
		{name: "auto_fallback_when_22_http_captive_portal", mode: "auto", captivePortal: true, wantWS: true, maxElapsed: 2 * time.Second},
		{name: "auto_prefers_22_when_prompt", mode: "auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				relayAddr    string
				tcpCancelled atomic.Bool
				dialTCP      func(context.Context, string) (net.Conn, error)
			)
			if tc.dead22 {
				relayAddr = deadPort(t)
			}
			if tc.blackhole22 {
				dialTCP = func(ctx context.Context, _ string) (net.Conn, error) {
					<-ctx.Done()
					tcpCancelled.Store(true)
					return nil, ctx.Err()
				}
			}
			if tc.l7Blackhole22 || tc.captivePortal {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ln.Close() })
				release := make(chan struct{})
				t.Cleanup(func() { close(release) })
				go func() {
					for {
						c, err := ln.Accept()
						if err != nil {
							return
						}
						go func(c net.Conn) {
							defer c.Close()
							if tc.captivePortal {
								_, _ = io.WriteString(c, "HTTP/1.1 302 Found\r\nLocation: http://portal.local/\r\n\r\n")
								return
							}
							<-release
						}(c)
					}
				}()
				relayAddr = ln.Addr().String()
			}

			fr, wsHits, c := newSSH443RelayHarness(t, tc.mode, relayAddr, dialTCP)
			start := time.Now()
			mustPunch(t, c, "t")
			if tc.maxElapsed > 0 && time.Since(start) >= tc.maxElapsed {
				t.Fatalf("fallback took %s, want < %s", time.Since(start), tc.maxElapsed)
			}
			if tc.wantWS && wsHits.Load() == 0 {
				t.Fatal("expected :443 WebSocket server to be dialed")
			}
			if !tc.wantWS && wsHits.Load() != 0 {
				t.Fatalf(":443 WebSocket was unexpectedly dialed %d time(s) when :22 connected promptly", wsHits.Load())
			}
			if fr.session.Load() == 0 {
				t.Fatal("the relay saw no session")
			}
			if tc.blackhole22 {
				linktest.Eventually(t, time.Second, "losing :22 dial context cancelled after :443 won", tcpCancelled.Load)
			}
		})
	}
}
