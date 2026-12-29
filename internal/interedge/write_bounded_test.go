package interedge

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"
)

// stallAfterNConn forwards the first allowBytes written to Conn, then blocks
// subsequent Write calls until release is closed.
type stallAfterNConn struct {
	net.Conn
	mu         sync.Mutex
	allowBytes int
	written    int
	release    chan struct{}
	stalled    chan struct{}
	stallOnce  sync.Once
}

func (c *stallAfterNConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	if c.written >= c.allowBytes {
		c.mu.Unlock()
		c.stallOnce.Do(func() { close(c.stalled) })
		<-c.release
		return 0, io.ErrClosedPipe
	}
	rem := c.allowBytes - c.written
	if len(b) <= rem {
		c.written += len(b)
		c.mu.Unlock()
		return c.Conn.Write(b)
	}
	head := b[:rem]
	c.written += rem
	c.mu.Unlock()
	if _, err := c.Conn.Write(head); err != nil {
		return 0, err
	}
	c.stallOnce.Do(func() { close(c.stalled) })
	<-c.release
	return rem, io.ErrClosedPipe
}

// TestOpenAndWriteBounded_Yamux192 verifies OpenAndWriteBounded enforces both
// ctx cancellation/deadline and stream deadline even when hashicorp/yamux#192
// stalls Session.OpenStream or Stream.Write inside waitForSendErr (which
// ignores SetWriteDeadline while sendWindow > 0 and waits for
// ConnectionWriteTimeout = 10s).
func TestOpenAndWriteBounded_Yamux192(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		allowBytes int // 0 stalls OpenStream SYN; 12 allows SYN header then stalls WriteOpen
		useCtx     bool
	}{
		{name: "stalled_open_ctx_deadline", allowBytes: 0, useCtx: true},
		{name: "stalled_open_stream_deadline", allowBytes: 0, useCtx: false},
		{name: "stalled_write_ctx_deadline", allowBytes: 12, useCtx: true},
		{name: "stalled_write_stream_deadline", allowBytes: 12, useCtx: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c1, c2 := net.Pipe()
			release := make(chan struct{})
			var relOnce sync.Once
			unblock := func() { relOnce.Do(func() { close(release) }) }

			stalled := &stallAfterNConn{
				Conn:       c1,
				allowBytes: tc.allowBytes,
				release:    release,
				stalled:    make(chan struct{}),
			}
			cfg := yamuxcfg.Config()
			cfg.EnableKeepAlive = false
			cliSess, err := yamux.Client(stalled, cfg)
			if err != nil {
				t.Fatalf("yamux.Client: %v", err)
			}
			srvSess, err := yamux.Server(c2, cfg)
			if err != nil {
				t.Fatalf("yamux.Server: %v", err)
			}
			// Drain server side AcceptStream so the first 12-byte SYN frame
			// completes cleanly in the allowBytes=12 cases.
			go func() {
				for {
					st, err := srvSess.AcceptStream()
					if err != nil {
						return
					}
					_ = st.Close()
				}
			}()
			defer func() {
				unblock()
				_ = srvSess.Close()
				_ = cliSess.Close()
			}()

			ctx := context.Background()
			var cancel context.CancelFunc
			streamDeadline := time.Now().Add(5 * time.Second)
			if tc.useCtx {
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			} else {
				streamDeadline = time.Now().Add(100 * time.Millisecond)
			}

			start := time.Now()
			st, err := OpenAndWriteBounded(ctx, cliSess, streamDeadline, func(st *yamux.Stream) error {
				return WriteOpen(st, Open{Room: "r1", Target: "k1", Kind: "ssh", Caller: "c1"})
			})
			elapsed := time.Since(start)
			if st != nil {
				_ = st.Close()
				t.Fatalf("expected nil stream on stalled transport")
			}
			if tc.useCtx {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err = %v, want context.DeadlineExceeded", err)
				}
			} else {
				if !errors.Is(err, yamux.ErrTimeout) {
					t.Fatalf("err = %v, want yamux.ErrTimeout", err)
				}
			}
			if elapsed > 2*time.Second {
				t.Fatalf("OpenAndWriteBounded took %v, expected ~100ms (must not wait 10s ConnectionWriteTimeout)", elapsed)
			}
		})
	}

	t.Run("expired_deadline_fast_fail", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		cfg := yamuxcfg.Config()
		cfg.EnableKeepAlive = false
		cliSess, err := yamux.Client(c1, cfg)
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		srvSess, err := yamux.Server(c2, cfg)
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		defer srvSess.Close()
		defer cliSess.Close()

		st, err := OpenAndWriteBounded(context.Background(), cliSess, time.Now().Add(-time.Second), func(st *yamux.Stream) error {
			return WriteOpen(st, Open{Room: "r1", Target: "k1", Kind: "ssh", Caller: "c1"})
		})
		if st != nil || !errors.Is(err, yamux.ErrTimeout) {
			t.Fatalf("expired deadline: st=%v err=%v, want nil, yamux.ErrTimeout", st, err)
		}
	})
}
