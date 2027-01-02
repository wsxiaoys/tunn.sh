package workspace

import (
	"encoding/binary"
	"sync"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer"
)

const stateTimeout = muxer.DefaultSampleBudget

var ctrlFocusTimeout = 3 * time.Second

type ctrlTask struct {
	id        uint64
	wantReply bool
	kind      string // "select", "focus", "blur", "release-size"
	unit      string
	sizeGen   uint64
}

func decodeWindowChange(b []byte) (cols, rows, width, height uint32, ok bool) {
	if len(b) < 16 {
		return 0, 0, 0, 0, false
	}
	return binary.BigEndian.Uint32(b[0:4]),
		binary.BigEndian.Uint32(b[4:8]),
		binary.BigEndian.Uint32(b[8:12]),
		binary.BigEndian.Uint32(b[12:16]),
		true
}

func decodeSSHString(b []byte) (string, bool) {
	if len(b) < 4 {
		return "", false
	}
	n := binary.BigEndian.Uint32(b[0:4])
	if uint64(n) > uint64(len(b)-4) {
		return "", false
	}
	return string(b[4 : 4+n]), true
}

func (s *shellSession) muxQuery(needCwd bool) muxer.Query {
	s.mu.Lock()
	var pid int
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	unit := s.selectedUnit
	s.mu.Unlock()
	return muxer.Query{Shell: s.shell, PID: pid, Unit: unit, NeedCwd: needCwd}
}

func (s *shellSession) enqueueCtrl(task ctrlTask) {
	s.ctrlMu.Lock()
	if s.ctrlClosed {
		s.ctrlMu.Unlock()
		s.sendReply(task.id, task.wantReply, false)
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

func (s *shellSession) stopCtrlWorker() {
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

func (s *shellSession) runCtrlWorker() {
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
				s.sendReply(t.id, t.wantReply, false)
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
		s.sendReply(task.id, task.wantReply, err == nil)
	}
}

func (s *shellSession) focus() error {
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

func (s *shellSession) blur() error {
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

func (s *shellSession) releaseSizeIfGen(gen uint64) error {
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

func (s *shellSession) beginClose() {
	s.mu.Lock()
	s.beginCloseLocked()
	s.mu.Unlock()
}

func (s *shellSession) beginCloseLocked() {
	if s.closing == 0 {
		s.closingDone = make(chan struct{})
	}
	s.closing++
}

func (s *shellSession) endCloseLocked() {
	s.closing--
	if s.closing == 0 && s.closingDone != nil {
		close(s.closingDone)
		s.closingDone = nil
	}
}

func (s *shellSession) tabAction(req muxer.TabRequest) error {
	s.ptmxMu.RLock()
	defer s.ptmxMu.RUnlock()
	if req.Action == "close" {
		s.beginClose()
	}
	ctx, cancel := s.boundedCtx(stateTimeout)
	defer cancel()
	q := s.muxQuery(false)
	var (
		next string
		err  error
	)
	if p := s.srv.resolveMuxerProvider(ctx, q); p != nil && p.Muxer != nil {
		next, err = muxer.DoTabActionOn(ctx, p.Muxer, q, req)
	} else {
		next, err = muxer.DoTabAction(ctx, q, req)
	}
	if err != nil {
		if req.Action == "close" {
			s.mu.Lock()
			s.endCloseLocked()
			s.mu.Unlock()
		}
		return err
	}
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
