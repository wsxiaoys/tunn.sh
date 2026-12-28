package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// startUDPEchoServer binds a local UDP socket that echoes every datagram back
// prefixed with the observed source address ("<srcAddr>|<payload>"), and also
// exposes a method to push an unsolicited server->client datagram to any
// observed upstream address.
type udpEchoServer struct {
	pc   *net.UDPConn
	mu   sync.Mutex
	seen []string
}

func startUDPEchoServer(t *testing.T) *udpEchoServer {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	s := &udpEchoServer{pc: pc}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			s.mu.Lock()
			s.seen = append(s.seen, addr.String())
			s.mu.Unlock()
			reply := append([]byte(addr.String()+"|"), buf[:n]...)
			_, _ = pc.WriteToUDP(reply, addr)
		}
	}()
	return s
}

func (s *udpEchoServer) Addr() string { return s.pc.LocalAddr().String() }

func (s *udpEchoServer) SendTo(t *testing.T, addrStr string, payload string) {
	t.Helper()
	ua, err := net.ResolveUDPAddr("udp4", addrStr)
	if err != nil {
		t.Fatalf("resolve %q: %v", addrStr, err)
	}
	if _, err := s.pc.WriteToUDP([]byte(payload), ua); err != nil {
		t.Fatalf("WriteToUDP %s: %v", addrStr, err)
	}
}

func dialUDPClient(t *testing.T, target string) *net.UDPConn {
	t.Helper()
	ua, err := net.ResolveUDPAddr("udp4", target)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialUDP("udp4", nil, ua)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func udpRoundTrip(t *testing.T, c *net.UDPConn, payload string, timeout time.Duration) (string, bool) {
	t.Helper()
	if _, err := c.Write([]byte(payload)); err != nil {
		t.Fatalf("udp write: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return "", false
		}
		t.Fatalf("udp read: %v", err)
	}
	return string(buf[:n]), true
}

func getUDPStatus(t *testing.T, ctrlURL string) UDPFaultStatus {
	t.Helper()
	resp, err := http.Get(ctrlURL + "/udp/status")
	if err != nil {
		t.Fatalf("GET /udp/status: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /udp/status = %d, want 200", resp.StatusCode)
	}
	var st UDPFaultStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatalf("decode /udp/status: %v", err)
	}
	return st
}

func postUDPJSON(t *testing.T, ctrlURL, path, body string) UDPFaultStatus {
	t.Helper()
	resp, err := http.Post(ctrlURL+path, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s = %d, want 200", path, resp.StatusCode)
	}
	var st UDPFaultStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return st
}

