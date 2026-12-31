// Package pair holds the one-time secrets a room device creates in the TUI: browser
// pairing links and node invite codes. A browser or a
// machine claims one, waits, and the room then approves or denies it in the
// TUI.
//
// It is shared by internal/tui (creates, approves), internal/edgehttp (claims
// device links) and internal/server (claims node links), so none imports the
// others. Links live in this process (New) or, so that a link minted on one
// edge can be claimed on another, in a shared Redis (NewRedis).
package pair

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"unicode"

	"tunn.sh/internal/store"
)

// Kind is what a link enrolls: a paired browser or a node.
type Kind string

const (
	KindDevice Kind = "device" // a browser over tunn.sh
	KindNode   Kind = "node"   // a machine running `connect --code`
)

const (
	// TTL is how long a pairing link stays valid.
	TTL = 5 * time.Minute
	// NodeTTL is how long an invite code stays valid: longer than a pairing
	// link, because a joining machine may still be booting.
	NodeTTL = 10 * time.Minute
)

func (k Kind) ttl() time.Duration {
	if k == KindNode {
		return NodeTTL
	}
	return TTL
}

// codeLen is the length of an invite code in Crockford base32 characters
// (50 bits); crockford is that alphabet: no I, L, O or U.
const (
	codeLen   = 10
	crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
)

// NewCode returns a fresh invite code: codeLen Crockford base32 characters,
// chosen uniformly from the 32-symbol alphabet.
func NewCode() string {
	var b [codeLen]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = crockford[int(b[i])&31]
	}
	return string(b[:])
}

// NormalizeCode canonicalizes a typed invite code: upper case, without dashes
// or spaces, so "k7qw2-9xm4t" and "K7QW29XM4T" are the same code.
func NormalizeCode(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '-' || unicode.IsSpace(r):
			return -1
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		}
		return r
	}, s)
}

// GroupCode renders an invite code the way it is shown: XXXXX-XXXXX.
func GroupCode(code string) string {
	code = NormalizeCode(code)
	if len(code) != codeLen {
		return code
	}
	return code[:5] + "-" + code[5:]
}

// Link states returned by Link.State.
const (
	StateWaiting  = "waiting"
	StatePending  = "pending"
	StateApproved = "approved"
	StateDenied   = "denied"
	StateExpired  = "expired"
	StateCanceled = "canceled"
)

// IsNormalizedCode reports whether s is a canonical (already normalized)
// invite code: exactly codeLen uppercase Crockford base32 characters with no
// dashes or spaces.
func IsNormalizedCode(s string) bool {
	if len(s) != codeLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(crockford, s[i]) < 0 {
			return false
		}
	}
	return true
}

// normalizeSecret canonicalizes a node invite code (10 Crockford chars,
// forgiving of case/dashes/spaces) while leaving case-sensitive device secrets
// untouched.
func normalizeSecret(secret string) string {
	if norm := NormalizeCode(secret); IsNormalizedCode(norm) {
		return norm
	}
	return secret
}

func stateFromResult(res Result) (state string, claim Claim, hasClaim bool, name string) {
	switch {
	case res.Err == nil:
		return StateApproved, Claim{}, false, res.Name
	case errors.Is(res.Err, ErrDenied):
		return StateDenied, Claim{}, false, ""
	case errors.Is(res.Err, ErrCanceled), errors.Is(res.Err, context.Canceled), errors.Is(res.Err, context.DeadlineExceeded):
		return StateCanceled, Claim{}, false, ""
	case errors.Is(res.Err, ErrInvalid):
		return StateExpired, Claim{}, false, ""
	default:
		return StateDenied, Claim{}, false, ""
	}
}

// Errors returned to a claiming app or machine.
var (
	ErrInvalid            = errors.New("this pairing link is invalid, expired or already used; ask for a new one")
	ErrDenied             = errors.New("this device was not approved")
	ErrCanceled           = errors.New("the pairing dialog was closed")
	ErrApprovalInProgress = errors.New("approval already in progress")
)

func isRecoverableApproveErr(err error) bool {
	return errors.Is(err, store.ErrNameTaken) || errors.Is(err, store.ErrUnavailable)
}

// Registry is the set of live pairing links and invite codes. Where they
// live is its linkStore: in this process (New) or in a Redis shared by every
// edge (NewRedis), so a link minted on one edge can be claimed on another.
type Registry struct {
	links linkStore
	now   func() time.Time
}

// linkStore is the registry's internal seam for where links live and how a
// claimer waits for the decision. localLinks keeps them in this process;
// redisLinks keeps them in Redis.
type linkStore interface {
	// add records a new link.
	add(l *Link)
	// get resolves secret (already normalized) for roomID.
	get(roomID, secret string) (*Link, error)
	// claim registers c on the link with secret (already normalized) and
	// waits for the decision, as Registry.Claim.
	claim(ctx context.Context, secret string, c Claim, onPending func(room string)) (room, name string, err error)
	// pending returns the claim waiting on l, as Link.Pending.
	pending(l *Link) (Claim, bool)
	// done reports whether l can no longer be used, as Link.Done.
	done(l *Link) bool
	// state returns the current lifecycle state of l, as Link.State.
	state(l *Link) (state string, claim Claim, hasClaim bool, name string)
	// approve atomically guards, executes add, and finalizes l (or releases
	// the approving lock on recoverable errors).
	approve(l *Link, add func(Claim) (string, error)) error
	// finish decides l once; later calls (or calls during an active approval) do nothing.
	finish(l *Link, res Result)
}

