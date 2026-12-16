package exit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeExitSession struct {
	node      string
	dialCalls atomic.Int32
	closed    atomic.Int32
	dialTCPFn func(ctx context.Context, host string, port uint16) (net.Conn, error)
}

func (f *fakeExitSession) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	f.dialCalls.Add(1)
	if f.dialTCPFn != nil {
		return f.dialTCPFn(ctx, host, port)
	}
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		_, _ = fmt.Fprintf(c2, "%s:%s:%d", f.node, host, port)
	}()
	return c1, nil
}

func (f *fakeExitSession) Close() error {
	f.closed.Add(1)
	return nil
}

func TestClientLifecycleConnectReapAndLazyRedial(t *testing.T) {
	var (
		mu       sync.Mutex
		now      = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		sessions []*fakeExitSession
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
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if firstSess.closed.Load() > 0 && c.Status() == StatusIdle {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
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
			if node.Name == "relay-node" {
				kind = "peer-relay"
			}
			return DialResult{Session: s, PathKind: kind}, nil
		},
	})
	defer c.Close()

	st, err := c.Select(context.Background(), ExitNode{Name: "alpha"})
	if err != nil || st != StatusDirect {
		t.Fatalf("Select(alpha) = (%q, %v), want (direct, nil)", st, err)
	}

	// Swap to relay-node: alpha's session must be closed, status becomes peer-relay.
	st, err = c.Select(context.Background(), ExitNode{Name: "relay-node"})
	if err != nil || st != StatusPeerRelay {
		t.Fatalf("Select(relay-node) = (%q, %v), want (peer-relay, nil)", st, err)
	}
	mu.Lock()
	alphaSess := sessions["alpha"]
	relaySess := sessions["relay-node"]
	mu.Unlock()
	if alphaSess.closed.Load() != 1 {
		t.Fatalf("old session alpha closed = %d, want 1", alphaSess.closed.Load())
	}
	if relaySess.closed.Load() != 0 {
		t.Fatalf("new session relay-node closed = %d, want 0", relaySess.closed.Load())
	}

	// UDP blocked error sets status to StatusUDPBlocked.
	st, err = c.Select(context.Background(), ExitNode{Name: "blocked"})
	if !errors.Is(err, ErrUDPBlocked) || st != StatusUDPBlocked || c.Status() != StatusUDPBlocked {
		t.Fatalf("Select(blocked) = (%q, %v) status=%q, want UDP blocked", st, err, c.Status())
	}
	if relaySess.closed.Load() != 1 {
		t.Fatalf("relay-node session not closed after swap: %d", relaySess.closed.Load())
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
}