func TestUDPFaultProxyDistinctFlowsAndModes(t *testing.T) {
	t.Parallel()
	tcpEcho := startEchoServer(t)
	udpEcho := startUDPEchoServer(t)
	logPath := filepath.Join(t.TempDir(), "netfault.jsonl")

	tcpProxy, err := StartNetFaultProxy(tcpEcho, ProfileClean, logPath)
	if err != nil {
		t.Fatalf("StartNetFaultProxy: %v", err)
	}
	defer tcpProxy.Close()

	// Unattached /udp/status must report 503.
	if resp, err := http.Get(tcpProxy.ControlURL() + "/udp/status"); err != nil {
		t.Fatalf("GET unattached /udp/status: %v", err)
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("unattached /udp/status = %d, want 503", resp.StatusCode)
		}
	}

	udpProxy, err := StartUDPFaultProxy("", tcpProxy.logEvent)
	if err != nil {
		t.Fatalf("StartUDPFaultProxy: %v", err)
	}
	defer udpProxy.Close()
	tcpProxy.AttachUDP(udpProxy)

	if err := udpProxy.SetUpstream(udpEcho.Addr()); err != nil {
		t.Fatalf("SetUpstream: %v", err)
	}

	// 1. Two distinct client ports must map to two distinct upstream source ports.
	c1 := dialUDPClient(t, udpProxy.ListenAddr())
	c2 := dialUDPClient(t, udpProxy.ListenAddr())

	reply1, ok := udpRoundTrip(t, c1, "hello-1", time.Second)
	if !ok {
		t.Fatal("c1 round-trip timed out")
	}
	reply2, ok := udpRoundTrip(t, c2, "hello-2", time.Second)
	if !ok {
		t.Fatal("c2 round-trip timed out")
	}
	src1, pay1, ok1 := strings.Cut(reply1, "|")
	src2, pay2, ok2 := strings.Cut(reply2, "|")
	if !ok1 || !ok2 || pay1 != "hello-1" || pay2 != "hello-2" {
		t.Fatalf("unexpected echo payloads: %q, %q", reply1, reply2)
	}
	if src1 == src2 {
		t.Fatalf("two distinct client ports shared upstream port %s", src1)
	}

	st := getUDPStatus(t, tcpProxy.ControlURL())
	if st.Mode != "clean" || st.TotalFlows != 2 || st.ActiveFlows != 2 || st.BlackholedFlows != 0 {
		t.Fatalf("unexpected clean status: %+v", st)
	}
	if st.PacketsC2S < 2 || st.PacketsS2C < 2 || st.DroppedC2S != 0 || st.DroppedS2C != 0 {
		t.Fatalf("unexpected clean packet counters: %+v", st)
	}

	// 2. existing_flows blackhole drops c1 & c2 in BOTH directions while a
	// brand-new client port c3 passes cleanly.
	st = postUDPJSON(t, tcpProxy.ControlURL(), "/udp/blackhole", `{"mode":"existing_flows"}`)
	if st.Mode != "existing_flows" || st.ActiveFlows != 0 || st.BlackholedFlows != 2 {
		t.Fatalf("unexpected existing_flows status: %+v", st)
	}

	// Client->server on blackholed flow c1 must be silently dropped.
	if reply, ok := udpRoundTrip(t, c1, "drop-c1", 120*time.Millisecond); ok {
		t.Fatalf("blackholed c1 unexpectedly received %q", reply)
	}
	// Server->client unsolicited packet on blackholed flow c1 must also be dropped.
	udpEcho.SendTo(t, src1, "unsolicited-s2c")
	_ = c1.SetReadDeadline(time.Now().Add(120 * time.Millisecond))
	buf := make([]byte, 256)
	if n, err := c1.Read(buf); err == nil {
		t.Fatalf("blackholed c1 unexpectedly received s2c packet %q", string(buf[:n]))
	}

	// New client port c3 (simulating rebindUDP after mobile roam) passes cleanly!
	c3 := dialUDPClient(t, udpProxy.ListenAddr())
	reply3, ok := udpRoundTrip(t, c3, "roamed-c3", time.Second)
	if !ok {
		t.Fatal("new flow c3 timed out during existing_flows blackhole")
	}
	src3, pay3, ok3 := strings.Cut(reply3, "|")
	if !ok3 || pay3 != "roamed-c3" || src3 == src1 || src3 == src2 {
		t.Fatalf("unexpected c3 reply: %q (src1=%s src2=%s)", reply3, src1, src2)
	}

	st = getUDPStatus(t, tcpProxy.ControlURL())
	if st.TotalFlows != 3 || st.ActiveFlows != 1 || st.BlackholedFlows != 2 {
		t.Fatalf("unexpected status after c3 roam: %+v", st)
	}
	if st.DroppedC2S < 1 || st.DroppedS2C < 1 {
		t.Fatalf("expected dropped_c2s >= 1 and dropped_s2c >= 1, got %+v", st)
	}

	// 3. all blackhole with duration_ms drops both existing (c3) and new (c4)
	// flows, and auto-expires after duration_ms.
	st = postUDPJSON(t, tcpProxy.ControlURL(), "/udp/blackhole", `{"mode":"all","duration_ms":250}`)
	if st.Mode != "all" || st.BlackholeRemainingMS <= 0 || st.ActiveFlows != 0 || st.BlackholedFlows != 3 {
		t.Fatalf("unexpected all-blackhole status: %+v", st)
	}
	if reply, ok := udpRoundTrip(t, c3, "drop-c3-all", 100*time.Millisecond); ok {
		t.Fatalf("c3 unexpectedly passed during all blackhole: %q", reply)
	}
	c4 := dialUDPClient(t, udpProxy.ListenAddr())
	if reply, ok := udpRoundTrip(t, c4, "drop-c4-all", 100*time.Millisecond); ok {
		t.Fatalf("new flow c4 unexpectedly passed during all blackhole: %q", reply)
	}

	// Poll /udp/status until the 250ms auto-expiry window completes, then verify both c1 and c4 work again.
	expiryTimer := time.NewTimer(2 * time.Second)
	defer expiryTimer.Stop()
	expiryTicker := time.NewTicker(5 * time.Millisecond)
	defer expiryTicker.Stop()
	for {
		st = getUDPStatus(t, tcpProxy.ControlURL())
		if st.Mode == "clean" && st.BlackholeRemainingMS == 0 {
			break
		}
		select {
		case <-expiryTicker.C:
		case <-expiryTimer.C:
			t.Fatalf("timed out waiting for timed all blackhole to expire; last status=%+v", st)
		}
	}
	if _, ok := udpRoundTrip(t, c1, "after-expiry-c1", time.Second); !ok {
		t.Fatal("c1 failed to recover after timed all blackhole expired")
	}
	if _, ok := udpRoundTrip(t, c4, "after-expiry-c4", time.Second); !ok {
		t.Fatal("c4 failed after timed all blackhole expired")
	}
	st = getUDPStatus(t, tcpProxy.ControlURL())
	if st.Mode != "clean" || st.TotalFlows != 4 || st.ActiveFlows != 4 || st.BlackholedFlows != 0 {
		t.Fatalf("unexpected status after auto-expiry: %+v", st)
	}

	// 4. Indefinite all blackhole clears immediately on POST /udp/clean.
	postUDPJSON(t, tcpProxy.ControlURL(), "/udp/blackhole", `{"mode":"all"}`)
	if reply, ok := udpRoundTrip(t, c3, "drop-indef", 100*time.Millisecond); ok {
		t.Fatalf("c3 unexpectedly passed during indefinite all blackhole: %q", reply)
	}
	st = postUDPJSON(t, tcpProxy.ControlURL(), "/udp/clean", "")
	if st.Mode != "clean" || st.BlackholedFlows != 0 {
		t.Fatalf("unexpected status after /udp/clean: %+v", st)
	}
	if _, ok := udpRoundTrip(t, c3, "after-clean", time.Second); !ok {
		t.Fatal("c3 failed after /udp/clean")
	}

	// 5. Invalid mode returns 400 Bad Request.
	resp, err := http.Post(tcpProxy.ControlURL()+"/udp/blackhole", "application/json", bytes.NewBufferString(`{"mode":"bogus"}`))
	if err != nil {
		t.Fatalf("POST invalid mode: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid mode status = %d, want 400", resp.StatusCode)
	}

	// 6. Verify netfault.jsonl recorded UDP events.
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		`"event":"udp_start"`,
		`"event":"udp_set_upstream"`,
		`"event":"udp_flow_open"`,
		`"event":"udp_blackhole"`,
		`"event":"udp_blackhole_expired"`,
		`"event":"udp_clean"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("netfault.jsonl missing %s:\n%s", want, text)
		}
	}
}

func TestUDPFaultProxyImpairAndRebindUpstream(t *testing.T) {
	t.Parallel()
	echo := startUDPEchoServer(t)

	logPath := filepath.Join(t.TempDir(), "netfault.jsonl")
	tcpProxy, err := StartNetFaultProxy("127.0.0.1:1", ProfileClean, logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcpProxy.Close() })

	udpProxy, err := StartUDPFaultProxy(echo.Addr(), tcpProxy.logEvent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udpProxy.Close() })
	tcpProxy.AttachUDP(udpProxy)

	c := dialUDPClient(t, udpProxy.ListenAddr())

	// 1. Baseline round-trip records initial upstream port.
	reply1, ok := udpRoundTrip(t, c, "before-rebind", time.Second)
	if !ok {
		t.Fatal("baseline round-trip failed")
	}
	src1, _, found := strings.Cut(reply1, "|")
	if !found {
		t.Fatalf("unexpected reply %q", reply1)
	}

	// 2. Rebind upstream simulates NAT mapping port drift without changing client socket.
	resp, err := http.Post(tcpProxy.ControlURL()+"/udp/rebind_upstream", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /udp/rebind_upstream: %v", err)
	}
	var rebindResp struct {
		Rebound int `json:"rebound"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rebindResp); err != nil {
		t.Fatalf("decode rebind response: %v", err)
	}
	_ = resp.Body.Close()
	if rebindResp.Rebound != 1 {
		t.Fatalf("rebound = %d, want 1", rebindResp.Rebound)
	}

	reply2, ok := udpRoundTrip(t, c, "after-rebind", time.Second)
	if !ok {
		t.Fatal("round-trip after rebind failed")
	}
	src2, _, found := strings.Cut(reply2, "|")
	if !found {
		t.Fatalf("unexpected reply %q", reply2)
	}
	if src1 == src2 {
		t.Fatalf("upstream source addr did not change after rebind: both %q", src1)
	}

	// 3. One-way delay of 40ms => round-trip >= 70ms.
	st := postUDPJSON(t, tcpProxy.ControlURL(), "/udp/impair", `{"delay_ms":40,"jitter_ms":0,"loss_pct":0}`)
	if st.DelayMS != 40 || st.LossPct != 0 {
		t.Fatalf("unexpected status after /udp/impair: %+v", st)
	}
	t0 := time.Now()
	if _, ok := udpRoundTrip(t, c, "delayed", time.Second); !ok {
		t.Fatal("delayed round-trip failed")
	}
	if elapsed := time.Since(t0); elapsed < 65*time.Millisecond {
		t.Fatalf("delayed round-trip too fast: %v (want >= 65ms)", elapsed)
	}

	// 4. 100% loss drops datagrams and increments dropped counters; /udp/clean resets.
	st = postUDPJSON(t, tcpProxy.ControlURL(), "/udp/impair", `{"delay_ms":0,"jitter_ms":0,"loss_pct":100}`)
	if st.LossPct != 100 {
		t.Fatalf("loss_pct = %v, want 100", st.LossPct)
	}
	if reply, ok := udpRoundTrip(t, c, "dropped", 100*time.Millisecond); ok {
		t.Fatalf("unexpected reply under 100%% loss: %q", reply)
	}
	st = postUDPJSON(t, tcpProxy.ControlURL(), "/udp/clean", "")
	if st.DelayMS != 0 || st.JitterMS != 0 || st.LossPct != 0 {
		t.Fatalf("impairment not cleared by /udp/clean: %+v", st)
	}
	if _, ok := udpRoundTrip(t, c, "clean-again", time.Second); !ok {
		t.Fatal("round-trip failed after /udp/clean")
	}

	// 5. Invalid /udp/impair parameters return 400 Bad Request.
	badResp, err := http.Post(tcpProxy.ControlURL()+"/udp/impair", "application/json", bytes.NewBufferString(`{"delay_ms":-1,"loss_pct":150}`))
	if err != nil {
		t.Fatalf("POST invalid /udp/impair: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid /udp/impair status = %d, want 400", badResp.StatusCode)
	}

	// 6. Concurrent RebindUpstream + SetBlackhole/Clean must be race-free, and
	// Close() must cancel and drain in-flight delayed sends promptly.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 10 {
			_, _ = udpProxy.RebindUpstream()
		}
	}()
	go func() {
		defer wg.Done()
		for range 10 {
			udpProxy.SetBlackhole(UDPModeExistingFlows, 0)
			udpProxy.Clean()
		}
	}()
	wg.Wait()

	udpProxy.SetImpairment(5000, 0, 0)
	_, _ = c.Write([]byte("in-flight-during-close"))
	delayTimer := time.NewTimer(2 * time.Second)
	defer delayTimer.Stop()
	delayTicker := time.NewTicker(time.Millisecond)
	defer delayTicker.Stop()
	for udpProxy.DelayedInFlight() < 1 {
		select {
		case <-delayTicker.C:
		case <-delayTimer.C:
			t.Fatalf("timed out waiting for delayed packet to enter impairment timer (in_flight=%d)", udpProxy.DelayedInFlight())
		}
	}
	closeStart := time.Now()
	_ = udpProxy.Close()
	if elapsed := time.Since(closeStart); elapsed > time.Second {
		t.Fatalf("Close() waited too long for delayed packet timer: %v", elapsed)
	}
}
