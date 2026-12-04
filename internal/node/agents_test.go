package node

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

func TestAgentObserverSnapshotAndSince(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	obs := newAgentObserver("herdr", io.Discard)
	obs.now = func() time.Time { return now }

	tabs := []Tab{
		// Plain shell: omitted.
		{ID: "shell-1", Title: "zsh"},
		// Harness only, no OSC 7501 status: included with state=idle.
		{ID: "p1", Title: "claude-tab", Workspace: "ws-1", WorkspaceLabel: "api", Harness: "claude"},
		// OSC 7501 idle without harness: included.
		{ID: "p2", Title: "custom", Status: &AgentStatus{State: "idle", Msg: "secret msg"}},
		// Harness + blocked/permission with Msg: included, Msg omitted.
		{ID: "p3", Title: "codex-tab", Harness: "codex", Status: &AgentStatus{State: "blocked", Kind: "permission", Msg: "run rm -rf?"}},
	}

	got := obs.buildSnapshot(tabs)
	if len(got) != 3 {
		t.Fatalf("len(snapshot) = %d, want 3: %+v", len(got), got)
	}
	if got[0].Tab != "p1" || got[0].Harness != "claude" || got[0].State != "idle" || got[0].Kind != "" || got[0].WorkspaceLabel != "api" || got[0].Since != "2026-12-04T12:00:00Z" {
		t.Errorf("got[0] = %+v", got[0])
	}
	if got[1].Tab != "p2" || got[1].Harness != "" || got[1].State != "idle" || got[1].Since != "2026-12-04T12:00:00Z" {
		t.Errorf("got[1] = %+v", got[1])
	}
	if got[2].Tab != "p3" || got[2].Harness != "codex" || got[2].State != "blocked" || got[2].Kind != "permission" || got[2].Since != "2026-12-04T12:00:00Z" {
		t.Errorf("got[2] = %+v", got[2])
	}

	// Advance clock by 5 minutes; title changes on p1, kind changes on p3.
	now = now.Add(5 * time.Minute)
	tabs[1].Title = "claude-renamed"
	tabs[3].Status = &AgentStatus{State: "blocked", Kind: "question"}
	got2 := obs.buildSnapshot(tabs)
	if got2[0].Since != "2026-12-04T12:00:00Z" {
		t.Errorf("p1 since changed on title-only edit: %s", got2[0].Since)
	}
	if got2[2].Since != "2026-12-04T12:05:00Z" || got2[2].Kind != "question" {
		t.Errorf("p3 since did not update on kind change: %+v", got2[2])
	}
}

func TestAgentObserverPublishInitialAndDebouncedChange(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var mu sync.Mutex
	current := []Tab{}
	obs := newAgentObserver("herdr", io.Discard)
	obs.interval = 20 * time.Millisecond
	obs.debounce = 40 * time.Millisecond
	obs.sample = func(context.Context) ([]Tab, error) {
		mu.Lock()
		defer mu.Unlock()
		cp := make([]Tab, len(current))
		copy(cp, current)
		return cp, nil
	}
	go obs.serve(ctx)

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	clientCtrl := proto.NewConn(c1)
	serverCtrl := proto.NewConn(c2)

	received := make(chan proto.Msg, 8)
	go func() {
		for {
			m, err := serverCtrl.Recv()
			if err != nil {
				return
			}
			received <- m
		}
	}()

	// Connecting sends initial empty snapshot immediately.
	obs.setControl(clientCtrl)
	select {
	case m := <-received:
		if m.Type != proto.TypeAgents || m.Seq != 1 || len(m.Agents) != 0 {
			t.Fatalf("initial msg = %+v, want TypeAgents seq=1 empty", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial TypeAgents")
	}

	// No change -> no message sent.
	select {
	case m := <-received:
		t.Fatalf("unexpected duplicate msg: %+v", m)
	case <-time.After(80 * time.Millisecond):
	}

	// Agent appears -> debounced snapshot with seq=2.
	mu.Lock()
	current = []Tab{{ID: "p1", Title: "work", Harness: "claude", Status: &AgentStatus{State: "working"}}}
	mu.Unlock()

	select {
	case m := <-received:
		if m.Type != proto.TypeAgents || m.Seq != 2 || len(m.Agents) != 1 || m.Agents[0].Tab != "p1" || m.Agents[0].State != "working" {
			t.Fatalf("change msg = %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for changed TypeAgents")
	}
}

func TestAgentObserverSkipsTransientPollFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu      sync.Mutex
		now     = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
		failing atomic.Bool
		title   = "build"
	)

	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "herdr" || len(args) < 2 {
			return nil, errors.New("unexpected command")
		}
		if failing.Load() {
			return nil, errors.New("herdr socket busy")
		}
		switch args[0] + " " + args[1] {
		case "tab list":
			return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"dev","focused":true}]}}`), nil
		case "pane list":
			mu.Lock()
			lbl := title
			mu.Unlock()
			return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true,"agent":"claude","label":"` + lbl + `","status":{"state":"working"}}]}}`), nil
		}
		return nil, errors.New("unexpected herdr subcommand")
	})

	obs := newAgentObserver("herdr", io.Discard)
	obs.interval = 20 * time.Millisecond
	obs.debounce = 30 * time.Millisecond
	obs.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	go obs.serve(ctx)

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	clientCtrl := proto.NewConn(c1)
	serverCtrl := proto.NewConn(c2)

	received := make(chan proto.Msg, 8)
	go func() {
		for {
			m, err := serverCtrl.Recv()
			if err != nil {
				return
			}
			received <- m
		}
	}()

	// Initial connect publishes p1 with Since = 12:00:00Z.
	obs.setControl(clientCtrl)
	select {
	case m := <-received:
		if m.Type != proto.TypeAgents || m.Seq != 1 || len(m.Agents) != 1 ||
			m.Agents[0].Tab != "w1:p1" || m.Agents[0].Since != "2026-12-04T12:00:00Z" {
			t.Fatalf("initial msg = %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial TypeAgents")
	}

	// Simulate transient muxer poll failure while clock advances.
	mu.Lock()
	now = now.Add(10 * time.Second)
	mu.Unlock()
	failing.Store(true)

	// Must NOT publish an empty snapshot during the transient failure.
	select {
	case m := <-received:
		t.Fatalf("unexpected msg during transient muxer failure: %+v", m)
	case <-time.After(120 * time.Millisecond):
	}

	// Muxer recovers with the same state and a title edit so a publish occurs:
	// seq must be 2 (no empty publish happened) and Since must still be 12:00:00Z.
	mu.Lock()
	now = now.Add(10 * time.Second)
	title = "build-v2"
	mu.Unlock()
	failing.Store(false)

	select {
	case m := <-received:
		if m.Seq != 2 {
			t.Fatalf("recovered msg Seq = %d, want 2", m.Seq)
		}
		if len(m.Agents) != 1 || m.Agents[0].Title != "build-v2" {
			t.Fatalf("recovered msg Agents = %+v", m.Agents)
		}
		if m.Agents[0].Since != "2026-12-04T12:00:00Z" {
			t.Fatalf("Since was reset across transient poll failure: got %q, want 2026-12-04T12:00:00Z", m.Agents[0].Since)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for recovered TypeAgents")
	}
}
