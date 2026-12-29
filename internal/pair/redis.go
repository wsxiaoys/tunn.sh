package pair

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/redisretry"
	"tunn.sh/internal/store"
)

// redisLinks keeps links in a Redis shared by every edge, so the TUI
// that mints a link and the browser or machine that claims it may be on
// different edges:
//
//	tunn:pair:<secret>  the link as JSON (redisLink), EX its TTL
//
// A link is minted with its own TTL (a pairing link 5 minutes, EX 300; an
// invite code 10 minutes). Claiming is a compare-and-set under WATCH: only an
// unclaimed, undecided, unexpired link of the claim's kind takes the claim,
// so a link is single use across edges. Deciding (approve, deny, cancel, the
// claimer leaving or expiring) is a compare-and-set too: the first decision
// wins and is written into the link, which then stays readable for
// decidedTTL so the claimer can collect it, and refuses further claims.
//
// The claimer waits by re-reading the link: whenever watch fires and at
// least every poll. An approval adds a member, which every edge sees as the
// ordinary room.changed event — the mesh's Watch fires on it, so
// the claiming edge re-reads at once; there is no pairing-specific event. A
// denial or cancel changes no room, and pub/sub is best-effort, so the poll
// bounds how late a claimer learns any decision.
// RoomWatchFunc subscribes to room-change notifications for roomID, returning
// a buffered-1 wakeup channel and a cleanup function to unregister the watcher.
type RoomWatchFunc func(roomID string) (<-chan struct{}, func())

type redisLinks struct {
	c         *redis.Client
	now       func() time.Time
	watchRoom RoomWatchFunc // may be nil: poll only
	poll      time.Duration
}

const (
	redisPairPrefix = "tunn:pair:"

	// decidedTTL is how long a decided link stays readable: long enough for
	// a claimer that just missed a wakeup to collect the decision on its next
	// poll, or after a Redis blip.
	decidedTTL = time.Minute
	// redisPoll is how often a waiting claimer re-reads its link without a
	// wakeup: a full-jitter draw below it (redisretry.Jitter), so claimers on
	// different edges do not poll on the same tick. A read that fails backs
	// off from it instead (redisPollMax).
	redisPoll = 500 * time.Millisecond
	// redisPollMax caps the backoff of a claimer whose Redis reads keep
	// failing: the wait grows from redisPoll, fully jittered below a cap
	// doubling to this, and a run that lasts the link's life gives up (the
	// link is gone, or Redis with it).
	redisPollMax = 5 * time.Second

	// redisMaxAttempts bounds the optimistic retries of one compare-and-set.
	redisMaxAttempts = 32
)

var errRedisContention = errors.New("pair: redis: too many concurrent updates")

func redisPairKey(secret string) string { return redisPairPrefix + secret }

func redisCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisretry.Timeout)
}

// NewRedis returns a registry whose links live in the Redis behind c, shared
// with every other edge on it. watchRoom subscribes to room-scoped change
// notifications (WatchRoomChanged) for the claimed link's room; a waiting
// claimer re-reads its link whenever it fires. With a nil watchRoom, claimers
// only poll.
func NewRedis(c *redis.Client, watchRoom RoomWatchFunc) *Registry {
	r := &Registry{now: time.Now}
	r.links = &redisLinks{c: c, now: func() time.Time { return r.now() }, watchRoom: watchRoom, poll: redisPoll}
	return r
}

// approveLeaseTTL bounds how long an in-flight Approve holds exclusive
// ownership of a Redis link so a crashed edge never locks a link permanently.
// Overridable in tests.
var approveLeaseTTL = 30 * time.Second

type redisApprovalLease struct {
	Token string    `json:"token"`
	Until time.Time `json:"until"`
}

// redisLink is the value of tunn:pair:<secret>.
type redisLink struct {
	Room      string              `json:"room"`
	Kind      Kind                `json:"kind"`
	Expires   time.Time           `json:"expires"`
	Claim     *Claim              `json:"claim,omitempty"`
	Approving *redisApprovalLease `json:"approving,omitempty"`
	Result    *wireResult         `json:"result,omitempty"` // set once decided
}

func (rl redisLink) isApproving(now time.Time) bool {
	return rl.Approving != nil && rl.Approving.Token != "" && rl.Approving.Until.After(now)
}

func newApproveToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// wireResult is a Result in Redis. Code names a sentinel error the claimer
// matches with errors.Is; Err keeps the error's text.
type wireResult struct {
	Name string `json:"name,omitempty"`
	Err  string `json:"err,omitempty"`
	Code string `json:"code,omitempty"`
}

