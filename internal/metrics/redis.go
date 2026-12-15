package metrics

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

type redisHook struct {
	m *Metrics
}

// RedisHook returns a go-redis Hook that records operation duration and errors
// (excluding redis.Nil). Returns nil when m is nil.
func (m *Metrics) RedisHook() redis.Hook {
	if m == nil {
		return nil
	}
	return &redisHook{m: m}
}

func (h *redisHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return next(ctx, network, addr)
	}
}

func (h *redisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		start := time.Now()
		err := next(ctx, cmd)
		op := strings.ToLower(strings.TrimSpace(cmd.Name()))
		if op == "" {
			op = "unknown"
		}
		h.m.redisOpDuration.WithLabelValues(op).Observe(time.Since(start).Seconds())
		if err != nil && !errors.Is(err, redis.Nil) {
			h.m.redisErrors.WithLabelValues(op).Inc()
		}
		return err
	}
}

func (h *redisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		start := time.Now()
		err := next(ctx, cmds)
		h.m.redisOpDuration.WithLabelValues("pipeline").Observe(time.Since(start).Seconds())
		if err != nil && !errors.Is(err, redis.Nil) {
			h.m.redisErrors.WithLabelValues("pipeline").Inc()
		}
		return err
	}
}
