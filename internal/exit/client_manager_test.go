package exit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestClientLifecycleConnectReapAndLazyRedial(t *testing.T) {
	t.Parallel()
	clk := newTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	nowFn, advance := clk.Now, clk.Advance
	var (
		mu       sync.Mutex
		sessions []*fakeExitSession
	)

	c := NewClient(ClientConfig{
		IdleTimeout:  15 * time.Minute,
		ReapInterval: 10 * time.Millisecond,
		Now:          nowFn,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			s := &fakeExitSession{node: node.Name}
			mu.Lock()
			sessions = append(sessions, s)
			mu.Unlock()
			return DialResult{Session: s, PathKind: "direct-wan"}, nil
		},
	})
	defer c.Close()

	// No node selected initially -> DialTCP fails with ErrNoExitNode.
	if _, err := c.DialTCP(context.Background(), "example.com", 80); !errors.Is(err, ErrNoExitNode) {
		t.Fatalf("DialTCP without selection: got %v, want ErrNoExitNode", err)
	}

	// Connect-on-select immediately dials and reports direct-wan status.
	st, err := c.Select(context.Background(), ExitNode{Name: "tokyo"})
	if err != nil {
		t.Fatalf("Select(tokyo): %v", err)
	}
	if st != StatusDirectWAN || c.Status() != StatusDirectWAN {
		t.Fatalf("status = %q/%q, want direct-wan", st, c.Status())
	}

	// Reuse live connection across two DialTCP calls.
	for i := 0; i < 2; i++ {
		conn, err := c.DialTCP(context.Background(), "example.com", 443)
		if err != nil {
			t.Fatalf("DialTCP %d: %v", i, err)
		}
		_ = conn.Close()
	}
	mu.Lock()
	if len(sessions) != 1 || sessions[0].dialCalls.Load() != 2 {
		t.Fatalf("expected 1 reused session with 2 dials, got %d sessions", len(sessions))
	}
	firstSess := sessions[0]
	mu.Unlock()

	// Advance fake clock past 15m idle timeout -> reaper closes transport and sets status idle.
	advance(16 * time.Minute)
	eventually(t, 2*time.Second, "idle reap", func() bool {
		return firstSess.closed.Load() > 0 && c.Status() == StatusIdle
	})
	if firstSess.closed.Load() != 1 || c.Status() != StatusIdle {
		t.Fatalf("reap failed: closed=%d status=%q", firstSess.closed.Load(), c.Status())
	}

	// Subsequent traffic lazily re-dials the still-selected node.
	conn, err := c.DialTCP(context.Background(), "example.com", 80)
	if err != nil {
		t.Fatalf("lazy re-dial DialTCP: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	gotCount := len(sessions)
	mu.Unlock()
	if gotCount != 2 {
		t.Fatalf("expected lazy re-dial to create 2nd session, got %d", gotCount)
	}
	if c.Status() != StatusDirectWAN {
		t.Fatalf("status after lazy re-dial = %q, want direct-wan", c.Status())
	}
}

func TestClientLifecycleNodeSwapClearAndUDPBlocked(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		sessions = make(map[string]*fakeExitSession)
	)
	c := NewClient(ClientConfig{
		IdleTimeout: 15 * time.Minute,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			if node.Name == "blocked" {
				return DialResult{}, fmt.Errorf("quic handshake: %w", ErrUDPBlocked)
			}
			s := &fakeExitSession{node: node.Name}
			mu.Lock()
			sessions[node.Name] = s
			mu.Unlock()
			kind := "direct"
			if node.Name == "wan-node" {
				kind = "direct-wan"
			}
			return DialResult{Session: s, PathKind: kind}, nil
		},
	})
	defer c.Close()

	st, err := c.Select(context.Background(), ExitNode{Name: "alpha"})
	if err != nil || st != StatusDirect {
		t.Fatalf("Select(alpha) = (%q, %v), want (direct, nil)", st, err)
	}

	// Swap to wan-node: alpha's session must be closed, status becomes direct-wan.
	st, err = c.Select(context.Background(), ExitNode{Name: "wan-node"})
	if err != nil || st != StatusDirectWAN {
		t.Fatalf("Select(wan-node) = (%q, %v), want (direct-wan, nil)", st, err)
	}
	mu.Lock()
	alphaSess := sessions["alpha"]
	wanSess := sessions["wan-node"]
	mu.Unlock()
	if alphaSess.closed.Load() != 1 {
		t.Fatalf("old session alpha closed = %d, want 1", alphaSess.closed.Load())
	}
	if wanSess.closed.Load() != 0 {
		t.Fatalf("new session wan-node closed = %d, want 0", wanSess.closed.Load())
	}

	// UDP blocked error sets status to StatusUDPBlocked.
	st, err = c.Select(context.Background(), ExitNode{Name: "blocked"})
	if !errors.Is(err, ErrUDPBlocked) || st != StatusUDPBlocked || c.Status() != StatusUDPBlocked {
		t.Fatalf("Select(blocked) = (%q, %v) status=%q, want UDP blocked", st, err, c.Status())
	}
	if wanSess.closed.Load() != 1 {
		t.Fatalf("wan-node session not closed after swap: %d", wanSess.closed.Load())
	}

	// Clear selection resets to idle and rejects DialTCP.
	c.Clear()
	if c.Status() != StatusIdle || c.SelectedNode().Name != "" {
		t.Fatalf("after Clear: status=%q node=%q", c.Status(), c.SelectedNode().Name)
	}
	if _, err := c.DialTCP(context.Background(), "example.com", 80); !errors.Is(err, ErrNoExitNode) {
		t.Fatalf("DialTCP after Clear: got %v, want ErrNoExitNode", err)
	}
}

func TestClientLifecycleConcurrentSelectAndTraffic(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := NewClient(ClientConfig{
			IdleTimeout:  100 * time.Millisecond,
			ReapInterval: 10 * time.Millisecond,
			Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				time.Sleep(2 * time.Millisecond)
				return DialResult{
					Session:  &fakeExitSession{node: node.Name},
					PathKind: "direct",
				}, nil
			},
		})
		defer c.Close()

		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := 0; j < 10; j++ {
					if (id+j)%3 == 0 {
						_, _ = c.Select(context.Background(), ExitNode{Name: fmt.Sprintf("n%d", j%3)})
					} else if (id+j)%5 == 0 {
						c.Clear()
					} else {
						if conn, err := c.DialTCP(context.Background(), "example.com", 80); err == nil {
							_ = conn.Close()
						}
					}
					_ = c.State()
				}
			}(i)
		}
		wg.Wait()
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := c.DialTCP(context.Background(), "example.com", 80); !errors.Is(err, ErrClientClosed) {
			t.Fatalf("DialTCP after Close: got %v, want ErrClientClosed", err)
		}
	})
}

func TestClientEvictsDeadSessionOnTransportError(t *testing.T) {
	t.Parallel()
	transportErr := errors.New("quic: connection closed")

	var (
		mu       sync.Mutex
		sessions []*fakeExitSession
		mode     atomic.Int32 // 0=protocol err, 1=transport err, 2=ok
	)

	c := NewClient(ClientConfig{
		IdleTimeout: 15 * time.Minute,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			s := &fakeExitSession{
				node: node.Name,
				dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
					switch mode.Load() {
					case 0:
						return nil, ErrDialFailed
					case 1:
						return nil, transportErr
					default:
						c1, c2 := net.Pipe()
						go func() {
							_ = c2.Close()
						}()
						return c1, nil
					}
				},
			}
			mu.Lock()
			sessions = append(sessions, s)
			mu.Unlock()
			return DialResult{Session: s, PathKind: "direct-wan"}, nil
		},
	})
	defer c.Close()

	if st, err := c.Select(context.Background(), ExitNode{Name: "tokyo"}); err != nil || st != StatusDirectWAN {
		t.Fatalf("Select(tokyo) = (%q, %v), want (direct-wan, nil)", st, err)
	}

	// 1. Protocol error (ErrDialFailed) must NOT evict the session or trigger re-dial.
	mode.Store(0)
	if _, err := c.DialTCP(context.Background(), "example.com", 80); !errors.Is(err, ErrDialFailed) {
		t.Fatalf("DialTCP protocol err = %v, want ErrDialFailed", err)
	}
	if c.Status() != StatusDirectWAN {
		t.Fatalf("status after protocol error = %q, want direct-wan", c.Status())
	}
	mu.Lock()
	firstSess := sessions[0]
	sessionCount := len(sessions)
	mu.Unlock()
	if firstSess.closed.Load() != 0 {
		t.Fatalf("session closed on protocol error: %d", firstSess.closed.Load())
	}

	// Next DialTCP still reuses the first session.
	mode.Store(2)
	conn, err := c.DialTCP(context.Background(), "example.com", 80)
	if err != nil {
		t.Fatalf("DialTCP reuse after protocol error: %v", err)
	}
	_ = conn.Close()
	mu.Lock()
	if len(sessions) != sessionCount {
		t.Fatalf("protocol error triggered re-dial: sessions=%d, want %d", len(sessions), sessionCount)
	}
	mu.Unlock()

	// 2. Transport error must evict the dead session, close it, set status idle, and record lastErr.
	mode.Store(1)
	if _, err := c.DialTCP(context.Background(), "example.com", 80); !errors.Is(err, transportErr) {
		t.Fatalf("DialTCP transport err = %v, want %v", err, transportErr)
	}
	if st := c.State(); st.Status != StatusIdle || st.LastError != transportErr.Error() || st.Node.Name != "tokyo" {
		t.Fatalf("state after transport error = %+v, want idle + lastErr + node=tokyo", st)
	}
	if firstSess.closed.Load() != 1 {
		t.Fatalf("evicted session close count = %d, want 1", firstSess.closed.Load())
	}

	// 3. Subsequent DialTCP lazily re-dials via DialFunc (fresh session) and succeeds.
	// Step 2 evicted session #1 and transparently retried once (session #2, which
	// also saw mode=1), so this fresh lazy re-dial creates session #3.
	mode.Store(2)
	conn, err = c.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP after eviction: %v", err)
	}
	_ = conn.Close()
	mu.Lock()
	gotSessions := len(sessions)
	mu.Unlock()
	if gotSessions != 3 {
		t.Fatalf("sessions after lazy re-dial = %d, want 3", gotSessions)
	}
	if st := c.State(); st.Status != StatusDirectWAN || st.LastError != "" {
		t.Fatalf("state after lazy re-dial = %+v, want direct-wan and empty lastErr", st)
	}
}

func TestClientRemoteIPLifecycle(t *testing.T) {
	t.Parallel()
	clk := newTestClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	nowFn, advance := clk.Now, clk.Advance
	var (
		mu      sync.Mutex
		liveMap = make(map[string]*fakeRemoteIPSession)
	)

	ipA := netip.MustParseAddr("93.184.216.34")
	ipB := netip.MustParseAddr("93.184.216.35")

	c := NewClient(ClientConfig{
		IdleTimeout:  15 * time.Minute,
		ReapInterval: 10 * time.Millisecond,
		Now:          nowFn,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			switch node.Name {
			case "node-a":
				// Uses DialResult.RemoteIP with 4-in-6 mapped address.
				s := &fakeExitSession{node: node.Name}
				return DialResult{
					Session:  s,
					PathKind: "direct-wan",
					RemoteIP: netip.MustParseAddr("::ffff:93.184.216.34"),
				}, nil
			case "node-b":
				// Uses remoteIPProvider on ExitSession.
				s := &fakeRemoteIPSession{
					fakeExitSession: fakeExitSession{node: node.Name},
					remoteIP:        ipB,
				}
				mu.Lock()
				liveMap[node.Name] = s
				mu.Unlock()
				return DialResult{Session: s, PathKind: "direct"}, nil
			case "blocked":
				return DialResult{}, ErrUDPBlocked
			default:
				return DialResult{}, fmt.Errorf("unexpected node %s", node.Name)
			}
		},
	})
	defer c.Close()

	// No node selected -> invalid RemoteIP.
	if got := c.RemoteIP(); got.IsValid() {
		t.Fatalf("initial RemoteIP() = %v, want invalid", got)
	}

	// Select node-a -> unmapped IPv4 returned.
	if _, err := c.Select(context.Background(), ExitNode{Name: "node-a"}); err != nil {
		t.Fatalf("Select(node-a): %v", err)
	}
	if got := c.RemoteIP(); got != ipA || !got.Is4() {
		t.Fatalf("RemoteIP() after Select(node-a) = %v, want %v", got, ipA)
	}

	// Idle-reaping retains cached RemoteIP for the still-selected node.
	advance(16 * time.Minute)
	eventually(t, 2*time.Second, "status idle after reap", func() bool {
		return c.Status() == StatusIdle
	})
	if got := c.RemoteIP(); got != ipA {
		t.Fatalf("RemoteIP() after idle reap = %v, want %v", got, ipA)
	}

	// Switching to node-b updates RemoteIP via remoteIPProvider.
	if _, err := c.Select(context.Background(), ExitNode{Name: "node-b"}); err != nil {
		t.Fatalf("Select(node-b): %v", err)
	}
	if got := c.RemoteIP(); got != ipB {
		t.Fatalf("RemoteIP() after Select(node-b) = %v, want %v", got, ipB)
	}

	// Live remoteIPProvider update is reflected and cached.
	ipB2 := netip.MustParseAddr("198.51.100.42")
	mu.Lock()
	liveMap["node-b"].setRemoteIP(ipB2)
	mu.Unlock()
	if got := c.RemoteIP(); got != ipB2 {
		t.Fatalf("RemoteIP() after live update = %v, want %v", got, ipB2)
	}

	// Switching to a failing node clears the previous node's RemoteIP.
	if _, err := c.Select(context.Background(), ExitNode{Name: "blocked"}); !errors.Is(err, ErrUDPBlocked) {
		t.Fatalf("Select(blocked) err = %v, want ErrUDPBlocked", err)
	}
	if got := c.RemoteIP(); got.IsValid() {
		t.Fatalf("RemoteIP() after failed Select(blocked) = %v, want invalid", got)
	}

	// Select node-a again, then Clear() -> clears RemoteIP.
	if _, err := c.Select(context.Background(), ExitNode{Name: "node-a"}); err != nil {
		t.Fatalf("Select(node-a): %v", err)
	}
	c.Clear()
	if got := c.RemoteIP(); got.IsValid() {
		t.Fatalf("RemoteIP() after Clear() = %v, want invalid", got)
	}

	// Select node-a again, then Close() -> clears RemoteIP.
	if _, err := c.Select(context.Background(), ExitNode{Name: "node-a"}); err != nil {
		t.Fatalf("Select(node-a): %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if got := c.RemoteIP(); got.IsValid() {
		t.Fatalf("RemoteIP() after Close() = %v, want invalid", got)
	}
}