// wireErrors are the errors a claimer tells apart, by their code in Redis.
var wireErrors = map[string]error{
	"invalid":           ErrInvalid,
	"denied":            ErrDenied,
	"canceled":          ErrCanceled,
	"key_taken":         store.ErrKeyTaken,
	"name_taken":        store.ErrNameTaken,
	"context_canceled":  context.Canceled,
	"deadline_exceeded": context.DeadlineExceeded,
}

func encodeResult(res Result) *wireResult {
	w := &wireResult{Name: res.Name}
	if res.Err != nil {
		w.Err = res.Err.Error()
		for code, sentinel := range wireErrors {
			if errors.Is(res.Err, sentinel) {
				w.Code = code
				break
			}
		}
	}
	return w
}

// wireError is a decoded error: the original text, matching its sentinel.
type wireError struct {
	msg      string
	sentinel error
}

func (e *wireError) Error() string { return e.msg }
func (e *wireError) Unwrap() error { return e.sentinel }

func (w *wireResult) result() Result {
	res := Result{Name: w.Name}
	switch sentinel := wireErrors[w.Code]; {
	case w.Err == "":
	case sentinel != nil && sentinel.Error() == w.Err:
		res.Err = sentinel
	case sentinel != nil:
		res.Err = &wireError{msg: w.Err, sentinel: sentinel}
	default:
		res.Err = errors.New(w.Err)
	}
	return res
}

// getLink reads the link with secret; ok is false when there is none (never
// minted, or expired).
func getLink(ctx context.Context, c redis.Cmdable, secret string) (rl redisLink, ok bool, err error) {
	b, err := c.Get(ctx, redisPairKey(secret)).Bytes()
	if errors.Is(err, redis.Nil) {
		return redisLink{}, false, nil
	}
	if err != nil {
		return redisLink{}, false, err
	}
	if err := json.Unmarshal(b, &rl); err != nil {
		return redisLink{}, false, fmt.Errorf("pair link: %w", err)
	}
	return rl, true, nil
}

// cas runs fn on the link with secret under WATCH, retrying when another
// edge changed it first. fn returns the new value and its TTL (or
// redis.KeepTTL), or write false to leave the link as it is.
func (s *redisLinks) cas(ctx context.Context, secret string, fn func(rl redisLink, ok bool) (next redisLink, ttl time.Duration, write bool, err error)) error {
	key := redisPairKey(secret)
	for range redisMaxAttempts {
		err := s.c.Watch(ctx, func(tx *redis.Tx) error {
			rl, ok, err := getLink(ctx, tx, secret)
			if err != nil {
				return err
			}
			next, ttl, write, err := fn(rl, ok)
			if err != nil || !write {
				return err
			}
			b, err := json.Marshal(next)
			if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
				p.Set(ctx, key, b, ttl)
				return nil
			})
			return err
		}, key)
		if !errors.Is(err, redis.TxFailedErr) {
			return err
		}
	}
	return errRedisContention
}

func (s *redisLinks) add(l *Link) {
	b, _ := json.Marshal(redisLink{Room: l.Room, Kind: l.Kind, Expires: l.Expires})
	ctx, cancel := redisCtx()
	defer cancel()
	if err := s.c.Set(ctx, redisPairKey(l.Secret), b, l.Kind.ttl()).Err(); err != nil {
		// The link is unusable; a claim finds nothing and is told it is
		// invalid.
		slog.Warn("pair redis create link failed", "room", l.Room, "kind", l.Kind, "err", err)
	}
}

