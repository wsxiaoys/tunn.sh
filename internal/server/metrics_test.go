package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	dto "github.com/prometheus/client_model/go"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/stun"
)

func gatherMetricValue(t *testing.T, s *Server, name string, wantLabels map[string]string) float64 {
	t.Helper()
	mfs, err := s.metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if matchLabels(m.GetLabel(), wantLabels) {
				switch mf.GetType() {
				case dto.MetricType_COUNTER:
					return m.GetCounter().GetValue()
				case dto.MetricType_GAUGE:
					return m.GetGauge().GetValue()
				case dto.MetricType_HISTOGRAM:
					return float64(m.GetHistogram().GetSampleCount())
				}
			}
		}
	}
	return 0
}

func waitMetric(t *testing.T, s *Server, name string, wantLabels map[string]string, timeout time.Duration, pred func(float64) bool) float64 {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if got := gatherMetricValue(t, s, name, wantLabels); pred(got) {
			return got
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			return gatherMetricValue(t, s, name, wantLabels)
		}
	}
}

func matchLabels(got []*dto.LabelPair, want map[string]string) bool {
	if len(want) == 0 {
		return true
	}
	byName := make(map[string]string, len(got))
	for _, lp := range got {
		byName[lp.GetName()] = lp.GetValue()
	}
	for k, v := range want {
		if byName[k] != v {
			return false
		}
	}
	return true
}

func TestMetricsDisabledByDefaultAndNeverOnWeb(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{WebAddr: ":0"})
	if s.Metrics != nil || s.metrics != nil {
		t.Fatalf("Metrics/metrics = (%v, %v), want both nil when MetricsAddr is empty", s.Metrics, s.metrics)
	}
	rr := httptest.NewRecorder()
	s.Web.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("GET /metrics on Web = %d, want 404", rr.Code)
	}
}

func TestMetricsServerIsolation(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{
		WebAddr:     ":0",
		MetricsAddr: "127.0.0.1:0",
		EdgeRegion:  "sin",
	})
	if s.Metrics == nil {
		t.Fatal("s.Metrics == nil when MetricsAddr is set")
	}

	rr := httptest.NewRecorder()
	s.Metrics.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /metrics on Metrics = %d, want 200", rr.Code)
	}
	assertContainsAll(t, "GET /metrics", rr.Body.String(),
		`tunn_nodes_online{edge_region="sin"} 0`,
		`tunn_callers_active{edge_region="sin"} 0`,
	)

	for _, path := range []string{"/", "/healthz", "/v1/pair"} {
		rr := httptest.NewRecorder()
		s.Metrics.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusNotFound {
			t.Errorf("GET %s on Metrics = %d, want 404", path, rr.Code)
		}
	}

	rrWeb := httptest.NewRecorder()
	s.Web.Handler.ServeHTTP(rrWeb, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rrWeb.Code != http.StatusNotFound {
		t.Fatalf("GET /metrics on Web = %d, want 404", rrWeb.Code)
	}
}

