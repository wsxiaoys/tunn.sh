package push

import (
	"context"
	"errors"
	"log"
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
	PushTimeout  time.Duration
	Now          func() time.Time
}

type sendJob struct {
	ep      Endpoint
	env     *proto.AlertEnvelope
	dismiss *proto.AlertDismiss
}

type tokenLimiter struct {
	lim  *rate.Limiter
	last time.Time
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
	pushTimeout      time.Duration
	now              func() time.Time

	queue  chan sendJob
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu              sync.Mutex
	limiters        map[string]*tokenLimiter
	dismissLimiters map[string]*tokenLimiter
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
		pushTimeout:      timeout,
		now:              nowFn,
		queue:            make(chan sendJob, qSize),
		ctx:              ctx,
		cancel:           cancel,
		limiters:         map[string]*tokenLimiter{},
		dismissLimiters:  map[string]*tokenLimiter{},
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
	if s == nil || s.ctx.Err() != nil {
		return false
	}
	if !s.allowToken(ep.Token) {
		s.rateDropped.Add(1)
		s.logDrops()
		return false
	}
	select {
	case s.queue <- sendJob{ep: ep, env: env}:
		return true
	default:
		s.queueDropped.Add(1)
		s.logDrops()
		return false
	}
}

// EnqueueDismiss schedules one silent background dismiss delivery without
// blocking. It drops the dismiss (and returns false) if s is nil or closed,
// d is invalid, the device token's dismiss rate bucket is exhausted, or the
// bounded queue is full.
func (s *Sender) EnqueueDismiss(ep Endpoint, d *proto.AlertDismiss) bool {
	if s == nil || s.ctx.Err() != nil || !proto.AlertDismissWithinCap(d) {
		return false
	}
	if !s.allowDismissToken(ep.Token) {
		s.rateDropped.Add(1)
		s.logDrops()
		return false
	}
	select {
	case s.queue <- sendJob{ep: ep, dismiss: d}:
		return true
	default:
		s.queueDropped.Add(1)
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

func (s *Sender) allowTokenWith(limiters map[string]*tokenLimiter, rLim rate.Limit, burst int, token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	tl, ok := limiters[token]
	if !ok {
		if len(limiters) >= limiterSweepThreshold {
			for k, v := range limiters {
				if now.Sub(v.last) > limiterStaleAge {
					delete(limiters, k)
				}
			}
		}
		tl = &tokenLimiter{lim: rate.NewLimiter(rLim, burst)}
		limiters[token] = tl
	}
	tl.last = now
	return tl.lim.AllowN(now, 1)
}

func (s *Sender) logDrops() {
	if s.logLim.Allow() {
		q, r := s.Dropped()
		log.Printf("push: dropped %d alert(s) (queue=%d rate=%d)", q+r, q, r)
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

func (s *Sender) deliver(job sendJob) {
	ctx, cancel := context.WithTimeout(s.ctx, s.pushTimeout)
	defer cancel()

	var err error
	if job.dismiss != nil {
		err = s.provider.Dismiss(ctx, job.ep, job.dismiss)
	} else {
		err = s.provider.Push(ctx, job.ep, job.env)
	}
	if err == nil {
		return
	}
	if errors.Is(err, ErrBadToken) && s.registry != nil {
		s.pruneIfUnchanged(job.ep.FP, job.ep.Token)
	}
	log.Printf("push: %s: %v", job.ep.FP, err)
}

// pruneIfUnchanged deletes tunn:push:<fp> only if the stored token still
// matches failedToken, avoiding a race against a concurrent re-registration.
func (s *Sender) pruneIfUnchanged(fp, failedToken string) {
	cur, found, err := s.registry.GetPushEndpoint(fp)
	if err != nil || !found {
		return
	}
	if cur.Token != failedToken {
		return
	}
	_ = s.registry.DeletePushEndpoint(fp)
}