func (s *redisLinks) claim(ctx context.Context, secret string, c Claim, onPending func(room string)) (room, name string, err error) {
	var rl redisLink
	rctx, cancel := redisCtx()
	err = s.cas(rctx, secret, func(cur redisLink, ok bool) (redisLink, time.Duration, bool, error) {
		if !ok || cur.Result != nil || cur.Claim != nil || cur.Kind != c.Kind || s.now().After(cur.Expires) {
			return redisLink{}, 0, false, ErrInvalid
		}
		cur.Claim = &c
		rl = cur
		return cur, redis.KeepTTL, true, nil
	})
	cancel()
	if err != nil {
		if !errors.Is(err, ErrInvalid) {
			slog.Warn("pair redis claim link failed", "kind", c.Kind, "err", err)
		}
		return "", "", ErrInvalid
	}
	if onPending != nil {
		onPending(rl.Room)
	}

	l := &Link{Secret: secret, Kind: rl.Kind, Room: rl.Room, Expires: rl.Expires}
	expire := time.NewTimer(time.Until(rl.Expires))
	defer expire.Stop()
	expireC := expire.C
	expired := false
	// The poll cadence: a healthy read waits a jittered poll (redisretry.Jitter),
	// a read that failed backs off (Min redisPoll, cap redisPollMax), and a run
	// of failures that lasts the link's life gives up — the link is gone, or
	// Redis with it.
	var wake <-chan struct{}
	if s.watchRoom != nil {
		var closeWatch func()
		wake, closeWatch = s.watchRoom(rl.Room) // subscribed before first read, so no change is missed
		if closeWatch != nil {
			defer closeWatch()
		}
	}
	bo := redisretry.Policy{Min: s.poll, Max: redisPollMax, Window: time.Until(rl.Expires)}.New()
	for {
		rctx, cancel := redisCtx()
		cur, ok, err := getLink(rctx, s.c, secret)
		cancel()
		switch {
		case err != nil:
			slog.Warn("pair redis read link failed", "room", rl.Room, "err", err) // retried with backoff
		case !ok:
			return "", "", ErrInvalid // expired
		case cur.Result != nil:
			res := cur.Result.result()
			return cur.Room, res.Name, res.Err
		case expired && !cur.isApproving(s.now()):
			if room, name, ferr, done := s.tryExpire(l); done {
				return room, name, ferr
			}
		}
		wait := redisretry.Jitter(s.poll)
		if err == nil {
			bo.Reset()
		} else if w, ok := bo.Next(); ok {
			wait = w
		} else {
			// Redis has not answered for the link's whole life: treat the
			// link as gone.
			s.finish(l, Result{Err: ErrInvalid})
			return "", "", ErrInvalid
		}
		poll := time.NewTimer(wait)
		select {
		case <-wake:
			poll.Stop()
			bo.Reset()
		case <-poll.C:
		case <-expireC:
			poll.Stop()
			expired = true
			expireC = nil
			if room, name, ferr, done := s.tryExpire(l); done {
				return room, name, ferr
			}
		case <-ctx.Done():
			poll.Stop()
			s.finish(l, Result{Err: ctx.Err()})
			return "", "", ctx.Err()
		}
	}
}

func (s *redisLinks) get(roomID, secret string) (*Link, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	rl, ok, err := getLink(ctx, s.c, secret)
	if err != nil {
		slog.Warn("pair redis read link failed", "room", roomID, "err", err)
		return nil, err
	}
	if !ok || rl.Room != roomID {
		return nil, ErrInvalid
	}
	if rl.Result == nil && !rl.isApproving(s.now()) && s.now().After(rl.Expires) {
		return nil, ErrInvalid
	}
	return &Link{
		Secret:  secret,
		Kind:    rl.Kind,
		Room:    rl.Room,
		Expires: rl.Expires,
	}, nil
}

func (s *redisLinks) state(l *Link) (string, Claim, bool, string) {
	ctx, cancel := redisCtx()
	defer cancel()
	rl, ok, err := getLink(ctx, s.c, l.Secret)
	if err != nil {
		slog.Warn("pair redis read link failed", "room", l.Room, "err", err)
		if s.now().After(l.Expires) {
			return StateExpired, Claim{}, false, ""
		}
		return StateWaiting, Claim{}, false, ""
	}
	if !ok {
		return StateExpired, Claim{}, false, ""
	}
	if rl.Result != nil {
		return stateFromResult(rl.Result.result())
	}
	if !rl.isApproving(s.now()) && s.now().After(rl.Expires) {
		return StateExpired, Claim{}, false, ""
	}
	if rl.Claim != nil {
		return StatePending, *rl.Claim, true, ""
	}
	return StateWaiting, Claim{}, false, ""
}

func (s *redisLinks) pending(l *Link) (Claim, bool) {
	ctx, cancel := redisCtx()
	defer cancel()
	rl, ok, err := getLink(ctx, s.c, l.Secret)
	if err != nil {
		slog.Warn("pair redis read link failed", "room", l.Room, "err", err)
		return Claim{}, false
	}
	if !ok || rl.Claim == nil || rl.Result != nil || (!rl.isApproving(s.now()) && s.now().After(rl.Expires)) {
		return Claim{}, false
	}
	return *rl.Claim, true
}

func (s *redisLinks) done(l *Link) bool {
	ctx, cancel := redisCtx()
	defer cancel()
	rl, ok, err := getLink(ctx, s.c, l.Secret)
	if err != nil {
		slog.Warn("pair redis read link failed", "room", l.Room, "err", err)
		return false
	}
	if !ok || rl.Result != nil {
		return true
	}
	if rl.isApproving(s.now()) {
		return false
	}
	return rl.Claim == nil && s.now().After(rl.Expires)
}