func TestMetricsSSHConnectionsAndRejections(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{
		WebAddr:          ":0",
		MetricsAddr:      "127.0.0.1:0",
		SSHProxyProtocol: true,
	})
	s.SSH.HandshakeTimeout = 5 * time.Second
	s.sshLimiter = newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       1,
		maxConnsPerIP:  1,
		ratePerIP:      rate.Limit(10),
		burstPerIP:     10,
		exemptLoopback: true,
	})
	addr := listenSSHTest(t, s, true).Addr().String()

	// 1. Active TCP SSH connection + sshlimit rejection when cap=1 is reached.
	signer, _ := mintSigner(t)
	c1 := dialSSH(t, addr, signer)
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "tcp22"}); got != 1 {
		t.Errorf("tunn_ssh_conns_active{tcp22} = %v, want 1", got)
	}
	if raw2, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = raw2.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = raw2.Read(make([]byte, 1))
		_ = raw2.Close()
	}
	if got := waitMetric(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "sshlimit"}, time.Second, func(v float64) bool { return v >= 1 }); got < 1 {
		t.Errorf("tunn_ssh_conn_rejected_total{sshlimit} = %v, want >= 1", got)
	}
	_ = c1.Close()
	if got := waitMetric(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "tcp22"}, time.Second, func(v float64) bool { return v == 0 }); got != 0 {
		t.Errorf("tunn_ssh_conns_active{tcp22} after close = %v, want 0", got)
	}

	// 2. Malformed PROXY protocol header -> proxy_header rejection.
	rawBadProxy, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_, _ = io.WriteString(rawBadProxy, "PROXY GARBAGE\r\n")
	_ = rawBadProxy.SetReadDeadline(time.Now().Add(time.Second))
	_, _ = rawBadProxy.Read(make([]byte, 16))
	_ = rawBadProxy.Close()
	if got := waitMetric(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "proxy_header"}, time.Second, func(v float64) bool { return v >= 1 }); got < 1 {
		t.Errorf("tunn_ssh_conn_rejected_total{proxy_header} = %v, want >= 1", got)
	}

	// 3. Handshake timeout on a non-PROXY listener (stalled client after banner).
	s2 := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	s2.SSH.HandshakeTimeout = 100 * time.Millisecond
	addr2 := listenSSHTest(t, s2, true).Addr().String()
	rawStall, err := net.DialTimeout("tcp", addr2, time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer rawStall.Close()
	if got := waitMetric(t, s2, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "handshake_timeout"}, 2*time.Second, func(v float64) bool { return v >= 1 }); got < 1 {
		t.Errorf("tunn_ssh_conn_rejected_total{handshake_timeout} = %v, want >= 1", got)
	}

	// 4. Auth failure via corrupted publickey signature -> auth_failed.
	goodSigner, _ := mintSigner(t)
	if _, err := gossh.Dial("tcp", addr2, sshClientConfig(badAuthSigner{wrongSigner: goodSigner, corrupt: true})); err == nil {
		t.Fatal("corrupted publickey auth succeeded, want error")
	}
	if got := waitMetric(t, s2, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "auth_failed"}, time.Second, func(v float64) bool { return v >= 1 }); got < 1 {
		t.Errorf("tunn_ssh_conn_rejected_total{auth_failed} = %v, want >= 1", got)
	}

	// 5. Unauthenticated WebSocket upgrade on :443 -> auth_failed.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	s.Web.Handler.ServeHTTP(httptest.NewRecorder(), req)
	if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "auth_failed"}); got < 1 {
		t.Errorf("tunn_ssh_conn_rejected_total{auth_failed} after bad WS upgrade = %v, want >= 1", got)
	}

	// 6. ws443 active gauge increments and decrements cleanly around HandleConn.
	cA, cB := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.HandleConn(cA)
	}()
	if got := waitMetric(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "ws443"}, time.Second, func(v float64) bool { return v == 1 }); got != 1 {
		t.Errorf("tunn_ssh_conns_active{ws443} = %v, want 1", got)
	}
	_ = cB.Close()
	<-done
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "ws443"}); got != 0 {
		t.Errorf("tunn_ssh_conns_active{ws443} after close = %v, want 0", got)
	}
}

func TestMetricsRoomCreatePairAndSTUN(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{
		WebAddr:     ":0",
		MetricsAddr: "127.0.0.1:0",
		STUNAddr:    "127.0.0.1:0",
	})
	s.roomCreateLimiter = newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP:   rate.Every(time.Hour),
		burstPerIP:  1,
		rateGlobal:  rate.Every(time.Second),
		burstGlobal: 10,
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	// Room creation: 1st succeeds, 2nd from same IP is rate limited.
	s1, _ := mintSigner(t)
	s2, _ := mintSigner(t)
	c1 := dialSSH(t, addr, s1)
	sess1, err := c1.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess1.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := sess1.Shell(); err != nil {
		t.Fatal(err)
	}
	waitMetric(t, s, "tunn_room_create_total", map[string]string{"result": "ok"}, 2*time.Second, func(v float64) bool { return v >= 1 })
	_ = sess1.Close()
	_ = c1.Close()

	if got := gatherMetricValue(t, s, "tunn_room_create_total", map[string]string{"result": "ok"}); got != 1 {
		t.Errorf("tunn_room_create_total{ok} = %v, want 1", got)
	}
	if _, _, code := openTUIShellWithPTY(t, addr, s2); code == 0 {
		t.Fatal("second room creation succeeded, want rate-limited")
	}
	if got := gatherMetricValue(t, s, "tunn_room_create_total", map[string]string{"result": "rate_limited_ip"}); got != 1 {
		t.Errorf("tunn_room_create_total{rate_limited_ip} = %v, want 1", got)
	}

	// Pairing attempt via Web with bad origin -> origin_denied.
	req := httptest.NewRequest(http.MethodGet, "/v1/pair", nil)
	req.Header.Set("Origin", "https://evil.example")
	rr := httptest.NewRecorder()
	s.Web.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("pair bad origin status = %d, want 403", rr.Code)
	}
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "origin_denied"}); got != 1 {
		t.Errorf("tunn_pair_attempts_total{origin_denied} = %v, want 1", got)
	}

	// Invite attempt via SSH with invalid code -> invalid.
	runSSH(t, dialSSH(t, addr, s2), "connect --code 0000-0000")
	if got := gatherMetricValue(t, s, "tunn_pair_attempts_total", map[string]string{"result": "invalid"}); got != 1 {
		t.Errorf("tunn_pair_attempts_total{invalid} = %v, want 1", got)
	}

	// STUN packets: 1 valid Binding Request -> ok, 1 garbage packet -> ignored.
	stunAddr, err := net.ResolveUDPAddr("udp", s.StunAddr)
	if err != nil {
		t.Fatalf("ResolveUDPAddr: %v", err)
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()
	if _, err := stun.Bind(context.Background(), pc, stunAddr); err != nil {
		t.Fatalf("stun.Bind: %v", err)
	}
	if _, err := pc.WriteTo([]byte("not-a-stun-packet"), stunAddr); err != nil {
		t.Fatalf("WriteTo garbage: %v", err)
	}
	ignored := waitMetric(t, s, "tunn_stun_packets_total", map[string]string{"result": "ignored"}, time.Second, func(v float64) bool { return v >= 1 })
	if got := gatherMetricValue(t, s, "tunn_stun_packets_total", map[string]string{"result": "ok"}); got < 1 {
		t.Errorf("tunn_stun_packets_total{ok} = %v, want >= 1", got)
	}
	if ignored < 1 {
		t.Errorf("tunn_stun_packets_total{ignored} = %v, want >= 1", ignored)
	}
}

