package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/redisretry"
)

// Redis is a Store kept in Redis, uncached: every read goes to Redis, so any
// number of instances sharing one Redis see the same rooms.
// An edge reads it through a Cache.
//
// Keys:
//
//	tunn:room:<id>            the room, the same JSON as a room-<id>.json file
//	tunn:key:<normalized key> the id of the room the key belongs to
//	tunn:rooms                hash: room id → the room's revision
//	tunn:push:<fp>            a paired app's PushEndpoint JSON (no TTL)
//	tunn:push:live-start:<fp> cross-edge push-to-start claim (TTL)
//	tunn:oidc:jti:<jti>       cross-edge single-use OIDC JWT replay claim (TTL)
//	tunn:events               the pub/sub channel room.changed is published on
//
// Every mutation runs under WATCH on the room and key-index keys it reads and
// commits the room and the index together in MULTI/EXEC, retrying when
// another instance got there first. So a key belongs to at most one room and
// no room update is lost. The same MULTI/EXEC sets the room's revision to
// the revision it read plus one, mirrors it in tunn:rooms and publishes
// room.changed with it: a change is never committed
// without its event, and a retry after a lost race re-reads the room, so one
// change advances the revision once.
type Redis struct {
	c *redis.Client
	// edgeID names the edge in the room.changed events it publishes, so the
	// edge's mesh can ignore its own.
	edgeID string
	// committed, if set, is told of every room this store commits, at its
	// new revision (closed for CloseRoom): the edge's Cache, which does not
	// hear its own edge's events.
	committed func(r Room, closed bool)
	// roomIDGen overrides randomRoomID in tests.
	roomIDGen func() string
	// now overrides time.Now in tests.
	now func() time.Time
}

func (s *Redis) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

const (
	redisRoomPrefix      = "tunn:room:"
	redisKeyPrefix       = "tunn:key:"
	redisRoomsKey        = "tunn:rooms"
	redisPushPrefix      = "tunn:push:"
	redisLiveStartPrefix = "tunn:push:live-start:"
	redisOIDCJTIPrefix   = "tunn:oidc:jti:"

	// RedisEvents is the pub/sub channel the edges share; the store publishes
	// EventRoomChanged on it, the mesh the node events.
	RedisEvents = "tunn:events"
	// EventRoomChanged is the type of the event announcing a committed
	// change to a room's membership, access or metadata.
	EventRoomChanged = "room.changed"

	// redisMaxAttempts bounds the optimistic retries of one mutation.
	redisMaxAttempts = 32
)

// errRedisContention means a mutation lost its optimistic race
// redisMaxAttempts times in a row.
var errRedisContention = errors.New("store: redis: too many concurrent updates, try again")

func redisRoomKey(id string) string      { return redisRoomPrefix + id }
func redisKeyKey(key string) string      { return redisKeyPrefix + key }
func redisPushKey(fp string) string      { return redisPushPrefix + fp }
func redisLiveStartKey(fp string) string { return redisLiveStartPrefix + fp }
func redisOIDCJTIKey(jti string) string  { return redisOIDCJTIPrefix + jti }

// OpenRedis connects to the Redis at url (redis:// or rediss://) and checks
// that it answers. Its room.changed events name no edge, so every edge
// applies them.
func OpenRedis(url string) (Store, error) {
	c, err := ConnectRedis(url)
	if err != nil {
		return nil, err
	}
	return NewRedis(c, ""), nil
}

// The bounds every Redis call runs under, set on the one client the store,
// the mesh and pair share. go-redis reads a zero in each of these as "use
// the default", not "none" (MaxRetries 0 means 3 retries; zero backoffs
// mean 10 ms / 1 s; a zero ReadTimeout means 5 s), so all are set here and
// nothing is inherited by accident.
const (
	// redisSocketTimeout caps one socket read or write. 5 s is go-redis's
	// own default, kept so the effective read bound does not move.
	redisSocketTimeout = 5 * time.Second
	redisMaxRetries    = 3
	redisMinBackoff    = 10 * time.Millisecond
	redisMaxBackoff    = time.Second
	// redisConnMaxIdleTime reaps a pooled connection once it has been idle
	// this long, so a socket a NAT or a firewall silently dropped after a few
	// idle minutes is not handed to the next caller (go-redis's own default is
	// 30 min, far past the idle timeouts seen on the wire).
	redisConnMaxIdleTime = 2 * time.Minute
)

