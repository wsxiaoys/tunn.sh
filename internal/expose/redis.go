package expose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/redisretry"
)

// RedisLeasePrefix is the key prefix for cross-edge expose route leases.
const RedisLeasePrefix = "tunn:expose:"

// RedisLeaseKey returns the Redis key for hostLabel.
func RedisLeaseKey(hostLabel string) string {
	return RedisLeasePrefix + hostLabel
}

// refreshExposeLeaseScript extends the TTL of KEYS[1] to ARGV[2] seconds only
// when the key still exists and its stored owner_id equals ARGV[1]. This
// prevents a stale edge from renewing or resurrecting another edge's lease or
// a recently deleted lease. Returns 1 if renewed, 0 if missing or owned by
// another registration.
var refreshExposeLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then
  return 0
end
local ok, decoded = pcall(cjson.decode, cur)
if not ok or decoded.owner_id ~= ARGV[1] then
  return 0
end
redis.call('EXPIRE', KEYS[1], ARGV[2])
return 1
`)

// deleteExposeLeaseScript deletes KEYS[1] only if its stored owner_id equals
// ARGV[1], so an unregister or teardown never deletes a newer registration's
// lease. Returns 1 if deleted, 0 otherwise.
var deleteExposeLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then
  return 0
end
local ok, decoded = pcall(cjson.decode, cur)
if ok and decoded.owner_id == ARGV[1] then
  redis.call('DEL', KEYS[1])
  return 1
end
return 0
`)

func redisCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisretry.Timeout)
}

