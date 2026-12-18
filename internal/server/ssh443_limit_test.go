package server

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"
)

// addrConn wraps a net.Conn (e.g. net.Pipe) with a custom RemoteAddr and a
// close counter so HandleConn tests can exercise per-IP limits and verify
// rejected connections are closed.
type addrConn struct {
	net.Conn
	remote net.Addr
	closed atomic.Int32
}

func (c *addrConn) RemoteAddr() net.Addr { return c.remote }

func (c *addrConn) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

func newPipeAddrConn(t *testing.T, ip string, port int) (srv *addrConn, cli net.Conn) {
	t.Helper()
	s, c := net.Pipe()
	t.Cleanup(func() {
		_ = c.Close()
		_ = s.Close()
	})
	return &addrConn{
		Conn:   s,
		remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: port},
	}, c
}

func TestHandleConnSSHLimitGlobalCap(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	s.sshLimiter = newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       1,
		maxConnsPerIP:  8,
		ratePerIP:      rate.Limit(100),
		burstPerIP:     100,
		maxEntries:     100,
		exemptLoopback: false,
	})

	var handshakes atomic.Int32
	origCfgCb := s.SSH.ServerConfigCallback
	s.SSH.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
		handshakes.Add(1)
		return origCfgCb(ctx)
	}

	ws443Labels := map[string]string{"transport": "ws443"}
	rejectedLabels := map[string]string{"reason": "sshlimit"}

	// 1. First connection is admitted and blocks in SSH handshake on net.Pipe.
	srv1, cli1 := newPipeAddrConn(t, "203.0.113.10", 40001)
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		s.HandleConn(srv1)
	}()
	t.Cleanup(func() {
		_ = cli1.Close()
		<-done1
	})

	if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 1 }); got != 1 {
		t.Fatalf("ws443 active gauge after c1 = %v, want 1", got)
	}
	waitFor(t, "c1 enters SSH handshake", func() bool { return handshakes.Load() == 1 })

	// 2. Second connection (even from a different IP) hits global cap and is
	// rejected before SSH handshake.
	srv2, cli2 := newPipeAddrConn(t, "203.0.113.11", 40002)
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		s.HandleConn(srv2)
	}()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		_ = cli2.Close()
		<-done2
		t.Fatalf("c2 was not rejected promptly at global cap")
	}

	if got := srv2.closed.Load(); got != 1 {
		t.Fatalf("rejected c2 close count = %d, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", rejectedLabels); got != 1 {
		t.Fatalf("sshconn_rejected{reason=sshlimit} = %v, want 1", got)
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("handshakes after rejected c2 = %d, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", ws443Labels); got != 1 {
		t.Fatalf("ws443 active gauge after rejected c2 = %v, want 1", got)
	}

	// 3. Closing c1 releases the slot and decrements the ws443 gauge to 0.
	_ = cli1.Close()
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatalf("c1 HandleConn did not return after client close")
	}
	if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 0 }); got != 0 {
		t.Fatalf("ws443 active gauge after c1 close = %v, want 0", got)
	}

	// 4. Third connection is admitted now that the slot is free.
	srv3, cli3 := newPipeAddrConn(t, "203.0.113.10", 40003)
	done3 := make(chan struct{})
	go func() {
		defer close(done3)
		s.HandleConn(srv3)
	}()
	t.Cleanup(func() {
		_ = cli3.Close()
		<-done3
	})

	if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 1 }); got != 1 {
		t.Fatalf("ws443 active gauge after c3 = %v, want 1", got)
	}
	waitFor(t, "c3 enters SSH handshake", func() bool { return handshakes.Load() == 2 })

	_ = cli3.Close()
	select {
	case <-done3:
	case <-time.After(2 * time.Second):
		t.Fatalf("c3 HandleConn did not return after client close")
	}
	if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 0 }); got != 0 {
		t.Fatalf("ws443 active gauge after c3 close = %v, want 0", got)
	}
}

