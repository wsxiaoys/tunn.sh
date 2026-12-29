package push

import (
	"container/list"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

const (
	// DefaultQueueSize bounds queued alerts so APNs latency never stalls a
	// node's control-stream read loop.
	DefaultQueueSize = 256
	// DefaultWorkers bounds concurrent APNs deliveries.
	DefaultWorkers = 4
	// DefaultTokenBurst and DefaultTokenInterval enforce the per-device-token
	// token bucket for alert pushes (burst 5, sustained ~1 per 5s).
	DefaultTokenBurst    = 5
	DefaultTokenInterval = 5 * time.Second
	// DefaultDismissTokenBurst and DefaultDismissTokenInterval enforce a
	// separate per-device-token bucket for silent dismiss pushes so alerts and
	// dismissals cannot starve each other.
	DefaultDismissTokenBurst    = 10
	DefaultDismissTokenInterval = 2 * time.Second
	// DefaultLiveTokenBurst and DefaultLiveTokenInterval enforce a separate
	// per-token bucket for Live Activity / Live Status updates so live updates
	// never starve alerts or dismissals.
	DefaultLiveTokenBurst    = 6
	DefaultLiveTokenInterval = 2 * time.Second
	// DefaultPushTimeout bounds one APNs HTTP request.
	DefaultPushTimeout = 10 * time.Second

	// limiterSweepThreshold caps the per-token limiter map size; stale entries
	// older than limiterStaleAge are evicted when exceeded.
	limiterSweepThreshold = 4096
	limiterStaleAge       = 10 * time.Minute
)

// SenderOptions configures a Sender. Zero values use defaults.
type SenderOptions struct {
	QueueSize    int
	Workers      int
	Rate         rate.Limit
	Burst        int
	DismissRate  rate.Limit
	DismissBurst int
	LiveRate     rate.Limit
	LiveBurst    int
	PushTimeout  time.Duration
	Now          func() time.Time
	OnEvent      func(platform, kind, result string)
}

type sendJob struct {
	ep      Endpoint
	env     *proto.AlertEnvelope
	dismiss *proto.AlertDismiss
	live    *LiveSummary
}

type tokenLimiter struct {
	token string
	lim   *rate.Limiter
	last  time.Time
}

// tokenLimiterLRU tracks per-token rate limiters in a bounded O(1) LRU cache
// capped at cap entries (limiterSweepThreshold).
type tokenLimiterLRU struct {
	cap     int
	entries map[string]*list.Element
	lru     *list.List // front = most recently used, back = least recently used
}

func newTokenLimiterLRU(capacity int) *tokenLimiterLRU {
	if capacity <= 0 {
		capacity = limiterSweepThreshold
	}
	return &tokenLimiterLRU{
		cap:     capacity,
		entries: make(map[string]*list.Element),
		lru:     list.New(),
	}
}

func (c *tokenLimiterLRU) allow(now time.Time, rLim rate.Limit, burst int, token string) bool {
	if el, ok := c.entries[token]; ok {
		tl := el.Value.(*tokenLimiter)
		tl.last = now
		c.lru.MoveToFront(el)
		return tl.lim.AllowN(now, 1)
	}
	// Opportunistically evict stale entries from the tail, then enforce cap.
	for back := c.lru.Back(); back != nil; back = c.lru.Back() {
		tl := back.Value.(*tokenLimiter)
		if c.lru.Len() < c.cap && now.Sub(tl.last) <= limiterStaleAge {
			break
		}
		c.lru.Remove(back)
		delete(c.entries, tl.token)
	}
	tl := &tokenLimiter{
		token: token,
		lim:   rate.NewLimiter(rLim, burst),
		last:  now,
	}
	c.entries[token] = c.lru.PushFront(tl)
	return tl.lim.AllowN(now, 1)
}

func (c *tokenLimiterLRU) len() int { return len(c.entries) }

func (c *tokenLimiterLRU) has(token string) bool {
	_, ok := c.entries[token]
	return ok
}

// Sender wraps a Provider with a bounded worker pool, per-device-token rate
// limiting, drop counting, and stale-token pruning. A nil *Sender is a no-op.
type Sender struct {
	provider         Provider
	registry         store.PushRegistry
	rateLimit        rate.Limit
	burst            int
	dismissRateLimit rate.Limit
	dismissBurst     int
	liveRateLimit    rate.Limit
	liveBurst        int
	pushTimeout      time.Duration
	now              func() time.Time
	onEvent          func(platform, kind, result string)

	queue  chan sendJob
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu              sync.Mutex
	limiters        *tokenLimiterLRU
	dismissLimiters *tokenLimiterLRU
	liveLimiters    *tokenLimiterLRU
	logLim          *rate.Limiter

	queueDropped atomic.Int64
	rateDropped  atomic.Int64
}

// NewSender starts a bounded worker pool backed by provider. If provider is
// nil, it returns nil so callers can treat a nil *Sender as disabled.
func NewSender(provider Provider, reg store.PushRegistry, opts SenderOptions) *Sender {
	if provider == nil {
		return nil
	}
	qSize := opts.QueueSize
	if qSize <= 0 {
		qSize = DefaultQueueSize
	}
	workers := opts.Workers
	if workers <= 0 {
		workers = DefaultWorkers
	}
	rLim := opts.Rate
	if rLim <= 0 {
		rLim = rate.Every(DefaultTokenInterval)
	}
	burst := opts.Burst
	if burst <= 0 {
		burst = DefaultTokenBurst
	}
	dLim := opts.DismissRate
	if dLim <= 0 {
		dLim = rate.Every(DefaultDismissTokenInterval)
	}
	dBurst := opts.DismissBurst
	if dBurst <= 0 {
		dBurst = DefaultDismissTokenBurst
	}
	lLim := opts.LiveRate
	if lLim <= 0 {
		lLim = rate.Every(DefaultLiveTokenInterval)
	}
	lBurst := opts.LiveBurst
	if lBurst <= 0 {
		lBurst = DefaultLiveTokenBurst
	}
	timeout := opts.PushTimeout
	if timeout <= 0 {
		timeout = DefaultPushTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Sender{
		provider:         provider,
		registry:         reg,
		rateLimit:        rLim,
		burst:            burst,
		dismissRateLimit: dLim,
		dismissBurst:     dBurst,
		liveRateLimit:    lLim,
		liveBurst:        lBurst,
		pushTimeout:      timeout,
		now:              nowFn,
		onEvent:          opts.OnEvent,
		queue:            make(chan sendJob, qSize),
		ctx:              ctx,
		cancel:           cancel,
		limiters:         newTokenLimiterLRU(limiterSweepThreshold),
		dismissLimiters:  newTokenLimiterLRU(limiterSweepThreshold),
		liveLimiters:     newTokenLimiterLRU(limiterSweepThreshold),
		logLim:           rate.NewLimiter(rate.Every(10*time.Second), 1),
	}
	for range workers {
		s.wg.Add(1)
		go s.worker()
	}
	return s
}

// Enqueue schedules one alert delivery without blocking. It drops the alert
// (and returns false) if s is nil or closed, the device token's rate bucket is
// exhausted, or the bounded queue is full.
func (s *Sender) Enqueue(ep Endpoint, env *proto.AlertEnvelope) bool {
	if s == nil || s.ctx.Err() != nil || ep.Token == "" {
		return false
	}
	if !s.allowToken(ep.Token) {
		s.rateDropped.Add(1)
		s.emit(ep.Platform, "alert", "rate_dropped")
		s.logDrops()
		return false
	}
	select {
	case s.queue <- sendJob{ep: ep, env: env}:
		return true
	default:
		s.queueDropped.Add(1)
		s.emit(ep.Platform, "alert", "queue_dropped")
		s.logDrops()
		return false
	}
}

// EnqueueDismiss schedules one silent background dismiss delivery without
// blocking. It drops the dismiss (and returns false) if s is nil or closed,
// d is invalid, the device token's dismiss rate bucket is exhausted, or the
// bounded queue is full.
func (s *Sender) EnqueueDismiss(ep Endpoint, d *proto.AlertDismiss) bool {
	if s == nil || s.ctx.Err() != nil || ep.Token == "" || !proto.AlertDismissWithinCap(d) {
		return false
	}
	if !s.allowDismissToken(ep.Token) {
		s.rateDropped.Add(1)
		s.emit(ep.Platform, "dismiss", "rate_dropped")
		s.logDrops()
		return false
	}
	select {
	case s.queue <- sendJob{ep: ep, dismiss: d}:
		return true
	default:
		s.queueDropped.Add(1)
		s.emit(ep.Platform, "dismiss", "queue_dropped")
		s.logDrops()
		return false
	}
}

// EnqueueLive schedules one desensitized live summary delivery without
// blocking. It uses its own per-token rate bucket so live updates never starve
// alerts or dismissals.
func (s *Sender) EnqueueLive(ep Endpoint, summary LiveSummary) bool {
	if s == nil || s.ctx.Err() != nil || ep.Token == "" || !validLiveEvent(summary.Event) {
		return false
	}
	if !s.allowLiveToken(ep.Token) {
		s.rateDropped.Add(1)
		s.emit(ep.Platform, "live", "rate_dropped")
		s.logDrops()
		return false
	}
	cp := summary
	select {
	case s.queue <- sendJob{ep: ep, live: &cp}:
		return true
	default:
		s.queueDropped.Add(1)
		s.emit(ep.Platform, "live", "queue_dropped")
		s.logDrops()
		return false
	}
}

// Close stops the worker pool and waits for in-flight deliveries to return.
func (s *Sender) Close() {
	if s == nil {
		return
	}
	s.cancel()
	s.wg.Wait()
}

// Dropped returns the cumulative counts of alerts dropped by the bounded queue
// and by the per-token rate limiter.
func (s *Sender) Dropped() (queueDrops, rateDrops int64) {
	if s == nil {
		return 0, 0
	}
	return s.queueDropped.Load(), s.rateDropped.Load()
}

func (s *Sender) allowToken(token string) bool {
	return s.allowTokenWith(s.limiters, s.rateLimit, s.burst, token)
}

func (s *Sender) allowDismissToken(token string) bool {
	return s.allowTokenWith(s.dismissLimiters, s.dismissRateLimit, s.dismissBurst, token)
}

func (s *Sender) allowLiveToken(token string) bool {
	return s.allowTokenWith(s.liveLimiters, s.liveRateLimit, s.liveBurst, token)
}

func (s *Sender) allowTokenWith(limiters *tokenLimiterLRU, rLim rate.Limit, burst int, token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return limiters.allow(s.now(), rLim, burst, token)
}

func (s *Sender) logDrops() {
	if s.logLim.Allow() {
		q, r := s.Dropped()
		slog.Warn("push alerts dropped", "total_dropped", q+r, "queue_dropped", q, "rate_dropped", r)
	}
}

func (s *Sender) worker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case job := <-s.queue:
			s.deliver(job)
		}
	}
}

