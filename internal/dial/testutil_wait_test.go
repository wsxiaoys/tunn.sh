package dial

import (
	"sync"
	"testing"
	"time"
)

func TestFakeClockWaitForDurationSurvivesSlowArming(t *testing.T) {
	if got := (&runner{}).upgradeWindow(); got >= fakeClockWaitTimeout {
		t.Fatalf("default upgradeWindow() = %s, want < fakeClockWaitTimeout (%s)", got, fakeClockWaitTimeout)
	}

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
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
		timer := time.NewTimer(2200 * time.Millisecond)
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
