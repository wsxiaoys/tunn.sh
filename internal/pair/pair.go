// Package pair holds the one-time secrets an admin creates in the TUI: browser
// pairing links (PLAN-M4 §4) and node invite codes (PLAN-M7). A browser or a
// machine claims one, waits, and the admin then approves or denies it in the
// TUI.
//
// It is shared by internal/tui (creates, approves), internal/web (claims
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
)

// Kind is what a link enrolls: a paired browser (M4) or a node (M7).
type Kind string

const (
	KindDevice Kind = "device" // a browser over relay.tunn.sh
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

// Errors returned to a claiming browser or machine.
var (
	ErrInvalid  = errors.New("this pairing link is invalid, expired or already used; ask an admin for a new one")
	ErrDenied   = errors.New("the admin did not approve this browser")
	ErrCanceled = errors.New("the admin closed the pairing dialog")
)

// Registry is the set of live pairing links and invite codes. Where they
// live is its linkStore: in this process (New) or in a Redis shared by every
// edge (NewRedis), so a link minted on one edge can be claimed on another.
type Registry struct {
	links linkStore
	now   func() time.Time
}

// linkStore is the registry's internal seam for where links live and how a
// claimer waits for the decision. localLinks keeps them in this process;
// redisLinks keeps them in Redis (PLAN-M10 §2.1, M10.3).
type linkStore interface {
	// add records a new link.
	add(l *Link)
	// claim registers c on the link with secret (already normalized) and
	// waits for the decision, as Registry.Claim.
	claim(ctx context.Context, secret string, c Claim, onPending func(room string)) (room, name string, err error)
	// pending returns the claim waiting on l, as Link.Pending.
	pending(l *Link) (Claim, bool)
	// done reports whether l can no longer be used, as Link.Done.
	done(l *Link) bool
	// finish decides l once; later calls do nothing.
	finish(l *Link, res Result)
}

// New returns an empty registry kept in this process.
func New() *Registry {
	r := &Registry{now: time.Now}
	r.links = newLocalLinks(func() time.Time { return r.now() })
	return r
}

// Claim is a browser or machine waiting for the admin's decision.
type Claim struct {
	Kind        Kind   `json:"kind"`
	Key         string `json:"key"` // public key, authorized_keys form
	Fingerprint string `json:"fingerprint"`
	Label       string `json:"label"` // suggested name, e.g. "chrome-macos"
}

// Result is the admin's decision for a claim.
type Result struct {
	Name string // the member's name when approved
	Err  error
}

// Link is one pairing link or invite code, owned by the admin TUI session
// that created it.
type Link struct {
	reg     *Registry
	Secret  string
	Kind    Kind
	Room    string
	Expires time.Time

	// Used by localLinks only, guarded by its mu.
	claim  *Claim
	result chan Result // buffered 1; the claimer waits on it
	done   bool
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
		if _, err := rand.Read(b); err != nil {
			panic(err)
		}
		l.Secret = base64.RawURLEncoding.EncodeToString(b)
	}
	r.links.add(l)
	return l
}

// Claim registers a claimer on the link with secret and waits for the admin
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

// Pending returns the claim waiting for a decision, if any.
func (l *Link) Pending() (Claim, bool) { return l.reg.links.pending(l) }

// Done reports whether the link can no longer be used (decided, canceled,
// claimer gone, or expired without a claim).
func (l *Link) Done() bool { return l.reg.links.done(l) }

// Approve accepts the pending claim: add authorizes the claim's key and
// returns the member's name. Errors from add are passed to the claimer and
// returned.
func (l *Link) Approve(add func(Claim) (string, error)) error {
	c, ok := l.Pending()
	if !ok {
		return errors.New("nothing is waiting")
	}
	name, err := add(c)
	l.reg.links.finish(l, Result{Name: name, Err: err})
	return err
}

// Deny refuses the pending claim.
func (l *Link) Deny() { l.reg.links.finish(l, Result{Err: ErrDenied}) }

// Cancel ends the link (the dialog closed); a waiting claimer is told.
func (l *Link) Cancel() { l.reg.links.finish(l, Result{Err: ErrCanceled}) }
