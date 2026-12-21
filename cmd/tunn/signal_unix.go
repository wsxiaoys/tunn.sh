//go:build !windows

package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"

	"tunn.sh/internal/x/link/listener"
)

type resumeGraceSignal struct {
	listener atomic.Pointer[listener.Listener]
	ch       chan os.Signal
	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func newResumeGraceSignal(stderr io.Writer) *resumeGraceSignal {
	s := &resumeGraceSignal{
		ch:     make(chan os.Signal, 1),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	signal.Notify(s.ch, syscall.SIGUSR1)
	go func() {
		defer close(s.done)
		for {
			select {
			case <-s.stopCh:
				return
			case <-s.ch:
				n := s.listener.Load().CloseAllResumeSessions()
				if stderr != nil {
					fmt.Fprintf(stderr, "tunn.sh: SIGUSR1: closed %d resume session(s)\n", n)
				}
			}
		}
	}()
	return s
}

func (s *resumeGraceSignal) attach(l *listener.Listener) {
	if s == nil {
		return
	}
	s.listener.Store(l)
}

func (s *resumeGraceSignal) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		signal.Stop(s.ch)
		close(s.stopCh)
		<-s.done
	})
}

func detachDaemonConsole() {}
