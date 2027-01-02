package muxer

import "context"

const (
	hubEventQueueSize = 512
	hubSyncQueueSize  = 16
)

// hubEventLoop is the shared bounded event-processing loop used by persistent
// muxer hubs (hcHub and rexHub). Events are buffered up to hubEventQueueSize;
// overflow coalesces into a single refreshCh signal that drains stale events
// and triggers a full refresh. Callers can wait for all queued events to be
// applied via syncEvents.
type hubEventLoop[E any] struct {
	eventCh   chan E
	refreshCh chan struct{}
	syncCh    chan chan struct{}
	done      chan struct{}
}

func newHubEventLoop[E any]() hubEventLoop[E] {
	return hubEventLoop[E]{
		eventCh:   make(chan E, hubEventQueueSize),
		refreshCh: make(chan struct{}, 1),
		syncCh:    make(chan chan struct{}, hubSyncQueueSize),
		done:      make(chan struct{}),
	}
}

// enqueue pushes ev onto the bounded event queue, coalescing into refreshCh on
// overflow so the producer (e.g. a socket readLoop) never blocks.
func (l *hubEventLoop[E]) enqueue(ev E) {
	select {
	case l.eventCh <- ev:
	default:
		select {
		case l.refreshCh <- struct{}{}:
		default:
		}
	}
}

// syncEvents blocks until all events and refreshes queued before this call
// have been processed, or until the loop exits or ctx is cancelled.
func (l *hubEventLoop[E]) syncEvents(ctx context.Context) {
	reply := make(chan struct{})
	select {
	case l.syncCh <- reply:
	case <-l.done:
		return
	case <-ctx.Done():
		return
	}
	select {
	case <-reply:
	case <-l.done:
	case <-ctx.Done():
	}
}

func (l *hubEventLoop[E]) drainEventQueue() {
	for {
		select {
		case <-l.eventCh:
		default:
			return
		}
	}
}

func (l *hubEventLoop[E]) drainQueued(connDone <-chan struct{}, extraCh <-chan struct{}, onExtra func(), onEvent func(E), onRefresh func()) {
	for {
		select {
		case <-connDone:
			return
		default:
		}
		select {
		case <-connDone:
			return
		case <-l.refreshCh:
			l.drainEventQueue()
			onRefresh()
		case ev := <-l.eventCh:
			onEvent(ev)
		default:
			select {
			case <-connDone:
				return
			case <-extraCh:
				if onExtra != nil {
					onExtra()
				}
			default:
				return
			}
		}
	}
}

// run processes events until connDone closes. extraCh and onExtra are optional
// (nil when unused, e.g. for hcHub's creditCh flow-control flush). onExit runs
// before pending sync waiters are released and l.done is closed.
func (l *hubEventLoop[E]) run(
	connDone <-chan struct{},
	extraCh <-chan struct{},
	onExtra func(),
	onEvent func(E),
	onRefresh func(),
	onExit func(),
) {
	defer func() {
		if onExit != nil {
			onExit()
		}
		// Drain any pending sync waiters so callers never block.
		for {
			select {
			case reply := <-l.syncCh:
				close(reply)
			default:
				close(l.done)
				return
			}
		}
	}()

	for {
		select {
		case <-connDone:
			return
		default:
		}
		select {
		case <-connDone:
			return
		case <-extraCh:
			if onExtra != nil {
				onExtra()
			}
		case <-l.refreshCh:
			l.drainEventQueue()
			onRefresh()
		case ev := <-l.eventCh:
			onEvent(ev)
		case reply := <-l.syncCh:
			l.drainQueued(connDone, extraCh, onExtra, onEvent, onRefresh)
			close(reply)
		}
	}
}
