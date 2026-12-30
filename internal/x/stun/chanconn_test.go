package stun

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// testAddr is a minimal net.Addr for the ChanConn tests.
type testAddr string

func (a testAddr) Network() string { return "udp" }
func (a testAddr) String() string  { return string(a) }

// newTestChanConn wires a ChanConn whose writes and local address are recorded
// in the returned pointers, so a test can assert delegation.
func newTestChanConn(ch <-chan Datagram, closed <-chan struct{}) (*ChanConn, *net.Addr, *[]byte) {
	var wrote net.Addr
	var payload []byte
	c := NewChanConn(
		func(p []byte, addr net.Addr) (int, error) {
			wrote, payload = addr, append([]byte(nil), p...)
			return len(p), nil
		},
		func() net.Addr { return testAddr("127.0.0.1:4567") },
		ch, closed,
	)
	return c, &wrote, &payload
}

// A queued datagram is delivered with its source address, and a datagram
// longer than the read buffer is truncated (a datagram socket's behaviour).
func TestChanConnReadFromDelivery(t *testing.T) {
	t.Parallel()
	ch := make(chan Datagram, 2)
	from := testAddr("203.0.113.7:1234")
	ch <- Datagram{Data: []byte("hello"), Addr: from}
	c, _, _ := newTestChanConn(ch, make(chan struct{}))

	buf := make([]byte, 16)
	n, addr, err := c.ReadFrom(buf)
	if err != nil || n != 5 || string(buf[:n]) != "hello" {
		t.Fatalf("ReadFrom = %d, %v, %v; want 5, %v, nil", n, addr, err, from)
	}
	if addr != from {
		t.Fatalf("ReadFrom addr = %v, want %v", addr, from)
	}

	ch <- Datagram{Data: []byte("truncated-payload"), Addr: from}
	if n, _, err := c.ReadFrom(make([]byte, 4)); err != nil || n != 4 {
		t.Fatalf("truncating ReadFrom = %d, %v; want 4, nil", n, err)
	}
}

// A past read deadline makes ReadFrom return os.ErrDeadlineExceeded rather than
// block for a datagram that never arrives.
func TestChanConnReadDeadline(t *testing.T) {
	t.Parallel()
	c, _, _ := newTestChanConn(make(chan Datagram), make(chan struct{}))
	if err := c.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	start := time.Now()
	_, _, err := c.ReadFrom(make([]byte, 8))
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("ReadFrom err = %v, want os.ErrDeadlineExceeded", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("ReadFrom did not honour the read deadline")
	}
	// A follow-up read with a datagram queued still succeeds: the expired
	// deadline does not wedge the conn.
	ch := make(chan Datagram, 1)
	from := testAddr("203.0.113.9:99")
	ch <- Datagram{Data: []byte("late"), Addr: from}
	c2, _, _ := newTestChanConn(ch, make(chan struct{}))
	if err := c2.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, _, err := c2.ReadFrom(make([]byte, 8)); err != nil || n != 4 {
		t.Fatalf("ReadFrom after deadline = %d, %v; want 4, nil", n, err)
	}
}

// Closing the closed channel makes a parked ReadFrom return net.ErrClosed.
func TestChanConnClosed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		closed := make(chan struct{})
		c, _, _ := newTestChanConn(make(chan Datagram), closed)

		done := make(chan error, 1)
		go func() {
			_, _, err := c.ReadFrom(make([]byte, 8))
			done <- err
		}()
		// Wait for the reader goroutine to park in ReadFrom, then close the shared socket.
		synctest.Wait()
		close(closed)
		select {
		case err := <-done:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("ReadFrom err = %v, want net.ErrClosed", err)
			}
		case <-time.After(time.Second):
			t.Fatal("ReadFrom did not unblock on close")
		}
	})
}

// WriteTo delegates to the transport's write function and LocalAddr to the
// shared socket; Close is a no-op (the socket belongs to the caller).
func TestChanConnWriteToAndLocalAddr(t *testing.T) {
	t.Parallel()
	c, wrote, payload := newTestChanConn(make(chan Datagram), make(chan struct{}))
	to := testAddr("198.51.100.4:3478")
	n, err := c.WriteTo([]byte("ping"), to)
	if err != nil || n != 4 {
		t.Fatalf("WriteTo = %d, %v; want 4, nil", n, err)
	}
	if *wrote != to || string(*payload) != "ping" {
		t.Fatalf("WriteTo delegated %v %q, want %v %q", *wrote, *payload, to, "ping")
	}
	if got := c.LocalAddr(); got != testAddr("127.0.0.1:4567") {
		t.Fatalf("LocalAddr = %v, want 127.0.0.1:4567", got)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
}

// Calling SetReadDeadline(time.Now()) from another goroutine must immediately
// wake a parked ReadFrom (<20ms) instead of waiting out the original deadline.
func TestChanConnSetReadDeadlineWakesParkedRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, _, _ := newTestChanConn(make(chan Datagram), make(chan struct{}))
		if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			_, _, err := c.ReadFrom(make([]byte, 8))
			done <- err
		}()

		// Wait deterministically until ReadFrom is parked on the 5s timer.
		synctest.Wait()
		start := time.Now()
		if err := c.SetReadDeadline(time.Now()); err != nil {
			t.Fatalf("SetReadDeadline(now): %v", err)
		}
		select {
		case err := <-done:
			elapsed := time.Since(start)
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("ReadFrom err = %v, want os.ErrDeadlineExceeded", err)
			}
			if elapsed > 20*time.Millisecond {
				t.Fatalf("ReadFrom took %v to wake after SetReadDeadline(now), want <20ms", elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("ReadFrom did not wake on SetReadDeadline(now)")
		}
	})
}