// ConnectRedis opens a client for the Redis at url (redis:// or rediss://)
// and checks that it answers, so a server sharing one client between the
// store and the live mesh fails fast on an unreachable Redis. The check is
// retried like a store read (readWithRetry), so a connection Redis does not
// answer at boot costs an attempt, not the boot.
//
// Measured envelope (TestConnectRedisSilentConns): the boot survives Redis
// staying silent on two fresh connections (~3.1 s) and exits after the
// third, ~6.6 s of silence; past that the platform's restart is the next
// layer, as observed in production, which exited on two boots in a row.
// That exit read "read tcp …: i/o timeout", but the string does not
// mean the 5 s socket timeout fired: the socket deadline is the earlier of
// the context's and ReadTimeout, so an attempt budget's expiry reads the
// same.
//
// The client honours the caller's context: one socket read or write gives
// up at the earlier of the context's deadline and redisSocketTimeout. That
// bounds an attempt, not the operation — go-redis retries a timed-out read,
// so a blocked operation costs more than one socket timeout (measured 10.0 s
// at a 5 s redisSocketTimeout, with and without ContextTimeoutEnabled; the
// operation bound is redisretry.Timeout). Without ContextTimeoutEnabled
// go-redis hands the socket context.Background(), and only the socket timeout
// would bound it. These settings override any the URL carries.
//
// The connection pool reaps an idle socket after redisConnMaxIdleTime, so a
// pooled connection a NAT or firewall dropped while idle is not handed to the
// next caller. A custom Dialer is deliberately not set: go-redis's default
// dialer already enables TCP keepalive (30 s idle, 5 s interval, 3 probes),
// and setting one would mean re-implementing its TLS branch for a
// rediss:// URL. This is the one client the store, the mesh and pair share,
// so the idle bound covers all three.
func ConnectRedis(url string) (*redis.Client, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opt.ContextTimeoutEnabled = true
	opt.ReadTimeout = redisSocketTimeout
	opt.WriteTimeout = redisSocketTimeout
	opt.MaxRetries = redisMaxRetries
	opt.MinRetryBackoff = redisMinBackoff
	opt.MaxRetryBackoff = redisMaxBackoff
	opt.ConnMaxIdleTime = redisConnMaxIdleTime
	c := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), redisretry.Timeout)
	defer cancel()
	if err := readWithRetry(ctx, func(ctx context.Context) error { return c.Ping(ctx).Err() }); err != nil {
		c.Close()
		return nil, fmt.Errorf("redis: %w", err)
	}
	return c, nil
}

// NewRedis returns the store kept in the Redis behind c; edgeID names this
// edge in the room.changed events it publishes.
func NewRedis(c *redis.Client, edgeID string) *Redis { return &Redis{c: c, edgeID: edgeID} }

// roomChangedEvent is the room.changed message on tunn:events.
type roomChangedEvent struct {
	Type   string `json:"type"`
	Edge   string `json:"edge"`
	Room   string `json:"room"`
	Rev    uint64 `json:"rev"`
	Closed bool   `json:"closed,omitempty"`
}

// publishRoomChanged queues room.changed for room id at rev in p.
func (s *Redis) publishRoomChanged(ctx context.Context, p redis.Pipeliner, id string, rev uint64, closed bool) {
	b, _ := json.Marshal(roomChangedEvent{Type: EventRoomChanged, Edge: s.edgeID, Room: id, Rev: rev, Closed: closed})
	p.Publish(ctx, RedisEvents, b)
}

// Warnings is always empty: rooms are validated as they are written.
func (s *Redis) Warnings() []string { return nil }

// getRoom reads active room id; ErrNoRoom when it does not exist or is closed.
func getRoom(ctx context.Context, c redis.Cmdable, id string) (*Room, error) {
	b, err := c.Get(ctx, redisRoomKey(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNoRoom
	}
	if err != nil {
		return nil, err
	}
	r, err := decodeRedisRoom(id, b)
	if err != nil {
		return nil, err
	}
	if r.ClosedAt != nil {
		return nil, ErrNoRoom
	}
	return r, nil
}

// decodeRedisRoom decodes the tunn:room:<id> value b.
func decodeRedisRoom(id string, b []byte) (*Room, error) {
	var r Room
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("room %s: %w", id, err)
	}
	return &r, nil
}

// keyRoom returns the id of the room key belongs to, or "".
func keyRoom(ctx context.Context, c redis.Cmdable, key string) (string, error) {
	id, err := c.Get(ctx, redisKeyKey(key)).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return id, err
}

// setRoom queues writing r in a transaction.
func setRoom(ctx context.Context, p redis.Pipeliner, r *Room) error {
	b, err := encodeRoom(r)
	if err != nil {
		return err
	}
	p.Set(ctx, redisRoomKey(r.ID), b, 0)
	return nil
}