func (r *Registry) leaseTTLSeconds() int {
	secs := int(r.leaseTTL / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs
}

// acquireExposeLeaseScript atomically claims KEYS[1] with payload ARGV[1] and
// TTL ARGV[2] seconds. It succeeds if KEYS[1] does not exist (returning 1), or
// if KEYS[1] decodes cleanly as a JSON lease with matching room_id (lowercased)
// equal to ARGV[3] and member_key equal to ARGV[4] (same-member reconnect
// takeover, returning 2). Otherwise it leaves KEYS[1] untouched and returns 0.
var acquireExposeLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then
  redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
  return 1
end
local ok, decoded = pcall(cjson.decode, cur)
if ok and type(decoded) == 'table' and type(decoded.room_id) == 'string' and type(decoded.member_key) == 'string' then
  if ARGV[3] ~= '' and ARGV[4] ~= '' and string.lower(decoded.room_id) == ARGV[3] and decoded.member_key == ARGV[4] then
    redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
    return 2
  end
end
return 0
`)

// acquireLease atomically claims tunn:expose:<label>, allowing the same
// (room_id, member_key) to take over an existing lease. It reports whether an
// existing Redis lease was overwritten.
func (r *Registry) acquireLease(ctx context.Context, label string, lease Lease) (bool, error) {
	payload, err := json.Marshal(lease)
	if err != nil {
		return false, fmt.Errorf("expose: marshal lease: %w", err)
	}
	res, err := acquireExposeLeaseScript.Run(
		ctx,
		r.redis,
		[]string{RedisLeaseKey(label)},
		payload,
		r.leaseTTLSeconds(),
		strings.ToLower(lease.RoomID),
		lease.MemberKey,
	).Int()
	if err != nil {
		return false, fmt.Errorf("expose: acquire lease: %w", err)
	}
	if res == 0 {
		return false, ErrConflict
	}
	return res == 2, nil
}

// readLease fetches and decodes tunn:expose:<label> from Redis.
func (r *Registry) readLease(ctx context.Context, label string) (Lease, bool, error) {
	b, err := r.redis.Get(ctx, RedisLeaseKey(label)).Bytes()
	if errors.Is(err, redis.Nil) {
		return Lease{}, false, nil
	}
	if err != nil {
		return Lease{}, false, err
	}
	var l Lease
	if err := json.Unmarshal(b, &l); err != nil {
		slog.Warn("expose redis corrupt lease", "host", label, "err", err)
		return Lease{}, false, nil
	}
	return l, true, nil
}

// deleteLease atomically removes tunn:expose:<label> iff its owner_id matches.
func (r *Registry) deleteLease(ctx context.Context, label, ownerToken string) {
	if r.redis == nil || ownerToken == "" {
		return
	}
	if err := deleteExposeLeaseScript.Run(ctx, r.redis, []string{RedisLeaseKey(label)}, ownerToken).Err(); err != nil && !errors.Is(err, redis.Nil) {
		slog.Warn("expose redis delete lease failed", "host", label, "err", err)
	}
}

// deleteLeases atomically removes leases for routes in one pipelined round trip.
func (r *Registry) deleteLeases(ctx context.Context, routes []*Route) {
	if r.redis == nil || len(routes) == 0 {
		return
	}
	_, err := r.redis.Pipelined(ctx, func(p redis.Pipeliner) error {
		for _, rt := range routes {
			if rt.ownerToken == "" {
				continue
			}
			deleteExposeLeaseScript.Eval(ctx, p, []string{RedisLeaseKey(rt.HostLabel)}, rt.ownerToken)
		}
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		slog.Warn("expose redis delete leases failed", "count", len(routes), "err", err)
	}
}

// RefreshLeases renews the Redis TTL for every active local route in a single
// pipeline. If a route's lease expired or was taken over by another owner in
// Redis, that stale local route is evicted and its OnClose callback is invoked.
// Transient Redis errors keep local routes intact and return false.
func (r *Registry) RefreshLeases() bool {
	if r.redis == nil {
		return true
	}
	r.mu.Lock()
	if r.closed || len(r.local) == 0 {
		r.mu.Unlock()
		return true
	}
	held := make([]*Route, 0, len(r.local))
	for _, rt := range r.local {
		held = append(held, rt)
	}
	r.mu.Unlock()

	ctx, cancel := redisCtx()
	defer cancel()
	if err := refreshExposeLeaseScript.Load(ctx, r.redis).Err(); err != nil {
		slog.Warn("expose redis load refresh script failed", "err", err)
		return false
	}
	ttlSecs := r.leaseTTLSeconds()
	cmds := make([]*redis.Cmd, len(held))
	_, err := r.redis.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, rt := range held {
			cmds[i] = refreshExposeLeaseScript.EvalSha(ctx, p, []string{RedisLeaseKey(rt.HostLabel)}, rt.ownerToken, ttlSecs)
		}
		return nil
	})
	if err != nil {
		slog.Warn("expose redis refresh leases failed", "count", len(held), "err", err)
		return false
	}

	var evicted []*Route
	r.mu.Lock()
	for i, rt := range held {
		if n, cerr := cmds[i].Int(); cerr == nil && n == 0 {
			if cur, ok := r.local[rt.HostLabel]; ok && cur == rt {
				delete(r.local, rt.HostLabel)
				evicted = append(evicted, rt)
			}
		}
	}
	r.mu.Unlock()

	for _, rt := range evicted {
		slog.Warn("expose lease lost; tearing down local route", "host", rt.HostLabel, "room", rt.RoomID)
		rt.invokeClose()
	}
	return true
}

func (r *Registry) runRefresh(ctx context.Context) {
	defer r.wg.Done()
	policy := redisretry.Policy{
		Min:    min(time.Second, r.leaseRefresh),
		Max:    r.leaseRefresh,
		Window: r.leaseTTL,
	}
	bo := policy.New()
	failed := false
	for {
		var wait time.Duration
		if failed {
			w, ok := bo.Next()
			if !ok {
				slog.Error("expose redis losing route leases", "window", policy.Window)
				bo.Reset()
				w, _ = bo.Next()
			}
			wait = w
		} else {
			bo.Reset()
			wait = redisretry.Jitter(r.leaseRefresh)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		failed = !r.RefreshLeases()
	}
}
