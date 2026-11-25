// Package pair holds browser pairing links (PLAN-M4 §4): one-time secrets an
// admin creates in the TUI, a browser claims over relay.tunn.sh, and the
// admin then approves or denies in the TUI.
//
// It is shared by internal/tui (creates, approves) and internal/web
// (claims), so neither imports the other. State is in memory only.
package pair

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sync"
	"time"
)

// TTL is how long a pairing link stays valid.
const TTL = 5 * time.Minute

// Errors returned to a claiming browser.
var (
	ErrInvalid  = errors.New("this pairing link is invalid, expired or already used; ask an admin for a new one")
	ErrDenied   = errors.New("the admin did not approve this browser")
	ErrCanceled = errors.New("the admin closed the pairing dialog")
)

// Registry is the set of live pairing links.
type Registry struct {
	mu    sync.Mutex
	links map[string]*Link // secret → link
	now   func() time.Time
}

// New returns an empty registry.
func New() *Registry { return &Registry{links: map[string]*Link{}, now: time.Now} }

// Claim is a browser waiting for the admin's decision.
type Claim struct {
	Key         string // device public key, authorized_keys form
	Fingerprint string
	Label       string // suggested name, e.g. "chrome-macos"
}

// Result is the admin's decision for a claim.
type Result struct {
	Name string // the device's member name when approved
	Err  error
}

// Link is one pairing link, owned by the admin TUI session that created it.
type Link struct {
	reg     *Registry
	Secret  string
	Room    string
	Expires time.Time

	// guarded by reg.mu
	claim  *Claim
	result chan Result // buffered 1; the claimer waits on it
	done   bool
}

// Create makes a new link for room. Call Cancel when the dialog closes.
func (r *Registry) Create(room string) *Link {
	b := make([]byte, 16) // 128-bit secret
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	l := &Link{reg: r, Secret: base64.RawURLEncoding.EncodeToString(b), Room: room,
		Expires: r.now().Add(TTL)}
	r.mu.Lock()
	r.gcLocked()
	r.links[l.Secret] = l
	r.mu.Unlock()
	return l
}

func (r *Registry) gcLocked() {
	now := r.now()
	for s, l := range r.links {
		if now.After(l.Expires) && l.claim == nil {
			l.done = true
			delete(r.links, s)
		}
	}
}

// Claim registers a browser on the link with secret and waits for the
// admin (or ctx, or expiry). The link is single use: a second claim fails.
// It returns the room id and the device's member name once approved.
// onPending is called once the claim is registered.
func (r *Registry) Claim(ctx context.Context, secret string, c Claim, onPending func(room string)) (room, name string, err error) {
	r.mu.Lock()
	l, ok := r.links[secret]
	if !ok || l.done || l.claim != nil || r.now().After(l.Expires) {
		r.mu.Unlock()
		return "", "", ErrInvalid
	}
	l.claim = &c
	l.result = make(chan Result, 1)
	ch := l.result
	r.mu.Unlock()
	if onPending != nil {
		onPending(l.Room)
	}

	expire := time.NewTimer(time.Until(l.Expires))
	defer expire.Stop()
	select {
	case res := <-ch:
		return l.Room, res.Name, res.Err
	case <-expire.C:
		l.finish(Result{Err: ErrInvalid})
		return "", "", ErrInvalid
	case <-ctx.Done():
		l.finish(Result{Err: ctx.Err()})
		return "", "", ctx.Err()
	}
}

// Pending returns the claim waiting for a decision, if any.
func (l *Link) Pending() (Claim, bool) {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	if l.claim == nil || l.done {
		return Claim{}, false
	}
	return *l.claim, true
}

// Done reports whether the link can no longer be used (decided, canceled,
// claimer gone, or expired without a claim).
func (l *Link) Done() bool {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	return l.done || (l.claim == nil && l.reg.now().After(l.Expires))
}

// Approve accepts the pending claim: add authorizes the claim's key and
// returns the device's member name. Errors from add are passed to the
// browser and returned.
func (l *Link) Approve(add func(Claim) (string, error)) error {
	c, ok := l.Pending()
	if !ok {
		return errors.New("no browser is waiting")
	}
	name, err := add(c)
	l.finish(Result{Name: name, Err: err})
	return err
}

// Deny refuses the pending claim.
func (l *Link) Deny() { l.finish(Result{Err: ErrDenied}) }

// Cancel ends the link (the dialog closed); a waiting browser is told.
func (l *Link) Cancel() { l.finish(Result{Err: ErrCanceled}) }

func (l *Link) finish(res Result) {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	if l.done {
		return
	}
	l.done = true
	delete(l.reg.links, l.Secret)
	if l.result != nil {
		l.result <- res
	}
}
