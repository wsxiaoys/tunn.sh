package socks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

type fakeExitSession struct {
	mu      sync.Mutex
	targets []string
	closed  atomic.Bool
	backend string // loopback echo server address
}

func (f *fakeExitSession) DialTCP(_ context.Context, host string, port uint16) (net.Conn, error) {
	f.mu.Lock()
	f.targets = append(f.targets, net.JoinHostPort(host, strconv.Itoa(int(port))))
	backend := f.backend
	f.mu.Unlock()
	return net.Dial("tcp", backend)
}

func (f *fakeExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("udp not used in test")
}

func (f *fakeExitSession) Close() error {
	f.closed.Store(true)
	return nil
}

func (f *fakeExitSession) dialed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.targets...)
}

func TestExitRoutingPublicPrivateTunnAndClear(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	routeRelay(t, fn.addr)

	directEchoAddr := startEcho(t)
	_, directEchoPortStr, _ := net.SplitHostPort(directEchoAddr)
	directEchoPort, _ := strconv.Atoi(directEchoPortStr)

	exitEchoAddr := startEcho(t)

	var mu sync.Mutex
	var dialedNodes []exit.ExitNode
	var sessions []*fakeExitSession
	exitRemoteIP := netip.MustParseAddr("198.51.100.77")

	s, err := Start(Config{
		Dialer: newTestDialer(signer),
		Nodes: []NodeEntry{
			{Name: "laptop", HostKey: fn.hostKeyLine},
			{Name: "tokyo-vps", HostKey: fn.hostKeyLine},
			{Name: "unpinned", HostKey: ""},
		},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
				mu.Lock()
				dialedNodes = append(dialedNodes, node)
				sess := &fakeExitSession{backend: exitEchoAddr}
				sessions = append(sessions, sess)
				mu.Unlock()
				return exit.DialResult{
					Session:  sess,
					PathKind: "direct-wan",
					RemoteIP: exitRemoteIP,
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Reject unknown and unpinned nodes.
	if _, err := s.SetExit(context.Background(), "missing"); err == nil {
		t.Fatal("SetExit(missing) = nil, want error")
	}
	if _, err := s.SetExit(context.Background(), "unpinned"); err == nil {
		t.Fatal("SetExit(unpinned) = nil, want error")
	}

	// Select tokyo-vps (case-insensitive).
	st, err := s.SetExit(context.Background(), "TOKYO-VPS")
	if err != nil {
		t.Fatalf("SetExit(TOKYO-VPS): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("SetExit status = %q, want %q", st, exit.StatusDirectWAN)
	}
	mu.Lock()
	if len(dialedNodes) != 1 || dialedNodes[0].Name != "tokyo-vps" || dialedNodes[0].HostKey != fn.hostKeyLine {
		t.Fatalf("dialedNodes = %+v, want tokyo-vps with pinned host key", dialedNodes)
	}
	sess := sessions[0]
	mu.Unlock()

	// 1. Public domain routes through exit.
	c, rep := via(t, s, "example.com", 443)
	if rep != repSuccess {
		t.Fatalf("CONNECT example.com:443 rep = %#x, want success", rep)
	}
	msg := "hello-public-domain"
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatal(err)
	}
	if got := string(readFull(t, c, len(msg))); got != msg {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
	_ = c.Close()

	// 2. Public IP (different from exitRemoteIP) routes through exit.
	c, rep = via(t, s, "93.184.216.34", 80)
	if rep != repSuccess {
		t.Fatalf("CONNECT 93.184.216.34:80 rep = %#x, want success", rep)
	}
	_ = c.Close()

	// 3. Private/loopback IP stays direct while exit is active.
	c, rep = via(t, s, "127.0.0.1", directEchoPort)
	if rep != repSuccess {
		t.Fatalf("CONNECT 127.0.0.1:%d rep = %#x, want success", directEchoPort, rep)
	}
	msg = "hello-direct-loopback"
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatal(err)
	}
	if got := string(readFull(t, c, len(msg))); got != msg {
		t.Fatalf("loopback echo = %q, want %q", got, msg)
	}
	_ = c.Close()

	// 4. *.tunn stays on the node SSH pool while exit is active.
	c, rep = via(t, s, "laptop.tunn", directEchoPort)
	if rep != repSuccess {
		t.Fatalf("CONNECT laptop.tunn:%d rep = %#x, want success", directEchoPort, rep)
	}
	msg = "hello-tunn-node"
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatal(err)
	}
	if got := string(readFull(t, c, len(msg))); got != msg {
		t.Fatalf("tunn echo = %q, want %q", got, msg)
	}
	_ = c.Close()

	// Verify only public targets went through the exit session.
	gotTargets := sess.dialed()
	wantTargets := []string{"example.com:443", "93.184.216.34:80"}
	if len(gotTargets) != len(wantTargets) || gotTargets[0] != wantTargets[0] || gotTargets[1] != wantTargets[1] {
		t.Fatalf("exit session targets = %v, want %v", gotTargets, wantTargets)
	}
	if chs := fn.channels(); len(chs) != 1 {
		t.Fatalf("fakeNode channels = %v, want 1 channel for laptop.tunn", chs)
	}

	// Verify bypass rules directly (local domains, private IPs, zoned IPs, exit self-IP hairpin).
	for _, host := range []string{
		"localhost",
		"foo.localhost",
		"printer.local",
		"nas.lan",
		"stun.cloudflare.com",
		"stun.chat.bilibili.com",
		"127.0.0.1",
		"10.0.0.5",
		"192.168.1.2",
		"::1",
		"fe80::1%en0",
		exitRemoteIP.String(),
	} {
		if s.exitClient.SelectedNode().Name != "" && !s.mixed.ShouldRouteDirect(host) {
			t.Errorf("shouldUseExit(%q) = true, want false", host)
		}
	}
	for _, host := range []string{"tunn.sh", "app.tunn.sh", "example.com", "93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"} {
		if s.exitClient.SelectedNode().Name == "" || s.mixed.ShouldRouteDirect(host) {
			t.Errorf("shouldUseExit(%q) = false, want true", host)
		}
	}

	// 5. Clearing exit closes the session and reverts to direct.
	st, err = s.SetExit(context.Background(), "")
	if err != nil {
		t.Fatalf("SetExit(clear): %v", err)
	}
	if st != exit.StatusIdle {
		t.Fatalf("SetExit(clear) status = %q, want %q", st, exit.StatusIdle)
	}
	if !sess.closed.Load() {
		t.Fatal("exit session was not closed on clear")
	}
	if got := s.exitClient.SelectedNode(); got.Name != "" {
		t.Fatalf("SelectedNode() after clear = %+v, want empty", got)
	}
}

func TestExitResetUpdateNodesAndClose(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	exitEchoAddr := startEcho(t)

	var mu sync.Mutex
	var sessions []*fakeExitSession

	s, err := Start(Config{
		Dialer: noopDialer{},
		Nodes:  []NodeEntry{{Name: "tokyo-vps", HostKey: fn.hostKeyLine}},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
				sess := &fakeExitSession{backend: exitEchoAddr}
				mu.Lock()
				sessions = append(sessions, sess)
				mu.Unlock()
				return exit.DialResult{
					Session:  sess,
					PathKind: "direct",
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}

	// Reset drops the stale exit session while keeping tokyo-vps selected.
	if _, err := s.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	mu.Lock()
	firstSess := sessions[0]
	mu.Unlock()
	if !firstSess.closed.Load() {
		t.Fatal("first exit session was not closed by Server.Reset()")
	}
	if got := s.exitClient.SelectedNode().Name; got != "tokyo-vps" {
		t.Fatalf("SelectedNode().Name after Reset() = %q, want tokyo-vps", got)
	}

	// Next public request lazily re-dials the exit session.
	c, rep := via(t, s, "example.org", 443)
	if rep != repSuccess {
		t.Fatalf("CONNECT example.org:443 after Reset rep = %#x, want success", rep)
	}
	_ = c.Close()

	mu.Lock()
	if len(sessions) != 2 {
		t.Fatalf("exit dial count after Reset + request = %d, want 2", len(sessions))
	}
	secondSess := sessions[1]
	mu.Unlock()
	if secondSess.closed.Load() {
		t.Fatal("second exit session unexpectedly closed")
	}

	// UpdateNodes removing tokyo-vps clears the exit selection and closes the session.
	s.UpdateNodes([]NodeEntry{{Name: "other-node", HostKey: fn.hostKeyLine}})
	if !secondSess.closed.Load() {
		t.Fatal("second exit session was not closed when UpdateNodes removed it")
	}
	if got := s.exitClient.SelectedNode().Name; got != "" {
		t.Fatalf("SelectedNode().Name after UpdateNodes removal = %q, want empty", got)
	}

	// Re-add and select, then Close() closes the exit session cleanly.
	s.UpdateNodes([]NodeEntry{{Name: "tokyo-vps", HostKey: fn.hostKeyLine}})
	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit(re-select): %v", err)
	}
	mu.Lock()
	thirdSess := sessions[2]
	mu.Unlock()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !thirdSess.closed.Load() {
		t.Fatal("third exit session was not closed by Server.Close()")
	}
}

func TestExitFailedSetExitClearsSelectionAndHostKeyRotation(t *testing.T) {
	signer := testSigner(t)
	fn1 := startFakeNode(t, signer.PublicKey())
	fn2 := startFakeNode(t, signer.PublicKey())
	exitEchoAddr := startEcho(t)

	var mu sync.Mutex
	var sessions []*fakeExitSession

	s, err := Start(Config{
		Dialer: noopDialer{},
		Nodes: []NodeEntry{
			{Name: "tokyo-vps", HostKey: fn1.hostKeyLine},
			{Name: "broken-vps", HostKey: fn1.hostKeyLine},
		},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
				if node.Name == "broken-vps" {
					return exit.DialResult{}, exit.ErrUDPBlocked
				}
				sess := &fakeExitSession{backend: exitEchoAddr}
				mu.Lock()
				sessions = append(sessions, sess)
				mu.Unlock()
				return exit.DialResult{
					Session:  sess,
					PathKind: "direct-wan",
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// 1. Failed SetExit clears selection instead of leaving a broken node selected.
	if _, err := s.SetExit(context.Background(), "broken-vps"); !errors.Is(err, exit.ErrUDPBlocked) {
		t.Fatalf("SetExit(broken-vps) err = %v, want ErrUDPBlocked", err)
	}
	if got := s.exitClient.SelectedNode(); got.Name != "" {
		t.Fatalf("SelectedNode() after failed SetExit = %+v, want empty", got)
	}
	// Direct browsing still works after failed SetExit.
	directEcho := startEcho(t)
	_, portStr, _ := net.SplitHostPort(directEcho)
	port, _ := strconv.Atoi(portStr)
	c, rep := via(t, s, "127.0.0.1", port)
	if rep != repSuccess {
		t.Fatalf("direct CONNECT after failed SetExit rep = %#x, want success", rep)
	}
	_ = c.Close()

	// 2. Active exit node whose host key rotates in UpdateNodes is cleared.
	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit(tokyo-vps): %v", err)
	}
	mu.Lock()
	sess := sessions[0]
	mu.Unlock()
	s.UpdateNodes([]NodeEntry{{Name: "tokyo-vps", HostKey: fn2.hostKeyLine}})
	if !sess.closed.Load() {
		t.Fatal("exit session was not closed on host key rotation")
	}
	if got := s.exitClient.SelectedNode(); got.Name != "" {
		t.Fatalf("SelectedNode() after host key rotation = %+v, want empty", got)
	}

	// 3. Special-purpose IPv4/IPv6 prefixes stay direct (aligned with exit.IsAllowedExitIP).
	r := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	for _, host := range []string{"0.0.0.1", "192.0.0.1", "192.88.99.1", "240.0.0.1", "2002::1"} {
		if r.Match(host) != exitroute.ActionDirect {
			t.Errorf("exitRouter.Match(%q) = %v, want ActionDirect", host, r.Match(host))
		}
	}
}

type clearOnDialSession struct {
	client *exit.Client
}

func (c *clearOnDialSession) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	c.client.Clear()
	return nil, exit.ErrNoExitNode
}

func (c *clearOnDialSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (c *clearOnDialSession) Close() error { return nil }

func TestExitOpenFallsBackToDirectOnErrNoExitNode(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	directEcho := startEcho(t)
	_, portStr, _ := net.SplitHostPort(directEcho)

	var directCalled atomic.Bool
	var srv *Server
	var err error
	srv, err = Start(Config{
		Dialer: noopDialer{},
		Nodes:  []NodeEntry{{Name: "tokyo-vps", HostKey: fn.hostKeyLine}},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{
					Session:  &clearOnDialSession{client: srv.exitClient},
					PathKind: "direct",
				}, nil
			},
		},
		DirectDial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			directCalled.Store(true)
			var d net.Dialer
			return d.DialContext(ctx, network, directEcho)
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	if _, err := srv.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}

	portNum, _ := strconv.Atoi(portStr)
	echoVia(t, srv, "nonexistent.invalid", portNum, "fallback-direct\n")
	if !directCalled.Load() {
		t.Fatal("expected fallthrough to DirectDial when DialTCP returned ErrNoExitNode")
	}
}

func TestExitConcurrentSameNodeRetryPreservesHealthySession(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	exitEchoAddr := startEcho(t)

	call1Started := make(chan struct{})
	releaseCall1 := make(chan struct{})
	var dialNum atomic.Int32
	var healthySess *fakeExitSession

	s, err := Start(Config{
		Dialer: noopDialer{},
		Nodes:  []NodeEntry{{Name: "tokyo-vps", HostKey: fn.hostKeyLine}},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
				n := dialNum.Add(1)
				if n == 1 {
					close(call1Started)
					<-releaseCall1
					return exit.DialResult{}, exit.ErrUDPBlocked
				}
				healthySess = &fakeExitSession{backend: exitEchoAddr}
				return exit.DialResult{
					Session:  healthySess,
					PathKind: "direct-wan",
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Call 1 starts dialing tokyo-vps and stalls.
	call1Done := make(chan error, 1)
	go func() {
		_, err := s.SetExit(context.Background(), "tokyo-vps")
		call1Done <- err
	}()
	<-call1Started

	// Call 2 clears, then Call 3 retries tokyo-vps and succeeds.
	if _, err := s.SetExit(context.Background(), ""); err != nil {
		t.Fatalf("SetExit(clear): %v", err)
	}
	st, err := s.SetExit(context.Background(), "tokyo-vps")
	if err != nil {
		t.Fatalf("SetExit(retry tokyo-vps): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("retry status = %q, want %q", st, exit.StatusDirectWAN)
	}

	// Now unblock stale Call 1 so it fails; it must NOT clear or close Call 3's
	// healthy session for the same node!
	close(releaseCall1)
	if err := <-call1Done; !errors.Is(err, exit.ErrUDPBlocked) {
		t.Fatalf("stale call 1 err = %v, want ErrUDPBlocked", err)
	}

	if got := s.exitClient.SelectedNode().Name; got != "tokyo-vps" {
		t.Fatalf("SelectedNode().Name after stale failure = %q, want tokyo-vps", got)
	}
	if got := s.exitClient.Status(); got != exit.StatusDirectWAN {
		t.Fatalf("Status() after stale failure = %q, want %q", got, exit.StatusDirectWAN)
	}
	if healthySess.closed.Load() {
		t.Fatal("stale failed SetExit closed the newer healthy session")
	}
}

func TestSetExitRouteParsingAndSplitRouting(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	directEchoAddr := startEcho(t)
	exitEchoAddr := startEcho(t)

	var directMu sync.Mutex
	var directTargets []string
	var exitSess *fakeExitSession
	exitRemoteIP := netip.MustParseAddr("198.51.100.77")

	s, err := Start(Config{
		Dialer: noopDialer{},
		Nodes:  []NodeEntry{{Name: "tokyo-vps", HostKey: fn.hostKeyLine}},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
				exitSess = &fakeExitSession{backend: exitEchoAddr}
				return exit.DialResult{
					Session:  exitSess,
					PathKind: "direct-wan",
					RemoteIP: exitRemoteIP,
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	s.directDialMu.Lock()
	s.directDialFn = func(_ context.Context, _, addr string) (net.Conn, error) {
		directMu.Lock()
		directTargets = append(directTargets, addr)
		directMu.Unlock()
		return net.Dial("tcp", directEchoAddr)
	}
	s.directDialMu.Unlock()

	resetCounts := func() {
		directMu.Lock()
		directTargets = nil
		directMu.Unlock()
		if exitSess != nil {
			exitSess.mu.Lock()
			exitSess.targets = nil
			exitSess.mu.Unlock()
		}
	}
	getDirect := func() []string {
		directMu.Lock()
		defer directMu.Unlock()
		return append([]string(nil), directTargets...)
	}

	// Default policy is ModeAll (canonical "").
	if got := s.ExitRoute(); got != "" {
		t.Fatalf("default ExitRoute() = %q, want empty", got)
	}

	// Valid SetExitRoute inputs and canonical forms.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"all", ""},
		{" ALL ", ""},
		{"bypass:86", "bypass:86"},
		{"only:86", "only:86"},
		{"bypass:0x56", "bypass:86"},
	} {
		got, err := s.SetExitRoute(tc.raw)
		if err != nil {
			t.Fatalf("SetExitRoute(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("SetExitRoute(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if cur := s.ExitRoute(); cur != tc.want {
			t.Fatalf("ExitRoute() after %q = %q, want %q", tc.raw, cur, tc.want)
		}
	}

	// Invalid SetExitRoute inputs return error and preserve previous policy.
	if _, err := s.SetExitRoute("bypass:86"); err != nil {
		t.Fatalf("SetExitRoute(bypass:86): %v", err)
	}
	for _, bad := range []string{"bypass", "bypass:0", "only:abc", "direct:86", "all:86"} {
		if _, err := s.SetExitRoute(bad); err == nil {
			t.Errorf("SetExitRoute(%q) = nil, want error", bad)
		}
	}
	if got := s.ExitRoute(); got != "bypass:86" {
		t.Fatalf("ExitRoute() after invalid inputs = %q, want bypass:86", got)
	}

	// Activate exit node.
	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}

	connect := func(host string, port int) {
		t.Helper()
		c, rep := via(t, s, host, port)
		if rep != repSuccess {
			t.Fatalf("CONNECT %s:%d rep = %#x, want success", host, port, rep)
		}
		const msg = "ping"
		if _, err := io.WriteString(c, msg); err != nil {
			t.Fatal(err)
		}
		if got := string(readFull(t, c, len(msg))); got != msg {
			t.Fatalf("echo(%s) = %q, want %q", host, got, msg)
		}
		_ = c.Close()
	}

	// 1. bypass:86 -> 0x56 IP/domain go direct; other public hosts go via exit.
	if _, err := s.SetExitRoute("bypass:86"); err != nil {
		t.Fatalf("SetExitRoute(bypass:86): %v", err)
	}
	resetCounts()
	connect("223.5.5.5", 443)
	connect("baidu.com", 443)
	connect("8.8.8.8", 443)
	connect("example.com", 443)

	wantDirect := []string{"223.5.5.5:443", "baidu.com:443"}
	wantExit := []string{"8.8.8.8:443", "example.com:443"}
	if got := getDirect(); len(got) != len(wantDirect) || got[0] != wantDirect[0] || got[1] != wantDirect[1] {
		t.Fatalf("bypass:86 direct targets = %v, want %v", got, wantDirect)
	}
	if got := exitSess.dialed(); len(got) != len(wantExit) || got[0] != wantExit[0] || got[1] != wantExit[1] {
		t.Fatalf("bypass:86 exit targets = %v, want %v", got, wantExit)
	}

	// 2. only:86 -> 0x56 IP/domain go via exit; other public hosts go direct.
	if _, err := s.SetExitRoute("only:86"); err != nil {
		t.Fatalf("SetExitRoute(only:86): %v", err)
	}
	resetCounts()
	connect("223.5.5.5", 443)
	connect("baidu.com", 443)
	connect("8.8.8.8", 443)
	connect("example.com", 443)

	wantDirect = []string{"8.8.8.8:443", "example.com:443"}
	wantExit = []string{"223.5.5.5:443", "baidu.com:443"}
	if got := getDirect(); len(got) != len(wantDirect) || got[0] != wantDirect[0] || got[1] != wantDirect[1] {
		t.Fatalf("only:86 direct targets = %v, want %v", got, wantDirect)
	}
	if got := exitSess.dialed(); len(got) != len(wantExit) || got[0] != wantExit[0] || got[1] != wantExit[1] {
		t.Fatalf("only:86 exit targets = %v, want %v", got, wantExit)
	}

	// 3. ModeAll -> all public hosts (including tunn.sh:443) go via exit;
	// private, STUN hosts, and exit self-IP stay direct.
	if _, err := s.SetExitRoute("all"); err != nil {
		t.Fatalf("SetExitRoute(all): %v", err)
	}
	resetCounts()
	connect("223.5.5.5", 443)
	connect("example.com", 443)
	connect("10.0.0.5", 80)
	connect("tunn.sh", 443)
	connect("stun.cloudflare.com", 3478)
	connect(exitRemoteIP.String(), 443)

	wantDirect = []string{"10.0.0.5:80", "stun.cloudflare.com:3478", exitRemoteIP.String() + ":443"}
	wantExit = []string{"223.5.5.5:443", "example.com:443", "tunn.sh:443"}
	if got := getDirect(); len(got) != len(wantDirect) || got[0] != wantDirect[0] || got[1] != wantDirect[1] || got[2] != wantDirect[2] {
		t.Fatalf("ModeAll direct targets = %v, want %v", got, wantDirect)
	}
	if got := exitSess.dialed(); len(got) != len(wantExit) || got[0] != wantExit[0] || got[1] != wantExit[1] || got[2] != wantExit[2] {
		t.Fatalf("ModeAll exit targets = %v, want %v", got, wantExit)
	}
}

type closableFakeExitSession struct {
	*fakeExitSession
	closedCh chan struct{}
}

func (c *closableFakeExitSession) Closed() <-chan struct{} { return c.closedCh }

func TestExitCallbacksWired(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	exitEchoAddr := startEcho(t)

	var resetCalls atomic.Int32
	degradedCh := make(chan string, 4)
	sessClosed := make(chan struct{})

	s, err := Start(Config{
		Dialer: noopDialer{},
		Nodes:  []NodeEntry{{Name: "tokyo-vps", HostKey: fn.hostKeyLine}},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{
					Session:   &closableFakeExitSession{fakeExitSession: &fakeExitSession{backend: exitEchoAddr}, closedCh: sessClosed},
					PathKind:  "peer-relay",
					RelayName: "amp-1",
				}, nil
			},
			OnReset: func() {
				resetCalls.Add(1)
			},
			OnPeerRelayDegraded: func(node exit.ExitNode, relayName string) {
				degradedCh <- node.Name + ":" + relayName
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}

	// Simulate the active peer-relay session dropping unexpectedly; exit.Client
	// must fire OnExitPeerRelayDegraded with the node and relay name.
	close(sessClosed)
	select {
	case got := <-degradedCh:
		if got != "tokyo-vps:amp-1" {
			t.Fatalf("OnExitPeerRelayDegraded = %q, want %q", got, "tokyo-vps:amp-1")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnExitPeerRelayDegraded callback")
	}

	s.ResetExit()
	if got := resetCalls.Load(); got != 1 {
		t.Fatalf("OnExitReset calls = %d, want 1", got)
	}
}

func TestStartSharesExitDegradedRelaysLedger(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	exitEchoAddr := startEcho(t)

	shared := exit.NewDegradedRelayTracker(time.Minute)
	sessClosed := make(chan struct{})
	var (
		mu           sync.Mutex
		lastExcludes []string
		dialNum      atomic.Int32
	)

	s, err := Start(Config{
		Dialer: noopDialer{},
		Nodes:  []NodeEntry{{Name: "tokyo-vps", HostKey: fn.hostKeyLine}},
		ExitClientConfig: exit.ClientConfig{
			DegradedRelays: shared,
			Dial: func(ctx context.Context, _ exit.ExitNode) (exit.DialResult, error) {
				mu.Lock()
				lastExcludes = exit.ExcludePeerRelaysFromContext(ctx)
				mu.Unlock()
				if dialNum.Add(1) == 1 {
					return exit.DialResult{
						Session:   &closableFakeExitSession{fakeExitSession: &fakeExitSession{backend: exitEchoAddr}, closedCh: sessClosed},
						PathKind:  "peer-relay",
						RelayName: " AMP-1 ",
					}, nil
				}
				return exit.DialResult{
					Session:  &fakeExitSession{backend: exitEchoAddr},
					PathKind: "direct",
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}

	// Peer-relay drop marks normalized "amp-1" directly into the shared tracker.
	close(sessClosed)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got := shared.Excluded("tokyo-vps"); len(got) == 1 && got[0] == "amp-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shared.Excluded(tokyo-vps) = %v, want [amp-1]", shared.Excluded("tokyo-vps"))
		}
		time.Sleep(10 * time.Millisecond)
	}

	// External clear (e.g. automigrate.OnFailed) clears what socks's exitClient sees.
	shared.Clear()
	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("second SetExit: %v", err)
	}
	mu.Lock()
	gotExcl := append([]string(nil), lastExcludes...)
	mu.Unlock()
	if len(gotExcl) != 0 {
		t.Fatalf("SetExit after shared.Clear ExcludePeerRelays = %v, want empty", gotExcl)
	}

	// Clearing exit via SetExit("") clears the shared tracker.
	shared.Mark("tokyo-vps", "AMP-2")
	if _, err := s.SetExit(context.Background(), ""); err != nil {
		t.Fatalf("SetExit clear: %v", err)
	}
	if got := shared.Excluded("tokyo-vps"); len(got) != 0 {
		t.Fatalf("shared.Excluded after SetExit(\"\") = %v, want empty", got)
	}
}

func TestDirectHostsAndBypassIPBypassExit(t *testing.T) {
	t.Parallel()

	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	exitEchoAddr := startEcho(t)
	directEchoAddr := startEcho(t)

	relayResolvedIP := netip.MustParseAddr("198.51.100.10")
	literalBypassIP := netip.MustParseAddr("198.51.100.99")
	cidrMemberIP := netip.MustParseAddr("203.0.113.42")
	dynamicBypassIP := netip.MustParseAddr("198.51.100.55")

	sess := &fakeExitSession{backend: exitEchoAddr}
	var (
		mu          sync.Mutex
		directCalls []string
	)
	resetCalls := func() {
		mu.Lock()
		directCalls = nil
		mu.Unlock()
		sess.mu.Lock()
		sess.targets = nil
		sess.mu.Unlock()
	}
	getCalls := func() ([]string, []string) {
		mu.Lock()
		d := append([]string(nil), directCalls...)
		mu.Unlock()
		return d, sess.dialed()
	}

	s, err := Start(Config{
		Dialer:      noopDialer{},
		Nodes:       []NodeEntry{{Name: "tokyo-vps", HostKey: fn.hostKeyLine}},
		DirectHosts: []string{"relay.tunn.test:2222", "198.51.100.99", "203.0.113.0/24"},
		ResolveDirect: func(ctx context.Context, host string) ([]netip.Addr, error) {
			if host == "relay.tunn.test" {
				return []netip.Addr{relayResolvedIP}, nil
			}
			return nil, fmt.Errorf("unexpected lookup %q", host)
		},
		ExitClientConfig: exit.ClientConfig{
			Dial: func(ctx context.Context, _ exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{
					Session:  sess,
					PathKind: "direct-wan",
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	s.directDialMu.Lock()
	s.directDialFn = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		directCalls = append(directCalls, address)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, directEchoAddr)
	}
	s.directDialMu.Unlock()

	if _, err := s.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}

	// Literal IP and CIDR entries are seeded synchronously.
	if !s.IsBypassIP(literalBypassIP) {
		t.Fatalf("IsBypassIP(%s) = false, want true", literalBypassIP)
	}
	if !s.IsBypassIP(cidrMemberIP) {
		t.Fatalf("IsBypassIP(%s) = false, want true", cidrMemberIP)
	}

	// Wait for async DirectHosts DNS seeding to populate relayResolvedIP.
	deadline := time.Now().Add(2 * time.Second)
	for !s.IsBypassIP(relayResolvedIP) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for async DirectHosts seeding of %s", relayResolvedIP)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Dynamic AddBypassIP adds endpoint IP at runtime.
	s.AddBypassIP(dynamicBypassIP)
	if !s.IsBypassIP(dynamicBypassIP) {
		t.Fatalf("IsBypassIP(%s) = false after AddBypassIP", dynamicBypassIP)
	}

	dialAndCheck := func(host string, port int, wantDirect bool) {
		t.Helper()
		resetCalls()
		c, m := greet(t, s.Addr(), methodUserPass)
		defer c.Close()
		if m != methodUserPass {
			t.Fatalf("greet(%s): method = 0x%02x", host, m)
		}
		if st := authenticate(t, c, s.Username(), s.Password()); st != 0x00 {
			t.Fatalf("auth(%s): status = 0x%02x", host, st)
		}
		if rep := connect(t, c, host, port); rep != repSuccess {
			t.Fatalf("CONNECT %s:%d rep = 0x%02x, want 0x00", host, port, rep)
		}
		msg := "ping-" + host
		if _, err := io.WriteString(c, msg); err != nil {
			t.Fatalf("write %s: %v", host, err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("read %s: %v", host, err)
		}
		dCalls, eCalls := getCalls()
		if wantDirect {
			if len(dCalls) != 1 || len(eCalls) != 0 {
				t.Fatalf("%s:%d expected direct only, got direct=%v exit=%v", host, port, dCalls, eCalls)
			}
		} else {
			if len(dCalls) != 0 || len(eCalls) != 1 {
				t.Fatalf("%s:%d expected exit only, got direct=%v exit=%v", host, port, dCalls, eCalls)
			}
		}
	}

	// DirectHosts, resolved IPs, CIDRs, and AddBypassIP targets bypass exit.
	dialAndCheck("relay.tunn.test", 443, true)
	dialAndCheck(relayResolvedIP.String(), 443, true)
	dialAndCheck(literalBypassIP.String(), 22, true)
	dialAndCheck(cidrMemberIP.String(), 443, true)
	dialAndCheck(dynamicBypassIP.String(), 443, true)
	dialAndCheck("::ffff:"+dynamicBypassIP.String(), 443, true)

	// Public non-bypassed targets still route through exit.
	dialAndCheck("example.com", 443, false)
	dialAndCheck("1.1.1.1", 443, false)
}
