package pair

import (
	"context"
	"sync"
	"time"
)

// localLinks keeps links in this process: a map by secret, and a channel the
// claimer waits on, so the TUI and the claimer must share the process.
type localLinks struct {
	mu    sync.Mutex
	links map[string]*Link // secret → link
	now   func() time.Time
}

func newLocalLinks(now func() time.Time) *localLinks {
	return &localLinks{links: map[string]*Link{}, now: now}
}

func (s *localLinks) add(l *Link) {
	s.mu.Lock()
	s.gcLocked()
	s.links[l.Secret] = l
	s.mu.Unlock()
}

func (s *localLinks) gcLocked() {
	now := s.now()
	for secret, l := range s.links {
		if l.done {
			if !l.decidedUntil.IsZero() && now.After(l.decidedUntil) {
				delete(s.links, secret)
			}
			continue
		}
		if now.After(l.Expires) && l.claim == nil {
			l.done = true
			delete(s.links, secret)
		}
	}
}

func (s *localLinks) get(roomID, secret string) (*Link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	l, ok := s.links[secret]
	if !ok || l.Room != roomID {
		return nil, ErrInvalid
	}
	if !l.done && s.now().After(l.Expires) {
		return nil, ErrInvalid
	}
	return l, nil
}

func (s *localLinks) claim(ctx context.Context, secret string, c Claim, onPending func(room string)) (room, name string, err error) {
	s.mu.Lock()
	l, ok := s.links[secret]
	if !ok || l.done || l.claim != nil || l.Kind != c.Kind || s.now().After(l.Expires) {
		s.mu.Unlock()
		return "", "", ErrInvalid
	}
	l.claim = &c
	l.result = make(chan Result, 1)
	ch := l.result
	s.mu.Unlock()
	if onPending != nil {
		onPending(l.Room)
	}

	expire := time.NewTimer(time.Until(l.Expires))
	defer expire.Stop()
	select {
	case res := <-ch:
		return l.Room, res.Name, res.Err
	case <-expire.C:
		s.finish(l, Result{Err: ErrInvalid})
		return "", "", ErrInvalid
	case <-ctx.Done():
		s.finish(l, Result{Err: ctx.Err()})
		return "", "", ctx.Err()
	}
}

func (s *localLinks) pending(l *Link) (Claim, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.claim == nil || l.done {
		return Claim{}, false
	}
	return *l.claim, true
}

func (s *localLinks) done(l *Link) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return l.done || (l.claim == nil && s.now().After(l.Expires))
}

func (s *localLinks) state(l *Link) (string, Claim, bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.done {
		if l.hasResult {
			return stateFromResult(l.res)
		}
		return StateExpired, Claim{}, false, ""
	}
	if s.now().After(l.Expires) {
		return StateExpired, Claim{}, false, ""
	}
	if l.claim != nil {
		return StatePending, *l.claim, true, ""
	}
	return StateWaiting, Claim{}, false, ""
}

func (s *localLinks) finish(l *Link, res Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.done {
		return
	}
	l.done = true
	l.hasResult = true
	l.res = res
	l.decidedUntil = s.now().Add(decidedTTL)
	if l.result != nil {
		l.result <- res
	}
}
