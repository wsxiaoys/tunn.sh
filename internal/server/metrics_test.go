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
	"tunn.sh/internal/stun"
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
	if s.Metrics != nil {
		t.Fatal("s.Metrics != nil when MetricsAddr is empty")
	}
	if s.metrics != nil {
		t.Fatal("s.metrics != nil when MetricsAddr is empty")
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

	// /metrics is served on s.Metrics.
	rr := httptest.NewRecorder()
	s.Metrics.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /metrics on Metrics = %d, want 200", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, `tunn_nodes_online{edge_region="sin"} 0`) {
		t.Errorf("GET /metrics missing tunn_nodes_online:\n%s", body)
	}
	if !strings.Contains(body, `tunn_callers_active{edge_region="sin"} 0`) {
		t.Errorf("GET /metrics missing tunn_callers_active:\n%s", body)
	}

	// Other paths on s.Metrics return 404.
	for _, path := range []string{"/", "/healthz", "/v1/pair"} {
		rr := httptest.NewRecorder()
		s.Metrics.Handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusNotFound {
			t.Errorf("GET %s on Metrics = %d, want 404", path, rr.Code)
		}
	}

	// /metrics is still 404 on s.Web.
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
	s.SSH.HandshakeTimeout = 150 * time.Millisecond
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

	// Second connection is rejected by sshlimit (maxConns=1).
	raw2, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		// Wait for server to close it.
		_ = raw2.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 1)
		_, _ = raw2.Read(buf)
		_ = raw2.Close()
	}
	deadline := time.Now().Add(time.Second)
	for gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "sshlimit"}) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "sshlimit"}); got < 1 {
		t.Errorf("tunn_ssh_conn_rejected_total{sshlimit} = %v, want >= 1", got)
	}

	_ = c1.Close()
	deadline = time.Now().Add(time.Second)
	for gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "tcp22"}) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "tcp22"}); got != 0 {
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

	deadline = time.Now().Add(time.Second)
	for gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "proxy_header"}) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "proxy_header"}); got < 1 {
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
	deadline = time.Now().Add(2 * time.Second)
	for gatherMetricValue(t, s2, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "handshake_timeout"}) < 1 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s2, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "handshake_timeout"}); got < 1 {
		t.Errorf("tunn_ssh_conn_rejected_total{handshake_timeout} = %v, want >= 1", got)
	}

	// 4. Auth failure via corrupted publickey signature -> auth_failed.
	goodSigner, _ := mintSigner(t)
	_, err = gossh.Dial("tcp", addr2, &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(&badSigSigner{Signer: goodSigner})},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         2 * time.Second,
	})
	if err == nil {
		t.Fatal("corrupted publickey auth succeeded, want error")
	}
	deadline = time.Now().Add(time.Second)
	for gatherMetricValue(t, s2, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "auth_failed"}) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s2, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "auth_failed"}); got < 1 {
		t.Errorf("tunn_ssh_conn_rejected_total{auth_failed} = %v, want >= 1", got)
	}

	// 5. Unauthenticated WebSocket upgrade on :443 -> auth_failed.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	rr := httptest.NewRecorder()
	s.Web.Handler.ServeHTTP(rr, req)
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
	deadline = time.Now().Add(time.Second)
	for gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "ws443"}) != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "ws443"}); got != 1 {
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
	// Connect with PTY and immediately close once created.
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
	deadline := time.Now().Add(2 * time.Second)
	for gatherMetricValue(t, s, "tunn_room_create_total", map[string]string{"result": "ok"}) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	_ = sess1.Close()
	_ = c1.Close()

	if got := gatherMetricValue(t, s, "tunn_room_create_total", map[string]string{"result": "ok"}); got != 1 {
		t.Errorf("tunn_room_create_total{ok} = %v, want 1", got)
	}

	_, _, code := openTUIShellWithPTY(t, addr, s2)
	if code == 0 {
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
	c2 := dialSSH(t, addr, s2)
	runSSH(t, c2, "connect --code 0000-0000")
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
	deadline = time.Now().Add(time.Second)
	for gatherMetricValue(t, s, "tunn_stun_packets_total", map[string]string{"result": "ignored"}) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s, "tunn_stun_packets_total", map[string]string{"result": "ok"}); got < 1 {
		t.Errorf("tunn_stun_packets_total{ok} = %v, want >= 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_stun_packets_total", map[string]string{"result": "ignored"}); got < 1 {
		t.Errorf("tunn_stun_packets_total{ignored} = %v, want >= 1", got)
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
	room, err := s.Mesh.Store.CreateRoom(devKey)
	if err != nil {
		t.Fatal(err)
	}
	_, nodeKey := mintSigner(t)
	node, err := s.Mesh.Enroll(room.ID, nodeKey)
	if err != nil {
		t.Fatal(err)
	}

	// Dial as device and try direct-tcpip while node is offline -> node_offline.
	cl := dialSSH(t, addr, devSigner)
	_, _, err = cl.OpenChannel("direct-tcpip", gossh.Marshal(forwardData{
		DestAddr: node.Name + ".tunn", DestPort: 22, OriginAddr: "127.0.0.1", OriginPort: 12345,
	}))
	if err == nil {
		t.Fatal("direct-tcpip to offline node succeeded, want error")
	}
	if got := gatherMetricValue(t, s, "tunn_relay_stream_rejected_total", map[string]string{"reason": "node_offline"}); got != 1 {
		t.Errorf("tunn_relay_stream_rejected_total{node_offline} = %v, want 1", got)
	}

	// Bring node online and check tunn_nodes_online == 1.
	nodeSess := connectFakeNode(t, s, nodeKey)
	deadline := time.Now().Add(time.Second)
	for gatherMetricValue(t, s, "tunn_nodes_online", nil) != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s, "tunn_nodes_online", nil); got != 1 {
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

	ch, reqs, err := cl.OpenChannel("direct-tcpip", gossh.Marshal(forwardData{
		DestAddr: node.Name + ".tunn", DestPort: 22, OriginAddr: "127.0.0.1", OriginPort: 12346,
	}))
	if err != nil {
		t.Fatalf("OpenChannel direct-tcpip: %v", err)
	}
	go gossh.DiscardRequests(reqs)

	if got := gatherMetricValue(t, s, "tunn_callers_active", nil); got != 1 {
		t.Errorf("tunn_callers_active = %v, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_relay_streams_active", map[string]string{"scope": "local"}); got != 1 {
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

	deadline = time.Now().Add(time.Second)
	for gatherMetricValue(t, s, "tunn_relay_streams_active", map[string]string{"scope": "local"}) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s, "tunn_relay_bytes_total", map[string]string{"scope": "local", "direction": "rx"}); got < 400 {
		t.Errorf("tunn_relay_bytes_total{local,rx} = %v, want >= 400", got)
	}
	if got := gatherMetricValue(t, s, "tunn_relay_bytes_total", map[string]string{"scope": "local", "direction": "tx"}); got < 400 {
		t.Errorf("tunn_relay_bytes_total{local,tx} = %v, want >= 400", got)
	}
	if got := gatherMetricValue(t, s, "tunn_relay_throttled_total", nil); got < 1 {
		t.Errorf("tunn_relay_throttled_total = %v, want >= 1", got)
	}

	// Signal ops: resolve (ok + not_found), punch (unsupported), peer_relay_arm (no_relay).
	runSSH(t, cl, "resolve "+node.Name)
	runSSH(t, cl, "resolve nonexistent")
	runSSH(t, cl, "punch "+node.Name)
	if resp := s.handleSignal(devKey, "127.0.0.1", proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: node.Name}); !resp.OK {
		t.Fatalf("handleSignal resolve failed: %+v", resp)
	}
	if resp := s.handleSignal(devKey, "127.0.0.1", proto.SignalReq{ID: 2, Op: proto.SignalOpRelay, Target: node.Name}); !resp.OK {
		t.Fatalf("handleSignal relay failed: %+v", resp)
	}

	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "resolve", "result": "ok"}); got != 2 {
		t.Errorf("tunn_signal_total{resolve,ok} = %v, want 2 (1 single-shot + 1 multiplexed, no double-count)", got)
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "resolve", "result": "not_found"}); got != 1 {
		t.Errorf("tunn_signal_total{resolve,not_found} = %v, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "punch", "result": "unsupported"}); got != 1 {
		t.Errorf("tunn_signal_total{punch,unsupported} = %v, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "peer_relay_arm", "result": "no_relay"}); got != 1 {
		t.Errorf("tunn_signal_total{peer_relay_arm,no_relay} = %v, want 1", got)
	}

	// Push events wired via SenderOptions.OnEvent.
	fp := &fakePushProvider{err: push.ErrBadToken}
	sender := push.NewSender(fp, nil, push.SenderOptions{
		Workers: 1,
		Burst:   1,
		Rate:    rate.Every(time.Hour),
		OnEvent: s.metrics.IncPush,
	})
	defer sender.Close()
	ep := push.Endpoint{Platform: "ios", Token: "tok-1", FP: "fp-1"}
	sender.Enqueue(ep, &proto.AlertEnvelope{})
	sender.Enqueue(ep, &proto.AlertEnvelope{}) // rate_dropped
	deadline = time.Now().Add(time.Second)
	for gatherMetricValue(t, s, "tunn_push_total", map[string]string{"platform": "ios", "kind": "alert", "result": "bad_token"}) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := gatherMetricValue(t, s, "tunn_push_total", map[string]string{"platform": "ios", "kind": "alert", "result": "bad_token"}); got != 1 {
		t.Errorf("tunn_push_total{ios,alert,bad_token} = %v, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_push_total", map[string]string{"platform": "ios", "kind": "alert", "result": "rate_dropped"}); got != 1 {
		t.Errorf("tunn_push_total{ios,alert,rate_dropped} = %v, want 1", got)
	}
}

type badSigSigner struct {
	gossh.Signer
}

func (b *badSigSigner) Sign(rand io.Reader, data []byte) (*gossh.Signature, error) {
	sig, err := b.Signer.Sign(rand, data)
	if err != nil {
		return nil, err
	}
	if len(sig.Blob) > 0 {
		sig.Blob[0] ^= 0xff
	}
	return sig, nil
}

type fakePushProvider struct {
	err error
}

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