func TestClientResetDropsSessionAndLazilyRedials(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var dialCount int
	var sessions []*fakeExitSession

	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			mu.Lock()
			dialCount++
			s := &fakeExitSession{node: node.Name}
			sessions = append(sessions, s)
			mu.Unlock()
			return DialResult{
				Session:  s,
				PathKind: "direct-wan",
				RemoteIP: netip.MustParseAddr("93.184.216.34"),
			}, nil
		},
	})
	defer c.Close()

	node := ExitNode{Name: "tokyo-vps", HostKey: "ssh-ed25519 AAAA"}
	st, err := c.Select(context.Background(), node)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if st != StatusDirectWAN {
		t.Fatalf("Select status = %q, want %q", st, StatusDirectWAN)
	}

	c.Reset()

	if got := c.SelectedNode(); got != node {
		t.Fatalf("SelectedNode() after Reset() = %+v, want %+v", got, node)
	}
	if got := c.Status(); got != StatusIdle {
		t.Fatalf("Status() after Reset() = %q, want %q", got, StatusIdle)
	}
	mu.Lock()
	firstSess := sessions[0]
	mu.Unlock()
	if firstSess.closed.Load() == 0 {
		t.Fatal("first session was not closed by Reset()")
	}

	// Next DialTCP should lazily re-dial the same selected node.
	conn, err := c.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP after Reset(): %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	gotDials := dialCount
	secondSess := sessions[1]
	mu.Unlock()
	if gotDials != 2 {
		t.Fatalf("dialCount = %d, want 2", gotDials)
	}
	if secondSess.closed.Load() != 0 {
		t.Fatal("second session unexpectedly closed")
	}
	if got := c.Status(); got != StatusDirectWAN {
		t.Fatalf("Status() after lazy re-dial = %q, want %q", got, StatusDirectWAN)
	}

	// Reset on a closed client is a safe no-op.
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c.Reset()
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestClientLifecycleDebugLogs(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		now      = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		failDial atomic.Bool
		failTCP  atomic.Bool
		logBuf   syncBuffer
	)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	c := NewClient(ClientConfig{
		IdleTimeout:  15 * time.Minute,
		ReapInterval: 10 * time.Millisecond,
		Now:          nowFn,
		Log:          &logBuf,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			if failDial.Load() || node.Name == "blocked" {
				return DialResult{}, ErrUDPBlocked
			}
			s := &fakeExitSession{
				node: node.Name,
				dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
					if failTCP.Load() {
						return nil, errors.New("quic: connection lost")
					}
					c1, c2 := net.Pipe()
					go func() { _ = c2.Close() }()
					return c1, nil
				},
			}
			return DialResult{
				Session:  s,
				PathKind: "direct-wan",
				RemoteIP: netip.MustParseAddr("93.184.216.34"),
			}, nil
		},
	})
	defer c.Close()

	// 1. Select failure.
	if _, err := c.Select(context.Background(), ExitNode{Name: "blocked"}); !errors.Is(err, ErrUDPBlocked) {
		t.Fatalf("Select(blocked) err = %v, want ErrUDPBlocked", err)
	}

	// 2. Select success.
	if _, err := c.Select(context.Background(), ExitNode{Name: "tokyo"}); err != nil {
		t.Fatalf("Select(tokyo): %v", err)
	}

	// 3. Reset active transport -> lazy re-dial failure -> lazy re-dial success.
	c.Reset()
	failDial.Store(true)
	if _, err := c.DialTCP(context.Background(), "example.com", 443); !errors.Is(err, ErrUDPBlocked) {
		t.Fatalf("DialTCP redial fail = %v, want ErrUDPBlocked", err)
	}
	failDial.Store(false)
	conn, err := c.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP redial ok: %v", err)
	}
	_ = conn.Close()

	// 4. Transport error -> session eviction.
	failTCP.Store(true)
	if _, err := c.DialTCP(context.Background(), "example.com", 443); err == nil {
		t.Fatal("expected transport error")
	}
	failTCP.Store(false)

	// Re-dial so we have a live session to reap.
	conn, err = c.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP before reap: %v", err)
	}
	_ = conn.Close()

	// 5. Idle reap.
	advance(16 * time.Minute)
	eventually(t, 2*time.Second, "status idle and reaped log", func() bool {
		return c.Status() == StatusIdle && strings.Contains(logBuf.String(), "exit: idle session reaped")
	})

	// 6. Clear non-empty node.
	c.Clear()

	got := logBuf.String()
	wantSubstrings := []string{
		"exit: select node=blocked",
		"exit: select failed node=blocked status=UDP blocked",
		"exit: select node=tokyo",
		"exit: selected node=tokyo path=direct-wan remote=93.184.216.34",
		"exit: reset transport node=tokyo",
		"exit: redialing node=tokyo",
		"exit: redial failed node=tokyo status=UDP blocked",
		"exit: redialed node=tokyo path=direct-wan remote=93.184.216.34",
		"exit: session evicted node=tokyo err=quic: connection lost",
		"exit: idle session reaped node=tokyo idle=16m0s",
		"exit: cleared node=tokyo",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(got, want) {
			t.Errorf("log missing %q\nfull log:\n%s", want, got)
		}
	}
}

func TestClientHighRTTDirectWANHotSwapsToPeerRelayWithGracefulDrain(t *testing.T) {
	t.Parallel()
	directSess := &fakeExitSession{node: "direct-wan"}
	relaySess := &fakeExitSession{node: "peer-relay"}

	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var logBuf syncBuffer

	c := NewClient(ClientConfig{
		Log:          &logBuf,
		ProbeDelay:   10 * time.Millisecond,
		ProbeBackoff: []time.Duration{20 * time.Millisecond},
		Dial: staticDial(DialResult{
			Session:  directSess,
			PathKind: "direct-wan",
			RemoteIP: netip.MustParseAddr("198.51.100.10"),
			RTT:      240 * time.Millisecond,
		}),
		PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			close(probeStarted)
			<-releaseProbe
			return DialResult{
				Session:  relaySess,
				PathKind: "peer-relay",
				RemoteIP: netip.MustParseAddr("203.0.113.20"),
				RTT:      90 * time.Millisecond,
			}, nil
		},
	})
	defer c.Close()

	st, err := c.Select(context.Background(), ExitNode{Name: "exit-a"})
	if err != nil || st != StatusDirectWAN {
		t.Fatalf("Select = (%q, %v), want (direct-wan, nil)", st, err)
	}

	// Open an active stream on the direct-wan session before the probe finishes.
	activeConn, err := c.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP on direct-wan: %v", err)
	}
	if directSess.dialCalls.Load() != 1 {
		t.Fatalf("directSess.dialCalls = %d, want 1", directSess.dialCalls.Load())
	}

	// Wait for background probe to start, then let it complete.
	select {
	case <-probeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("background peer-relay probe did not start")
	}
	close(releaseProbe)

	eventually(t, 2*time.Second, "hot-swap to peer-relay", func() bool {
		return c.Status() == StatusPeerRelay
	})

	// Old direct-wan session MUST still be open while activeConn is alive.
	if directSess.closed.Load() != 0 {
		t.Fatalf("directSess closed early while stream active: %d", directSess.closed.Load())
	}
	if got := c.RemoteIP(); got != netip.MustParseAddr("203.0.113.20") {
		t.Fatalf("RemoteIP after swap = %v, want 203.0.113.20", got)
	}

	// New streams must use the new peer-relay session.
	newConn, err := c.DialTCP(context.Background(), "example.com", 80)
	if err != nil {
		t.Fatalf("DialTCP after swap: %v", err)
	}
	if relaySess.dialCalls.Load() != 1 {
		t.Fatalf("relaySess.dialCalls = %d, want 1", relaySess.dialCalls.Load())
	}
	_ = newConn.Close()

	// Closing activeConn drains the retiring direct-wan session and closes it exactly once.
	_ = activeConn.Close()
	if directSess.closed.Load() != 1 {
		t.Fatalf("directSess.closed after drain = %d, want 1", directSess.closed.Load())
	}
	if relaySess.closed.Load() != 0 {
		t.Fatalf("relaySess unexpectedly closed: %d", relaySess.closed.Load())
	}

	wantLog := "exit: switched node=exit-a path=peer-relay remote=203.0.113.20 rtt=90ms (was 240ms)"
	eventually(t, 2*time.Second, "switch log line", func() bool {
		return strings.Contains(logBuf.String(), wantLog)
	})
}

func TestClientLowRTTDirectWANDoesNotProbePeerRelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var probeCalls atomic.Int32
		directSess := &fakeExitSession{node: "direct-wan"}

		c := NewClient(ClientConfig{
			ProbeDelay:   10 * time.Millisecond,
			ProbeBackoff: []time.Duration{20 * time.Millisecond},
			Dial: staticDial(DialResult{
				Session:  directSess,
				PathKind: "direct-wan",
				RemoteIP: netip.MustParseAddr("198.51.100.10"),
				RTT:      80 * time.Millisecond, // < 100ms threshold
			}),
			PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				probeCalls.Add(1)
				return DialResult{
					Session:  &fakeExitSession{node: "peer-relay"},
					PathKind: "peer-relay",
					RTT:      40 * time.Millisecond,
				}, nil
			},
		})
		defer c.Close()

		st, err := c.Select(context.Background(), ExitNode{Name: "exit-low"})
		if err != nil || st != StatusDirectWAN {
			t.Fatalf("Select = (%q, %v), want (direct-wan, nil)", st, err)
		}

		time.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if got := probeCalls.Load(); got != 0 {
			t.Fatalf("PeerRelayDial called %d times for low-RTT direct-wan, want 0", got)
		}
		if c.Status() != StatusDirectWAN {
			t.Fatalf("Status = %q, want direct-wan", c.Status())
		}
	})
}

func TestClientPeerRelayProbeRejectedWhenInsufficientMarginOrLossy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		directRTT     time.Duration
		relayRTT      time.Duration
		handshakeLost uint64
		threshold     time.Duration
	}{
		{
			name:      "fails 20pct ratio after tier bonus",
			directRTT: 200 * time.Millisecond, // curCost = 155ms
			relayRTT:  160 * time.Millisecond, // candCost = 120ms, gain = 35ms < 40ms (20% of 200ms)
		},
		{
			name:      "fails 25ms minimum gain",
			directRTT: 100 * time.Millisecond, // curCost = 55ms
			relayRTT:  75 * time.Millisecond,  // candCost = 35ms, gain = 20ms < 25ms
			threshold: 80 * time.Millisecond,
		},
		{
			name:          "lossy candidate rejected",
			directRTT:     250 * time.Millisecond,
			relayRTT:      60 * time.Millisecond,
			handshakeLost: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directSess := &fakeExitSession{node: "direct-wan"}
			relaySess := &fakeExitSession{node: "peer-relay"}
			var probeOnce sync.Once
			probeDone := make(chan struct{})

			c := NewClient(ClientConfig{
				PeerRelayRTTThreshold: tc.threshold,
				ProbeDelay:            10 * time.Millisecond,
				ProbeBackoff:          []time.Duration{5 * time.Second},
				Dial: staticDial(DialResult{
					Session:  directSess,
					PathKind: "direct-wan",
					RTT:      tc.directRTT,
				}),
				PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
					defer probeOnce.Do(func() { close(probeDone) })
					return DialResult{
						Session:       relaySess,
						PathKind:      "peer-relay",
						RTT:           tc.relayRTT,
						HandshakeLost: tc.handshakeLost,
					}, nil
				},
			})
			defer c.Close()

			if _, err := c.Select(context.Background(), ExitNode{Name: "exit-margin"}); err != nil {
				t.Fatalf("Select: %v", err)
			}
			<-probeDone

			eventually(t, 2*time.Second, "rejected peer-relay closed", func() bool {
				return relaySess.closed.Load() == 1
			})
			if c.Status() != StatusDirectWAN {
				t.Fatalf("Status = %q, want direct-wan", c.Status())
			}
			if directSess.closed.Load() != 0 {
				t.Fatalf("directSess unexpectedly closed: %d", directSess.closed.Load())
			}
		})
	}
}

func TestClientPeerRelayUpgradesToFasterDirectAndDoesNotOscillate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		relaySess := &fakeExitSession{node: "peer-relay"}
		directSess := &fakeExitSession{node: "direct-wan"}

		var directAttempts atomic.Int32
		var prProbes atomic.Int32

		c := NewClient(ClientConfig{
			ProbeDelay:   10 * time.Millisecond,
			ProbeBackoff: []time.Duration{15 * time.Millisecond},
			Dial: staticDial(DialResult{
				Session:  relaySess,
				PathKind: "peer-relay",
				RemoteIP: netip.MustParseAddr("203.0.113.20"),
				RTT:      120 * time.Millisecond, // curCost = 80ms
			}),
			DirectDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				n := directAttempts.Add(1)
				if n == 1 {
					// First probe fails -> retries on ProbeBackoff.
					return DialResult{}, errors.New("transient direct miss")
				}
				// Second probe lands at 95ms direct-wan: candCost = 50ms, gain = 30ms >= 25ms and >= 24ms (20% of 120ms).
				return DialResult{
					Session:  directSess,
					PathKind: "direct-wan",
					RemoteIP: netip.MustParseAddr("198.51.100.10"),
					RTT:      95 * time.Millisecond,
				}, nil
			},
			PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				prProbes.Add(1)
				return DialResult{
					Session:  &fakeExitSession{node: "peer-relay-2"},
					PathKind: "peer-relay",
					RTT:      120 * time.Millisecond,
				}, nil
			},
		})
		defer c.Close()

		st, err := c.Select(context.Background(), ExitNode{Name: "exit-bi"})
		if err != nil || st != StatusPeerRelay {
			t.Fatalf("Select = (%q, %v), want (peer-relay, nil)", st, err)
		}

		// ProbeDelay (10ms) triggers the first failing probe; ProbeBackoff (15ms)
		// triggers the second probe which upgrades to direct-wan.
		time.Sleep(25 * time.Millisecond)
		synctest.Wait()
		if c.Status() != StatusDirectWAN || relaySess.closed.Load() != 1 {
			t.Fatalf("expected upgrade to direct-wan and closed relaySess; status=%q closed=%d", c.Status(), relaySess.closed.Load())
		}
		if directAttempts.Load() < 2 {
			t.Fatalf("directAttempts = %d, want >= 2 (backoff retry)", directAttempts.Load())
		}

		// Ensure no oscillation back to peer-relay.
		time.Sleep(60 * time.Millisecond)
		synctest.Wait()
		if c.Status() != StatusDirectWAN {
			t.Fatalf("Status oscillated to %q, want direct-wan", c.Status())
		}
		if prProbes.Load() != 0 {
			t.Fatalf("PeerRelayDial probed %d times on 95ms direct-wan (< 100ms threshold), want 0", prProbes.Load())
		}
	})
}