// txn runs fn under WATCH keys until its MULTI/EXEC commits, fn returns an
// error, or redisMaxAttempts is reached.
func (s *Redis) txn(ctx context.Context, fn func(*redis.Tx) error, keys ...string) error {
	for range redisMaxAttempts {
		err := s.c.Watch(ctx, fn, keys...)
		if !errors.Is(err, redis.TxFailedErr) {
			return err
		}
	}
	return errRedisContention
}

// commitRoom commits r, as read under WATCH and changed, in one MULTI/EXEC:
// r.Rev advances by one from the read revision (a new room's is 0), and the
// room, its tunn:rooms entry and its room.changed event go together;
// claim/release add and remove keys from the key index, and dropPush deletes
// orphaned push endpoints and live-start claims for removed/retyped apps.
func (s *Redis) commitRoom(ctx context.Context, tx *redis.Tx, r *Room, claim, release, dropPush []string) error {
	r.Rev++
	_, err := tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
		if err := setRoom(ctx, p, r); err != nil {
			return err
		}
		for _, k := range release {
			p.Del(ctx, redisKeyKey(k))
		}
		for _, k := range claim {
			p.Set(ctx, redisKeyKey(k), r.ID, 0)
		}
		delPushKeys(ctx, p, dropPush)
		p.HSet(ctx, redisRoomsKey, r.ID, r.Rev)
		s.publishRoomChanged(ctx, p, r.ID, r.Rev, false)
		return nil
	})
	if err == nil && s.committed != nil {
		s.committed(*r, false)
	}
	return err
}

// delPushKeys queues deleting push endpoint and live-start claim keys for fps.
func delPushKeys(ctx context.Context, p redis.Pipeliner, fps []string) {
	for _, fp := range fps {
		if fp != "" {
			p.Del(ctx, redisPushKey(fp), redisLiveStartKey(fp))
		}
	}
}

// devicePushFP returns d's fingerprint for push cleanup when non-empty.
func devicePushFP(d Device) []string {
	if fp := d.Fingerprint(); fp != "" {
		return []string{fp}
	}
	return nil
}

func redisCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisretry.Timeout)
}

// A store read is retried when Redis did not answer, shaped after LiveKit's
// signal relay (ConnectAttempts 3, a per-attempt budget that grows with the
// attempt): each attempt gets its own timeout, so a dead pooled connection
// costs one attempt, not the client's 5 s socket timeout, and the next
// attempt can take a fresh one. The delay between attempts is fully
// jittered (LiveKit's has none) so edges do not retry in lockstep. All
// attempts and delays fit well inside redisretry.Timeout.
var readAttemptTimeouts = [...]time.Duration{time.Second, 2 * time.Second, 3 * time.Second}

// readRetryDelay caps the jittered delay before the second attempt; it
// doubles for each later one.
const readRetryDelay = 250 * time.Millisecond

// readWithRetry runs read, an idempotent read, until it returns an answer,
// each attempt bounded by both its readAttemptTimeouts entry and ctx. It
// retries only when Redis did not answer (retryableRead) and returns at once
// when ctx is done; the last attempt's error is returned.
func readWithRetry(ctx context.Context, read func(context.Context) error) error {
	var err error
	for i, timeout := range readAttemptTimeouts {
		if i > 0 {
			t := time.NewTimer(rand.N(readRetryDelay << (i - 1)))
			select {
			case <-ctx.Done():
				t.Stop()
				return err
			case <-t.C:
			}
		}
		attempt, cancel := context.WithTimeout(ctx, timeout)
		err = read(attempt)
		attemptExpired := attempt.Err() != nil
		cancel()
		if err == nil || ctx.Err() != nil {
			return err
		}
		if !attemptExpired && !retryableRead(err) {
			return err
		}
	}
	return err
}

// retryableRead reports whether err means Redis did not answer: a network
// error or timeout, a dropped or refused connection, or ErrUnavailable. A
// miss, a decode error or an error reply (auth, config) is an answer.
func retryableRead(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, ErrUnavailable)
}

// unavailable wraps a failed Redis read as ErrUnavailable.
func unavailable(err error) error { return fmt.Errorf("%w (%v)", ErrUnavailable, err) }

func (s *Redis) lookupRoomRaw(key string) (*Room, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var r *Room
	err := readWithRetry(ctx, func(ctx context.Context) error {
		r = nil
		id, err := keyRoom(ctx, s.c, key)
		if err != nil || id == "" {
			return err
		}
		r, err = getRoom(ctx, s.c, id)
		return err
	})
	if errors.Is(err, ErrNoRoom) || (err == nil && r == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, unavailable(err)
	}
	return r, nil
}

