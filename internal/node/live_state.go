package node

import (
	"os"
	"sync"
)

// LiveState bridges a running node.Run instance's in-memory runtime state
// (live connection metadata, active inbound sessions, and live PTY sessions)
// to an in-process host such as the unified local daemon supervisor.
// Its zero value is safe for concurrent use; pass one instance via
// Config.LiveState across node restarts.
type LiveState struct {
	mu  sync.RWMutex
	srv *innerServer
	sw  *statusWriter
}

// NewLiveState returns a ready-to-use LiveState handle.
func NewLiveState() *LiveState { return &LiveState{} }

func (l *LiveState) attach(srv *innerServer, sw *statusWriter) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.srv = srv
	l.sw = sw
	l.mu.Unlock()
}

func (l *LiveState) detach(srv *innerServer) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.srv == srv {
		l.srv = nil
		l.sw = nil
	}
	l.mu.Unlock()
}

// Attached reports whether a live node.Run instance is currently attached.
func (l *LiveState) Attached() bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	ok := l.srv != nil
	l.mu.RUnlock()
	return ok
}

// BuildStatus builds a DaemonStatus from static service metadata and the
// attached node's in-memory live status, active inbound sessions, and live
// machine stats without reading $state/daemon.json from disk.
// Returns (DaemonStatus{}, false) when no live node is attached (e.g. node
// stopped or RunNode stubbed in tests).
func (l *LiveState) BuildStatus(cfg Config) (DaemonStatus, bool) {
	if l == nil {
		return DaemonStatus{}, false
	}
	l.mu.RLock()
	srv := l.srv
	sw := l.sw
	l.mu.RUnlock()
	if srv == nil {
		return DaemonStatus{}, false
	}
	if sw == nil {
		sw = srv.status
	}

	st := staticStatus(cfg)
	st.Running = true
	st.PID = os.Getpid()
	if st.Mode == "" {
		st.Mode = "detached"
	}
	if ls, ok := sw.snapshot(); ok {
		applyLiveStatus(&st, ls)
	} else if srv.shell != "" {
		st.Shell = srv.shell
	}
	st.InboundSessions = srv.inboundSessionsSnapshot()
	st.Stats = SampleStats()
	if srv.extHost != nil {
		st.Extensions = srv.extHost.Status()
	}
	return st, true
}

func (l *LiveState) snapshotPTYSessions() []*session {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	srv := l.srv
	l.mu.RUnlock()
	if srv == nil {
		return nil
	}
	return srv.snapshotPTYSessions()
}
