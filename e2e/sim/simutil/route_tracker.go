package simutil

import (
	"slices"
	"sync"
	"time"

	"tunn.sh/internal/x/link"
)

// RouteTracker records link.Route updates and supports event-driven waits for
// expected route transitions in simulator harnesses.
type RouteTracker struct {
	mu     sync.Mutex
	routes []link.Route
	notify chan struct{}
}

// NewRouteTracker constructs a RouteTracker.
func NewRouteTracker() *RouteTracker {
	return &RouteTracker{notify: make(chan struct{}, 128)}
}

// Record appends rt to the route history and wakes any waiters.
func (r *RouteTracker) Record(rt link.Route) {
	r.mu.Lock()
	r.routes = append(r.routes, rt)
	r.mu.Unlock()
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

// History returns a snapshot of all recorded routes.
func (r *RouteTracker) History() []link.Route {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.routes)
}

// Current returns the most recently recorded route, or a zero link.Route if none.
func (r *RouteTracker) Current() link.Route {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.routes) == 0 {
		return link.Route{}
	}
	return r.routes[len(r.routes)-1]
}

// Count returns the number of recorded routes.
func (r *RouteTracker) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.routes)
}

// WaitFor waits until a route at index >= afterIdx has a Kind in wantKinds.
func (r *RouteTracker) WaitFor(timeout time.Duration, afterIdx int, wantKinds ...string) (link.Route, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		r.mu.Lock()
		for i := afterIdx; i < len(r.routes); i++ {
			rt := r.routes[i]
			if slices.Contains(wantKinds, rt.Kind) {
				r.mu.Unlock()
				return rt, true
			}
		}
		r.mu.Unlock()
		select {
		case <-r.notify:
		case <-deadline.C:
			return link.Route{}, false
		}
	}
}

// WaitForCurrent waits until the most recently recorded route's Kind is in wantKinds.
func (r *RouteTracker) WaitForCurrent(timeout time.Duration, wantKinds ...string) (link.Route, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		r.mu.Lock()
		if len(r.routes) > 0 {
			cur := r.routes[len(r.routes)-1]
			if slices.Contains(wantKinds, cur.Kind) {
				r.mu.Unlock()
				return cur, true
			}
		}
		r.mu.Unlock()
		select {
		case <-r.notify:
		case <-deadline.C:
			return link.Route{}, false
		}
	}
}