func TestMetricsRelaySignalGaugesAndPush(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{
		MetricsAddr: "127.0.0.1:0",
		NodeRate:    2000,
		NodeBurst:   100,
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	devSigner, devKey := mintSigner(t)
	room := mustCreateRoom(t, s, devKey)
	_, nodeKey := mintSigner(t)
	node, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Dial as device and try direct-tcpip while node is offline -> node_offline.
	cl := dialSSH(t, addr, devSigner)
	if _, err := openDirectTCPIP(cl, node.Name+".tunn"); err == nil {
		t.Fatal("direct-tcpip to offline node succeeded, want error")
	}
	if got := gatherMetricValue(t, s, "tunn_relay_stream_rejected_total", map[string]string{"reason": "node_offline"}); got != 1 {
		t.Errorf("tunn_relay_stream_rejected_total{node_offline} = %v, want 1", got)
	}

	// Bring node online and check tunn_nodes_online == 1.
	nodeSess := connectFakeNode(t, s, nodeKey)
	if got := waitMetric(t, s, "tunn_nodes_online", nil, time.Second, func(v float64) bool { return v == 1 }); got != 1 {
		t.Errorf("tunn_nodes_online = %v, want 1", got)
	}

	// Accept one relayed stream on the node, echo 400 bytes (> NodeBurst=100)
	// to exercise relay bytes, active streams, callers_active, and throttling.
	nodeEchoDone := make(chan struct{})
	go func() {
		defer close(nodeEchoDone)
		st, err := nodeSess.AcceptStream()
		if err != nil {
			return
		}
		defer st.Close()
		_, _ = proto.ReadStreamHeader(st)
		_, _ = io.Copy(st, st)
	}()

	ch, err := openDirectTCPIP(cl, node.Name+".tunn")
	if err != nil {
		t.Fatalf("OpenChannel direct-tcpip: %v", err)
	}

	if got := waitMetric(t, s, "tunn_callers_active", nil, time.Second, func(v float64) bool { return v == 1 }); got != 1 {
		t.Errorf("tunn_callers_active = %v, want 1", got)
	}
	if got := waitMetric(t, s, "tunn_relay_streams_active", map[string]string{"scope": "local"}, time.Second, func(v float64) bool { return v == 1 }); got != 1 {
		t.Errorf("tunn_relay_streams_active{local} = %v, want 1", got)
	}

	payload := strings.Repeat("a", 400)
	if _, err := io.WriteString(ch, payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	_ = ch.CloseWrite()
	gotEcho, err := io.ReadAll(ch)
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	_ = ch.Close()
	<-nodeEchoDone
	if string(gotEcho) != payload {
		t.Fatalf("echo len = %d, want %d", len(gotEcho), len(payload))
	}

	waitMetric(t, s, "tunn_relay_streams_active", map[string]string{"scope": "local"}, time.Second, func(v float64) bool { return v == 0 })
	for _, dir := range []string{"rx", "tx"} {
		if got := gatherMetricValue(t, s, "tunn_relay_bytes_total", map[string]string{"scope": "local", "direction": dir}); got < 400 {
			t.Errorf("tunn_relay_bytes_total{local,%s} = %v, want >= 400", dir, got)
		}
	}
	if got := gatherMetricValue(t, s, "tunn_relay_throttled_total", nil); got < 1 {
		t.Errorf("tunn_relay_throttled_total = %v, want >= 1", got)
	}

	// Signal ops: resolve (ok + not_found), punch (unsupported), peer_relay_arm (no_relay).
	for i, tc := range []struct {
		req       proto.SignalReq
		wantOK    bool
		metricOp  string
		metricRes string
	}{
		{proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: node.Name}, true, "resolve", "ok"},
		{proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "nonexistent"}, false, "resolve", "not_found"},
		{proto.SignalReq{ID: 3, Op: proto.SignalOpPunch, Target: node.Name}, false, "punch", "unsupported"},
		{proto.SignalReq{ID: 4, Op: proto.SignalOpRelay, Target: node.Name}, true, "peer_relay_arm", "no_relay"},
	} {
		if resp := s.handleSignalOne(t.Context(), devKey, "127.0.0.1", tc.req); resp.OK != tc.wantOK {
			t.Fatalf("signal[%d] %+v -> OK=%v, want %v (%+v)", i, tc.req, resp.OK, tc.wantOK, resp)
		}
		if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": tc.metricOp, "result": tc.metricRes}); got != 1 {
			t.Errorf("tunn_signal_total{%s,%s} = %v, want 1", tc.metricOp, tc.metricRes, got)
		}
	}

	// Push events wired via SenderOptions.OnEvent.
	sender := push.NewSender(&fakePushProvider{err: push.ErrBadToken}, nil, push.SenderOptions{
		Workers: 1,
		Burst:   1,
		Rate:    rate.Every(time.Hour),
		OnEvent: s.metrics.IncPush,
	})
	defer sender.Close()
	ep := push.Endpoint{Platform: "ios", Token: "tok-1", FP: "fp-1"}
	sender.Enqueue(ep, &proto.AlertEnvelope{})
	sender.Enqueue(ep, &proto.AlertEnvelope{}) // rate_dropped
	if got := waitMetric(t, s, "tunn_push_total", map[string]string{"platform": "ios", "kind": "alert", "result": "bad_token"}, time.Second, func(v float64) bool { return v >= 1 }); got != 1 {
		t.Errorf("tunn_push_total{ios,alert,bad_token} = %v, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_push_total", map[string]string{"platform": "ios", "kind": "alert", "result": "rate_dropped"}); got != 1 {
		t.Errorf("tunn_push_total{ios,alert,rate_dropped} = %v, want 1", got)
	}
}

