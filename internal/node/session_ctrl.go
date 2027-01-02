package node

import (
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
)

// stateTimeout bounds one muxer query or action when a provider does not
// declare a larger sampling budget.
const stateTimeout = muxer.DefaultSampleBudget

// Type aliases for muxer wire types used across node packages and tests.
type (
	AgentStatus = muxer.AgentStatus
	Tab         = muxer.Tab
	HarnessInfo = muxer.HarnessInfo
	tabRequest  = muxer.TabRequest
)

type ctrlTask struct {
	req     *ssh.Request
	kind    string // "select", "focus", "blur", "release-size"
	unit    string
	sizeGen uint64
}

// muxQuery builds a muxer.Query from this session's process, shell, and
// currently selected unit, read under s.mu.
func (s *session) muxQuery(needCwd bool) muxer.Query {
	s.mu.Lock()
	var pid int
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	unit := s.selectedUnit
	s.mu.Unlock()
	var shell string
	if s.srv != nil {
		shell = s.srv.shell
	}
	return muxer.Query{Shell: shell, PID: pid, Unit: unit, NeedCwd: needCwd}
}

func (s *session) enqueueCtrl(task ctrlTask) {
	s.ctrlMu.Lock()
	if s.ctrlClosed {
		s.ctrlMu.Unlock()
		if task.req != nil && task.req.WantReply {
			_ = task.req.Reply(false, nil)
		}
		return
	}
	s.ctrlQueue = append(s.ctrlQueue, task)
	if !s.ctrlWorkerStarted {
		s.ctrlWorkerStarted = true
		if s.ctrlCond == nil {
			s.ctrlCond = sync.NewCond(&s.ctrlMu)
		}
		s.ctrlWorkerDone = make(chan struct{})
		go s.runCtrlWorker()
	}
	s.ctrlCond.Signal()
	s.ctrlMu.Unlock()
}

func (s *session) stopCtrlWorker() {
	s.ctrlMu.Lock()
	s.ctrlClosed = true
	if s.ctrlCond != nil {
		s.ctrlCond.Broadcast()
	}
	done := s.ctrlWorkerDone
	s.ctrlMu.Unlock()
	if done != nil {
		<-done
	}
}

func (s *session) runCtrlWorker() {
	defer close(s.ctrlWorkerDone)
	for {
		s.ctrlMu.Lock()
		for len(s.ctrlQueue) == 0 && !s.ctrlClosed {
			s.ctrlCond.Wait()
		}
		if s.ctrlClosed {
			remaining := s.ctrlQueue
			s.ctrlQueue = nil
			s.ctrlMu.Unlock()
			for _, t := range remaining {
				if t.req != nil && t.req.WantReply {
					_ = t.req.Reply(false, nil)
				}
			}
			return
		}
		task := s.ctrlQueue[0]
		s.ctrlQueue = s.ctrlQueue[1:]
		if len(s.ctrlQueue) == 0 {
			s.ctrlQueue = nil
		}
		s.ctrlMu.Unlock()

		var err error
		switch task.kind {
		case "select":
			err = s.tabAction(muxer.TabRequest{Action: "select", ID: task.unit})
		case "focus":
			err = s.focus()
		case "blur":
			err = s.blur()
		case "release-size":
			err = s.releaseSizeIfGen(task.sizeGen)
		}
		if task.req != nil && task.req.WantReply {
			_ = task.req.Reply(err == nil, nil)
		}
	}
}

// ctrlFocusTimeout bounds focus/blur RPCs so a slow muxer core cannot wedge
// the per-session control worker indefinitely.
var ctrlFocusTimeout = 3 * time.Second

func (s *session) focus() error {
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.mu.Lock()
	s.focused = true
	ps := s.proto
	s.mu.Unlock()
	if f, ok := ps.(muxer.ProtoContextFocuser); ok {
		ctx, cancel := s.boundedCtx(ctrlFocusTimeout)
		defer cancel()
		return f.FocusContext(ctx)
	}
	if f, ok := ps.(muxer.ProtoFocuser); ok {
		return f.Focus()
	}
	return nil
}

func (s *session) blur() error {
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.mu.Lock()
	s.focused = false
	ps := s.proto
	s.mu.Unlock()
	if f, ok := ps.(muxer.ProtoContextFocuser); ok {
		ctx, cancel := s.boundedCtx(ctrlFocusTimeout)
		defer cancel()
		return f.BlurContext(ctx)
	}
	if f, ok := ps.(muxer.ProtoFocuser); ok {
		return f.Blur()
	}
	return nil
}