func TestClientLifecycleCancelsInFlightPeerRelayProbe(t *testing.T) {
	t.Parallel()
	actions := []struct {
		name string
		act  func(t *testing.T, c *Client)
	}{
		{
			name: "Clear",
			act:  func(_ *testing.T, c *Client) { c.Clear() },
		},
		{
			name: "Reset",
			act:  func(_ *testing.T, c *Client) { c.Reset() },
		},
		{
			name: "Select",
			act: func(t *testing.T, c *Client) {
				if _, err := c.Select(context.Background(), ExitNode{Name: "exit-other"}); err != nil {
					t.Fatalf("Select(exit-other): %v", err)
				}
			},
		},
		{
			name: "Close",
			act:  func(_ *testing.T, c *Client) { _ = c.Close() },
		},
	}

	for _, tc := range actions {
		t.Run(tc.name, func(t *testing.T) {
			probeStarted := make(chan struct{})
			probeCanceled := make(chan struct{})
			staleRelaySess := &fakeExitSession{node: "stale-relay"}

			c := NewClient(ClientConfig{
				ProbeDelay:   10 * time.Millisecond,
				ProbeBackoff: []time.Duration{20 * time.Millisecond},
				Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
					rtt := 220 * time.Millisecond
					if node.Name == "exit-other" {
						rtt = 50 * time.Millisecond
					}
					return DialResult{
						Session:  &fakeExitSession{node: node.Name},
						PathKind: "direct-wan",
						RTT:      rtt,
					}, nil
				},
				PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
					close(probeStarted)
					<-ctx.Done()
					close(probeCanceled)
					// Even if a buggy dialer returns a session after cancellation,
					// Client must close it and never install it.
					return DialResult{
						Session:  staleRelaySess,
						PathKind: "peer-relay",
						RTT:      60 * time.Millisecond,
					}, nil
				},
			})
			defer c.Close()

			if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
				t.Fatalf("Select(exit-a): %v", err)
			}
			<-probeStarted

			tc.act(t, c)

			select {
			case <-probeCanceled:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not cancel in-flight peer-relay probe", tc.name)
			}

			eventually(t, 2*time.Second, "stale relay session closed", func() bool {
				return staleRelaySess.closed.Load() == 1
			})
			if c.Status() == StatusPeerRelay {
				t.Fatalf("stale probe installed StatusPeerRelay after %s", tc.name)
			}
		})
	}
}

type statusEvent struct {
	node   string
	status Status
}

func TestClientOnStatusChangeTransitions(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		events []statusEvent
	)
	takeEvents := func() []statusEvent {
		mu.Lock()
		defer mu.Unlock()
		out := append([]statusEvent(nil), events...)
		events = nil
		return out
	}

	fatalErr := errors.New("broken transport")
	var failNextDial atomic.Bool

	c := NewClient(ClientConfig{
		ProbeDelay:   10 * time.Millisecond,
		ProbeBackoff: []time.Duration{5 * time.Second},
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			s := &fakeExitSession{
				node: node.Name,
				dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
					if failNextDial.Load() {
						return nil, fatalErr
					}
					c1, c2 := net.Pipe()
					_ = c2.Close()
					return c1, nil
				},
			}
			return DialResult{
				Session:  s,
				PathKind: "direct-wan",
				RTT:      220 * time.Millisecond,
			}, nil
		},
		PeerRelayDial: func(_ context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: &fakeExitSession{node: node.Name + "-pr"}, PathKind: "peer-relay", RTT: 60 * time.Millisecond}, nil
		},
		OnStatusChange: func(node ExitNode, status Status) {
			mu.Lock()
			events = append(events, statusEvent{node: node.Name, status: status})
			mu.Unlock()
		},
	})
	defer c.Close()

	// 1. Select / commitDial -> direct-wan, then probe swapSessionWithClose -> peer-relay.
	nodeA := ExitNode{Name: "exit-a", HostKey: "hk-a"}
	if _, err := c.Select(context.Background(), nodeA); err != nil {
		t.Fatalf("Select: %v", err)
	}
	eventually(t, 2*time.Second, "swapSessionWithClose peer-relay notification", func() bool {
		mu.Lock()
		done := len(events) >= 2 && events[len(events)-1] == (statusEvent{node: "exit-a", status: StatusPeerRelay})
		mu.Unlock()
		if !done {
			return false
		}
		c.mu.Lock()
		running := c.notifyRunning
		c.mu.Unlock()
		return !running
	})
	got := takeEvents()
	want := []statusEvent{
		{node: "exit-a", status: StatusDirectWAN},
		{node: "exit-a", status: StatusPeerRelay},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("Select+swap events = %+v, want %+v", got, want)
	}

	// 2. SetStatus -> UDP blocked; repeated identical SetStatus does not re-fire.
	setStatusForTest(c, StatusUDPBlocked)
	setStatusForTest(c, StatusUDPBlocked)
	got = takeEvents()
	if len(got) != 1 || got[0] != (statusEvent{node: "exit-a", status: StatusUDPBlocked}) {
		t.Fatalf("SetStatus events = %+v, want [{exit-a UDP blocked}]", got)
	}

	// 3. Reset -> (exit-a, idle); repeated Reset is a no-op.
	c.Reset()
	c.Reset()
	got = takeEvents()
	if len(got) != 1 || got[0] != (statusEvent{node: "exit-a", status: StatusIdle}) {
		t.Fatalf("Reset events = %+v, want [{exit-a idle}]", got)
	}

	// 4. Lazy redial + evictSession on fatal DialTCP error.
	// Disable probe so status stays direct-wan before eviction.
	c.mu.Lock()
	c.peerRelayDialFn = nil
	c.mu.Unlock()

	failNextDial.Store(true)
	if _, err := c.DialTCP(context.Background(), "example.com", 443); !errors.Is(err, fatalErr) {
		t.Fatalf("DialTCP expected fatalErr, got %v", err)
	}
	got = takeEvents()
	want = []statusEvent{
		{node: "exit-a", status: StatusDirectWAN},
		{node: "exit-a", status: StatusIdle},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("redial+evict events = %+v, want %+v", got, want)
	}

	// 5. No-op ClearIfSelected (wrong node) does not fire; matching ClearIfSelected does.
	c.ClearIfSelected(ExitNode{Name: "other", HostKey: "hk-other"})
	if got = takeEvents(); len(got) != 0 {
		t.Fatalf("no-op ClearIfSelected fired %+v, want none", got)
	}
	c.ClearIfSelected(nodeA)
	got = takeEvents()
	if len(got) != 1 || got[0] != (statusEvent{node: "", status: StatusIdle}) {
		t.Fatalf("ClearIfSelected events = %+v, want [{ idle}]", got)
	}
	// Repeating ClearIfSelected / Clear on already-empty client does not fire.
	c.Clear()
	if got = takeEvents(); len(got) != 0 {
		t.Fatalf("repeated Clear fired %+v, want none", got)
	}
}

func TestClientOnStatusChangeNoFireOnReapCloseOrStale(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		now    = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		events []statusEvent
	)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
	takeEvents := func() []statusEvent {
		mu.Lock()
		defer mu.Unlock()
		out := append([]statusEvent(nil), events...)
		events = nil
		return out
	}

	dialGate := make(chan struct{})
	dialStarted := make(chan struct{})
	var dialCount atomic.Int32

	c := NewClient(ClientConfig{
		IdleTimeout:  15 * time.Minute,
		ReapInterval: 10 * time.Millisecond,
		Now:          nowFn,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			if dialCount.Add(1) == 1 {
				close(dialStarted)
				<-dialGate
				return DialResult{
					Session:  &fakeExitSession{node: node.Name},
					PathKind: "peer-relay",
				}, nil
			}
			return DialResult{
				Session:  &fakeExitSession{node: node.Name},
				PathKind: "direct-wan",
			}, nil
		},
		OnStatusChange: func(node ExitNode, status Status) {
			mu.Lock()
			events = append(events, statusEvent{node: node.Name, status: status})
			mu.Unlock()
		},
	})

	// Stale-gen dial: start Select(node1), supersede with Select(node2), then release node1's dial.
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		_, _ = c.Select(context.Background(), ExitNode{Name: "stale-node"})
	}()
	<-dialStarted

	if _, err := c.Select(context.Background(), ExitNode{Name: "fresh-node"}); err != nil {
		t.Fatalf("Select(fresh-node): %v", err)
	}
	close(dialGate)
	<-done1

	got := takeEvents()
	if len(got) != 1 || got[0] != (statusEvent{node: "fresh-node", status: StatusDirectWAN}) {
		t.Fatalf("stale dial events = %+v, want only [{fresh-node direct-wan}]", got)
	}

	// Stale-gen swapSessionWithClose must not fire.
	staleSess := &fakeExitSession{node: "stale-swap"}
	c.swapSessionWithClose(0, nil, staleSess, StatusPeerRelay, "", netip.Addr{}, 50*time.Millisecond, 200*time.Millisecond, false)
	if staleSess.closed.Load() != 1 {
		t.Fatalf("stale swap session not closed")
	}
	if got = takeEvents(); len(got) != 0 {
		t.Fatalf("stale swapSessionWithClose fired %+v, want none", got)
	}

	// reapOnce must NOT fire OnStatusChange.
	advance(16 * time.Minute)
	eventually(t, 2*time.Second, "reap sets idle", func() bool {
		return c.Status() == StatusIdle
	})
	if got = takeEvents(); len(got) != 0 {
		t.Fatalf("reapOnce fired %+v, want none", got)
	}

	// Close must NOT fire OnStatusChange.
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got = takeEvents(); len(got) != 0 {
		t.Fatalf("Close fired %+v, want none", got)
	}
}

func TestClientOnStatusChangeReentrantAndConcurrent(t *testing.T) {
	t.Parallel()
	var (
		c        *Client
		mu       sync.Mutex
		observed []statusEvent
	)

	c = NewClient(ClientConfig{
		Dial: func(_ context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: &fakeExitSession{node: node.Name}, PathKind: "direct-wan"}, nil
		},
		OnStatusChange: func(node ExitNode, status Status) {
			// Re-entering Status() and State() must not deadlock.
			_ = c.Status()
			st := c.State()
			_ = st.Node
			mu.Lock()
			observed = append(observed, statusEvent{node: node.Name, status: status})
			mu.Unlock()
		},
	})
	defer c.Close()

	if _, err := c.Select(context.Background(), ExitNode{Name: "reenter-node"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	// Concurrent SetStatus and swapSessionWithClose must serialize and deliver final state.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				setStatusForTest(c, StatusUDPBlocked)
			} else {
				c.mu.Lock()
				gen := c.gen
				ms := c.sess
				c.mu.Unlock()
				c.swapSessionWithClose(gen, ms, &fakeExitSession{node: "swap"}, StatusPeerRelay, "", netip.Addr{}, 50*time.Millisecond, 150*time.Millisecond, false)
			}
		}(i)
	}
	wg.Wait()

	// Final explicit SetStatus must be the last observed event.
	setStatusForTest(c, StatusDirect)
	mu.Lock()
	last := observed[len(observed)-1]
	mu.Unlock()
	if last != (statusEvent{node: "reenter-node", status: StatusDirect}) {
		t.Fatalf("last observed = %+v, want {reenter-node direct}", last)
	}
}

func TestClientOnStatusChangePanicResetsNotifyRunning(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		panicked bool
		observed []statusEvent
	)

	c := NewClient(ClientConfig{
		OnStatusChange: func(node ExitNode, status Status) {
			mu.Lock()
			if !panicked {
				panicked = true
				mu.Unlock()
				panic("callback boom")
			}
			observed = append(observed, statusEvent{node: node.Name, status: status})
			mu.Unlock()
		},
	})
	defer c.Close()

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("expected panic from OnStatusChange")
			}
		}()
		setStatusForTest(c, StatusDirectWAN)
	}()

	// Subsequent status transitions must still be delivered (notifyRunning was reset).
	setStatusForTest(c, StatusPeerRelay)

	mu.Lock()
	got := append([]statusEvent(nil), observed...)
	mu.Unlock()
	if len(got) != 1 || got[0] != (statusEvent{node: "", status: StatusPeerRelay}) {
		t.Fatalf("observed after recovered panic = %+v, want [{ peer-relay}]", got)
	}
}

