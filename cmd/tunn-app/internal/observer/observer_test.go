package observer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer"
	"tunn.sh/pkg/ext"
)

type fakeUplink struct {
	mu sync.Mutex

	presenceReqs []ext.PresenceUpdateRequest
	putErrs      []error
	putMaxBytes  int // when > 0, return BudgetError if decoded payload > putMaxBytes

	pushReqs     []ext.PushRequest
	pushErrs     []error
	pushResp     ext.PushResponse
	pushMaxBytes int
	dismissReqs  [][2]string
	putCh        chan ext.PresenceUpdateRequest
	pushCh       chan ext.PushRequest
	dismissCh    chan [2]string
}

func newFakeUplink() *fakeUplink {
	return &fakeUplink{
		pushResp:  ext.PushResponse{Recipients: 1},
		putCh:     make(chan ext.PresenceUpdateRequest, 16),
		pushCh:    make(chan ext.PushRequest, 16),
		dismissCh: make(chan [2]string, 16),
	}
}

func (f *fakeUplink) PutPresence(_ context.Context, _ string, req ext.PresenceUpdateRequest) error {
	f.mu.Lock()
	f.presenceReqs = append(f.presenceReqs, req)
	var err error
	if len(f.putErrs) > 0 {
		err = f.putErrs[0]
		f.putErrs = f.putErrs[1:]
	} else if f.putMaxBytes > 0 {
		raw, _ := base64.StdEncoding.DecodeString(req.PayloadB64)
		if len(raw) > f.putMaxBytes {
			err = &ext.BudgetError{MaxPayloadBytes: f.putMaxBytes, Message: "too large"}
		}
	}
	f.mu.Unlock()
	if err == nil {
		select {
		case f.putCh <- req:
		default:
		}
	}
	return err
}

func (f *fakeUplink) SendPush(_ context.Context, req ext.PushRequest) (ext.PushResponse, error) {
	f.mu.Lock()
	f.pushReqs = append(f.pushReqs, req)
	var err error
	if len(f.pushErrs) > 0 {
		err = f.pushErrs[0]
		f.pushErrs = f.pushErrs[1:]
	} else if f.pushMaxBytes > 0 {
		raw, _ := base64.StdEncoding.DecodeString(req.PayloadB64)
		if len(raw) > f.pushMaxBytes {
			err = &ext.BudgetError{MaxPayloadBytes: f.pushMaxBytes, Message: "too large"}
		}
	}
	resp := f.pushResp
	f.mu.Unlock()
	if err != nil {
		return ext.PushResponse{}, err
	}
	select {
	case f.pushCh <- req:
	default:
	}
	return resp, nil
}

func (f *fakeUplink) DismissPush(_ context.Context, id, roomID string) error {
	f.mu.Lock()
	f.dismissReqs = append(f.dismissReqs, [2]string{id, roomID})
	f.mu.Unlock()
	select {
	case f.dismissCh <- [2]string{id, roomID}:
	default:
	}
	return nil
}