// Lookup finds the room and membership for key.
func (s *Redis) Lookup(key string) (LookupResult, bool, error) {
	r, err := s.lookupRoomRaw(key)
	if err != nil || r == nil {
		return LookupResult{}, false, err
	}
	res, ok := lookupInRoom(*r, key, s.nowTime())
	if !ok {
		return LookupResult{}, false, nil
	}
	return res, true, nil
}

func (s *Redis) roomRaw(id string) (Room, bool, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var r *Room
	err := readWithRetry(ctx, func(ctx context.Context) (err error) {
		r, err = getRoom(ctx, s.c, id)
		return err
	})
	if errors.Is(err, ErrNoRoom) {
		return Room{}, false, nil
	}
	if err != nil {
		return Room{}, false, unavailable(err)
	}
	return *r, true, nil
}

// Room returns a snapshot of room id.
func (s *Redis) Room(id string) (Room, bool, error) {
	r, ok, err := s.roomRaw(id)
	if err != nil || !ok {
		return Room{}, false, err
	}
	filtered, _ := r.filterExpiredNodes(s.nowTime())
	return filtered, true, nil
}

// errRoomIDTaken asks CreateRoom to pick another random id.
var errRoomIDTaken = errors.New("room id taken")

// writeRoom runs a room mutation in the Redis store: under WATCH on watch, it
// loads roomID, prunes expired nodes, resolves lookupKey's owner in the key
// index, lets fn change the room, merges deltas safely, and commits the room
// and merged delta in one MULTI/EXEC (which advances the revision and publishes
// room.changed). lookupKey is "" for operations that do not touch the key
// index. A changed:false merged delta commits nothing.
func writeRoom[T any](s *Redis, ctx context.Context, roomID, lookupKey string, fn func(r *Room, keyOwner string) (T, roomDelta, error), watch ...string) (T, error) {
	return writeRoomWithPrune(s, ctx, roomID, lookupKey, func(r *Room, keyOwner string, _ []Node) (T, roomDelta, error) {
		return fn(r, keyOwner)
	}, watch...)
}

type redisPruneResult struct {
	pruned      []Node
	keyReleased bool
}

// pruneExpiredNodesCtx runs expired-node pruning on roomID through commitRoom.
// When checkKey is non-empty, keyReleased reports whether checkKey is absent
// from roomID after pruning (either released by this prune or already gone).
func (s *Redis) pruneExpiredNodesCtx(ctx context.Context, roomID, checkKey string) (redisPruneResult, error) {
	return writeRoomWithPrune(s, ctx, roomID, "", func(r *Room, _ string, pruned []Node) (redisPruneResult, roomDelta, error) {
		return redisPruneResult{
			pruned:      pruned,
			keyReleased: checkKey != "" && !r.HasKey(checkKey),
		}, roomDelta{}, nil
	}, redisRoomKey(roomID))
}

// tryPruneForeignOwner prunes expired nodes in ownerID via commitRoom at most
// once per ownerID on the cold cross-room collision path, returning true when
// key is no longer owned by ownerID (including when ownerID was closed
// concurrently) so the caller may retry its transaction.
func (s *Redis) tryPruneForeignOwner(ctx context.Context, attempted *map[string]struct{}, ownerID, key string) (bool, error) {
	if ownerID == "" {
		return false, nil
	}
	if *attempted != nil {
		if _, seen := (*attempted)[ownerID]; seen || len(*attempted) >= redisMaxAttempts {
			return false, nil
		}
	} else {
		*attempted = make(map[string]struct{}, 1)
	}
	(*attempted)[ownerID] = struct{}{}
	res, err := s.pruneExpiredNodesCtx(ctx, ownerID, key)
	if errors.Is(err, ErrNoRoom) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return res.keyReleased, nil
}

func writeRoomWithPrune[T any](s *Redis, ctx context.Context, roomID, lookupKey string, fn func(r *Room, keyOwner string, pruned []Node) (T, roomDelta, error), watch ...string) (T, error) {
	var out, zero T
	var prunedOwners map[string]struct{}
	for {
		var foreignOwner string
		err := s.txn(ctx, func(tx *redis.Tx) error {
			foreignOwner = ""
			r, err := getRoom(ctx, tx, roomID)
			if err != nil {
				return err
			}
			keyOwner := ""
			if lookupKey != "" {
				if keyOwner, err = keyRoom(ctx, tx, lookupKey); err != nil {
					return err
				}
			}
			pruned, pruneDelta := r.pruneExpiredNodes(s.nowTime())
			if lookupKey != "" && slices.Contains(pruneDelta.release, lookupKey) {
				keyOwner = ""
			}
			var fnDelta roomDelta
			if out, fnDelta, err = fn(r, keyOwner, pruned); err != nil {
				if errors.Is(err, ErrKeyTaken) && keyOwner != "" && keyOwner != roomID {
					foreignOwner = keyOwner
				}
				return err
			}
			delta := mergeRoomDeltas(pruneDelta, fnDelta)
			if !delta.changed {
				return nil
			}
			return s.commitRoom(ctx, tx, r, delta.claim, delta.release, delta.dropPush)
		}, watch...)
		if errors.Is(err, ErrKeyTaken) && foreignOwner != "" {
			retry, pruneErr := s.tryPruneForeignOwner(ctx, &prunedOwners, foreignOwner, lookupKey)
			if pruneErr != nil {
				return zero, pruneErr
			}
			if retry {
				continue
			}
		}
		if err != nil {
			return zero, err
		}
		return out, nil
	}
}