func TestClientDirectWANHealthTriggersPeerRelayProbe(t *testing.T) {
	t.Parallel()
	t.Run("rtt_climbs_from_low_initial", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			directSess := newFakeStatsExitSession("direct-wan", SessionStats{SmoothedRTT: 40 * time.Millisecond, PacketsSent: 10})
			var prProbes atomic.Int32
			c := NewClient(ClientConfig{
				ProbeDelay:          15 * time.Millisecond,
				HealthCheckInterval: 10 * time.Millisecond,
				ProbeBackoff:        []time.Duration{20 * time.Millisecond},
				Dial:                staticDial(DialResult{Session: directSess, PathKind: "direct-wan", RTT: 40 * time.Millisecond}),
				PeerRelayDial: func(context.Context, ExitNode) (DialResult, error) {
					prProbes.Add(1)
					return DialResult{Session: &fakeExitSession{node: "amp-1"}, PathKind: "peer-relay", RelayName: "amp-1", RTT: 80 * time.Millisecond}, nil
				},
			})
			defer c.Close()
			if _, err := c.Select(context.Background(), ExitNode{Name: "exit-climb"}); err != nil {
				t.Fatalf("Select: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
			if got := prProbes.Load(); got != 0 {
				t.Fatalf("PeerRelayDial called %d times while RTT=40ms, want 0", got)
			}
			directSess.setStats(SessionStats{SmoothedRTT: 160 * time.Millisecond, PacketsSent: 20})
			time.Sleep(25 * time.Millisecond)
			synctest.Wait()
			if c.Status() != StatusPeerRelay || directSess.closed.Load() != 1 {
				t.Fatalf("expected switch to peer-relay and closed directSess; status=%q closed=%d", c.Status(), directSess.closed.Load())
			}
		})
	})

	t.Run("soft_loss_at_low_rtt", func(t *testing.T) {
		t.Parallel()
		directSess := newFakeStatsExitSession("direct-wan", SessionStats{SmoothedRTT: 80 * time.Millisecond, PacketsSent: 100})
		c := NewClient(ClientConfig{
			ProbeDelay:          15 * time.Millisecond,
			HealthCheckInterval: 10 * time.Millisecond,
			ProbeBackoff:        []time.Duration{20 * time.Millisecond},
			Dial:                staticDial(DialResult{Session: directSess, PathKind: "direct-wan", RTT: 80 * time.Millisecond}),
			PeerRelayDial:       staticDial(DialResult{Session: &fakeExitSession{node: "amp-clean"}, PathKind: "peer-relay", RelayName: "amp-clean", RTT: 80 * time.Millisecond}),
		})
		defer c.Close()
		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-softloss"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		eventually(t, 2*time.Second, "initial stats anchor", func() bool { return directSess.statsCalls.Load() >= 2 })
		directSess.setStats(SessionStats{SmoothedRTT: 80 * time.Millisecond, PacketsSent: 200, PacketsLost: 5})
		eventually(t, 2*time.Second, "switch to peer-relay on 5% soft loss", func() bool { return c.Status() == StatusPeerRelay })
	})
}

func TestClientProactiveEvictionOnClosedChannel(t *testing.T) {
	t.Parallel()
	firstSess := newFakeStatsExitSession("first", SessionStats{SmoothedRTT: 20 * time.Millisecond})
	secondSess := newFakeStatsExitSession("second", SessionStats{SmoothedRTT: 25 * time.Millisecond})

	var dialCount atomic.Int32
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			n := dialCount.Add(1)
			if n == 1 {
				return DialResult{Session: firstSess, PathKind: "direct", RTT: 20 * time.Millisecond}, nil
			}
			return DialResult{Session: secondSess, PathKind: "direct-wan", RTT: 25 * time.Millisecond}, nil
		},
	})
	defer c.Close()

	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-evict"}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	if c.Status() != StatusDirect {
		t.Fatalf("Status = %q, want direct", c.Status())
	}

	// Simulate CloseOnPortHopExhausted closing the underlying ExitConn.
	firstSess.signalClosed()

	eventually(t, 2*time.Second, "proactively evicted to idle", func() bool {
		return c.Status() == StatusIdle && firstSess.closed.Load() == 1
	})

	// Next DialTCP immediately redials without failing on the closed firstSess.
	conn, err := c.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP after proactive eviction: %v", err)
	}
	_ = conn.Close()
	if dialCount.Load() != 2 {
		t.Fatalf("dialCount = %d, want 2", dialCount.Load())
	}
	if c.Status() != StatusDirectWAN {
		t.Fatalf("Status after redial = %q, want direct-wan", c.Status())
	}
}

func TestClientPeerRelayDegradationMarksExcludedAndSwitchesLaterally(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		relay1 := newFakeStatsExitSession("amp-1", SessionStats{
			SmoothedRTT: 60 * time.Millisecond,
			PacketsSent: 100,
			PacketsLost: 0,
		})
		relay2 := newFakeStatsExitSession("amp-2", SessionStats{
			SmoothedRTT: 70 * time.Millisecond,
			PacketsSent: 10,
			PacketsLost: 0,
		})

		var (
			mu             sync.Mutex
			degradedEvents []string
			seenExcludes   [][]string
		)
		c := NewClient(ClientConfig{
			ProbeDelay:          500 * time.Millisecond, // long normal probe delay; degrade triggers immediately
			HealthCheckInterval: 10 * time.Millisecond,
			ProbeBackoff:        []time.Duration{50 * time.Millisecond},
			OnPeerRelayDegraded: func(node ExitNode, relayName string) {
				mu.Lock()
				degradedEvents = append(degradedEvents, node.Name+":"+relayName)
				mu.Unlock()
			},
			Dial: staticDial(DialResult{
				Session:   relay1,
				PathKind:  "peer-relay",
				RelayName: "amp-1",
				RTT:       60 * time.Millisecond,
			}),
			PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				excl := ExcludePeerRelaysFromContext(ctx)
				mu.Lock()
				seenExcludes = append(seenExcludes, excl)
				mu.Unlock()
				return DialResult{
					Session:   relay2,
					PathKind:  "peer-relay",
					RelayName: "amp-2",
					RTT:       70 * time.Millisecond,
				}, nil
			},
		})
		defer c.Close()

		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-pr-deg"}); err != nil {
			t.Fatalf("Select: %v", err)
		}

		// Wait for initial anchor tick, then feed 2 consecutive severe-loss windows (40% loss).
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		relay1.setStats(SessionStats{
			SmoothedRTT: 65 * time.Millisecond,
			PacketsSent: 120,
			PacketsLost: 8,
		})
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		relay1.setStats(SessionStats{
			SmoothedRTT: 65 * time.Millisecond,
			PacketsSent: 140,
			PacketsLost: 16,
		})
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()

		if relay1.closed.Load() != 1 {
			t.Fatalf("expected lateral switch to amp-2 and closed amp-1; relay1.closed=%d", relay1.closed.Load())
		}

		mu.Lock()
		gotDeg := append([]string(nil), degradedEvents...)
		gotExcl := append([][]string(nil), seenExcludes...)
		mu.Unlock()
		if len(gotDeg) == 0 || gotDeg[0] != "exit-pr-deg:amp-1" {
			t.Fatalf("OnPeerRelayDegraded = %v, want [exit-pr-deg:amp-1]", gotDeg)
		}
		if len(gotExcl) == 0 || len(gotExcl[0]) != 1 || gotExcl[0][0] != "amp-1" {
			t.Fatalf("PeerRelayDial exclude = %v, want [[amp-1]]", gotExcl)
		}
	})
}

func TestClientMinDwellBlocksImmediateSecondSwitchAndResetCallsOnReset(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		directSess := &fakeExitSession{node: "direct-wan"}
		relay1 := &fakeExitSession{node: "amp-1"}
		direct2 := &fakeExitSession{node: "direct-wan-2"}

		var directProbes atomic.Int32
		var resetCalls atomic.Int32
		c := NewClient(ClientConfig{
			ProbeDelay:   10 * time.Millisecond,
			MinDwell:     120 * time.Millisecond,
			ProbeBackoff: []time.Duration{20 * time.Millisecond},
			OnReset: func() {
				resetCalls.Add(1)
			},
			Dial: staticDial(DialResult{
				Session:  directSess,
				PathKind: "direct-wan",
				RTT:      200 * time.Millisecond,
			}),
			PeerRelayDial: staticDial(DialResult{
				Session:   relay1,
				PathKind:  "peer-relay",
				RelayName: "amp-1",
				RTT:       100 * time.Millisecond,
			}),
			DirectDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				directProbes.Add(1)
				return DialResult{
					Session:  direct2,
					PathKind: "direct-wan",
					RTT:      40 * time.Millisecond,
				}, nil
			},
		})
		defer c.Close()

		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-dwell"}); err != nil {
			t.Fatalf("Select: %v", err)
		}

		// First switch (from initial commitDial) is not dwell-gated -> switches to peer-relay at ProbeDelay (10ms).
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		if c.Status() != StatusPeerRelay {
			t.Fatalf("Status after initial ProbeDelay = %q, want peer-relay", c.Status())
		}

		// Immediately after switching, MinDwell (120ms) holds off the second switch.
		time.Sleep(40 * time.Millisecond)
		synctest.Wait()
		if c.Status() != StatusPeerRelay || directProbes.Load() != 0 {
			t.Fatalf("switched away before MinDwell elapsed: status=%q directProbes=%d", c.Status(), directProbes.Load())
		}

		// Once MinDwell (remaining 80ms) elapses, direct2 (40ms) takes over.
		time.Sleep(80 * time.Millisecond)
		synctest.Wait()
		if c.Status() != StatusDirectWAN || directProbes.Load() < 1 {
			t.Fatalf("expected switch to direct-wan after MinDwell; status=%q directProbes=%d", c.Status(), directProbes.Load())
		}

		c.Reset()
		if resetCalls.Load() != 1 {
			t.Fatalf("OnReset calls = %d, want 1", resetCalls.Load())
		}
	})
}

func TestClientHealthyPeerRelayLateralSwitchExcludesActiveRelay(t *testing.T) {
	t.Parallel()
	relay1 := &fakeExitSession{node: "amp-slow"}
	relay2 := &fakeExitSession{node: "amp-fast"}

	var (
		mu       sync.Mutex
		excluded []string
	)
	c := NewClient(ClientConfig{
		ProbeDelay:   10 * time.Millisecond,
		ProbeBackoff: []time.Duration{20 * time.Millisecond},
		Dial: staticDial(DialResult{
			Session:   relay1,
			PathKind:  "peer-relay",
			RelayName: "amp-slow",
			RTT:       150 * time.Millisecond,
		}),
		PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			mu.Lock()
			if len(excluded) == 0 {
				excluded = ExcludePeerRelaysFromContext(ctx)
			}
			mu.Unlock()
			// 80ms vs 150ms -> gain = 70ms >= 20ms and >= 30ms (20% of 150ms).
			return DialResult{
				Session:   relay2,
				PathKind:  "peer-relay",
				RelayName: "amp-fast",
				RTT:       80 * time.Millisecond,
			}, nil
		},
	})
	defer c.Close()

	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-lateral"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	eventually(t, 2*time.Second, "lateral switch to amp-fast", func() bool {
		return relay1.closed.Load() == 1
	})

	mu.Lock()
	gotExcl := append([]string(nil), excluded...)
	mu.Unlock()
	if len(gotExcl) != 1 || gotExcl[0] != "amp-slow" {
		t.Fatalf("lateral PeerRelayDial excluded = %v, want [amp-slow]", gotExcl)
	}
}

func TestClientRetiringSessionLifecycle(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, node string) (*Client, *fakeExitSession, *fakeExitSession, net.Conn, *managedSession, uint64) {
		t.Helper()
		oldSess := &fakeExitSession{node: node}
		newSess := &fakeExitSession{node: node}
		c := newSelectedClient(t, node, DialResult{Session: oldSess, PathKind: string(StatusDirectWAN), RTT: 100 * time.Millisecond})
		conn, err := c.DialTCP(context.Background(), "example.com", 443)
		if err != nil {
			t.Fatalf("DialTCP: %v", err)
		}
		c.mu.Lock()
		oldMS, oldGen := c.sess, c.gen
		c.mu.Unlock()
		return c, oldSess, newSess, conn, oldMS, oldGen
	}

	t.Run("evict_active_does_not_steal_retiring_refcount", func(t *testing.T) {
		t.Parallel()
		c, oldSess, newSess, conn, oldMS, oldGen := setup(t, "exit-ref")
		c.swapSessionWithClose(oldGen, oldMS, newSess, StatusPeerRelay, "amp-1", netip.MustParseAddr("203.0.113.10"), 50*time.Millisecond, 100*time.Millisecond, false)
		if evicted := c.evictActiveSession(oldGen, oldMS, errSessionClosed); evicted {
			t.Fatal("evictActiveSession returned true for retiring session, want false")
		}
		if oldSess.closed.Load() != 0 {
			t.Fatalf("oldSess closed prematurely while stream active: %d", oldSess.closed.Load())
		}
		c.mu.Lock()
		gotActive := oldMS.active
		_, stillRetiring := c.retiring[oldMS]
		c.mu.Unlock()
		if gotActive != 1 || !stillRetiring {
			t.Fatalf("retiring state mutated: active=%d retiring=%v, want 1/true", gotActive, stillRetiring)
		}
		_ = conn.Close()
		if oldSess.closed.Load() != 1 {
			t.Fatalf("oldSess.closed after stream close = %d, want 1", oldSess.closed.Load())
		}
	})

	t.Run("force_close_old_on_silent_blackhole_no_double_close", func(t *testing.T) {
		t.Parallel()
		c, oldSess, newSess, conn, oldMS, oldGen := setup(t, "exit-a")
		c.swapSessionWithClose(oldGen, oldMS, newSess, StatusPeerRelay, "amp-1", netip.MustParseAddr("198.51.100.2"), 70*time.Millisecond, 20*time.Millisecond, true)
		if got := oldSess.closed.Load(); got != 1 {
			t.Fatalf("oldSess.closed immediately after forceCloseOld = %d, want 1", got)
		}
		_ = conn.Close()
		if got := oldSess.closed.Load(); got != 1 || newSess.closed.Load() != 0 {
			t.Fatalf("after stream release: old.closed=%d new.closed=%d, want 1/0", got, newSess.closed.Load())
		}
	})
}

