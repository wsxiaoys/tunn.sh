//go:build windows

package netmon

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWinChangeCallbackDispatch(t *testing.T) {
	t.Parallel()

	m := &winOSMonitor{
		events: make(chan struct{}, 1),
	}
	winMonMu.Lock()
	winMonNextID++
	if winMonNextID == 0 {
		winMonNextID = 1
	}
	m.id = winMonNextID
	winMonitors[m.id] = m
	winMonMu.Unlock()
	t.Cleanup(func() {
		winMonMu.Lock()
		delete(winMonitors, m.id)
		winMonMu.Unlock()
	})

	// Unknown ID is a safe no-op.
	if got := winChangeCallback(0, 0, 0); got != 0 {
		t.Fatalf("winChangeCallback(0) = %d, want 0", got)
	}

	// Repeated callbacks coalesce into the buffered-1 channel without blocking.
	for i := 0; i < 4; i++ {
		if got := winChangeCallback(m.id, 0, 0); got != 0 {
			t.Fatalf("winChangeCallback(%d) = %d, want 0", m.id, got)
		}
	}
	select {
	case <-m.Events():
	default:
		t.Fatal("expected an event on m.Events()")
	}
	select {
	case <-m.Events():
		t.Fatal("expected events to coalesce to a single notification")
	default:
	}

	// Close with zero handles still removes m.id from the dispatch map.
	if err := m.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	winMonMu.RLock()
	_, stillPresent := winMonitors[m.id]
	winMonMu.RUnlock()
	if stillPresent {
		t.Fatal("monitor ID remained in dispatch map after Close()")
	}
}

func TestWinOSMonitorRegistersAllThreeNotifications(t *testing.T) {
	t.Parallel()

	mon, err := newOSMonitor()
	if err != nil {
		t.Fatalf("newOSMonitor() = %v", err)
	}
	wm, ok := mon.(*winOSMonitor)
	if !ok {
		_ = mon.Close()
		t.Fatalf("newOSMonitor() type = %T, want *winOSMonitor", mon)
	}
	if wm.ifaceHandle == 0 {
		t.Error("ifaceHandle == 0, want NotifyIpInterfaceChange registered")
	}
	if wm.addrHandle == 0 {
		t.Error("addrHandle == 0, want NotifyUnicastIpAddressChange registered")
	}
	if wm.routeHandle == 0 {
		t.Error("routeHandle == 0, want NotifyRouteChange2 registered")
	}
	id := wm.id
	if err := wm.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if wm.ifaceHandle != 0 || wm.addrHandle != 0 || wm.routeHandle != 0 {
		t.Fatalf("handles not zeroed after Close(): iface=%v addr=%v route=%v", wm.ifaceHandle, wm.addrHandle, wm.routeHandle)
	}
	winMonMu.RLock()
	_, present := winMonitors[id]
	winMonMu.RUnlock()
	if present {
		t.Fatalf("monitor id %d still present in winMonitors after Close()", id)
	}

	// Repeated open/close cycles must not error or leak entries in winMonitors.
	for i := 0; i < 50; i++ {
		m, err := newOSMonitor()
		if err != nil {
			t.Fatalf("cycle %d: newOSMonitor() = %v", i, err)
		}
		if err := m.Close(); err != nil {
			t.Fatalf("cycle %d: Close() = %v", i, err)
		}
	}
}

func TestWindowsUnbiasedMonoClockAndWakeDetection(t *testing.T) {
	t.Run("live_unbiased_interrupt_time", func(t *testing.T) {
		m1, ok := defaultQueryUnbiasedInterruptTimeNS()
		if !ok {
			t.Fatal("defaultQueryUnbiasedInterruptTimeNS() failed on Windows")
		}
		time.Sleep(25 * time.Millisecond)
		m2, ok := defaultQueryUnbiasedInterruptTimeNS()
		if !ok {
			t.Fatal("second defaultQueryUnbiasedInterruptTimeNS() failed")
		}
		if m2 <= m1 {
			t.Fatalf("unbiased interrupt time did not advance: m1=%d m2=%d", m1, m2)
		}

		w := New(Config{})
		if !w.hasMono {
			t.Fatal("Watcher.hasMono = false on live Windows host, want true")
		}
		w1, mono1 := w.now()
		time.Sleep(25 * time.Millisecond)
		w2, mono2 := w.now()
		if mono2 <= mono1 {
			t.Fatalf("Watcher.now() mono did not advance: mono1=%d mono2=%d", mono1, mono2)
		}
		drift := (w2 - w1) - (mono2 - mono1)
		if drift < -int64(time.Second) || drift > int64(time.Second) {
			t.Fatalf("unexpected awake drift between wall and unbiased mono: %v", time.Duration(drift))
		}
	})

	t.Run("sleep_resume_emits_reason_wake_via_real_now", func(t *testing.T) {
		origTimeNow := timeNow
		origQuery := queryUnbiasedInterruptTimeNS
		t.Cleanup(func() {
			timeNow = origTimeNow
			queryUnbiasedInterruptTimeNS = origQuery
		})

		baseWall := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		var wallOffset atomic.Int64
		var unbiasedNS atomic.Int64
		unbiasedNS.Store(int64(100 * time.Hour))

		timeNow = func() time.Time {
			return baseWall.Add(time.Duration(wallOffset.Load()))
		}
		queryUnbiasedInterruptTimeNS = func() (int64, bool) {
			return unbiasedNS.Load(), true
		}

		w := New(Config{
			Interval:      5 * time.Millisecond,
			WakeThreshold: 5 * time.Second,
		})
		w.osMonFn = nil
		w.warmNAT64Fn = nil
		w.snapFn = func() string { return "same-network" }
		if !w.hasMono {
			t.Fatal("expected w.hasMono = true when QueryUnbiasedInterruptTime succeeds")
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx)
		defer w.Stop()

		// Normal awake progression: both wall and unbiased mono advance by 20ms.
		wallOffset.Add(int64(20 * time.Millisecond))
		unbiasedNS.Add(int64(20 * time.Millisecond))
		expectNone(t, w, 30*time.Millisecond)

		// Simulated 30s Windows sleep/resume: wall clock (and Windows biased
		// InterruptTime) jumps +30s while QueryUnbiasedInterruptTime stays paused.
		wallOffset.Add(int64(30 * time.Second))
		c := expectChange(t, w, 2*time.Second)
		if c.Reason != ReasonWake {
			t.Fatalf("reason = %q, want %q", c.Reason, ReasonWake)
		}
		if c.Fingerprint != "same-network" {
			t.Fatalf("fingerprint = %q, want %q", c.Fingerprint, "same-network")
		}
	})

	t.Run("synctest_uses_fake_clock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := New(Config{Interval: 100 * time.Millisecond})
			if w.hasMono {
				t.Fatal("Watcher.hasMono = true inside testing/synctest bubble, want false")
			}
			_, m1 := w.now()
			time.Sleep(150 * time.Millisecond)
			_, m2 := w.now()
			if got := time.Duration(m2 - m1); got != 150*time.Millisecond {
				t.Fatalf("synctest Watcher.now() delta = %v, want 150ms", got)
			}
		})
	})
}