func (s *Redis) nextRoomID() string {
	if s.roomIDGen != nil {
		return s.roomIDGen()
	}
	return randomRoomID()
}

// CreateRoom creates a new room with keyLine as its first device, named
// after the key comment if there is one.
func (s *Redis) CreateRoom(keyLine string) (Room, error) {
	return s.CreateRoomWithName(keyLine, "")
}

// CreateRoomWithName creates a new room with keyLine as its first device.
// When deviceName is non-empty, it is validated and used as the first device's
// name in the same atomic transaction (Rev == 1).
func (s *Redis) CreateRoomWithName(keyLine, deviceName string) (Room, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Room{}, err
	}
	if deviceName != "" {
		if err := validateName(deviceName); err != nil {
			return Room{}, err
		}
	}
	comment := KeyComment(keyLine)
	ctx, cancel := redisCtx()
	defer cancel()
	var prunedOwners map[string]struct{}
	var id string
	for attempts := 0; attempts < maxRoomIDAttempts; {
		if id == "" {
			id = s.nextRoomID()
		}
		var r Room
		var foreignOwner string
		err := s.txn(ctx, func(tx *redis.Tx) error {
			foreignOwner = ""
			if owner, err := keyRoom(ctx, tx, key); err != nil {
				return err
			} else if owner != "" {
				foreignOwner = owner
				return ErrRoomCreated
			}
			if n, err := tx.Exists(ctx, redisRoomKey(id)).Result(); err != nil {
				return err
			} else if n > 0 {
				return errRoomIDTaken
			}
			r = newRoom(id, key, comment, deviceName, s.nowTime().UTC())
			return s.commitRoom(ctx, tx, &r, []string{key}, nil, nil)
		}, redisKeyKey(key), redisRoomKey(id))
		if errors.Is(err, errRoomIDTaken) {
			id = ""
			attempts++
			continue
		}
		if errors.Is(err, ErrRoomCreated) && foreignOwner != "" {
			retry, pruneErr := s.tryPruneForeignOwner(ctx, &prunedOwners, foreignOwner, key)
			if pruneErr != nil {
				return Room{}, pruneErr
			}
			if retry {
				continue
			}
		}
		if err != nil {
			return Room{}, err
		}
		return r, nil
	}
	return Room{}, fmt.Errorf("store: could not allocate unique room id after %d attempts", maxRoomIDAttempts)
}

// AddDevice authorizes a device key in room.
func (s *Redis) AddDevice(roomID, keyLine, name string) (Device, error) {
	in, err := prepareAddDevice(keyLine, name)
	if err != nil {
		return Device{}, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, in.key, func(r *Room, keyOwner string) (Device, roomDelta, error) {
		return r.addDevice(in, keyOwner, s.nowTime().UTC())
	}, redisRoomKey(roomID), redisKeyKey(in.key))
}

// EnrollDevice authorizes a device key from a pairing/invite claim in room.
// label is normalized as a base name (defaulting to "device") and suffixed on
// collision. Re-enrolling a key that is already a device of room is a no-op.
func (s *Redis) EnrollDevice(roomID, keyLine, label string) (Device, error) {
	in, err := prepareEnrollDevice(keyLine, label)
	if err != nil {
		return Device{}, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, in.key, func(r *Room, keyOwner string) (Device, roomDelta, error) {
		return r.enrollDevice(in, keyOwner, s.nowTime().UTC())
	}, redisRoomKey(roomID), redisKeyKey(in.key))
}

// RenameDevice renames the device called name (and the same key's node entry,
// if present) to newName.
func (s *Redis) RenameDevice(roomID, name, newName string) (Device, error) {
	if err := validateName(newName); err != nil {
		return Device{}, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (Device, roomDelta, error) {
		return r.renameDevice(name, newName)
	}, redisRoomKey(roomID))
}

