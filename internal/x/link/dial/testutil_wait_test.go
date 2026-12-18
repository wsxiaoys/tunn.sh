package dial

import (
	"sync"
	"testing"
	"time"
)

func TestFakeClockWaitForDurationSurvivesSlowArming(t *testing.T) {
	t.Parallel()
	if got := (&runner{}).upgradeWindow(); got >= fakeClockWaitTimeout {
		t.Fatalf("default upgradeWindow() = %s, want < fakeClockWaitTimeout (%s)", got, fakeClockWaitTimeout)
	}
	// Guard the original regression boundary: tests set UpgradeWindow up to 2s,
	// so fakeClockWaitTimeout must stay strictly above 2s.
	if fakeClockWaitTimeout <= 2*time.Second {
		t.Fatalf("fakeClockWaitTimeout = %s, want > 2s", fakeClockWaitTimeout)
	}

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	// Shorten the wait seam so slow async arming is verified without a 2.2s
	// wall-clock sleep.
	clock.WaitTimeout = 250 * time.Millisecond
	cancel := make(chan struct{})
	done := make(chan struct{})
	var stopMu sync.Mutex
	var stop func() bool

	defer func() {
		close(cancel)
		<-done
		stopMu.Lock()
		s := stop
		stopMu.Unlock()
		if s != nil {
			s()
		}
	}()

	go func() {
		defer close(done)
		timer := time.NewTimer(25 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-cancel:
			return
		case <-timer.C:
			_, s := clock.NewTimer(50 * time.Millisecond)
			stopMu.Lock()
			stop = s
			stopMu.Unlock()
		}
	}()

	clock.WaitForDuration(t, 50*time.Millisecond)
}