// New returns an empty registry kept in this process.
func New() *Registry {
	r := &Registry{now: time.Now}
	r.links = newLocalLinks(func() time.Time { return r.now() })
	return r
}

// Claim is a browser or machine waiting for the room's decision.
type Claim struct {
	Kind        Kind   `json:"kind"`
	Key         string `json:"key"` // public key, authorized_keys form
	HostKey     string `json:"host_key,omitempty"`
	Fingerprint string `json:"fingerprint"`
	Label       string `json:"label"` // suggested name, e.g. "chrome-macos"
}

// Result is the room's decision for a claim.
type Result struct {
	Name string // the member's name when approved
	Err  error
}

// Link is one pairing link or invite code, owned by the TUI session
// that created it.
type Link struct {
	reg     *Registry
	Secret  string
	Kind    Kind
	Room    string
	Expires time.Time

	// Used by localLinks only, guarded by its mu.
	claim        *Claim
	result       chan Result // buffered 1; the claimer waits on it
	approving    bool
	approveDone  chan struct{}
	done         bool
	hasResult    bool
	res          Result
	decidedUntil time.Time
}

// Create makes a new link for room. A node link's Secret is a typed invite
// code (NewCode); a device link's is a 128-bit URL secret. Call Cancel when
// the dialog closes.
func (r *Registry) Create(room string, kind Kind) *Link {
	l := &Link{reg: r, Kind: kind, Room: room, Expires: r.now().Add(kind.ttl())}
	if kind == KindNode {
		l.Secret = NewCode()
	} else {
		b := make([]byte, 16) // 128-bit secret
		for {
			if _, err := rand.Read(b); err != nil {
				panic(err)
			}
			s := base64.RawURLEncoding.EncodeToString(b)
			if s[0] != '-' {
				l.Secret = s
				break
			}
		}
	}
	r.links.add(l)
	return l
}

// Claim registers a claimer on the link with secret and waits for the room
// (or ctx, or expiry). The link is single use: a second claim fails. It
// returns the room id and the member name once approved. A node code is
// normalized before lookup, so typing is forgiving. The claim's Kind must
// match the link's, so a node code cannot pair a browser and a pairing link
// cannot enroll a node. onPending is called once the claim is registered.
func (r *Registry) Claim(ctx context.Context, secret string, c Claim, onPending func(room string)) (room, name string, err error) {
	if c.Kind == KindNode {
		secret = NormalizeCode(secret)
	}
	return r.links.claim(ctx, secret, c, onPending)
}

// Get resolves secret within roomID and returns its Link handle. It returns
// ErrInvalid when secret is unknown, expired, or belongs to a different room.
// Node invite codes (10 Crockford characters, ignoring dashes and spaces) are
// normalized case-insensitively; device secrets are matched case-sensitively.
// Decided links remain readable for as long as the backing store retains them.
func (r *Registry) Get(roomID, secret string) (*Link, error) {
	l, err := r.links.get(roomID, normalizeSecret(secret))
	if err != nil {
		return nil, err
	}
	// Local links already carry their registry from Create; assigning it again
	// on the shared *Link would race with concurrent readers. Only Redis
	// lookups return a fresh handle.
	if l.reg == nil {
		l.reg = r
	}
	return l, nil
}

// Pending returns the claim waiting for a decision, if any.
func (l *Link) Pending() (Claim, bool) { return l.reg.links.pending(l) }

// Done reports whether the link can no longer be used (decided, canceled,
// claimer gone, or expired).
func (l *Link) Done() bool { return l.reg.links.done(l) }

// State returns the link's current status: one of StateWaiting, StatePending,
// StateApproved, StateDenied, StateExpired, or StateCanceled. When StatePending,
// hasClaim is true and claim holds the waiting claim. When StateApproved, name
// holds the enrolled member's name.
func (l *Link) State() (state string, claim Claim, hasClaim bool, name string) {
	return l.reg.links.state(l)
}

// Approve accepts the pending claim: add authorizes the claim's key and
// returns the member's name. While add runs, concurrent Deny/Cancel/expiry
// cannot preempt the approval and duplicate Approve calls are rejected with
// ErrApprovalInProgress. Recoverable errors (store.ErrNameTaken,
// store.ErrUnavailable) release the approving lock so the caller may retry;
// terminal outcomes finalize the link once and wake the claimer.
func (l *Link) Approve(add func(Claim) (string, error)) error {
	return l.reg.links.approve(l, add)
}

// Deny refuses the pending claim.
func (l *Link) Deny() { l.reg.links.finish(l, Result{Err: ErrDenied}) }

// Cancel ends the link (the dialog closed); a waiting claimer is told.
func (l *Link) Cancel() { l.reg.links.finish(l, Result{Err: ErrCanceled}) }
