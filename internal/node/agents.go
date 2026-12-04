package node

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"tunn.sh/internal/proto"
)

const (
	// agentSampleInterval is how often the node polls its muxer for agent
	// state changes to publish over the control stream.
	agentSampleInterval = 3 * time.Second
	// agentDebounce coalesces rapid state transitions before publishing a
	// TypeAgents snapshot over the control stream.
	agentDebounce = 400 * time.Millisecond
)

// agentSince tracks when a tab entered its current (state, kind) pair so
// proto.Agent.Since stays stable across unchanged polls.
type agentSince struct {
	state string
	kind  string
	at    time.Time
}

// agentObserver periodically samples the node's muxer tabs, builds the
// filtered proto.Agent snapshot, tracks per-tab since timestamps, and pushes
// TypeAgents messages over the active control stream on initial connect and
// whenever the snapshot changes (debounced).
type agentObserver struct {
	shell    string
	log      io.Writer
	interval time.Duration
	debounce time.Duration
	sample   func(ctx context.Context) ([]Tab, error)
	now      func() time.Time

	ctrlMu sync.Mutex
	ctrl   *proto.Conn

	connectCh chan struct{}

	// Owned exclusively by serve() once running.
	since    map[string]agentSince
	lastSent []proto.Agent
	haveSent bool
	seq      uint64
}

func newAgentObserver(shell string, log io.Writer) *agentObserver {
	o := &agentObserver{
		shell:     shell,
		log:       log,
		interval:  agentSampleInterval,
		debounce:  agentDebounce,
		now:       time.Now,
		connectCh: make(chan struct{}, 1),
		since:     map[string]agentSince{},
	}
	o.sample = func(ctx context.Context) ([]Tab, error) {
		return sampleMuxerTabs(ctx, o.shell)
	}
	return o
}

// sampleMuxerTabs queries the configured muxer's tabs and detects harnesses
// using the existing muxer sampling path. Returns nil, nil when the node has no
// active muxer, and a non-nil error when the muxer command failed so the caller
// skips the snapshot instead of dropping live since timestamps.
func sampleMuxerTabs(ctx context.Context, shell string) ([]Tab, error) {
	q := muxQuery{shell: shell, needCwd: false}
	m := activeMuxer(ctx, q)
	if m == nil {
		return nil, nil
	}
	tabs, _, err := m.Tabs(ctx, q)
	if err != nil {
		return nil, err
	}
	detectTabHarness(ctx, tabs)
	return tabs, nil
}

// setControl attaches the active control stream (or clears it on disconnect).
// Attaching a non-nil stream triggers an immediate initial snapshot send.
func (o *agentObserver) setControl(c *proto.Conn) {
	if o == nil {
		return
	}
	o.ctrlMu.Lock()
	o.ctrl = c
	o.ctrlMu.Unlock()
	if c != nil {
		select {
		case o.connectCh <- struct{}{}:
		default:
		}
	}
}

func (o *agentObserver) control() *proto.Conn {
	o.ctrlMu.Lock()
	defer o.ctrlMu.Unlock()
	return o.ctrl
}

// buildSnapshot converts sampled muxer tabs into the contract's proto.Agent
// slice: every tab with a detected harness OR a non-nil OSC 7501 status
// (including idle). Per-tab since is updated only when state or kind changes.
// AgentStatus.Msg is never included.
func (o *agentObserver) buildSnapshot(tabs []Tab) []proto.Agent {
	now := o.now().UTC()
	out := make([]proto.Agent, 0)
	seen := make(map[string]bool, len(tabs))

	for _, tb := range tabs {
		if tb.Harness == "" && tb.Status == nil {
			continue
		}
		state := "idle"
		kind := ""
		if tb.Status != nil {
			state = tb.Status.State
			if state == "blocked" {
				kind = tb.Status.Kind
			}
		}
		seen[tb.ID] = true
		prev, ok := o.since[tb.ID]
		at := now
		if ok && prev.state == state && prev.kind == kind {
			at = prev.at
		} else {
			o.since[tb.ID] = agentSince{state: state, kind: kind, at: at}
		}
		out = append(out, proto.Agent{
			Tab:            tb.ID,
			Title:          tb.Title,
			Workspace:      tb.Workspace,
			WorkspaceLabel: tb.WorkspaceLabel,
			Harness:        tb.Harness,
			State:          state,
			Kind:           kind,
			Since:          at.Format(time.RFC3339),
		})
	}
	for id := range o.since {
		if !seen[id] {
			delete(o.since, id)
		}
	}
	return out
}

// serve runs the sampling and debounced publishing loop until ctx is cancelled.
func (o *agentObserver) serve(ctx context.Context) {
	if o == nil {
		return
	}
	ticker := time.NewTicker(o.interval)
	defer ticker.Stop()

	var (
		debounceTimer *time.Timer
		debounceC     <-chan time.Time
		pending       []proto.Agent
		hasPending    bool
	)
	stopDebounce := func() {
		if debounceTimer != nil {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceTimer = nil
			debounceC = nil
		}
		hasPending = false
		pending = nil
	}
	defer stopDebounce()

	poll := func() ([]proto.Agent, bool) {
		sctx, cancel := context.WithTimeout(ctx, stateTimeout)
		defer cancel()
		tabs, err := o.sample(sctx)
		if err != nil {
			return nil, false
		}
		return o.buildSnapshot(tabs), true
	}

	send := func(snap []proto.Agent) {
		ctrl := o.control()
		if ctrl == nil {
			return
		}
		if snap == nil {
			snap = []proto.Agent{}
		}
		o.seq++
		if err := ctrl.Send(proto.Msg{
			Type:   proto.TypeAgents,
			Seq:    o.seq,
			Agents: snap,
		}); err != nil {
			if o.log != nil {
				fmt.Fprintf(o.log, "tunn.sh: agents publish: %v\n", err)
			}
			return
		}
		o.lastSent = slices.Clone(snap)
		o.haveSent = true
	}

	for {
		select {
		case <-ctx.Done():
			return

		case <-o.connectCh:
			// New control stream attached: send the initial full snapshot
			// immediately without waiting for debounce. If this poll fails
			// transiently, clear haveSent so the next successful tick sends.
			stopDebounce()
			o.haveSent = false
			if snap, ok := poll(); ok {
				send(snap)
			}

		case <-ticker.C:
			if o.control() == nil {
				continue
			}
			snap, ok := poll()
			if !ok {
				continue
			}
			if o.haveSent && slices.Equal(snap, o.lastSent) {
				// Snapshot reverted to what was last sent: cancel any pending
				// debounced publish.
				stopDebounce()
				continue
			}
			if hasPending && slices.Equal(snap, pending) {
				// Already scheduled to publish this exact snapshot; let the
				// debounce timer fire without pushing it back.
				continue
			}
			pending = snap
			hasPending = true
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(o.debounce)
				debounceC = debounceTimer.C
			} else {
				if !debounceTimer.Stop() {
					select {
					case <-debounceTimer.C:
					default:
					}
				}
				debounceTimer.Reset(o.debounce)
			}

		case <-debounceC:
			debounceTimer = nil
			debounceC = nil
			if !hasPending {
				continue
			}
			snap := pending
			pending = nil
			hasPending = false
			if o.haveSent && slices.Equal(snap, o.lastSent) {
				continue
			}
			send(snap)
		}
	}
}
