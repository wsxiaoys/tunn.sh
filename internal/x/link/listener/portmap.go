package listener

import (
	"context"
	"sync"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/cand"
	"tunn.sh/internal/x/portmap"
)

// portMapper is the minimal lifecycle interface satisfied by *portmap.Client
// (and mock mappers in unit tests).
type portMapper interface {
	Start(ctx context.Context)
	Refresh()
	NetworkChanged()
	Close() error
}

// portmapState guards the listener's active router port mapping and mapper
// lifecycle. Its mutex is a leaf lock: never held while calling Listener
// callbacks (publish, refreshStatus) or mapper.Close().
type portmapState struct {
	mu     sync.Mutex
	closed bool
	cand   *link.Candidate
	mapper portMapper
	cancel context.CancelFunc
}

func (p *portmapState) candidate() *link.Candidate {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cand == nil {
		return nil
	}
	cp := *p.cand
	return &cp
}

func (p *portmapState) setCandidate(c *link.Candidate) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	if sameCandidate(p.cand, c) {
		return false
	}
	p.cand = c
	return true
}

func (p *portmapState) start(cfg portmap.Config, factory func(portmap.Config) portMapper) {
	var m portMapper
	if factory != nil {
		m = factory(cfg)
	} else {
		m = portmap.New(cfg)
	}
	if m == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.mapper = m
	p.cancel = cancel
	p.mu.Unlock()
	m.Start(ctx)
}

func (p *portmapState) networkChanged() {
	p.mu.Lock()
	p.cand = nil
	m := p.mapper
	p.mu.Unlock()
	if m != nil {
		m.NetworkChanged()
	}
}

func (p *portmapState) close() {
	p.mu.Lock()
	p.closed = true
	cancel := p.cancel
	m := p.mapper
	p.cancel = nil
	p.mapper = nil
	p.cand = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if m != nil {
		_ = m.Close()
	}
}

func (l *Listener) onPortMapChange(m portmap.Mapping) {
	var c *link.Candidate
	if m.Valid() {
		c = cand.SRFLXCandidate(m.External)
	}
	if !l.pm.setCandidate(c) {
		return
	}
	l.publish()
	l.refreshStatus()
}