func TestClientPeerRelayPersistentDegradationRespectsBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		relay1 := newFakeStatsExitSession("amp-1", SessionStats{
			SmoothedRTT: 60 * time.Millisecond,
			PacketsSent: 100,
			PacketsLost: 0,
		})

		var prProbes atomic.Int32
		c := NewClient(ClientConfig{
			ProbeDelay:          500 * time.Millisecond,
			HealthCheckInterval: 10 * time.Millisecond,
			ProbeBackoff:        []time.Duration{250 * time.Millisecond},
			Dial: staticDial(DialResult{
				Session:   relay1,
				PathKind:  "peer-relay",
				RelayName: "amp-1",
				RTT:       60 * time.Millisecond,
			}),
			PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				prProbes.Add(1)
				return DialResult{}, errors.New("no alternate amp relay")
			},
		})
		defer c.Close()

		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-pr-backoff"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		if relay1.statsCalls.Load() < 2 {
			t.Fatalf("expected initial stats anchor, got statsCalls=%d", relay1.statsCalls.Load())
		}

		// Feed 2 consecutive severe-loss windows (50% loss) to trigger the first degraded recovery probe.
		sent := uint64(100)
		lost := uint64(0)
		stepLoss := func() {
			sent += 20
			lost += 10
			relay1.setStats(SessionStats{
				SmoothedRTT: 65 * time.Millisecond,
				PacketsSent: sent,
				PacketsLost: lost,
			})
			time.Sleep(10 * time.Millisecond)
			synctest.Wait()
		}
		stepLoss()
		stepLoss()
		if got := prProbes.Load(); got != 1 {
			t.Fatalf("prProbes after 2 severe-loss windows = %d, want 1", got)
		}

		// Feed 10 more consecutive severe-loss windows (100ms within the 250ms ProbeBackoff).
		// Without backoff gating, this would trigger 4-5 additional recovery probes.
		for i := 0; i < 10; i++ {
			stepLoss()
		}

		if got := prProbes.Load(); got != 1 {
			t.Fatalf("prProbes during 250ms backoff = %d, want 1", got)
		}
	})
}

func TestClientPeerRelaySilentBlackholeFailsOverToHealthyAMP(t *testing.T) {
	t.Parallel()
	// AMP-1 has established traffic (PacketsReceived > 0), then goes 100% blackhole:
	// PacketsSent advances while PacketsReceived and PacketsLost stay frozen and
	// SmoothedRTT stays stale at 50ms (same RTT as healthy AMP-2).
	relay1 := newFakeStatsExitSession("amp-1", SessionStats{
		SmoothedRTT:     50 * time.Millisecond,
		PacketsSent:     100,
		PacketsReceived: 80,
		PacketsLost:     0,
	})
	relay2 := newFakeStatsExitSession("amp-2", SessionStats{
		SmoothedRTT:     50 * time.Millisecond,
		PacketsSent:     10,
		PacketsReceived: 10,
		PacketsLost:     0,
	})

	var (
		mu             sync.Mutex
		degradedEvents []string
		seenExcludes   [][]string
	)
	c := NewClient(ClientConfig{
		ProbeDelay:          5 * time.Second,
		HealthCheckInterval: 10 * time.Millisecond,
		ProbeBackoff:        []time.Duration{50 * time.Millisecond},
		OnPeerRelayDegraded: func(node ExitNode, relayName string) {
			mu.Lock()
			degradedEvents = append(degradedEvents, node.Name+":"+relayName)
			mu.Unlock()
		},
		Dial: staticDial(DialResult{
			Session:   relay1,
			PathKind:  "peer-relay",
			RelayName: "amp-1",
			RTT:       50 * time.Millisecond,
		}),
		PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			excl := ExcludePeerRelaysFromContext(ctx)
			mu.Lock()
			seenExcludes = append(seenExcludes, excl)
			mu.Unlock()
			return DialResult{
				Session:   relay2,
				PathKind:  "peer-relay",
				RelayName: "amp-2",
				RTT:       50 * time.Millisecond, // same RTT as stale amp-1
			}, nil
		},
	})
	defer c.Close()

	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-bh"}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	eventually(t, 2*time.Second, "initial stats anchor", func() bool {
		return relay1.statsCalls.Load() >= 2
	})

	// Feed 2 consecutive silent-blackhole windows (PacketsSent +10, PacketsReceived frozen, PacketsLost 0).
	// Anchor statsCalls under the same lock as the 110 write and wait for a subsequent Stats()
	// call before injecting 120 so timer-jittered runners cannot coalesce 100 -> 120 into one window.
	n := relay1.setStats(SessionStats{
		SmoothedRTT:     50 * time.Millisecond,
		PacketsSent:     110,
		PacketsReceived: 80,
		PacketsLost:     0,
	})
	eventually(t, 2*time.Second, "first blackhole window sampled", func() bool {
		return relay1.statsCalls.Load() >= n+1
	})
	relay1.setStats(SessionStats{
		SmoothedRTT:     50 * time.Millisecond,
		PacketsSent:     120,
		PacketsReceived: 80,
		PacketsLost:     0,
	})

	eventually(t, 2*time.Second, "failover from blackholed amp-1 to equal-RTT amp-2", func() bool {
		return relay1.closed.Load() == 1 && c.Status() == StatusPeerRelay
	})

	mu.Lock()
	gotDeg := append([]string(nil), degradedEvents...)
	gotExcl := append([][]string(nil), seenExcludes...)
	mu.Unlock()
	if len(gotDeg) == 0 || gotDeg[0] != "exit-bh:amp-1" {
		t.Fatalf("OnPeerRelayDegraded = %v, want [exit-bh:amp-1]", gotDeg)
	}
	if len(gotExcl) == 0 || len(gotExcl[0]) != 1 || gotExcl[0][0] != "amp-1" {
		t.Fatalf("PeerRelayDial exclude = %v, want [[amp-1]]", gotExcl)
	}
}

func TestClientPeerRelayUnexpectedClosedMarksRelayDegraded(t *testing.T) {
	t.Parallel()
	relay1 := newFakeStatsExitSession("amp-1", SessionStats{
		SmoothedRTT:     40 * time.Millisecond,
		PacketsSent:     50,
		PacketsReceived: 40,
	})
	relay2 := newFakeStatsExitSession("amp-2", SessionStats{
		SmoothedRTT:     45 * time.Millisecond,
		PacketsSent:     10,
		PacketsReceived: 10,
	})

	var (
		mu             sync.Mutex
		degradedEvents []string
		redialExcludes []string
		dialCount      atomic.Int32
	)
	c := NewClient(ClientConfig{
		ProbeDelay:          500 * time.Millisecond,
		HealthCheckInterval: 50 * time.Millisecond,
		OnPeerRelayDegraded: func(node ExitNode, relayName string) {
			mu.Lock()
			degradedEvents = append(degradedEvents, node.Name+":"+relayName)
			mu.Unlock()
		},
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			n := dialCount.Add(1)
			if n == 1 {
				return DialResult{
					Session:   relay1,
					PathKind:  "peer-relay",
					RelayName: "amp-1",
					RTT:       40 * time.Millisecond,
				}, nil
			}
			mu.Lock()
			redialExcludes = ExcludePeerRelaysFromContext(ctx)
			mu.Unlock()
			return DialResult{
				Session:   relay2,
				PathKind:  "peer-relay",
				RelayName: "amp-2",
				RTT:       45 * time.Millisecond,
			}, nil
		},
	})
	defer c.Close()

	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-crash"}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	if c.Status() != StatusPeerRelay {
		t.Fatalf("Status = %q, want peer-relay", c.Status())
	}

	// Simulate unexpected transport close (e.g., QUIC idle timeout after AMP crash).
	relay1.signalClosed()

	eventually(t, 2*time.Second, "evicted to idle and amp-1 marked degraded", func() bool {
		return c.Status() == StatusIdle && relay1.closed.Load() == 1
	})

	mu.Lock()
	gotDeg := append([]string(nil), degradedEvents...)
	mu.Unlock()
	if len(gotDeg) != 1 || gotDeg[0] != "exit-crash:amp-1" {
		t.Fatalf("OnPeerRelayDegraded = %v, want [exit-crash:amp-1]", gotDeg)
	}

	// Subsequent lazy redial must exclude the degraded amp-1.
	conn, err := c.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP after eviction: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	gotRedialExcl := append([]string(nil), redialExcludes...)
	mu.Unlock()
	if len(gotRedialExcl) != 1 || gotRedialExcl[0] != "amp-1" {
		t.Fatalf("redial ExcludePeerRelays = %v, want [amp-1]", gotRedialExcl)
	}
}

func TestSessionStatsTrackerSilentBlackholeNoFalsePositive(t *testing.T) {
	t.Parallel()
	t.Run("sub_rtt_burst_on_liveSnapshot_does_not_poison_loss", func(t *testing.T) {
		sess := newFakeStatsExitSession("direct-wan", SessionStats{
			SmoothedRTT:     150 * time.Millisecond,
			PacketsSent:     20,
			PacketsReceived: 20,
		})
		tr := newSessionStatsTracker(150 * time.Millisecond)

		// Anchor baseline on first health tick.
		if _, loss, deg, _ := tr.sample(sess); loss != 0 || deg {
			t.Fatalf("initial sample: loss=%v deg=%v, want 0/false", loss, deg)
		}

		// Simulate a healthy sub-RTT burst (>= 8 packets sent, ACKs not back yet)
		// right before acceptProbeOutcome/probeDue refreshes via liveSnapshot.
		sess.setStats(SessionStats{
			SmoothedRTT:     150 * time.Millisecond,
			PacketsSent:     32,
			PacketsReceived: 20,
		})
		if rtt, loss := tr.liveSnapshot(sess); rtt != 150*time.Millisecond || loss != 0 {
			t.Fatalf("liveSnapshot after sub-RTT burst: rtt=%v loss=%v, want 150ms/0", rtt, loss)
		}

		// ACKs arrive before the next periodic health tick.
		sess.setStats(SessionStats{
			SmoothedRTT:     150 * time.Millisecond,
			PacketsSent:     32,
			PacketsReceived: 32,
		})
		if _, loss, deg, healthy := tr.sample(sess); loss != 0 || deg || !healthy {
			t.Fatalf("next health tick after ACKs arrived: loss=%v deg=%v healthy=%v, want 0/false/true", loss, deg, healthy)
		}
	})

	t.Run("single_unconfirmed_silent_window_then_acks_and_idle", func(t *testing.T) {
		sess := newFakeStatsExitSession("direct-wan", SessionStats{
			SmoothedRTT:     50 * time.Millisecond,
			PacketsSent:     20,
			PacketsReceived: 20,
		})
		tr := newSessionStatsTracker(50 * time.Millisecond)
		tr.sample(sess) // anchor

		// Burst lands just before tick 1 so ACKs haven't arrived yet.
		sess.setStats(SessionStats{
			SmoothedRTT:     50 * time.Millisecond,
			PacketsSent:     30,
			PacketsReceived: 20,
		})
		_, loss1, deg1, _ := tr.sample(sess)
		if loss1 != 0 || deg1 {
			t.Fatalf("unconfirmed single silent window must not poison loss or trigger degrade: loss=%v deg=%v", loss1, deg1)
		}

		// ACKs arrive and traffic goes idle (< DefaultDegradeMinPackets).
		sess.setStats(SessionStats{
			SmoothedRTT:     50 * time.Millisecond,
			PacketsSent:     32,
			PacketsReceived: 32,
		})
		_, lossIdle, degIdle, _ := tr.sample(sess)
		if lossIdle != 0 || degIdle {
			t.Fatalf("idle tick after ACKs arrived: loss=%v deg=%v, want 0/false", lossIdle, degIdle)
		}
		if tr.tr.SilentWindows() != 0 || tr.tr.SilentConfirmed() {
			t.Fatalf("silent state not cleared on inbound progress: silentWindows=%d confirmed=%v", tr.tr.SilentWindows(), tr.tr.SilentConfirmed())
		}

		// Two consecutive genuinely silent windows DO confirm loss=1.0 and trigger degrade.
		sess.setStats(SessionStats{
			SmoothedRTT:     50 * time.Millisecond,
			PacketsSent:     45,
			PacketsReceived: 32,
		})
		_, lossA, degA, _ := tr.sample(sess)
		if lossA != 0 || degA {
			t.Fatalf("first silent window after recovery: loss=%v deg=%v, want 0/false", lossA, degA)
		}
		sess.setStats(SessionStats{
			SmoothedRTT:     50 * time.Millisecond,
			PacketsSent:     60,
			PacketsReceived: 32,
		})
		_, lossB, degB, _ := tr.sample(sess)
		if lossB != 1.0 || !degB {
			t.Fatalf("second consecutive silent window: loss=%v deg=%v, want 1.0/true", lossB, degB)
		}
	})
}

func TestClientPeerRelayDegradedCallbackFiresOnceWhileEmergencyInFlight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		relay1 := newFakeStatsExitSession("amp-1", SessionStats{
			SmoothedRTT:     40 * time.Millisecond,
			PacketsSent:     10,
			PacketsReceived: 10,
		})

		probeStarted := make(chan struct{}, 4)
		releaseProbe := make(chan struct{})
		var degradedCalls atomic.Int32

		c := NewClient(ClientConfig{
			ProbeDelay:            10 * time.Second,
			HealthCheckInterval:   15 * time.Millisecond,
			PeerRelayProbeTimeout: 5 * time.Second,
			OnPeerRelayDegraded: func(node ExitNode, relayName string) {
				degradedCalls.Add(1)
			},
			Dial: staticDial(DialResult{
				Session:   relay1,
				PathKind:  "peer-relay",
				RelayName: "amp-1",
				RTT:       40 * time.Millisecond,
			}),
			DirectDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				select {
				case probeStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseProbe:
					return DialResult{}, errors.New("direct unavailable")
				case <-ctx.Done():
					return DialResult{}, ctx.Err()
				}
			},
		})
		defer func() {
			close(releaseProbe)
			_ = c.Close()
		}()

		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-node"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		synctest.Wait()

		// Drive severe loss across 2 consecutive health ticks so the monitor confirms
		// degradation (2 suspect windows) and launches the emergency probe.
		var sent, lost uint64 = 10, 0
		stepLoss := func() {
			sent += 20
			lost += 15
			relay1.setStats(SessionStats{
				SmoothedRTT:     600 * time.Millisecond,
				PacketsSent:     sent,
				PacketsLost:     lost,
				PacketsReceived: sent - lost,
			})
			time.Sleep(15 * time.Millisecond)
			synctest.Wait()
		}
		stepLoss()
		stepLoss()

		select {
		case <-probeStarted:
		default:
			t.Fatal("emergency probe did not start after 2 severe-loss windows")
		}

		// Advance through 10 more healthCheckInterval ticks (150ms) while the
		// emergency probe is still in flight and severe loss continues.
		for i := 0; i < 10; i++ {
			stepLoss()
		}

		if got := degradedCalls.Load(); got != 1 {
			t.Fatalf("OnPeerRelayDegraded fired %d times while emergency probe in flight, want 1", got)
		}
	})
}