// RemoveDevice revokes the device called name. The last device cannot be
// removed (close the room instead).
func (s *Redis) RemoveDevice(roomID, name string) (Device, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (Device, roomDelta, error) {
		return r.removeDevice(name)
	}, redisRoomKey(roomID))
}

// AddNode authorizes a node key in room.
func (s *Redis) AddNode(roomID, keyLine, name string) (Node, error) {
	return s.AddNodeWithOptions(roomID, keyLine, AddNodeOptions{Name: name})
}

// AddNodeWithOptions atomically authorizes a node key in room with optional
// name and restricted flag in a single transaction.
func (s *Redis) AddNodeWithOptions(roomID, keyLine string, opts AddNodeOptions) (Node, error) {
	in, err := prepareAddNodeWithOptions(keyLine, opts)
	if err != nil {
		return Node{}, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, in.key, func(r *Room, keyOwner string) (Node, roomDelta, error) {
		return r.addNode(in, keyOwner, s.nowTime().UTC())
	}, redisRoomKey(roomID), redisKeyKey(in.key))
}

// UpdateNode renames the node called name (and the same key's device entry,
// if present) to newName.
func (s *Redis) UpdateNode(roomID, name, newName string) (Node, error) {
	if err := validateName(newName); err != nil {
		return Node{}, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.updateNode(name, newName)
	}, redisRoomKey(roomID))
}

// EditNode atomically applies any combination of rename and restricted toggle
// to the node called name. A true no-op does not bump Room.Rev.
func (s *Redis) EditNode(roomID, name string, opts EditNodeOptions) (EditNodeResult, error) {
	if opts.NewName != nil && *opts.NewName != name {
		if err := validateName(*opts.NewName); err != nil {
			return EditNodeResult{}, err
		}
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (EditNodeResult, roomDelta, error) {
		return r.editNode(name, opts)
	}, redisRoomKey(roomID))
}

// SetNodeRestricted sets whether the node called name is restricted from
// reaching other nodes in the room.
func (s *Redis) SetNodeRestricted(roomID, name string, restricted bool) (Node, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.setNodeRestricted(name, restricted)
	}, redisRoomKey(roomID))
}

// SetNodeHostKey persists the node's SSH host key (authorized_keys format)
// keyed by its normalized auth key. Re-setting the same value is a no-op that
// does not commit or advance Room.Rev.
func (s *Redis) SetNodeHostKey(roomID, key, hostKey string) (Node, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.setNodeHostKey(key, hostKey)
	}, redisRoomKey(roomID))
}

// RotateNodeKey atomically replaces a node's auth key from oldKey to newKey
// and updates the tunn:key:* index in the same MULTI/EXEC transaction.
func (s *Redis) RotateNodeKey(roomID, oldKey, newKey string) (Node, error) {
	in, err := prepareRotateNodeKey(oldKey, newKey)
	if err != nil {
		return Node{}, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	watch := []string{redisRoomKey(roomID), redisKeyKey(in.newKey)}
	if in.oldKey != in.newKey {
		watch = append(watch, redisKeyKey(in.oldKey))
	}
	return writeRoom(s, ctx, roomID, in.newKey, func(r *Room, keyOwner string) (Node, roomDelta, error) {
		return r.rotateNodeKey(in, keyOwner)
	}, watch...)
}

// RemoveNode revokes the node called name.
func (s *Redis) RemoveNode(roomID, name string) (Node, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.removeNode(name)
	}, redisRoomKey(roomID))
}

// EnrollNode enrolls keyLine as a node of roomID according to opts.
// If keyLine is already a node of roomID, its existing record is returned
// unchanged. When opts.RotateMatchingHostKey is set and opts.HostKey matches
// keyLine, a unique existing node in roomID with that HostKey is rotated
// in-place to keyLine. When opts.ExpectedRev > 0, enrollment fails with
// ErrRevMismatch unless the room is at opts.ExpectedRev.
func (s *Redis) EnrollNode(roomID, keyLine string, opts EnrollNodeOptions) (EnrollNodeResult, error) {
	in, err := prepareEnrollNode(keyLine, opts)
	if err != nil {
		return EnrollNodeResult{}, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, in.key, func(r *Room, keyOwner string) (EnrollNodeResult, roomDelta, error) {
		return r.enrollNodeAtRev(in, opts.ExpectedRev, keyOwner, s.nowTime().UTC())
	}, redisRoomKey(roomID), redisKeyKey(in.key))
}

// PruneExpiredNodes physically removes expired nodes from roomID and releases
// their non-device tunn:key:<pubkey> entries. It is idempotent and only
// advances Room.Rev when at least one node is pruned.
func (s *Redis) PruneExpiredNodes(roomID string) ([]Node, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	res, err := s.pruneExpiredNodesCtx(ctx, roomID, "")
	if err != nil {
		return nil, err
	}
	return res.pruned, nil
}