type fakePushProvider struct{ err error }

func (f *fakePushProvider) Push(context.Context, push.Endpoint, *proto.AlertEnvelope) error {
	return f.err
}
func (f *fakePushProvider) Dismiss(context.Context, push.Endpoint, *proto.AlertDismiss) error {
	return f.err
}
func (f *fakePushProvider) PushLive(context.Context, push.Endpoint, push.LiveSummary) error {
	return f.err
}

func TestMetricsRedisHookWiredInServer(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	s := newSSHTestServer(t, Config{
		RedisURL:    "redis://" + mr.Addr() + "/0",
		MetricsAddr: "127.0.0.1:0",
		EdgeRegion:  "sin",
	})

	// Lookup of an unknown key triggers a Redis GET returning redis.Nil.
	if _, ok, err := s.Mesh.Store.Lookup("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINonexistentKeyForMetricsTest"); err != nil || ok {
		t.Fatalf("Lookup unknown = (%v, %v), want (false, nil)", ok, err)
	}
	if got := gatherMetricValue(t, s, "tunn_redis_op_duration_seconds", map[string]string{"op": "get"}); got < 1 {
		t.Errorf("tunn_redis_op_duration_seconds{op=get} sample count = %v, want >= 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_redis_errors_total", map[string]string{"op": "get"}); got != 0 {
		t.Errorf("tunn_redis_errors_total{op=get} = %v, want 0 (redis.Nil excluded)", got)
	}
}
