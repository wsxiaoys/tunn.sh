package dial

import (
	"context"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
)

type roamPoolEvent struct {
	kind string
	at   time.Time
}

type roamPoolRecordingTransport struct {
	now    func() time.Time
	mu     sync.Mutex
	events []roamPoolEvent
}

func (t *roamPoolRecordingTransport) StartPunch(context.Context) (RelayPunch, error) {
	return prPunch{}, nil
}

func (t *roamPoolRecordingTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay"}, nil
}

func (t *roamPoolRecordingTransport) RetireStalePool(before time.Time) {
	t.mu.Lock()
	t.events = append(t.events, roamPoolEvent{kind: "retire", at: before})
	t.mu.Unlock()
}

func (t *roamPoolRecordingTransport) DialRelay(context.Context) (duplex, error) {
	t.mu.Lock()
	t.events = append(t.events, roamPoolEvent{kind: "dial", at: t.now()})
	t.mu.Unlock()
	return nopDuplex{}, nil
}

func (t *roamPoolRecordingTransport) snapshot() []roamPoolEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]roamPoolEvent, len(t.events))
	copy(out, t.events)
	return out
}

// TestReasonIfaceRoamRetiresRelayPoolBeforeHedgeDial verifies that an
// interface roam (netmon.ReasonIface) retires the cached relay pool before
// ProbeNow's hedged dial dials, while a same-network Probe trigger does not
// retire the pool.
func TestReasonIfaceRoamRetiresRelayPoolBeforeHedgeDial(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	netChanges := make(chan netmon.Change)
	netProbe := make(chan struct{})
	tr := &roamPoolRecordingTransport{now: clock.Now}
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Probe:  netProbe,
		Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
			return netChanges, func() {}
		},
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.setPathTier(pathRelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.probeOnNetworkChange(ctx, cl)

	roamAt := clock.Now()
	select {
	case netChanges <- netmon.Change{Reason: netmon.ReasonIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface")
	}
	// Synchronize on the unbuffered Probe channel so ReasonIface has finished
	// handleChange before we inspect events.
	select {
	case netProbe <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out synchronizing after ReasonIface")
	}

	got := tr.snapshot()
	if len(got) != 1 || got[0].kind != "retire" {
		t.Fatalf("events after ReasonIface = %+v, want [retire]", got)
	}
	if got[0].at.IsZero() || got[0].at.Before(roamAt) {
		t.Fatalf("RetireStalePool cutoff = %v, want non-zero and >= %v", got[0].at, roamAt)
	}

	// A following hedged dial must see the pool already retired.
	conn, _, err := r.hedgeDial(ctx)
	if err != nil {
		t.Fatalf("hedgeDial: %v", err)
	}
	defer conn.Close()

	got = tr.snapshot()
	if len(got) != 2 || got[0].kind != "retire" || got[1].kind != "dial" {
		t.Fatalf("events after hedgeDial = %+v, want [retire, dial]", got)
	}

	// Advance past activeChangeCoalesceWindow so a same-network Probe trigger
	// actually executes handleChange(""), and verify it does NOT retire the pool.
	clock.Advance(time.Second)
	for i := 0; i < 2; i++ {
		select {
		case netProbe <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending same-network probe %d", i+1)
		}
	}

	got = tr.snapshot()
	if len(got) != 2 || got[0].kind != "retire" || got[1].kind != "dial" {
		t.Fatalf("events after same-network probe = %+v, want [retire, dial] (no extra retire)", got)
	}
}