// EnsureOIDCRule idempotently ensures rule exists in roomID's OIDC trust rules.
// If an identical rule (same Issuer and Claims) is already present, it commits
// nothing and does not advance Room.Rev.
func (s *Redis) EnsureOIDCRule(roomID string, rule OIDCRule) error {
	in, err := prepareOIDCRule(rule, s.nowTime().UTC())
	if err != nil {
		return err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	_, err = writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (struct{}, roomDelta, error) {
		delta, err := r.ensureOIDCRule(in)
		return struct{}{}, delta, err
	}, redisRoomKey(roomID))
	return err
}

// AddOIDCRule strictly adds rule to roomID's OIDC trust rules, validating Name
// and Issuer and rejecting duplicate rule names with ErrNameTaken.
func (s *Redis) AddOIDCRule(roomID string, rule OIDCRule) (OIDCRule, error) {
	in, err := prepareAddOIDCRule(rule, s.nowTime().UTC())
	if err != nil {
		return OIDCRule{}, err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (OIDCRule, roomDelta, error) {
		return r.addOIDCRule(in)
	}, redisRoomKey(roomID))
}

// RemoveOIDCRule removes the OIDC trust rule named name from roomID, returning
// ErrNoMember if absent.
func (s *Redis) RemoveOIDCRule(roomID, name string) (OIDCRule, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	return writeRoom(s, ctx, roomID, "", func(r *Room, _ string) (OIDCRule, roomDelta, error) {
		return r.removeOIDCRule(name)
	}, redisRoomKey(roomID))
}

// ClaimOIDCJTI atomically claims jti across edges via SET NX PX for ttl.
// Returns true if this edge won the claim.
func (s *Redis) ClaimOIDCJTI(jti string, ttl time.Duration) (bool, error) {
	if jti == "" || ttl <= 0 {
		return false, errors.New("store: invalid oidc jti claim")
	}
	ctx, cancel := redisCtx()
	defer cancel()
	ok, err := s.c.SetNX(ctx, redisOIDCJTIKey(jti), "1", ttl).Result()
	if err != nil {
		return false, unavailable(err)
	}
	return ok, nil
}

// ReleaseOIDCJTI deletes an active jti claim so a caller may retry after a
// transient enrollment failure.
func (s *Redis) ReleaseOIDCJTI(jti string) error {
	if jti == "" {
		return nil
	}
	ctx, cancel := redisCtx()
	defer cancel()
	if err := s.c.Del(ctx, redisOIDCJTIKey(jti)).Err(); err != nil {
		return unavailable(err)
	}
	return nil
}

// CloseRoom tombstones a room and frees all of its keys; the closed room is
// returned at the revision of its close. The tombstone stays at
// tunn:room:<id> so CreateRoom never reuses the ID.
func (s *Redis) CloseRoom(roomID string) (Room, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var closed Room
	err := s.txn(ctx, func(tx *redis.Tx) error {
		r, err := getRoom(ctx, tx, roomID)
		if err != nil {
			return err
		}
		var tombstone Room
		var delta roomDelta
		closed, tombstone, delta = r.close(s.nowTime().UTC())
		_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			if err := setRoom(ctx, p, &tombstone); err != nil {
				return err
			}
			for _, k := range delta.release {
				p.Del(ctx, redisKeyKey(k))
			}
			delPushKeys(ctx, p, delta.dropPush)
			p.HDel(ctx, redisRoomsKey, roomID)
			s.publishRoomChanged(ctx, p, roomID, closed.Rev, true)
			return nil
		})
		if err == nil && s.committed != nil {
			s.committed(closed, true)
		}
		return err
	}, redisRoomKey(roomID))
	if err != nil {
		return Room{}, err
	}
	return closed, nil
}

