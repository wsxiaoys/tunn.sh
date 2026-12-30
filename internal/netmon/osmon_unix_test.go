//go:build linux || darwin

package netmon

import (
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func makeTestPipe(t *testing.T) (r, w int) {
	t.Helper()
	var p [2]int
	if err := unix.Pipe(p[:]); err != nil {
		t.Fatalf("unix.Pipe: %v", err)
	}
	unix.CloseOnExec(p[0])
	unix.CloseOnExec(p[1])
	if err := unix.SetNonblock(p[0], true); err != nil {
		_ = unix.Close(p[0])
		_ = unix.Close(p[1])
		t.Fatalf("unix.SetNonblock(r): %v", err)
	}
	if err := unix.SetNonblock(p[1], true); err != nil {
		_ = unix.Close(p[0])
		_ = unix.Close(p[1])
		t.Fatalf("unix.SetNonblock(w): %v", err)
	}
	return p[0], p[1]
}

func waitEventsClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected Events() channel to be closed, received event instead")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Events() channel to close")
	}
}

func TestUnixOSMonitorClosesEventsOnClose(t *testing.T) {
	t.Parallel()

	dataR, dataW := makeTestPipe(t)
	defer func() { _ = unix.Close(dataW) }()
	wakeR, wakeW := makeTestPipe(t)

	mon := newUnixOSMonitor(dataR, wakeR, wakeW, 256, false, nil)
	if _, err := unix.Write(dataW, []byte("x")); err != nil {
		t.Fatalf("write data pipe: %v", err)
	}
	select {
	case _, ok := <-mon.Events():
		if !ok {
			t.Fatal("Events() closed unexpectedly before Close()")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event")
	}

	if err := mon.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitEventsClosed(t, mon.Events())
	if err := mon.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestUnixOSMonitorClosesEventsOnHangup(t *testing.T) {
	t.Parallel()

	dataR, dataW := makeTestPipe(t)
	wakeR, wakeW := makeTestPipe(t)

	mon := newUnixOSMonitor(dataR, wakeR, wakeW, 256, false, nil)
	defer func() { _ = mon.Close() }()

	if err := unix.Close(dataW); err != nil {
		t.Fatalf("close dataW: %v", err)
	}
	waitEventsClosed(t, mon.Events())
}

func TestUnixOSMonitorClosesEventsOnPOLLNVAL(t *testing.T) {
	t.Parallel()

	wakeR, wakeW := makeTestPipe(t)
	var polls atomic.Int32
	m := &unixOSMonitor{
		fd:      -1,
		pipeR:   wakeR,
		pipeW:   wakeW,
		bufSize: 256,
		pollFn: func(pfds []unix.PollFd, _ int) (int, error) {
			polls.Add(1)
			pfds[0].Revents = unix.POLLNVAL
			return 1, nil
		},
		readFn: unix.Read,
		events: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go m.loop()
	defer func() { _ = m.Close() }()

	waitEventsClosed(t, m.Events())
	if got := polls.Load(); got != 1 {
		t.Fatalf("poll calls = %d, want 1", got)
	}
}

func TestUnixOSMonitorStickyPOLLERRNoBusySpin(t *testing.T) {
	t.Parallel()

	for _, allowENOBUFS := range []bool{false, true} {
		name := "disallow_enobufs"
		if allowENOBUFS {
			name = "allow_enobufs"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			wakeR, wakeW := makeTestPipe(t)
			var polls atomic.Int32
			m := &unixOSMonitor{
				fd:           -1,
				pipeR:        wakeR,
				pipeW:        wakeW,
				bufSize:      256,
				allowENOBUFS: allowENOBUFS,
				pollFn: func(pfds []unix.PollFd, _ int) (int, error) {
					polls.Add(1)
					pfds[0].Revents = unix.POLLERR
					return 1, nil
				},
				readFn: func(_ int, _ []byte) (int, error) {
					return 0, unix.EAGAIN
				},
				events: make(chan struct{}, 1),
				done:   make(chan struct{}),
			}
			go m.loop()
			defer func() { _ = m.Close() }()

			waitEventsClosed(t, m.Events())
			if got := polls.Load(); got != 1 {
				t.Fatalf("poll calls = %d, want 1 (sticky POLLERR must not busy-spin)", got)
			}
		})
	}
}

func TestUnixOSMonitorPOLLERRENOBUFSRecovery(t *testing.T) {
	t.Parallel()

	wakeR, wakeW := makeTestPipe(t)
	steps := make(chan int16)
	var readStep atomic.Int32

	m := &unixOSMonitor{
		fd:           -1,
		pipeR:        wakeR,
		pipeW:        wakeW,
		bufSize:      256,
		allowENOBUFS: true,
		pollFn: func(pfds []unix.PollFd, timeout int) (int, error) {
			if rev, ok := <-steps; ok {
				pfds[0].Revents = rev
				return 1, nil
			}
			return unix.Poll(pfds[1:], timeout)
		},
		readFn: func(_ int, buf []byte) (int, error) {
			switch readStep.Add(1) {
			case 1:
				return 0, unix.ENOBUFS
			case 2:
				buf[0] = 1
				return 1, nil
			default:
				return 0, unix.EAGAIN
			}
		},
		events: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go m.loop()
	closedSteps := false
	defer func() {
		if !closedSteps {
			close(steps)
		}
		_ = m.Close()
	}()

	// Step 1: POLLERR + ENOBUFS signals a change and keeps the monitor running.
	steps <- unix.POLLERR
	select {
	case _, ok := <-m.Events():
		if !ok {
			t.Fatal("Events() closed on ENOBUFS; expected monitor to recover")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ENOBUFS event")
	}

	// Step 2: subsequent POLLIN still delivers events after recovery.
	steps <- unix.POLLIN
	select {
	case _, ok := <-m.Events():
		if !ok {
			t.Fatal("Events() closed unexpectedly after ENOBUFS recovery")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-ENOBUFS event")
	}

	close(steps)
	closedSteps = true
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitEventsClosed(t, m.Events())
}

func TestUnixOSMonitorPOLLERRENOBUFSFatalWhenDisallowed(t *testing.T) {
	t.Parallel()

	wakeR, wakeW := makeTestPipe(t)
	var polls atomic.Int32
	m := &unixOSMonitor{
		fd:           -1,
		pipeR:        wakeR,
		pipeW:        wakeW,
		bufSize:      256,
		allowENOBUFS: false,
		pollFn: func(pfds []unix.PollFd, _ int) (int, error) {
			polls.Add(1)
			pfds[0].Revents = unix.POLLERR
			return 1, nil
		},
		readFn: func(_ int, _ []byte) (int, error) {
			return 0, unix.ENOBUFS
		},
		events: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go m.loop()
	defer func() { _ = m.Close() }()

	waitEventsClosed(t, m.Events())
	if got := polls.Load(); got != 1 {
		t.Fatalf("poll calls = %d, want 1", got)
	}
}

func TestUnixOSMonitorFilter(t *testing.T) {
	t.Parallel()

	dataR, dataW := makeTestPipe(t)
	defer func() { _ = unix.Close(dataW) }()
	wakeR, wakeW := makeTestPipe(t)

	mon := newUnixOSMonitor(dataR, wakeR, wakeW, 256, false, func(b []byte) bool {
		return len(b) > 0 && b[0] == 'Y'
	})
	defer func() { _ = mon.Close() }()

	if _, err := unix.Write(dataW, []byte("N")); err != nil {
		t.Fatalf("write ignored msg: %v", err)
	}
	// Give the loop a moment to drain the ignored message before sending a matching one.
	select {
	case _, ok := <-mon.Events():
		t.Fatalf("unexpected event for filtered message (ok=%v)", ok)
	case <-time.After(30 * time.Millisecond):
	}

	if _, err := unix.Write(dataW, []byte("Y")); err != nil {
		t.Fatalf("write matching msg: %v", err)
	}
	select {
	case _, ok := <-mon.Events():
		if !ok {
			t.Fatal("Events() closed unexpectedly")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for filtered event")
	}
}
