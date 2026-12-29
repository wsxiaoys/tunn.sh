package expose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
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

// RedisRoomExposesKey returns the room-scoped Redis ZSET key indexing active
// expose host labels for roomID (member = <host-label>, score = expires_at
// unix seconds).
func RedisRoomExposesKey(roomID string) string {
	return "tunn:room:" + strings.ToLower(roomID) + ":exposes"
}

// refreshExposeLeaseScript extends the TTL of KEYS[1] to ARGV[2] seconds only
// when the key still exists and its stored owner_id equals ARGV[1], and renews
// the room ZSET index KEYS[2] score and fallback TTL. When KEYS[1] no longer
// exists, it removes the stale member from KEYS[2]. Returns 1 if renewed, 0 if
// missing or owned by another registration.
var refreshExposeLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then
  redis.call('ZREM', KEYS[2], ARGV[3])
  return 0
end
local ok, decoded = pcall(cjson.decode, cur)
if not ok or decoded.owner_id ~= ARGV[1] then
  return 0
end
redis.call('EXPIRE', KEYS[1], ARGV[2])
redis.call('ZADD', KEYS[2], ARGV[4], ARGV[3])
redis.call('EXPIRE', KEYS[2], ARGV[5])
return 1
`)

// deleteExposeLeaseScript deletes KEYS[1] and removes ARGV[2] from KEYS[2]
// only if KEYS[1]'s stored owner_id equals ARGV[1], so an unregister or
// teardown never deletes a newer registration's lease or index entry. If
// KEYS[1] is already gone, it removes any stale member from KEYS[2]. Returns 1
// if deleted, 0 otherwise.
var deleteExposeLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then
  redis.call('ZREM', KEYS[2], ARGV[2])
  return 0
end
local ok, decoded = pcall(cjson.decode, cur)
if ok and decoded.owner_id == ARGV[1] then
  redis.call('DEL', KEYS[1])
  redis.call('ZREM', KEYS[2], ARGV[2])
  return 1
end
return 0
`)

// revokeExposeLeaseScript atomically verifies KEYS[1] belongs to room ARGV[1],
// deletes KEYS[1], and removes ARGV[2] from KEYS[2]. Returns "1:<owner_id>" if
// a matching lease was revoked, or "" otherwise.
var revokeExposeLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then
  redis.call('ZREM', KEYS[2], ARGV[2])
  return ''
end
local ok, decoded = pcall(cjson.decode, cur)
if ok and type(decoded) == 'table' and type(decoded.room_id) == 'string' and string.lower(decoded.room_id) == ARGV[1] then
  redis.call('DEL', KEYS[1])
  redis.call('ZREM', KEYS[2], ARGV[2])
  local owner = ''
  if type(decoded.owner_id) == 'string' then
    owner = decoded.owner_id
  end
  return '1:' .. owner
end
return ''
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

func (r *Registry) roomIndexTTLSeconds() int {
	return 3 * r.leaseTTLSeconds()
}

// acquireExposeLeaseScript atomically claims KEYS[1] with payload ARGV[1] and
// TTL ARGV[2] seconds, and indexes ARGV[5] in room ZSET KEYS[2] with score
// ARGV[6] and fallback TTL ARGV[7]. It succeeds if KEYS[1] does not exist
// (returning 1), or if KEYS[1] decodes cleanly as a JSON lease with matching
// room_id (lowercased) equal to ARGV[3] and member_key equal to ARGV[4]
// (same-member reconnect takeover, returning 2). Otherwise it leaves KEYS[1]
// untouched and returns 0.
var acquireExposeLeaseScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if not cur then
  redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
  redis.call('ZADD', KEYS[2], ARGV[6], ARGV[5])
  redis.call('EXPIRE', KEYS[2], ARGV[7])
  return 1
end
local ok, decoded = pcall(cjson.decode, cur)
if ok and type(decoded) == 'table' and type(decoded.room_id) == 'string' and type(decoded.member_key) == 'string' then
  if ARGV[3] ~= '' and ARGV[4] ~= '' and string.lower(decoded.room_id) == ARGV[3] and decoded.member_key == ARGV[4] then
    redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
    redis.call('ZADD', KEYS[2], ARGV[6], ARGV[5])
    redis.call('EXPIRE', KEYS[2], ARGV[7])
    return 2
  end