// PutPushEndpoint stores a paired app's push endpoint under tunn:push:<fp>
// with no expiration.
func (s *Redis) PutPushEndpoint(ep PushEndpoint) error {
	if ep.FP == "" {
		return errors.New("store: push endpoint missing fingerprint")
	}
	b, err := json.Marshal(ep)
	if err != nil {
		return err
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return s.c.Set(ctx, redisPushKey(ep.FP), b, 0).Err()
}

// GetPushEndpoint reads the push endpoint for fp. A missing key returns
// ok=false and a nil error.
func (s *Redis) GetPushEndpoint(fp string) (PushEndpoint, bool, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var b []byte
	err := readWithRetry(ctx, func(ctx context.Context) (err error) {
		b, err = s.c.Get(ctx, redisPushKey(fp)).Bytes()
		return err
	})
	if errors.Is(err, redis.Nil) {
		return PushEndpoint{}, false, nil
	}
	if err != nil {
		return PushEndpoint{}, false, unavailable(err)
	}
	var ep PushEndpoint
	if err := json.Unmarshal(b, &ep); err != nil {
		return PushEndpoint{}, false, fmt.Errorf("push endpoint %s: %w", fp, err)
	}
	return ep, true, nil
}

// GetPushEndpoints batch-reads push endpoints for fps in a single Redis MGET
// round trip. Missing or unreadable entries are omitted from the returned map.
func (s *Redis) GetPushEndpoints(fps []string) (map[string]PushEndpoint, error) {
	if len(fps) == 0 {
		return nil, nil
	}
	rkeys := make([]string, len(fps))
	for i, fp := range fps {
		rkeys[i] = redisPushKey(fp)
	}
	ctx, cancel := redisCtx()
	defer cancel()
	var vals []any
	err := readWithRetry(ctx, func(ctx context.Context) (err error) {
		vals, err = s.c.MGet(ctx, rkeys...).Result()
		return err
	})
	if err != nil {
		return nil, unavailable(err)
	}
	out := make(map[string]PushEndpoint, len(fps))
	for i, v := range vals {
		if v == nil {
			continue
		}
		var raw []byte
		switch s := v.(type) {
		case string:
			raw = []byte(s)
		case []byte:
			raw = s
		default:
			continue
		}
		var ep PushEndpoint
		if err := json.Unmarshal(raw, &ep); err != nil {
			continue
		}
		out[fps[i]] = ep
	}
	return out, nil
}

// DeletePushEndpoint removes the push endpoint and any in-flight live-start
// claim for fp. It is idempotent.
func (s *Redis) DeletePushEndpoint(fp string) error {
	ctx, cancel := redisCtx()
	defer cancel()
	return s.c.Del(ctx, redisPushKey(fp), redisLiveStartKey(fp)).Err()
}

// UpdatePushEndpoint atomically reads, transforms, and persists the push
// endpoint for fp under WATCH/MULTI/EXEC, retrying on concurrent writes.
func (s *Redis) UpdatePushEndpoint(fp string, fn func(cur PushEndpoint, found bool) (PushEndpoint, PushUpdateAction, error)) error {
	if fp == "" {
		return errors.New("store: push endpoint missing fingerprint")
	}
	ctx, cancel := redisCtx()
	defer cancel()
	key := redisPushKey(fp)
	return s.txn(ctx, func(tx *redis.Tx) error {
		var cur PushEndpoint
		found := false
		b, err := tx.Get(ctx, key).Bytes()
		switch {
		case errors.Is(err, redis.Nil):
		case err != nil:
			return unavailable(err)
		default:
			if err := json.Unmarshal(b, &cur); err != nil {
				return fmt.Errorf("push endpoint %s: %w", fp, err)
			}
			found = true
		}

		next, action, err := fn(cur, found)
		if err != nil {
			return err
		}
		switch action {
		case PushUpdateAbort:
			return nil
		case PushUpdatePut:
			if next.FP == "" {
				next.FP = fp
			} else if next.FP != fp {
				return errors.New("store: push endpoint fingerprint mismatch")
			}
			enc, err := json.Marshal(next)
			if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
				p.Set(ctx, key, enc, 0)
				return nil
			})
			return err
		case PushUpdateDelete:
			_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
				p.Del(ctx, key, redisLiveStartKey(fp))
				return nil
			})
			return err
		default:
			return fmt.Errorf("store: unknown push update action %d", action)
		}
	}, key)
}

// ClaimLiveStart atomically claims the right to send an iOS ActivityKit
// push-to-start for fp for ttl. Returns true if this edge won the claim.
func (s *Redis) ClaimLiveStart(fp, startToken string, ttl time.Duration) (bool, error) {
	if fp == "" || startToken == "" || ttl <= 0 {
		return false, errors.New("store: invalid live start claim")
	}
	ctx, cancel := redisCtx()
	defer cancel()
	ok, err := s.c.SetNX(ctx, redisLiveStartKey(fp), startToken, ttl).Result()
	if err != nil {
		return false, unavailable(err)
	}
	return ok, nil
}

// ReleaseLiveStart removes any in-flight push-to-start claim for fp.
func (s *Redis) ReleaseLiveStart(fp string) error {
	if fp == "" {
		return nil
	}
	ctx, cancel := redisCtx()
	defer cancel()
	return s.c.Del(ctx, redisLiveStartKey(fp)).Err()
}