func (s *Sender) emit(platform, kind, result string) {
	if s.onEvent != nil {
		s.onEvent(platform, kind, result)
	}
}

func (s *Sender) deliver(job sendJob) {
	ctx, cancel := context.WithTimeout(s.ctx, s.pushTimeout)
	defer cancel()

	var (
		kind string
		err  error
	)
	switch {
	case job.live != nil:
		kind = "live"
		err = s.provider.PushLive(ctx, job.ep, *job.live)
	case job.dismiss != nil:
		kind = "dismiss"
		err = s.provider.Dismiss(ctx, job.ep, job.dismiss)
	default:
		kind = "alert"
		err = s.provider.Push(ctx, job.ep, job.env)
	}
	if err == nil {
		s.emit(job.ep.Platform, kind, "ok")
		return
	}
	if errors.Is(err, ErrBadToken) {
		s.emit(job.ep.Platform, kind, "bad_token")
		if s.registry != nil {
			s.pruneIfUnchanged(job.ep)
		}
	} else {
		s.emit(job.ep.Platform, kind, "error")
	}
	slog.Warn("push delivery failed", "fp", job.ep.FP, "platform", job.ep.Platform, "err", err)
}

// pruneIfUnchanged clears or deletes the rejected token in tunn:push:<fp> only
// if the stored value still matches ep.Token, avoiding a race against a
// concurrent re-registration. For iOS Live Activity tokens (TokenKindLiveStart
// and TokenKindLiveUpdate), only that specific field is cleared so the device
// push endpoint and opt-in remain intact.
func (s *Sender) pruneIfUnchanged(ep Endpoint) {
	var pruned bool
	err := s.registry.UpdatePushEndpoint(ep.FP, func(cur store.PushEndpoint, found bool) (store.PushEndpoint, store.PushUpdateAction, error) {
		pruned = false
		if !found {
			return store.PushEndpoint{}, store.PushUpdateAbort, nil
		}
		switch ep.TokenKind {
		case TokenKindLiveStart:
			if cur.LiveStartToken != ep.Token {
				return store.PushEndpoint{}, store.PushUpdateAbort, nil
			}
			cur.LiveStartToken = ""
			cur.UpdatedAt = s.now().UTC()
			pruned = true
			return cur, store.PushUpdatePut, nil
		case TokenKindLiveUpdate:
			if cur.LiveUpdateToken != ep.Token {
				return store.PushEndpoint{}, store.PushUpdateAbort, nil
			}
			cur.LiveUpdateToken = ""
			cur.UpdatedAt = s.now().UTC()
			pruned = true
			return cur, store.PushUpdatePut, nil
		default:
			if cur.Token != ep.Token {
				return store.PushEndpoint{}, store.PushUpdateAbort, nil
			}
			pruned = true
			return store.PushEndpoint{}, store.PushUpdateDelete, nil
		}
	})
	if err != nil {
		slog.Warn("push token prune failed", "fp", ep.FP, "platform", ep.Platform, "err", err)
		return
	}
	if pruned {
		if claimer, ok := s.registry.(store.LiveStartClaimer); ok {
			if err := claimer.ReleaseLiveStart(ep.FP); err != nil {
				slog.Warn("push live start claim release failed", "fp", ep.FP, "err", err)
			}
		}
	}
}