func TestClientCloseWaitsForInFlightProbeGoroutines(t *testing.T) {
	t.Parallel()
	sess := newFakeStatsExitSession("direct-wan", SessionStats{
		SmoothedRTT:     250 * time.Millisecond,
		PacketsSent:     10,
		PacketsReceived: 10,
	})

	probeEntered := make(chan struct{})
	probeExiting := make(chan struct{})
	var probeExited atomic.Bool

	c := NewClient(ClientConfig{
		ProbeDelay:            10 * time.Millisecond,
		HealthCheckInterval:   50 * time.Millisecond,
		PeerRelayRTTThreshold: 100 * time.Millisecond,
		PeerRelayProbeTimeout: 5 * time.Second,
		Dial: staticDial(DialResult{
			Session:  sess,
			PathKind: "direct-wan",
			RTT:      250 * time.Millisecond,
		}),
		PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			close(probeEntered)
			<-ctx.Done()
			<-probeExiting
			probeExited.Store(true)
			return DialResult{}, ctx.Err()
		},
	})

	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-close-wait"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	select {
	case <-probeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background probe to start")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- c.Close()
	}()

	// Close() must block until the in-flight probe goroutine finishes exiting.
	select {
	case err := <-closeDone:
		t.Fatalf("Close() returned prematurely (%v) while probe goroutine was still running (probeExited=%v)", err, probeExited.Load())
	case <-time.After(60 * time.Millisecond):
	}

	close(probeExiting)

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not return after in-flight probe goroutine exited")
	}

	if !probeExited.Load() {
		t.Fatal("Close() returned before probe goroutine finished")
	}
}

func TestClientResetCancelsInFlightRedialAndUnblocksWaiters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		initialSess := &fakeExitSession{node: "initial"}
		staleSess := &fakeExitSession{node: "stale"}
		freshSess := &fakeExitSession{node: "fresh"}

		redialStarted := make(chan struct{})
		redialCanceled := make(chan struct{})
		releaseStaleDial := make(chan struct{})
		var dialCount atomic.Int32

		c := NewClient(ClientConfig{
			IdleTimeout: 15 * time.Minute,
			Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				switch dialCount.Add(1) {
				case 1:
					return DialResult{Session: initialSess, PathKind: "direct-wan"}, nil
				case 2:
					close(redialStarted)
					<-ctx.Done()
					close(redialCanceled)
					// Hold the stale dial slightly longer even after ctx cancellation
					// to verify post-Reset callers are unblocked immediately and do not
					// wait on the stale dial's waitCh.
					<-releaseStaleDial
					return DialResult{Session: staleSess, PathKind: "direct-wan"}, nil
				default:
					return DialResult{Session: freshSess, PathKind: "direct-wan"}, nil
				}
			},
		})
		defer c.Close()

		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
			t.Fatalf("Select(exit-a): %v", err)
		}
		c.Reset()

		// Start a lazy redial with an unbounded context (matching tun.Engine.runExitUDPSession).
		g1Err := make(chan error, 1)
		go func() {
			conn, err := c.DialTCP(context.Background(), "example.com", 443)
			if err == nil {
				_ = conn.Close()
			}
			g1Err <- err
		}()

		select {
		case <-redialStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for lazy redial to start")
		}

		// Start a concurrent waiter blocked on c.dial.done.
		g2Err := make(chan error, 1)
		go func() {
			wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer wcancel()
			conn, err := c.DialTCP(wctx, "example.com", 443)
			if err == nil {
				_ = conn.Close()
			}
			g2Err <- err
		}()
		// Wait until g2 is durably blocked on the in-flight dial attempt.
		synctest.Wait()

		// Simulate roam Reset() while the pre-roam redial is still hung.
		c.Reset()

		select {
		case <-redialCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("Reset() did not cancel in-flight redial context")
		}

		// Before the stale dial has even returned, a fresh DialTCP must succeed
		// immediately instead of blocking behind the stale dialWait until timeout.
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer dcancel()
		conn, err := c.DialTCP(dctx, "example.com", 443)
		if err != nil {
			t.Fatalf("DialTCP after Reset while stale redial unwinding: %v", err)
		}
		_ = conn.Close()

		if got := c.Status(); got != StatusDirectWAN {
			t.Fatalf("Status after post-Reset redial = %q, want %q", got, StatusDirectWAN)
		}

		// The pre-Reset waiter must have woken up and succeeded on the fresh session.
		select {
		case err := <-g2Err:
			if err != nil {
				t.Fatalf("waiter DialTCP failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pre-Reset waiter did not unblock after Reset()")
		}

		// Now let the canceled stale dial unwind and return a session; commitDial
		// must discard & close it without disturbing the fresh session, and g1 must
		// loop around onto the fresh session.
		close(releaseStaleDial)

		select {
		case err := <-g1Err:
			if err != nil {
				t.Fatalf("original DialTCP caller failed after Reset: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("original DialTCP caller did not complete after stale dial unwound")
		}

		// Wait for the unwound stale redial goroutine to finish closing staleSess.
		synctest.Wait()
		if staleSess.closed.Load() != 1 {
			t.Fatalf("stale dial session closed count = %d, want 1", staleSess.closed.Load())
		}
		if freshSess.closed.Load() != 0 {
			t.Fatalf("fresh session was unexpectedly closed")
		}
		if got := c.Status(); got != StatusDirectWAN {
			t.Fatalf("Status after stale dial unwound = %q, want %q", got, StatusDirectWAN)
		}
	})
}

func TestClientClearAndCloseCancelInFlightRedialAndWakeWaiters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		action  func(*Client)
		wantErr error
	}{
		{
			name:    "clear",
			action:  func(c *Client) { c.Clear() },
			wantErr: ErrNoExitNode,
		},
		{
			name:    "close",
			action:  func(c *Client) { _ = c.Close() },
			wantErr: ErrClientClosed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				redialStarted := make(chan struct{})
				redialCanceled := make(chan struct{})
				var dialCount atomic.Int32

				c := NewClient(ClientConfig{
					IdleTimeout: 15 * time.Minute,
					Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
						if dialCount.Add(1) == 1 {
							return DialResult{Session: &fakeExitSession{node: node.Name}, PathKind: "direct-wan"}, nil
						}
						close(redialStarted)
						<-ctx.Done()
						close(redialCanceled)
						return DialResult{}, ctx.Err()
					},
				})
				defer c.Close()

				if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
					t.Fatalf("Select: %v", err)
				}
				c.Reset()

				g1Err := make(chan error, 1)
				go func() {
					_, err := c.DialTCP(context.Background(), "example.com", 443)
					g1Err <- err
				}()
				select {
				case <-redialStarted:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for redial")
				}

				waiterErr := make(chan error, 1)
				go func() {
					_, err := c.DialTCP(context.Background(), "example.com", 443)
					waiterErr <- err
				}()
				synctest.Wait()

				tc.action(c)

				select {
				case <-redialCanceled:
				case <-time.After(2 * time.Second):
					t.Fatalf("%s did not cancel in-flight redial", tc.name)
				}
				for _, ch := range []chan error{g1Err, waiterErr} {
					select {
					case err := <-ch:
						if !errors.Is(err, tc.wantErr) {
							t.Fatalf("caller err = %v, want %v", err, tc.wantErr)
						}
					case <-time.After(2 * time.Second):
						t.Fatalf("caller blocked after %s", tc.name)
					}
				}
			})
		})
	}
}

func TestClientLazyRedialSurvivesShortCallerTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var (
			dials          atomic.Int32
			redialStarted  = make(chan struct{})
			releaseRedial  = make(chan struct{})
			redialCanceled atomic.Bool
		)
		initialSess := &fakeExitSession{node: "exit-a"}
		redialSess := &fakeExitSession{node: "exit-a"}

		c := NewClient(ClientConfig{
			Dial: func(ctx context.Context, _ ExitNode) (DialResult, error) {
				n := dials.Add(1)
				if n == 1 {
					return DialResult{Session: initialSess, PathKind: string(StatusDirectWAN)}, nil
				}
				close(redialStarted)
				select {
				case <-ctx.Done():
					redialCanceled.Store(true)
					return DialResult{}, ctx.Err()
				case <-releaseRedial:
					return DialResult{Session: redialSess, PathKind: string(StatusDirectWAN)}, nil
				}
			},
		})
		defer c.Close()

		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		c.Reset()

		// Caller 1 triggers lazy redial with a short 30ms timeout.
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer shortCancel()
		if _, err := c.DialTCP(shortCtx, "example.com", 443); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("short caller DialTCP err = %v, want context.DeadlineExceeded", err)
		}

		select {
		case <-redialStarted:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for lazy redial to start")
		}

		// Caller 2 joins the same in-flight redial with a generous timeout.
		longErr := make(chan error, 1)
		go func() {
			lctx, lcancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer lcancel()
			conn, err := c.DialTCP(lctx, "example.com", 443)
			if err == nil {
				_ = conn.Close()
			}
			longErr <- err
		}()

		synctest.Wait()
		close(releaseRedial)

		select {
		case err := <-longErr:
			if err != nil {
				t.Fatalf("long caller DialTCP failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for long caller DialTCP")
		}

		if redialCanceled.Load() {
			t.Fatal("short caller timeout canceled the shared lazy redial")
		}
		if got := dials.Load(); got != 2 {
			t.Fatalf("dial count = %d, want 2 (1 Select + 1 shared redial)", got)
		}
	})
}

func TestClientLazyRedialWaitersShareFailureWithoutStampede(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var (
			dials         atomic.Int32
			redialStarted = make(chan struct{})
			releaseFail   = make(chan struct{})
		)
		c := NewClient(ClientConfig{
			Dial: func(ctx context.Context, _ ExitNode) (DialResult, error) {
				n := dials.Add(1)
				if n == 1 {
					return DialResult{Session: &fakeExitSession{node: "exit-a"}, PathKind: string(StatusDirectWAN)}, nil
				}
				if n == 2 {
					close(redialStarted)
					<-releaseFail
				}
				return DialResult{}, ErrUDPBlocked
			},
		})
		defer c.Close()

		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		c.Reset()

		const waiters = 5
		errs := make(chan error, waiters)
		for i := 0; i < waiters; i++ {
			go func() {
				_, err := c.DialTCP(context.Background(), "example.com", 443)
				errs <- err
			}()
		}

		select {
		case <-redialStarted:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for redial to start")
		}
		synctest.Wait()
		close(releaseFail)

		for i := 0; i < waiters; i++ {
			select {
			case err := <-errs:
				if !errors.Is(err, ErrUDPBlocked) {
					t.Fatalf("waiter %d err = %v, want ErrUDPBlocked", i, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for waiter %d", i)
			}
		}
		if got := dials.Load(); got != 2 {
			t.Fatalf("dial count = %d, want 2 (no stampede retry)", got)
		}
	})
}

func TestDegradedRelayTrackerCaseInsensitiveAndCleanRelayNames(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tracker := NewDegradedRelayTracker(3 * time.Minute)
	tracker.SetNow(func() time.Time { return now })

	var nilTracker *DegradedRelayTracker
	nilTracker.SetNow(func() time.Time { return now })
	nilTracker.Mark("node-a", "AMP-1")
	nilTracker.Clear()
	nilTracker.ClearTarget("node-a")
	if got := nilTracker.Excluded("node-a"); len(got) != 0 {
		t.Fatalf("nilTracker.Excluded = %v, want empty", got)
	}

	tracker.Mark("Exit-A", " AMP-2 ")
	tracker.Mark("exit-a.tunn", "AMP-1")
	tracker.Mark("EXIT-A", "amp-1")
	tracker.Mark("exit-a", "  amp-1  ")
	tracker.Mark("exit-b", "Relay-Z")
	tracker.Mark("exit-a", "   ")
	tracker.Mark(" .tunn ", "amp-9")

	got := tracker.Excluded("EXIT-A.TUNN")
	if strings.Join(got, ",") != "amp-1,amp-2" {
		t.Fatalf("Excluded(EXIT-A.TUNN) = %v, want [amp-1 amp-2]", got)
	}

	// Refresh amp-1 1m later; after 2m more amp-2 expires while amp-1 remains.
	now = now.Add(time.Minute)
	tracker.Mark("exit-a", "Amp-1")
	now = now.Add(2 * time.Minute)
	got = tracker.Excluded("exit-a")
	if strings.Join(got, ",") != "amp-1" {
		t.Fatalf("Excluded after amp-2 expiry = %v, want [amp-1]", got)
	}

	// Mark exit-b fresh before checking ClearTarget isolation.
	tracker.Mark("exit-b", "Relay-Z")

	// ClearTarget clears only the named target.
	tracker.ClearTarget("EXIT-A.tunn")
	if got := tracker.Excluded("exit-a"); len(got) != 0 {
		t.Fatalf("Excluded(exit-a) after ClearTarget = %v, want empty", got)
	}
	if got := tracker.Excluded("exit-b"); strings.Join(got, ",") != "relay-z" {
		t.Fatalf("Excluded(exit-b) after ClearTarget(exit-a) = %v, want [relay-z]", got)
	}

	tracker.Clear()
	if got := tracker.Excluded("exit-b"); len(got) != 0 {
		t.Fatalf("Excluded(exit-b) after Clear = %v, want empty", got)
	}

	cleaned := CleanRelayNames([]string{" AMP-2 ", "amp-1", "AMP-1", "", "  ", "Amp-2"})
	if strings.Join(cleaned, ",") != "amp-1,amp-2" {
		t.Fatalf("CleanRelayNames = %v, want [amp-1 amp-2]", cleaned)
	}
	ctx := WithExcludePeerRelays(context.Background(), []string{" AMP-2 ", "amp-1", "AMP-1"})
	if got := ExcludePeerRelaysFromContext(ctx); strings.Join(got, ",") != "amp-1,amp-2" {
		t.Fatalf("ExcludePeerRelaysFromContext = %v, want [amp-1 amp-2]", got)
	}
}