func TestPresencePublish413TrimmingAndBudgetEvent(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	up := newFakeUplink()

	tabs := []muxer.Tab{
		{
			ID: "t1", Title: "agent-1", App: "claude",
			Status: &muxer.AgentStatus{State: "blocked", Kind: "permission", Msg: "allow write", Since: now.Add(-20 * time.Second).Format(time.RFC3339)},
		},
		{
			ID: "t2", Title: "agent-2", App: "codex",
			Status: &muxer.AgentStatus{State: "error", Msg: "build failed", Since: now.Add(-15 * time.Second).Format(time.RFC3339)},
		},
	}

	obs := New(Config{
		Uplink: up,
		Now:    func() time.Time { return now },
		CaptureSnippet: func(_ context.Context, tabID string) string {
			return "line1 " + tabID + " " + strings.Repeat("x", 120)
		},
	})

	snap := obs.buildSnapshot(tabs)
	obs.attachSnippets(context.Background(), snap)

	// Measure full payload and payload with tail snippet stripped.
	fullRaw, _ := marshalAgentsPayload(snap)
	oneStripped := cloneAgents(snap)
	oneStripped[1].Snippet = ""
	oneStrippedRaw, _ := marshalAgentsPayload(oneStripped)
	if len(oneStrippedRaw) >= len(fullRaw) {
		t.Fatalf("expected stripping tail snippet to shrink payload (%d vs %d)", len(oneStrippedRaw), len(fullRaw))
	}

	// Set budget to fit with tail snippet stripped (413 on first attempt, 200 on retry).
	up.putMaxBytes = len(oneStrippedRaw)
	obs.publishPresence(context.Background(), snap, 0)

	up.mu.Lock()
	reqs := append([]ext.PresenceUpdateRequest(nil), up.presenceReqs...)
	up.mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("presence PUT count = %d, want 2 (413 + trimmed retry)", len(reqs))
	}
	if reqs[1].Ext != "app" {
		t.Errorf("Ext = %q, want app", reqs[1].Ext)
	}
	if reqs[1].OnDisconnectPayloadB64 != emptyAgentsClearB64 {
		t.Errorf("OnDisconnectPayloadB64 = %q, want %q", reqs[1].OnDisconnectPayloadB64, emptyAgentsClearB64)
	}
	if reqs[1].Counters["blocked"] != 1 || reqs[1].Counters["error"] != 1 {
		t.Errorf("Counters = %+v, want blocked=1 error=1", reqs[1].Counters)
	}

	var decoded struct {
		Agents []Agent `json:"agents"`
	}
	raw, _ := base64.StdEncoding.DecodeString(reqs[1].PayloadB64)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode trimmed payload: %v", err)
	}
	if len(decoded.Agents) != 2 {
		t.Fatalf("agents count = %d, want 2 (only tail snippet stripped)", len(decoded.Agents))
	}
	if decoded.Agents[0].Snippet == "" || decoded.Agents[1].Snippet != "" {
		t.Errorf("expected tail-first snippet trim: got [0]=%q [1]=%q", decoded.Agents[0].Snippet, decoded.Agents[1].Snippet)
	}

	// Now force a smaller budget via presence_budget so tail agent must be dropped too.
	singleNoSnippet := []Agent{snap[0]}
	singleNoSnippet[0].Snippet = ""
	singleRaw, _ := marshalAgentsPayload(singleNoSnippet)
	up.mu.Lock()
	up.putMaxBytes = len(singleRaw)
	up.mu.Unlock()

	obs.publishPresence(context.Background(), snap, len(singleRaw))
	up.mu.Lock()
	last := up.presenceReqs[len(up.presenceReqs)-1]
	up.mu.Unlock()
	raw, _ = base64.StdEncoding.DecodeString(last.PayloadB64)
	decoded.Agents = nil
	_ = json.Unmarshal(raw, &decoded)
	if len(decoded.Agents) != 1 || decoded.Agents[0].Tab != "t1" {
		t.Fatalf("expected tail agent dropped under tight budget, got %+v", decoded.Agents)
	}
	if last.Counters["blocked"] != 1 || last.Counters["error"] != 0 {
		t.Errorf("recomputed counters after tail drop = %+v, want blocked=1 error=0", last.Counters)
	}
}

func TestAlertsRetry413Rollback503RecipientsZeroAndDismiss(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	up := newFakeUplink()

	obs := New(Config{
		Uplink:     up,
		Now:        func() time.Time { return now },
		HostActive: func() bool { return false },
		CaptureSnippet: func(_ context.Context, _ string) string {
			return "prompt: approve rm -rf?"
		},
	})

	// Seed initial empty snapshot.
	if got := obs.collectAlerts(nil); len(got) != 0 {
		t.Fatalf("initial seed emitted %d alerts", len(got))
	}

	a := Agent{
		Tab: "t1", Title: "claude", State: "blocked", Kind: "permission",
		Since: now.Add(-15 * time.Second).Format(time.RFC3339),
	}

	// 1. 503 rolls back seenAlerts so next tick retries.
	up.pushErrs = []error{&ext.StatusError{StatusCode: http.StatusServiceUnavailable, Message: "offline"}}
	alerts := obs.collectAlerts([]Agent{a})
	if len(alerts) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(alerts))
	}
	obs.sendAlerts(context.Background(), alerts, true, "room-1", "node-1")
	if _, seen := obs.seenAlerts["t1"]; seen {
		t.Fatalf("expected 503 to roll back seenAlerts[t1]")
	}

	// 2. 413 retries without snippet; recipients==0 does not record emittedAlerts.
	up.pushErrs = []error{&ext.BudgetError{MaxPayloadBytes: 100, Message: "too large"}}
	up.pushResp = ext.PushResponse{Recipients: 0}
	alerts = obs.collectAlerts([]Agent{a})
	if len(alerts) != 1 {
		t.Fatalf("expected retry alert after 503 rollback, got %d", len(alerts))
	}
	obs.sendAlerts(context.Background(), alerts, true, "room-1", "node-1")
	if len(obs.emittedAlerts) != 0 {
		t.Fatalf("expected recipients==0 not to record emittedAlerts, got %+v", obs.emittedAlerts)
	}
	up.mu.Lock()
	if len(up.pushReqs) != 3 { // 1 (503) + 1 (413 w/ snippet) + 1 (retry w/o snippet)
		t.Fatalf("pushReqs = %d, want 3", len(up.pushReqs))
	}
	rawRetry, _ := base64.StdEncoding.DecodeString(up.pushReqs[2].PayloadB64)
	var pRetry AlertPayload
	_ = json.Unmarshal(rawRetry, &pRetry)
	if pRetry.Snippet != "" {
		t.Errorf("413 retry still carried snippet %q", pRetry.Snippet)
	}
	up.mu.Unlock()

	// 3. New transition with recipients > 0 records emittedAlerts, then clearing tab queues & sends dismiss.
	a2 := Agent{
		Tab: "t1", Title: "claude", State: "error",
		Since: now.Add(-12 * time.Second).Format(time.RFC3339),
	}
	up.pushResp = ext.PushResponse{Recipients: 2}
	alerts = obs.collectAlerts([]Agent{a2})
	obs.sendAlerts(context.Background(), alerts, true, "room-1", "node-1")
	if _, ok := obs.emittedAlerts["t1"]; !ok {
		t.Fatalf("expected emittedAlerts[t1] when recipients > 0")
	}

	// Tab returns to working -> dismiss queued & sent via DELETE /v1/push/{id}?room_id=room-1.
	aWorking := Agent{Tab: "t1", Title: "claude", State: "working", Since: now.Format(time.RFC3339)}
	_ = obs.collectAlerts([]Agent{aWorking})
	obs.sendDismisses(context.Background(), true, "room-1")

	up.mu.Lock()
	if len(up.dismissReqs) != 1 || up.dismissReqs[0][1] != "room-1" {
		t.Fatalf("dismissReqs = %+v, want 1 dismiss for room-1", up.dismissReqs)
	}
	up.mu.Unlock()
}