func (s *redisLinks) approve(l *Link, add func(Claim) (string, error)) error {
	token := newApproveToken()
	var (
		c       Claim
		expired bool
	)
	ctx, cancel := redisCtx()
	err := s.cas(ctx, l.Secret, func(cur redisLink, ok bool) (redisLink, time.Duration, bool, error) {
		expired = false
		if !ok || cur.Result != nil {
			return redisLink{}, 0, false, errors.New("nothing is waiting")
		}
		now := s.now()
		if !cur.isApproving(now) && now.After(cur.Expires) {
			expired = true
			cur.Approving = nil
			cur.Result = encodeResult(Result{Err: ErrInvalid})
			return cur, decidedTTL, true, nil
		}
		if cur.Claim == nil {
			return redisLink{}, 0, false, errors.New("nothing is waiting")
		}
		if cur.isApproving(now) {
			return redisLink{}, 0, false, ErrApprovalInProgress
		}
		c = *cur.Claim
		cur.Approving = &redisApprovalLease{Token: token, Until: now.Add(approveLeaseTTL)}
		ttl := cur.Expires.Sub(now)
		if ttl < approveLeaseTTL {
			ttl = approveLeaseTTL
		}
		return cur, ttl, true, nil
	})
	cancel()
	if err != nil {
		return err
	}
	if expired {
		return ErrInvalid
	}

	committed := false
	defer func() {
		if !committed {
			s.releaseApprove(l, token)
		}
	}()

	name, addErr := add(c)
	if addErr != nil && isRecoverableApproveErr(addErr) {
		return addErr
	}

	fctx, fcancel := redisCtx()
	defer fcancel()
	if ferr := s.cas(fctx, l.Secret, func(cur redisLink, ok bool) (redisLink, time.Duration, bool, error) {
		if !ok || cur.Result != nil {
			return redisLink{}, 0, false, nil
		}
		if cur.Approving != nil && cur.Approving.Token != token {
			return redisLink{}, 0, false, nil
		}
		cur.Approving = nil
		cur.Result = encodeResult(Result{Name: name, Err: addErr})
		return cur, decidedTTL, true, nil
	}); ferr != nil {
		slog.Warn("pair redis finalize approve failed", "room", l.Room, "err", ferr)
	}
	committed = true
	return addErr
}

func (s *redisLinks) releaseApprove(l *Link, token string) {
	ctx, cancel := redisCtx()
	defer cancel()
	err := s.cas(ctx, l.Secret, func(cur redisLink, ok bool) (redisLink, time.Duration, bool, error) {
		if !ok || cur.Result != nil || cur.Approving == nil || cur.Approving.Token != token {
			return redisLink{}, 0, false, nil
		}
		cur.Approving = nil
		now := s.now()
		ttl := cur.Expires.Sub(now)
		if ttl <= 0 {
			cur.Result = encodeResult(Result{Err: ErrInvalid})
			return cur, decidedTTL, true, nil
		}
		return cur, ttl, true, nil
	})
	if err != nil {
		slog.Warn("pair redis release approve lease failed", "room", l.Room, "err", err)
	}
}

// tryExpire attempts to expire l once its timer fires. If an approval is
// actively holding a lease, it returns done=false so the claimer waits for
// the approval outcome instead of preempting it.
func (s *redisLinks) tryExpire(l *Link) (room, name string, err error, done bool) {
	var (
		gotRoom   string
		gotRes    Result
		decided   bool
		approving bool
	)
	ctx, cancel := redisCtx()
	defer cancel()
	cerr := s.cas(ctx, l.Secret, func(cur redisLink, ok bool) (redisLink, time.Duration, bool, error) {
		gotRoom, gotRes, decided, approving = "", Result{}, false, false
		if !ok {
			gotRes = Result{Err: ErrInvalid}
			decided = true
			return redisLink{}, 0, false, nil
		}
		if cur.Result != nil {
			gotRoom = cur.Room
			gotRes = cur.Result.result()
			decided = true
			return redisLink{}, 0, false, nil
		}
		if cur.isApproving(s.now()) {
			approving = true
			return redisLink{}, 0, false, nil
		}
		cur.Approving = nil
		cur.Result = encodeResult(Result{Err: ErrInvalid})
		gotRes = Result{Err: ErrInvalid}
		decided = true
		return cur, decidedTTL, true, nil
	})
	if cerr != nil {
		slog.Warn("pair redis expire link failed", "room", l.Room, "err", cerr)
		return "", "", ErrInvalid, true
	}
	if approving {
		return "", "", nil, false
	}
	if decided {
		return gotRoom, gotRes.Name, gotRes.Err, true
	}
	return "", "", ErrInvalid, true
}

func (s *redisLinks) finish(l *Link, res Result) {
	ctx, cancel := redisCtx()
	defer cancel()
	err := s.cas(ctx, l.Secret, func(cur redisLink, ok bool) (redisLink, time.Duration, bool, error) {
		if !ok || cur.Result != nil || cur.isApproving(s.now()) {
			return redisLink{}, 0, false, nil // expired, already decided, or actively approving
		}
		cur.Approving = nil
		cur.Result = encodeResult(res)
		return cur, decidedTTL, true, nil
	})
	if err != nil {
		slog.Warn("pair redis decide link failed", "room", l.Room, "err", err)
	}
}