func (s *session) releaseSize() error {
	s.mu.Lock()
	s.keepSize = true
	s.sizeGen++
	gen := s.sizeGen
	s.mu.Unlock()
	return s.releaseSizeIfGen(gen)
}

func (s *session) releaseSizeIfGen(gen uint64) error {
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.mu.Lock()
	if s.sizeGen != gen {
		s.mu.Unlock()
		return nil
	}
	s.keepSize = true
	ps := s.proto
	s.mu.Unlock()
	if r, ok := ps.(muxer.ProtoSizeReleaser); ok {
		return r.ReleaseSize()
	}
	return nil
}

// beginClose marks a tab close in flight so runProto/runAttach waits for its
// retarget decision instead of ending the session on the dying unit's EOF.
// Must be paired with endCloseLocked under s.mu.
func (s *session) beginClose() {
	s.mu.Lock()
	s.beginCloseLocked()
	s.mu.Unlock()
}

// beginCloseLocked is beginClose when the caller already holds s.mu.
func (s *session) beginCloseLocked() {
	if s.closing == 0 {
		s.closingDone = make(chan struct{})
	}
	s.closing++
}

// endCloseLocked finishes one in-flight tab close. Caller must hold s.mu;
// closingDone is closed only after any retarget has been queued so a waking
// pump observes it immediately.
func (s *session) endCloseLocked() {
	s.closing--
	if s.closing == 0 && s.closingDone != nil {
		close(s.closingDone)
		s.closingDone = nil
	}
}

// tabAction drives a tab action on this session's muxer, or fails when there
// is none. Holds ptmxMu across the muxer query so ptmx cannot close underneath.
func (s *session) tabAction(req tabRequest) error {
	s.ptmxMu.RLock()
	defer s.ptmxMu.RUnlock()
	if req.Action == "close" {
		s.beginClose()
	}
	ctx, cancel := s.boundedCtx(stateTimeout)
	defer cancel()
	q := s.muxQuery(false)
	next, err := muxer.DoTabAction(ctx, q, req)
	if err != nil {
		if req.Action == "close" {
			s.mu.Lock()
			s.endCloseLocked()
			s.mu.Unlock()
		}
		return err
	}
	// Resolve any pipe-a-TUI attach retarget BEFORE taking s.mu: RetargetCmd
	// may exec the muxer CLI (bounded by stateTimeout), and s.mu must never be
	// held across external calls. Retarget on select, new, and close because
	// after the first select the child is a single-pane view pinned to one unit.
	var attachCmd string
	if req.Action == "select" || req.Action == "new" || req.Action == "close" {
		s.mu.Lock()
		r := s.attachRetarget
		hasAttachSwitch := s.attachSwitch != nil
		s.mu.Unlock()
		if r != nil && hasAttachSwitch {
			attachCmd = r.RetargetCmd(ctx, q)
		}
	}
	s.mu.Lock()
	prev := s.selectedUnit
	s.selectedUnit = next
	var retarget muxer.ProtoStream
	if next != "" && (req.Action == "select" || ((req.Action == "new" || req.Action == "close") && next != prev)) {
		if s.protoSwitch != nil {
			// Replace any queued target and close the active stream so runProto
			// immediately re-opens on the newly picked, created, or fallback unit.
			select {
			case <-s.protoSwitch:
			default:
			}
			s.protoSwitch <- next
			retarget = s.proto
			s.proto = nil
			s.protoReady = false
		}
	}
	queuedAttach := false
	if attachCmd != "" && s.attachSwitch != nil {
		// Only restart when the resolved attach target actually changed or a
		// restart is already in flight.
		if len(s.attachSwitch) > 0 || attachCmd != s.attachCmd {
			select {
			case <-s.attachSwitch:
			default:
			}
			s.attachSwitch <- attachCmd
			queuedAttach = true
		}
	}
	var terminateChild func()
	if queuedAttach {
		terminateChild = s.prepareChildTerminateLocked()
	}
	if req.Action == "close" {
		s.endCloseLocked()
	}
	s.mu.Unlock()
	if retarget != nil {
		_ = retarget.Close()
	}
	if terminateChild != nil {
		terminateChild()
	}
	return nil
}