func TestClientSharedDegradedRelayLedgerSynchronizedClearing(t *testing.T) {
	t.Parallel()
	tracker := NewDegradedRelayTracker(3 * time.Minute)

	var (
		mu            sync.Mutex
		lastExcludes  []string
		probeExcludes []string
		activeSess    *fakeStatsExitSession
		probeCalled   = make(chan struct{}, 4)
	)
	c := NewClient(ClientConfig{
		DegradedRelays:      tracker,
		ProbeDelay:          40 * time.Millisecond,
		HealthCheckInterval: 20 * time.Millisecond,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			sess := newFakeStatsExitSession("amp-1", SessionStats{
				SmoothedRTT:     40 * time.Millisecond,
				PacketsSent:     20,
				PacketsReceived: 20,
			})
			mu.Lock()
			lastExcludes = ExcludePeerRelaysFromContext(ctx)
			activeSess = sess
			mu.Unlock()
			return DialResult{
				Session:   sess,
				PathKind:  "peer-relay",
				RelayName: " AMP-1 ",
				RTT:       40 * time.Millisecond,
			}, nil
		},
		PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			mu.Lock()
			probeExcludes = ExcludePeerRelaysFromContext(ctx)
			mu.Unlock()
			select {
			case probeCalled <- struct{}{}:
			default:
			}
			// Return same relay with different case; acceptProbeOutcome must reject it.
			return DialResult{
				Session:   newFakeStatsExitSession("amp-1-dup", SessionStats{SmoothedRTT: 5 * time.Millisecond}),
				PathKind:  "peer-relay",
				RelayName: "amp-1",
				RTT:       5 * time.Millisecond,
			}, nil
		},
	})
	defer c.Close()

	if c.DegradedRelays() != tracker {
		t.Fatal("Client.DegradedRelays() did not return the injected shared tracker")
	}

	node := ExitNode{Name: "Exit-Sync"}
	if _, err := c.Select(context.Background(), node); err != nil {
		t.Fatalf("Select: %v", err)
	}

	// Healthy lateral probe excludes active relay "amp-1" via extra without
	// mutating the shared degraded ledger, and rejects same-relay "amp-1" (case-insensitively).
	select {
	case <-probeCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for lateral peer-relay probe")
	}
	mu.Lock()
	gotProbeExcl := append([]string(nil), probeExcludes...)
	sess1 := activeSess
	mu.Unlock()
	if strings.Join(gotProbeExcl, ",") != "amp-1" {
		t.Fatalf("lateral probe ExcludePeerRelays = %v, want [amp-1]", gotProbeExcl)
	}
	if got := tracker.Excluded("exit-sync"); len(got) != 0 {
		t.Fatalf("shared tracker polluted by active-relay probe exclusion: %v", got)
	}

	// Unexpected peer-relay close marks normalized "amp-1" in the shared ledger.
	sess1.signalClosed()
	eventually(t, 2*time.Second, "shared tracker records degraded amp-1", func() bool {
		return strings.Join(tracker.Excluded("exit-sync.tunn"), ",") == "amp-1" && c.Status() == StatusIdle
	})

	// External clear (e.g. automigrate.OnFailed or dialer.ClearDegraded) is
	// immediately reflected on the next exit.Client dial.
	tracker.Clear()
	conn, err := c.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP after external tracker.Clear: %v", err)
	}
	_ = conn.Close()
	mu.Lock()
	gotAfterExtClear := append([]string(nil), lastExcludes...)
	mu.Unlock()
	if len(gotAfterExtClear) != 0 {
		t.Fatalf("ExcludePeerRelays after external tracker.Clear = %v, want empty", gotAfterExtClear)
	}

	// Client.ClearIfSelected(other) does not clear; ClearIfSelected(node) clears the shared tracker.
	tracker.Mark("Exit-Sync", "AMP-1")
	c.ClearIfSelected(ExitNode{Name: "other-node"})
	if got := tracker.Excluded("exit-sync"); strings.Join(got, ",") != "amp-1" {
		t.Fatalf("ClearIfSelected(other) cleared shared tracker: %v", got)
	}
	c.ClearIfSelected(node)
	if got := tracker.Excluded("exit-sync"); len(got) != 0 {
		t.Fatalf("ClearIfSelected(selected) did not clear shared tracker: %v", got)
	}

	// Client.Clear() clears the shared tracker.
	tracker.Mark("Exit-Sync", "AMP-2")
	c.Clear()
	if got := tracker.Excluded("exit-sync"); len(got) != 0 {
		t.Fatalf("Client.Clear() did not clear shared tracker: %v", got)
	}

	// Client.Reset() clears the shared tracker.
	tracker.Mark("Exit-Sync", "AMP-3")
	c.Reset()
	if got := tracker.Excluded("exit-sync"); len(got) != 0 {
		t.Fatalf("Client.Reset() did not clear shared tracker: %v", got)
	}
}

func TestClientStaleSessionTransparentRetryOnce(t *testing.T) {
	t.Parallel()

	t.Run("dial_tcp_and_eager_and_udp_recover_on_single_retry", func(t *testing.T) {
		t.Parallel()
		fatalErr := errors.New("quic connection died")

		for _, op := range []string{"DialTCP", "DialTCPEager", "OpenUDP"} {
			t.Run(op, func(t *testing.T) {
				t.Parallel()
				var dialCount atomic.Int32
				var firstSess *fakeStatsExitSession
				var failFirst atomic.Bool

				c := NewClient(ClientConfig{
					Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
						n := dialCount.Add(1)
						s := &fakeStatsExitSession{
							fakeExitSession: fakeExitSession{
								dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
									if n == 1 && failFirst.Load() {
										return nil, fatalErr
									}
									c1, c2 := net.Pipe()
									_ = c2.Close()
									return c1, nil
								},
								openUDPFn: func() (ExitUDPSession, error) {
									if n == 1 && failFirst.Load() {
										return nil, fatalErr
									}
									return newFakeExitUDPSession(1, nil), nil
								},
							},
						}
						if n == 1 {
							firstSess = s
						}
						return DialResult{Session: s, PathKind: "direct-wan"}, nil
					},
				})
				defer c.Close()

				if _, err := c.Select(context.Background(), ExitNode{Name: "tokyo"}); err != nil {
					t.Fatalf("Select: %v", err)
				}
				failFirst.Store(true)

				switch op {
				case "DialTCP":
					conn, err := c.DialTCP(context.Background(), "example.com", 443)
					if err != nil {
						t.Fatalf("DialTCP did not recover via transparent retry: %v", err)
					}
					_ = conn.Close()
				case "DialTCPEager":
					conn, err := c.DialTCPEager(context.Background(), "example.com", 443)
					if err != nil {
						t.Fatalf("DialTCPEager did not recover via transparent retry: %v", err)
					}
					_ = conn.Close()
				case "OpenUDP":
					u, err := c.OpenUDP(context.Background())
					if err != nil {
						t.Fatalf("OpenUDP did not recover via transparent retry: %v", err)
					}
					_ = u.Close()
				}

				if got := dialCount.Load(); got != 2 {
					t.Fatalf("dialCount = %d, want 2 (1 initial + 1 transparent retry)", got)
				}
				if firstSess.closed.Load() != 1 {
					t.Fatalf("stale session close count = %d, want 1", firstSess.closed.Load())
				}
				if c.Status() != StatusDirectWAN {
					t.Fatalf("status = %q, want direct-wan", c.Status())
				}
			})
		}
	})

	t.Run("fresh_session_failure_does_not_loop", func(t *testing.T) {
		t.Parallel()
		fatalErr := errors.New("still dead")
		var dialCount atomic.Int32

		c := NewClient(ClientConfig{
			Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				dialCount.Add(1)
				return DialResult{
					Session: &fakeExitSession{
						dialTCPFn: func(context.Context, string, uint16) (net.Conn, error) {
							return nil, fatalErr
						},
					},
					PathKind: "direct-wan",
				}, nil
			},
		})
		defer c.Close()

		if _, err := c.Select(context.Background(), ExitNode{Name: "tokyo"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		if _, err := c.DialTCP(context.Background(), "example.com", 443); !errors.Is(err, fatalErr) {
			t.Fatalf("DialTCP err = %v, want fatalErr", err)
		}
		// 1 initial Select dial + 1 retry dial = 2 total (no infinite loop).
		if got := dialCount.Load(); got != 2 {
			t.Fatalf("dialCount = %d, want 2", got)
		}
	})
}

func TestClientDeadlineExceededPacketsReceivedEviction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		rxDelta    uint64
		wantClosed int32
		wantStatus Status
	}{
		{"evicts_silently_dead_session_when_packets_received_frozen", 0, 1, StatusIdle},
		{"preserves_live_session_when_packets_received_advances", 3, 0, StatusDirectWAN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clk := newTestClock(time.Unix(1_700_000_000, 0))
			var rx atomic.Uint64
			rx.Store(10)
			var sess *fakeStatsExitSession
			c := NewClient(ClientConfig{
				Now: clk.Now,
				Dial: func(context.Context, ExitNode) (DialResult, error) {
					sess = &fakeStatsExitSession{
						fakeExitSession: fakeExitSession{
							dialTCPFn: func(context.Context, string, uint16) (net.Conn, error) {
								clk.Advance(500 * time.Millisecond)
								rx.Add(tc.rxDelta)
								return nil, context.DeadlineExceeded
							},
						},
						statsFn: func() (SessionStats, bool) {
							return SessionStats{SmoothedRTT: 50 * time.Millisecond, PacketsSent: 20, PacketsReceived: rx.Load()}, true
						},
					}
					return DialResult{Session: sess, PathKind: "direct-wan"}, nil
				},
			})
			defer c.Close()

			if _, err := c.Select(context.Background(), ExitNode{Name: "tokyo"}); err != nil {
				t.Fatalf("Select: %v", err)
			}
			dctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := c.DialTCP(dctx, "example.com", 443); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("DialTCP err = %v, want DeadlineExceeded", err)
			}
			if got := sess.closed.Load(); got != tc.wantClosed {
				t.Fatalf("sess.closed = %d, want %d", got, tc.wantClosed)
			}
			if got := c.Status(); got != tc.wantStatus {
				t.Fatalf("status = %q, want %q", got, tc.wantStatus)
			}
		})
	}
}

func TestClientSelectOrClear(t *testing.T) {
	t.Parallel()

	t.Run("failed_dial_clears_selection", func(t *testing.T) {
		c := NewClient(ClientConfig{
			Dial: func(context.Context, ExitNode) (DialResult, error) {
				return DialResult{}, ErrUDPBlocked
			},
		})
		defer c.Close()

		if _, err := c.SelectOrClear(context.Background(), ExitNode{Name: "broken"}); !errors.Is(err, ErrUDPBlocked) {
			t.Fatalf("SelectOrClear err = %v, want ErrUDPBlocked", err)
		}
		if got := c.SelectedNode(); got.Name != "" {
			t.Fatalf("SelectedNode() after failed SelectOrClear = %+v, want empty", got)
		}
	})

	t.Run("stale_same_node_failure_preserves_newer_healthy_session", func(t *testing.T) {
		call1Started := make(chan struct{})
		releaseCall1 := make(chan struct{})
		var dialNum atomic.Int32
		var healthySess *fakeExitSession

		c := NewClient(ClientConfig{
			Dial: func(context.Context, ExitNode) (DialResult, error) {
				if dialNum.Add(1) == 1 {
					close(call1Started)
					<-releaseCall1
					return DialResult{}, ErrUDPBlocked
				}
				healthySess = &fakeExitSession{node: "tokyo-vps"}
				return DialResult{Session: healthySess, PathKind: "direct-wan"}, nil
			},
		})
		defer c.Close()

		node := ExitNode{Name: "tokyo-vps"}
		call1Done := make(chan error, 1)
		go func() {
			_, err := c.SelectOrClear(context.Background(), node)
			call1Done <- err
		}()
		<-call1Started

		c.Clear()
		st, err := c.SelectOrClear(context.Background(), node)
		if err != nil || st != StatusDirectWAN {
			t.Fatalf("retry SelectOrClear = (%q, %v), want (direct-wan, nil)", st, err)
		}

		close(releaseCall1)
		if err := <-call1Done; !errors.Is(err, ErrUDPBlocked) {
			t.Fatalf("stale call 1 err = %v, want ErrUDPBlocked", err)
		}
		if c.SelectedNode().Name != "tokyo-vps" || c.Status() != StatusDirectWAN {
			t.Fatalf("after stale failure: node=%q status=%q, want tokyo-vps/direct-wan", c.SelectedNode().Name, c.Status())
		}
		if healthySess.closed.Load() != 0 {
			t.Fatal("stale failed SelectOrClear closed the newer healthy session")
		}
	})
}

func TestClientDirectWANEmergencyProbeOnDegradedTriggerBypassesBackoff(t *testing.T) {
	t.Parallel()

	var (
		statsMu sync.Mutex
		curStat = SessionStats{
			SmoothedRTT:     220 * time.Millisecond,
			LatestRTT:       220 * time.Millisecond,
			MinRTT:          200 * time.Millisecond,
			PacketsSent:     20,
			PacketsReceived: 20,
		}
	)
	directSess := &fakeStatsExitSession{
		fakeExitSession: fakeExitSession{node: "direct-wan"},
		statsFn: func() (SessionStats, bool) {
			statsMu.Lock()
			defer statsMu.Unlock()
			return curStat, true
		},
	}
	ampSess := &fakeExitSession{node: "amp-emergency"}

	var (
		probeCalls atomic.Int32
		firstDone  = make(chan struct{})
		firstOnce  sync.Once
		secondDone = make(chan struct{})
		secondOnce sync.Once
	)

	c := NewClient(ClientConfig{
		PeerRelayRTTThreshold: 150 * time.Millisecond,
		HealthCheckInterval:   15 * time.Millisecond,
		ProbeDelay:            10 * time.Millisecond,
		ProbeBackoff:          []time.Duration{2 * time.Minute}, // huge normal backoff!
		MinDwell:              time.Minute,
		Dial: staticDial(DialResult{
			Session:  directSess,
			PathKind: "direct-wan",
			RTT:      220 * time.Millisecond,
		}),
		PeerRelayDial: func(context.Context, ExitNode) (DialResult, error) {
			n := probeCalls.Add(1)
			if n == 1 {
				// First normal probe fails -> arms 2m ProbeBackoff.
				firstOnce.Do(func() { close(firstDone) })
				return DialResult{}, context.DeadlineExceeded
			}
			// Emergency probe succeeds with low-RTT AMP relay.
			secondOnce.Do(func() { close(secondDone) })
			return DialResult{
				Session:   ampSess,
				PathKind:  "peer-relay",
				RelayName: "amp-1",
				RTT:       30 * time.Millisecond,
			}, nil
		},
	})
	defer c.Close()

	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-dw"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	// Wait for the initial normal probe to fail and arm the 2m backoff.
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial normal probe")
	}

	// Now inject sustained severe loss (50% loss across consecutive windows) so
	// degradedTrigger fires on StatusDirectWAN. Emergency probe MUST bypass the
	// 2m backoff and MinDwell immediately!
	stopFeed := make(chan struct{})
	defer close(stopFeed)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for i := uint64(1); ; i++ {
			statsMu.Lock()
			curStat = SessionStats{
				SmoothedRTT:     350 * time.Millisecond,
				LatestRTT:       350 * time.Millisecond,
				MinRTT:          200 * time.Millisecond,
				PacketsSent:     20 + i*20,
				PacketsLost:     i * 10, // 50% severe loss
				PacketsReceived: 20 + i*10,
			}
			statsMu.Unlock()
			select {
			case <-stopFeed:
				return
			case <-ticker.C:
			}
		}
	}()

	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("StatusDirectWAN degradedTrigger did not launch emergency AMP probe bypassing 2m backoff")
	}

	eventually(t, 2*time.Second, "switched to peer-relay on emergency probe", func() bool {
		return c.Status() == StatusPeerRelay
	})
}

