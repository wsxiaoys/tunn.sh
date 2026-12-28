package exit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roamClosableFakeSession struct {
	*fakeExitSession
	closedCh   chan struct{}
	closeOnce  sync.Once
	roamClosed atomic.Bool
}

func (s *roamClosableFakeSession) Closed() <-chan struct{} { return s.closedCh }

func (s *roamClosableFakeSession) ClosedByRoam() bool { return s.roamClosed.Load() }

func (s *roamClosableFakeSession) Close() error {
	s.closeOnce.Do(func() { close(s.closedCh) })
	return s.fakeExitSession.Close()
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
	directSess := &statsFakeExitSession{
		fakeExitSession: &fakeExitSession{node: "direct-wan"},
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
		Dial: func(context.Context, ExitNode) (DialResult, error) {
			return DialResult{
				Session:  directSess,
				PathKind: "direct-wan",
				RTT:      220 * time.Millisecond,
			}, nil
		},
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
		for i := uint64(1); ; i++ {
			select {
			case <-stopFeed:
				return
			default:
			}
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
			time.Sleep(15 * time.Millisecond)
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
	sess := &roamClosableFakeSession{
		fakeExitSession: &fakeExitSession{node: "amp-roam"},
		closedCh:        make(chan struct{}),
	}

	c := NewClient(ClientConfig{
		DegradedRelays: tracker,
		Dial: func(context.Context, ExitNode) (DialResult, error) {
			return DialResult{
				Session:   sess,
				PathKind:  "peer-relay",
				RelayName: "amp-healthy-1",
				RTT:       25 * time.Millisecond,
			}, nil
		},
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