end
return 0
`)

// acquireLease atomically claims tunn:expose:<label>, allowing the same
// (room_id, member_key) to take over an existing lease. It reports whether an
// existing Redis lease was overwritten.
func (r *Registry) acquireLease(ctx context.Context, label, name string, lease Lease) (bool, error) {
	payload, err := json.Marshal(lease)
	if err != nil {
		return false, fmt.Errorf("expose: marshal lease: %w", err)
	}
	normRoom := strings.ToLower(lease.RoomID)
	ttlSecs := r.leaseTTLSeconds()
	expiresAt := time.Now().Unix() + int64(ttlSecs)
	res, err := acquireExposeLeaseScript.Run(
		ctx,
		r.redis,
		[]string{RedisLeaseKey(label), RedisRoomExposesKey(normRoom)},
		payload,
		ttlSecs,
		normRoom,
		lease.MemberKey,
		label,
		expiresAt,
		r.roomIndexTTLSeconds(),
	).Int()
	if err != nil {
		return false, fmt.Errorf("expose: acquire lease: %w", err)
	}
	if res == 0 {
		ce := &ConflictError{HostLabel: label, Name: name}
		if existing, ok, rerr := r.readLease(ctx, label); rerr == nil && ok && strings.EqualFold(existing.RoomID, normRoom) {
			ce.MemberKey = existing.MemberKey
		}
		return false, ce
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

// revokeLease atomically removes tunn:expose:<label> and its room index entry
// when the lease belongs to normRoom. Returns (true, ownerToken, nil) if a
// matching lease was deleted.
func (r *Registry) revokeLease(ctx context.Context, normRoom, label string) (bool, string, error) {
	res, err := revokeExposeLeaseScript.Run(
		ctx,
		r.redis,
		[]string{RedisLeaseKey(label), RedisRoomExposesKey(normRoom)},
		normRoom,
		label,
	).Text()
	if err != nil && !errors.Is(err, redis.Nil) {
		return false, "", fmt.Errorf("expose: revoke lease: %w", err)
	}
	owner, ok := strings.CutPrefix(res, "1:")
	if !ok {
		return false, "", nil
	}
	return true, owner, nil
}

// listByRoomRedis prunes expired members from tunn:room:<room-id>:exposes,
// batch-reads active leases via MGET, lazily removes stale members, and
// returns sorted RoomRoute snapshots.
func (r *Registry) listByRoomRedis(ctx context.Context, normRoom string) ([]RoomRoute, error) {
	idxKey := RedisRoomExposesKey(normRoom)
	now := time.Now().Unix()
	if err := r.redis.ZRemRangeByScore(ctx, idxKey, "-inf", strconv.FormatInt(now, 10)).Err(); err != nil {
		return nil, fmt.Errorf("expose: prune room index: %w", err)
	}
	members, err := r.redis.ZRange(ctx, idxKey, 0, -1).Result()
	if err != nil {
		return nil, fmt.Errorf("expose: list room index: %w", err)
	}
	if len(members) == 0 {
		return nil, nil
	}
	keys := make([]string, len(members))
	for i, m := range members {
		keys[i] = RedisLeaseKey(m)
	}
	vals, err := r.redis.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("expose: read room leases: %w", err)
	}

	var (
		out   []RoomRoute
		stale []any
	)
	for i, m := range members {
		if i >= len(vals) || vals[i] == nil {
			stale = append(stale, m)
			continue
		}
		var raw []byte
		switch v := vals[i].(type) {
		case string:
			raw = []byte(v)
		case []byte:
			raw = v
		default:
			stale = append(stale, m)
			continue
		}
		var l Lease
		if err := json.Unmarshal(raw, &l); err != nil {
			slog.Warn("expose redis corrupt lease in room list", "host", m, "err", err)
			stale = append(stale, m)
			continue
		}
		if !strings.EqualFold(l.RoomID, normRoom) {
			stale = append(stale, m)
			continue
		}
		name, ok := ExtractName(m)
		if !ok {
			stale = append(stale, m)
			continue
		}
		out = append(out, RoomRoute{
			HostLabel: m,
			Name:      name,
			Lease:     l,
		})
	}
	if len(stale) > 0 {
		if err := r.redis.ZRem(ctx, idxKey, stale...).Err(); err != nil && !errors.Is(err, redis.Nil) {
			slog.Warn("expose redis prune stale room index members failed", "room", normRoom, "count", len(stale), "err", err)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].HostLabel < out[j].HostLabel
	})
	return out, nil
}

// deleteLease atomically removes tunn:expose:<label> and its room index entry
// iff its owner_id matches.
func (r *Registry) deleteLease(ctx context.Context, roomID, label, ownerToken string) {
	if r.redis == nil || ownerToken == "" {
		return
	}
	if err := deleteExposeLeaseScript.Run(ctx, r.redis, []string{RedisLeaseKey(label), RedisRoomExposesKey(roomID)}, ownerToken, label).Err(); err != nil && !errors.Is(err, redis.Nil) {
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
			deleteExposeLeaseScript.Eval(ctx, p, []string{RedisLeaseKey(rt.HostLabel), RedisRoomExposesKey(rt.RoomID)}, rt.ownerToken, rt.HostLabel)
		}
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		slog.Warn("expose redis delete leases failed", "count", len(routes), "err", err)
	}
}

// RefreshLeases renews the Redis TTL and room ZSET score for every active
// local route in a single pipeline. If a route's lease expired or was taken
// over by another owner in Redis, that stale local route is evicted and its
// OnClose callback is invoked. Transient Redis errors keep local routes intact
// and return false.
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
	idxTTLSecs := r.roomIndexTTLSeconds()
	expiresAt := time.Now().Unix() + int64(ttlSecs)
	cmds := make([]*redis.Cmd, len(held))
	_, err := r.redis.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, rt := range held {
			cmds[i] = refreshExposeLeaseScript.EvalSha(
				ctx,
				p,
				[]string{RedisLeaseKey(rt.HostLabel), RedisRoomExposesKey(rt.RoomID)},
				rt.ownerToken,
				ttlSecs,
				rt.HostLabel,
				expiresAt,
				idxTTLSecs,
			)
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
		rt.invokeClose(CloseReason{})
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