func TestClientPeerRelayRoamCloseDoesNotPoisonDegradedRelayTracker(t *testing.T) {
	t.Parallel()

	tracker := NewDegradedRelayTracker(time.Minute)
	sess := &fakeStatsExitSession{
		closeSignalsCh:  true,
		fakeExitSession: fakeExitSession{node: "amp-roam"},
		closedCh:        make(chan struct{}),
	}

	c := NewClient(ClientConfig{
		DegradedRelays: tracker,
		Dial: staticDial(DialResult{
			Session:   sess,
			PathKind:  "peer-relay",
			RelayName: "amp-healthy-1",
			RTT:       25 * time.Millisecond,
		}),
	})
	defer c.Close()

	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-node"}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	if c.Status() != StatusPeerRelay {
		t.Fatalf("Status = %q, want peer-relay", c.Status())
	}

	// Simulate roam-triggered proactive close: ClosedByRoam() == true before closedCh closes.
	sess.roamClosed.Store(true)
	_ = sess.Close()

	eventually(t, 2*time.Second, "session evicted after roam close", func() bool {
		return c.Status() == StatusIdle
	})
	if excl := tracker.Excluded("exit-node"); len(excl) != 0 {
		t.Fatalf("DegradedRelayTracker falsely poisoned on roam close: excluded=%v, want empty", excl)
	}
}

func TestClientSilentBlackholeRecoveryBeforeProbeSwap(t *testing.T) {
	t.Parallel()

	runCase := func(
		t *testing.T,
		recoveryStats *SessionStats,
		wantStatus Status,
		wantClosedBeforeRelease int32,
		wantClosedAfterRelease int32,
		wantAmpClosed int32,
	) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			directSess := newFakeStatsExitSession("direct-wan", SessionStats{
				SmoothedRTT:     30 * time.Millisecond,
				PacketsSent:     20,
				PacketsReceived: 20,
			})
			ampSess := &fakeExitSession{node: "amp-1"}

			var probeCount atomic.Int32
			c := NewClient(ClientConfig{
				ProbeDelay:          5 * time.Second,
				HealthCheckInterval: 10 * time.Millisecond,
				ProbeBackoff:        []time.Duration{5 * time.Second},
				Dial: staticDial(DialResult{
					Session:  directSess,
					PathKind: "direct-wan",
					RTT:      30 * time.Millisecond,
				}),
				PeerRelayDial: func(context.Context, ExitNode) (DialResult, error) {
					probeCount.Add(1)
					if recoveryStats != nil {
						directSess.setStats(*recoveryStats)
					}
					return DialResult{
						Session:   ampSess,
						PathKind:  "peer-relay",
						RelayName: "amp-1",
						RTT:       75 * time.Millisecond,
					}, nil
				},
			})
			defer c.Close()

			if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
				t.Fatalf("Select: %v", err)
			}
			inFlight, err := c.DialTCP(context.Background(), "example.com", 443)
			if err != nil {
				t.Fatalf("DialTCP in-flight: %v", err)
			}

			// Anchor initial stats on first health tick.
			time.Sleep(10 * time.Millisecond)
			synctest.Wait()

			// Feed 2 consecutive silent windows (PacketsSent advances, PacketsReceived frozen).
			for _, sent := range []uint64{30, 40} {
				directSess.setStats(SessionStats{
					SmoothedRTT:     30 * time.Millisecond,
					PacketsSent:     sent,
					PacketsReceived: 20,
				})
				time.Sleep(10 * time.Millisecond)
				synctest.Wait()
			}

			if got := probeCount.Load(); got != 1 {
				t.Fatalf("probeCount = %d, want 1", got)
			}
			if got := c.Status(); got != wantStatus {
				t.Fatalf("Status = %q, want %q", got, wantStatus)
			}
			if got := directSess.closed.Load(); got != wantClosedBeforeRelease {
				t.Fatalf("directSess.closed before in-flight release = %d, want %d", got, wantClosedBeforeRelease)
			}
			if got := ampSess.closed.Load(); got != wantAmpClosed {
				t.Fatalf("ampSess.closed = %d, want %d", got, wantAmpClosed)
			}

			_ = inFlight.Close()
			if got := directSess.closed.Load(); got != wantClosedAfterRelease {
				t.Fatalf("directSess.closed after in-flight release = %d, want %d", got, wantClosedAfterRelease)
			}
		})
	}

	t.Run("recovered_degraded_path_gracefully_drains_inflight_stream", func(t *testing.T) {
		t.Parallel()
		runCase(t, &SessionStats{
			SmoothedRTT:     262 * time.Millisecond,
			PacketsSent:     40,
			PacketsReceived: 35,
		}, StatusPeerRelay, 0, 1, 0)
	})

	t.Run("recovered_fast_path_cancels_spurious_downgrade", func(t *testing.T) {
		t.Parallel()
		runCase(t, &SessionStats{
			SmoothedRTT:     25 * time.Millisecond,
			PacketsSent:     40,
			PacketsReceived: 35,
		}, StatusDirectWAN, 0, 0, 1)
	})

	t.Run("still_blackholed_path_force_closes_old_session", func(t *testing.T) {
		t.Parallel()
		runCase(t, nil, StatusPeerRelay, 1, 1, 0)
	})
}

func setStatusForTest(c *Client, st Status) {
	c.mu.Lock()
	if !c.closed {
		c.status = st
	}
	c.mu.Unlock()
	c.drainNotify()
}

func TestClientStatusDirectSilentBlackholeEvictsWithoutPeerRelayProbe(t *testing.T) {
	t.Parallel()

	t.Run("confirmed_silent_blackhole_evicts_and_never_probes_peer_relay", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			sess := newFakeStatsExitSession("lan-direct", SessionStats{
				SmoothedRTT:     2 * time.Millisecond,
				PacketsSent:     20,
				PacketsReceived: 20,
			})
			var peerRelayCalls atomic.Int32
			c := NewClient(ClientConfig{
				ProbeDelay:          50 * time.Millisecond,
				HealthCheckInterval: 20 * time.Millisecond,
				Dial: staticDial(DialResult{
					Session:  sess,
					PathKind: "direct",
					RTT:      2 * time.Millisecond,
				}),
				PeerRelayDial: func(context.Context, ExitNode) (DialResult, error) {
					peerRelayCalls.Add(1)
					return DialResult{}, errors.New("unexpected peer-relay probe on LAN direct")
				},
			})
			defer c.Close()

			st, err := c.Select(context.Background(), ExitNode{Name: "lan-box"})
			if err != nil {
				t.Fatalf("Select: %v", err)
			}
			if st != StatusDirect {
				t.Fatalf("Select status = %q, want %q", st, StatusDirect)
			}

			// Initial anchor window.
			time.Sleep(25 * time.Millisecond)
			synctest.Wait()

			// Two consecutive silent-blackhole windows: PacketsSent advances,
			// PacketsReceived stays frozen.
			for _, sent := range []uint64{30, 40} {
				sess.setStats(SessionStats{
					SmoothedRTT:     2 * time.Millisecond,
					PacketsSent:     sent,
					PacketsReceived: 20,
				})
				time.Sleep(25 * time.Millisecond)
				synctest.Wait()
			}

			if got := c.Status(); got != StatusIdle {
				t.Fatalf("Status after confirmed LAN silent blackhole = %q, want %q", got, StatusIdle)
			}
			if got := sess.closed.Load(); got != 1 {
				t.Fatalf("sess.closed = %d, want 1", got)
			}
			if got := peerRelayCalls.Load(); got != 0 {
				t.Fatalf("PeerRelayDial calls = %d, want 0", got)
			}
		})
	})

	t.Run("transient_blip_does_not_evict_status_direct", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			sess := newFakeStatsExitSession("lan-direct", SessionStats{
				SmoothedRTT:     2 * time.Millisecond,
				PacketsSent:     20,
				PacketsReceived: 20,
			})
			c := NewClient(ClientConfig{
				ProbeDelay:          50 * time.Millisecond,
				HealthCheckInterval: 20 * time.Millisecond,
				Dial: staticDial(DialResult{
					Session:  sess,
					PathKind: "direct",
					RTT:      2 * time.Millisecond,
				}),
			})
			defer c.Close()

			if _, err := c.Select(context.Background(), ExitNode{Name: "lan-box"}); err != nil {
				t.Fatalf("Select: %v", err)
			}

			// Anchor window.
			time.Sleep(25 * time.Millisecond)
			synctest.Wait()

			// Single silent window (transient blip), then inbound packet arrives.
			sess.setStats(SessionStats{
				SmoothedRTT:     2 * time.Millisecond,
				PacketsSent:     30,
				PacketsReceived: 20,
			})
			time.Sleep(25 * time.Millisecond)
			synctest.Wait()

			if got := c.Status(); got != StatusDirect {
				t.Fatalf("Status evicted on single transient silent window: %q", got)
			}

			sess.setStats(SessionStats{
				SmoothedRTT:     2 * time.Millisecond,
				PacketsSent:     40,
				PacketsReceived: 25,
			})
			time.Sleep(25 * time.Millisecond)
			synctest.Wait()

			if got := c.Status(); got != StatusDirect {
				t.Fatalf("Status = %q after recovery from blip, want %q", got, StatusDirect)
			}
			if got := sess.closed.Load(); got != 0 {
				t.Fatalf("sess.closed = %d, want 0", got)
			}
		})
	})
}

func TestClientPeerRelayLateralSwitchToleratesSingleHandshakeLoss(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		relay1 := newFakeStatsExitSession("amp-1", SessionStats{
			SmoothedRTT: 70 * time.Millisecond,
			PacketsSent: 100,
			PacketsLost: 0,
		})
		relay2Lossy := newFakeStatsExitSession("amp-2-lossy", SessionStats{
			SmoothedRTT: 70 * time.Millisecond,
			PacketsSent: 10,
			PacketsLost: 0,
		})
		relay2SingleLoss := newFakeStatsExitSession("amp-2-single", SessionStats{
			SmoothedRTT: 70 * time.Millisecond,
			PacketsSent: 10,
			PacketsLost: 0,
		})

		var probeCount atomic.Int32
		c := NewClient(ClientConfig{
			ProbeDelay:          500 * time.Millisecond,
			HealthCheckInterval: 10 * time.Millisecond,
			ProbeBackoff:        []time.Duration{20 * time.Millisecond},
			Dial: staticDial(DialResult{
				Session:   relay1,
				PathKind:  "peer-relay",
				RelayName: "amp-1",
				RemoteIP:  netip.MustParseAddr("198.51.100.2"),
				RTT:       70 * time.Millisecond,
			}),
			PeerRelayDial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				if probeCount.Add(1) == 1 {
					// Multi-packet handshake loss (>= 2) must still be rejected.
					return DialResult{
						Session:       relay2Lossy,
						PathKind:      "peer-relay",
						RelayName:     "amp-2",
						RemoteIP:      netip.MustParseAddr("198.51.100.3"),
						RTT:           70 * time.Millisecond,
						HandshakeLost: 2,
					}, nil
				}
				// Single transient/pre-pairing Initial loss (== 1) must be accepted.
				return DialResult{
					Session:       relay2SingleLoss,
					PathKind:      "peer-relay",
					RelayName:     "amp-2",
					RemoteIP:      netip.MustParseAddr("198.51.100.3"),
					RTT:           70 * time.Millisecond,
					HandshakeLost: 1,
				}, nil
			},
		})
		defer c.Close()

		if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
			t.Fatalf("Select: %v", err)
		}

		// Anchor window, then trigger 2 degraded RTT windows on amp-1.
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		relay1.setStats(SessionStats{
			SmoothedRTT: 320 * time.Millisecond,
			PacketsSent: 120,
			PacketsLost: 3,
		})
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		relay1.setStats(SessionStats{
			SmoothedRTT: 320 * time.Millisecond,
			PacketsSent: 140,
			PacketsLost: 6,
		})
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()

		// Probe 1 (HandshakeLost == 2) must be rejected and closed.
		if relay2Lossy.closed.Load() != 1 {
			t.Fatalf("relay2Lossy.closed = %d, want 1", relay2Lossy.closed.Load())
		}
		if relay1.closed.Load() != 0 {
			t.Fatalf("relay1 unexpectedly closed after HandshakeLost==2 probe")
		}

		// Advance past backoff (20ms) for probe 2 (HandshakeLost == 1), which must succeed.
		time.Sleep(25 * time.Millisecond)
		synctest.Wait()

		if relay1.closed.Load() != 1 {
			t.Fatalf("expected lateral switch on HandshakeLost==1 probe; relay1.closed=%d probes=%d", relay1.closed.Load(), probeCount.Load())
		}
		if got := c.RemoteIP(); got != netip.MustParseAddr("198.51.100.3") {
			t.Fatalf("RemoteIP = %v, want 198.51.100.3", got)
		}
		if relay2SingleLoss.closed.Load() != 0 {
			t.Fatalf("relay2SingleLoss unexpectedly closed: %d", relay2SingleLoss.closed.Load())
		}
	})
}