func TestHandleConnSSHLimitPerIPCap(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	s.sshLimiter = newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       8,
		maxConnsPerIP:  1,
		ratePerIP:      rate.Limit(100),
		burstPerIP:     100,
		maxEntries:     100,
		exemptLoopback: false,
	})

	var handshakes atomic.Int32
	origCfgCb := s.SSH.ServerConfigCallback
	s.SSH.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
		handshakes.Add(1)
		return origCfgCb(ctx)
	}

	ws443Labels := map[string]string{"transport": "ws443"}
	rejectedLabels := map[string]string{"reason": "sshlimit"}

	// 1. First connection from 203.0.113.10 is admitted.
	srv1, cli1 := newPipeAddrConn(t, "203.0.113.10", 41001)
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		s.HandleConn(srv1)
	}()
	t.Cleanup(func() {
		_ = cli1.Close()
		<-done1
	})

	if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 1 }); got != 1 {
		t.Fatalf("ws443 active gauge after c1 = %v, want 1", got)
	}
	waitFor(t, "c1 enters SSH handshake", func() bool { return handshakes.Load() == 1 })

	// 2. Second concurrent connection from the same IP is rejected.
	srv2, cli2 := newPipeAddrConn(t, "203.0.113.10", 41002)
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		s.HandleConn(srv2)
	}()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		_ = cli2.Close()
		<-done2
		t.Fatalf("same-IP c2 was not rejected promptly")
	}

	if got := srv2.closed.Load(); got != 1 {
		t.Fatalf("rejected c2 close count = %d, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", rejectedLabels); got != 1 {
		t.Fatalf("sshconn_rejected{reason=sshlimit} = %v, want 1", got)
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("handshakes after rejected same-IP c2 = %d, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", ws443Labels); got != 1 {
		t.Fatalf("ws443 active gauge after rejected c2 = %v, want 1", got)
	}

	// 3. Connection from a different IP (203.0.113.11) is admitted while c1 is active.
	srv3, cli3 := newPipeAddrConn(t, "203.0.113.11", 41003)
	done3 := make(chan struct{})
	go func() {
		defer close(done3)
		s.HandleConn(srv3)
	}()
	t.Cleanup(func() {
		_ = cli3.Close()
		<-done3
	})

	if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 2 }); got != 2 {
		t.Fatalf("ws443 active gauge with c1+c3 = %v, want 2", got)
	}
	waitFor(t, "c3 enters SSH handshake", func() bool { return handshakes.Load() == 2 })

	// 4. Closing both active connections returns ws443 gauge and limiter active count to 0.
	_ = cli1.Close()
	_ = cli3.Close()
	for _, ch := range []chan struct{}{done1, done3} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("HandleConn goroutine did not return after client close")
		}
	}
	if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 0 }); got != 0 {
		t.Fatalf("ws443 active gauge after closing all = %v, want 0", got)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", rejectedLabels); got != 1 {
		t.Fatalf("final sshconn_rejected{reason=sshlimit} = %v, want 1", got)
	}
	s.sshLimiter.mu.Lock()
	active := s.sshLimiter.active
	s.sshLimiter.mu.Unlock()
	if active != 0 {
		t.Fatalf("limiter active count after closing all = %d, want 0", active)
	}
}

func TestTrackedConnActiveLabelIdempotentClose(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       4,
		maxConnsPerIP:  4,
		ratePerIP:      rate.Limit(100),
		burstPerIP:     100,
		maxEntries:     100,
		exemptLoopback: false,
	})

	addr := &net.TCPAddr{IP: net.ParseIP("203.0.113.20"), Port: 42000}

	// Explicit ws443 label decrements ws443 exactly once even on double Close.
	entWS, ok := lim.admitAll(addr)
	if !ok {
		t.Fatal("admitAll ws443 failed")
	}
	s.metrics.IncSSHConnsActive("ws443")
	tcWS := &trackedConn{
		Conn:        newStubConn(addr),
		limiter:     lim,
		metrics:     s.metrics,
		entry:       entWS,
		activeLabel: "ws443",
	}

	// Empty label defaults to tcp22 and decrements tcp22 exactly once.
	entTCP, ok := lim.admitAll(addr)
	if !ok {
		t.Fatal("admitAll tcp22 failed")
	}
	s.metrics.IncSSHConnsActive("tcp22")
	tcTCP := &trackedConn{
		Conn:    newStubConn(addr),
		limiter: lim,
		metrics: s.metrics,
		entry:   entTCP,
	}

	_ = tcWS.Close()
	_ = tcWS.Close()
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "ws443"}); got != 0 {
		t.Fatalf("ws443 gauge after double Close = %v, want 0", got)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "tcp22"}); got != 1 {
		t.Fatalf("tcp22 gauge while still open = %v, want 1", got)
	}

	_ = tcTCP.Close()
	_ = tcTCP.Close()
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "tcp22"}); got != 0 {
		t.Fatalf("tcp22 gauge after double Close = %v, want 0", got)
	}

	lim.mu.Lock()
	active := lim.active
	lim.mu.Unlock()
	if active != 0 {
		t.Fatalf("limiter active after closing both = %d, want 0", active)
	}
}
