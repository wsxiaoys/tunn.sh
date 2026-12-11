package push

import (
	"testing"
	"time"

	"tunn.sh/internal/store"
)

// TestLiveCoordinatorForegroundPushToStartRace verifies that APNs push-to-start
// (LiveEventStart) is gated strictly on the Redis-authoritative
// PushEndpoint.PushToStartArmed flag rather than process-local watcher state:
//
//  1. same_edge_unarmed_suppresses_start_and_allows_update: an unarmed iOS
//     endpoint (PushToStartArmed=false) with a LiveStartToken and no
//     LiveUpdateToken never receives LiveEventStart, while an unarmed endpoint
//     holding a LiveUpdateToken still receives LiveEventUpdate. Arming the
//     endpoint in Redis then enqueues LiveEventStart on the next flush.
//  2. cross_edge_unarmed_suppresses_start_and_armed_dispatches: with two
//     LiveCoordinators sharing one Redis store (Edge A and Edge B), an unarmed
//     endpoint suppresses LiveEventStart when Edge B flushes; once the endpoint
//     is armed in Redis, Edge B enqueues LiveEventStart under the same
//     conditions.
func TestLiveCoordinatorForegroundPushToStartRace(t *testing.T) {
	t.Parallel()

	t.Run("same_edge_unarmed_suppresses_start_and_allows_update", func(t *testing.T) {
		t.Parallel()
		h := newLiveHarness(t, liveHarnessOpts{
			liveOpts: LiveOptions{Debounce: 20 * time.Millisecond},
		})
		fpStartOnly, epStartOnly := h.addEndpoint("iphone-fg-unarmed", store.PushEndpoint{
			Platform:         "ios",
			Token:            "dev-iphone-fg-unarmed",
			LiveEnabled:      true,
			PushToStartArmed: false,
			LiveStartToken:   "start-fg-drop",
		})
		fpWithUpdate, _ := h.addEndpoint("iphone-fg-with-upd", store.PushEndpoint{
			Platform:         "ios",
			Token:            "dev-iphone-fg-with-upd",
			LiveEnabled:      true,
			PushToStartArmed: false,
			LiveStartToken:   "start-fg-upd",
			LiveUpdateToken:  "upd-fg-1",
		})

		// 1. Room becomes active while both endpoints are unarmed (foreground):
		// update-token endpoint gets LiveEventUpdate; start-only endpoint gets
		// no LiveEventStart.
		h.setActive(LiveSummary{Working: 1})
		h.sync()

		rec := recvLivePush(t, h.ios.ch)
		if rec.ep.FP != fpWithUpdate || rec.ep.Token != "upd-fg-1" ||
			rec.ep.TokenKind != TokenKindLiveUpdate ||
			rec.summary.Event != LiveEventUpdate || rec.summary.Working != 1 {
			t.Fatalf("expected LiveEventUpdate for unarmed endpoint with update token, got: %+v", rec)
		}
		expectNoLivePush(t, h.ios.ch, 60*time.Millisecond)

		// 2. App enters background and sets PushToStartArmed=true in Redis:
		// next flush enqueues LiveEventStart for the start-only endpoint.
		epStartOnly.PushToStartArmed = true
		if err := h.redis.PutPushEndpoint(epStartOnly); err != nil {
			t.Fatal(err)
		}
		h.sync()

		rec = recvLivePush(t, h.ios.ch)
		if rec.ep.FP != fpStartOnly || rec.ep.Token != "start-fg-drop" ||
			rec.ep.TokenKind != TokenKindLiveStart ||
			rec.summary.Event != LiveEventStart ||
			rec.summary.Working != 1 || !rec.summary.HighPriority {
			t.Fatalf("expected LiveEventStart after arming endpoint, got: %+v", rec)
		}
	})

	t.Run("cross_edge_unarmed_suppresses_start_and_armed_dispatches", func(t *testing.T) {
		t.Parallel()
		// Edge A and Edge B share the same Redis store.
		edgeA := newLiveHarness(t, liveHarnessOpts{
			liveOpts: LiveOptions{Debounce: 20 * time.Millisecond},
		})
		fp, ep := edgeA.addEndpoint("iphone-fg-cross-edge", store.PushEndpoint{
			Platform:         "ios",
			Token:            "dev-iphone-fg-cross-edge",
			LiveEnabled:      true,
			PushToStartArmed: false,
			LiveStartToken:   "start-fg-cross",
		})

		senderB := NewSender(edgeA.ios, edgeA.redis, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
		t.Cleanup(senderB.Close)
		coordB := NewLiveCoordinator(edgeA.redis, senderB, edgeA.getCounts, LiveOptions{Debounce: 20 * time.Millisecond})
		t.Cleanup(coordB.Close)

		// 1. Endpoint is unarmed in Redis; agent starts on a node connected to
		// Edge B -> Edge B must NOT enqueue LiveEventStart.
		edgeA.setActive(LiveSummary{Working: 1})
		coordB.Sync(edgeA.roomID)
		expectNoLivePush(t, edgeA.ios.ch, 60*time.Millisecond)

		// 2. Endpoint is armed in Redis (app backgrounded on Edge A) -> Edge B
		// sees PushToStartArmed=true and enqueues LiveEventStart.
		ep.PushToStartArmed = true
		if err := edgeA.redis.PutPushEndpoint(ep); err != nil {
			t.Fatal(err)
		}
		coordB.Sync(edgeA.roomID)

		rec := recvLivePush(t, edgeA.ios.ch)
		if rec.ep.FP != fp || rec.ep.Token != "start-fg-cross" ||
			rec.ep.TokenKind != TokenKindLiveStart ||
			rec.summary.Event != LiveEventStart ||
			rec.summary.Working != 1 || !rec.summary.HighPriority {
			t.Fatalf("expected LiveEventStart on Edge B once armed, got: %+v", rec)
		}
	})
}