func decodePresenceAgents(t *testing.T, req ext.PresenceUpdateRequest) []Agent {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(req.PayloadB64)
	if err != nil {
		t.Fatalf("decode PayloadB64: %v", err)
	}
	var payload struct {
		Agents []Agent `json:"agents"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal presence payload: %v", err)
	}
	return payload.Agents
}

func TestPresenceBudgetIsOneShotAndRecoversFullSnapshot(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	up := newFakeUplink()

	var tabsMu sync.Mutex
	curTabs := []muxer.Tab{
		{ID: "t1", Title: "claude-a", Status: &muxer.AgentStatus{State: "blocked", Kind: "permission"}},
		{ID: "t2", Title: "claude-b", Status: &muxer.AgentStatus{State: "error"}},
	}

	obs := New(Config{
		Uplink:     up,
		Interval:   20 * time.Millisecond,
		Debounce:   15 * time.Millisecond,
		Now:        func() time.Time { return now },
		HostActive: func() bool { return false },
		Sample: func(context.Context) ([]muxer.Tab, error) {
			tabsMu.Lock()
			defer tabsMu.Unlock()
			out := make([]muxer.Tab, len(curTabs))
			copy(out, curTabs)
			return out, nil
		},
		CaptureSnippet: func(_ context.Context, tabID string) string {
			return "snippet-" + tabID + "-" + strings.Repeat("x", 90)
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		obs.Serve(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// 1. Trigger initial full snapshot via uplink_state event.
	obs.HandleEvent(ctx, ext.Event{
		Type:      ext.EventUplinkState,
		Connected: true,
		Room:      "room-1",
		Node:      "node-1",
	})

	var firstReq ext.PresenceUpdateRequest
	select {
	case firstReq = <-up.putCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial presence publish")
	}
	firstAgents := decodePresenceAgents(t, firstReq)
	if len(firstAgents) != 2 || firstAgents[0].Snippet == "" || firstAgents[1].Snippet == "" {
		t.Fatalf("initial snapshot = %+v, want 2 agents with snippets", firstAgents)
	}

	// 2. Host sends a tight presence_budget hint: forces dropping tail agent & snippet.
	singleNoSnippet := []Agent{firstAgents[0]}
	singleNoSnippet[0].Snippet = ""
	singleRaw, err := marshalAgentsPayload(singleNoSnippet)
	if err != nil {
		t.Fatal(err)
	}
	obs.HandleEvent(ctx, ext.Event{
		Type:            ext.EventPresenceBudget,
		Key:             presenceKeyAgents,
		MaxPayloadBytes: len(singleRaw),
	})

	var trimmedReq ext.PresenceUpdateRequest
	select {
	case trimmedReq = <-up.putCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for presence_budget trimmed publish")
	}
	trimmedAgents := decodePresenceAgents(t, trimmedReq)
	if len(trimmedAgents) != 1 || trimmedAgents[0].Snippet != "" {
		t.Fatalf("trimmed snapshot = %+v, want 1 agent with empty snippet", trimmedAgents)
	}

	// 3. Subsequent snapshot change (once host accepts larger payloads again) must
	// recover both agents and full snippets rather than sticking to the old budgetLimit.
	tabsMu.Lock()
	curTabs[1].Title = "claude-b-updated"
	tabsMu.Unlock()

	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case req := <-up.putCh:
			agents := decodePresenceAgents(t, req)
			if len(agents) == 2 && agents[1].Title == "claude-b-updated" {
				if agents[0].Snippet == "" || agents[1].Snippet == "" {
					t.Fatalf("subsequent snapshot remained degraded after one-shot budget hint: %+v", agents)
				}
				return
			}
		case <-deadline.C:
			t.Fatal("timed out waiting for full snapshot recovery after presence_budget")
		}
	}
}

func startBlockingStatusUnixServer(t *testing.T, body string) (sockPath string, inFlight <-chan struct{}, release chan<- struct{}) {
	t.Helper()
	dir, err := os.MkdirTemp("", "obs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath = filepath.Join(dir, "d.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	inFlightCh := make(chan struct{}, 1)
	releaseCh := make(chan struct{})

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/status" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			select {
			case inFlightCh <- struct{}{}:
			default:
			}
			<-releaseCh
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sockPath, inFlightCh, releaseCh
}

func TestSeedStatusFromSocketDoesNotClobberNewerUplinkState(t *testing.T) {
	t.Parallel()

	t.Run("newer_event_uplink_state_wins", func(t *testing.T) {
		t.Parallel()
		sockPath, inFlight, release := startBlockingStatusUnixServer(t, `{"state":"connected","room":"stale-room","node":"stale-node"}`)
		obs := New(Config{})

		seedDone := make(chan struct{})
		go func() {
			defer close(seedDone)
			obs.SeedStatusFromSocket(context.Background(), sockPath)
		}()

		select {
		case <-inFlight:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for GET /v1/status to be in-flight")
		}

		// Newer EventUplinkState arrives while GET /v1/status is in-flight.
		obs.HandleEvent(context.Background(), ext.Event{
			Type:      ext.EventUplinkState,
			Connected: true,
			Room:      "fresh-room",
			Node:      "fresh-node",
		})
		close(release)

		select {
		case <-seedDone:
		case <-time.After(2 * time.Second):
			t.Fatal("SeedStatusFromSocket did not return")
		}

		connected, room, node := obs.snapshotConnectionMeta()
		if !connected || room != "fresh-room" || node != "fresh-node" {
			t.Fatalf("state = (%v, %q, %q), want (true, fresh-room, fresh-node)", connected, room, node)
		}
	})

	t.Run("disconnect_wins_over_in_flight_seed", func(t *testing.T) {
		t.Parallel()
		sockPath, inFlight, release := startBlockingStatusUnixServer(t, `{"state":"connected","room":"stale-room","node":"stale-node"}`)
		obs := New(Config{})

		seedDone := make(chan struct{})
		go func() {
			defer close(seedDone)
			obs.SeedStatusFromSocket(context.Background(), sockPath)
		}()

		select {
		case <-inFlight:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for GET /v1/status to be in-flight")
		}

		// OnDisconnected clears uplink state while seed is in-flight.
		obs.SetUplinkState(false, "", "")
		close(release)

		select {
		case <-seedDone:
		case <-time.After(2 * time.Second):
			t.Fatal("SeedStatusFromSocket did not return")
		}

		connected, room, node := obs.snapshotConnectionMeta()
		if connected || room != "" || node != "" {
			t.Fatalf("state = (%v, %q, %q), want (false, \"\", \"\")", connected, room, node)
		}
	})

	t.Run("fresh_seed_applies_when_no_newer_event", func(t *testing.T) {
		t.Parallel()
		sockPath, _, release := startBlockingStatusUnixServer(t, `{"state":"connected","room":"seeded-room","node":"seeded-node"}`)
		close(release)
		obs := New(Config{})

		obs.SeedStatusFromSocket(context.Background(), sockPath)

		connected, room, node := obs.snapshotConnectionMeta()
		if !connected || room != "seeded-room" || node != "seeded-node" {
			t.Fatalf("state = (%v, %q, %q), want (true, seeded-room, seeded-node)", connected, room, node)
		}
	})
}