// bindRTT on a ChanConn must unblock immediately (<20ms) when its context is
// canceled, proving context.AfterFunc -> SetReadDeadline(time.Now()) wakes
// ChanConn.ReadFrom without wedging for defaultBindTimeout (500ms).
func TestChanConnBindRTTCancelWakesImmediately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, _, _ := newTestChanConn(make(chan Datagram), make(chan struct{}))
		ctx, cancel := context.WithCancel(context.Background())

		errCh := make(chan error, 1)
		go func() {
			cl := client{timeout: 5 * time.Second, retries: 3}
			_, _, err := cl.bindRTT(ctx, c, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 3478})
			errCh <- err
		}()

		synctest.Wait()
		start := time.Now()
		cancel()
		select {
		case err := <-errCh:
			elapsed := time.Since(start)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("bindRTT err = %v, want context.Canceled", err)
			}
			if elapsed > 20*time.Millisecond {
				t.Fatalf("bindRTT took %v to abort on ctx cancel, want <20ms", elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("bindRTT did not unblock on ctx cancel")
		}
	})
}

// Closing the datagram channel ch (even when closed == nil) must make ReadFrom
// return net.ErrClosed rather than (0, nil, nil) forever, stopping any active
// read timer and preventing caller loops such as Serve from spinning.
func TestChanConnClosedDataChannel(t *testing.T) {
	t.Parallel()

	t.Run("pre_closed", func(t *testing.T) {
		t.Parallel()
		ch := make(chan Datagram, 1)
		from := testAddr("203.0.113.10:3478")
		ch <- Datagram{Data: []byte("last"), Addr: from}
		close(ch)
		c, _, _ := newTestChanConn(ch, nil)

		// Buffered datagram is still delivered before EOF.
		buf := make([]byte, 8)
		n, addr, err := c.ReadFrom(buf)
		if err != nil || n != 4 || addr != from || string(buf[:n]) != "last" {
			t.Fatalf("buffered ReadFrom = %d, %v, %v, %q; want 4, %v, nil, %q", n, addr, err, buf[:n], from, "last")
		}

		// Subsequent reads on the drained closed channel return net.ErrClosed.
		for i := 0; i < 2; i++ {
			if i == 1 {
				if err := c.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatalf("SetReadDeadline: %v", err)
				}
			}
			n, addr, err = c.ReadFrom(buf)
			if !errors.Is(err, net.ErrClosed) || n != 0 || addr != nil {
				t.Fatalf("iter %d ReadFrom on closed ch = %d, %v, %v; want 0, nil, net.ErrClosed", i, n, addr, err)
			}
		}
	})

	t.Run("parked_without_deadline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ch := make(chan Datagram)
			c, _, _ := newTestChanConn(ch, nil)

			type readRes struct {
				n    int
				addr net.Addr
				err  error
			}
			done := make(chan readRes, 1)
			go func() {
				n, addr, err := c.ReadFrom(make([]byte, 8))
				done <- readRes{n, addr, err}
			}()

			synctest.Wait()
			close(ch)
			select {
			case res := <-done:
				if !errors.Is(res.err, net.ErrClosed) || res.n != 0 || res.addr != nil {
					t.Fatalf("ReadFrom = %d, %v, %v; want 0, nil, net.ErrClosed", res.n, res.addr, res.err)
				}
			case <-time.After(time.Second):
				t.Fatal("ReadFrom did not unblock on close(ch)")
			}
		})
	})

	t.Run("parked_with_deadline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ch := make(chan Datagram)
			c, _, _ := newTestChanConn(ch, nil)
			if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatalf("SetReadDeadline: %v", err)
			}

			type readRes struct {
				n    int
				addr net.Addr
				err  error
			}
			done := make(chan readRes, 1)
			go func() {
				n, addr, err := c.ReadFrom(make([]byte, 8))
				done <- readRes{n, addr, err}
			}()

			synctest.Wait()
			start := time.Now()
			close(ch)
			select {
			case res := <-done:
				if !errors.Is(res.err, net.ErrClosed) || res.n != 0 || res.addr != nil {
					t.Fatalf("ReadFrom = %d, %v, %v; want 0, nil, net.ErrClosed", res.n, res.addr, res.err)
				}
				if elapsed := time.Since(start); elapsed > 20*time.Millisecond {
					t.Fatalf("ReadFrom took %v to wake on close(ch), want <20ms", elapsed)
				}
			case <-time.After(time.Second):
				t.Fatal("ReadFrom did not unblock on close(ch) with active deadline")
			}
		})
	})

	t.Run("serve_exits_without_spin", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ch := make(chan Datagram)
			c, _, _ := newTestChanConn(ch, nil)

			errCh := make(chan error, 1)
			go func() {
				errCh <- Serve(context.Background(), c)
			}()

			synctest.Wait()
			close(ch)
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("Serve err = %v, want nil on closed ch", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Serve did not exit on closed ch")
			}
		})
	})
}
