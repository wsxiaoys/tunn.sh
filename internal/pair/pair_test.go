package pair

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestApprove(t *testing.T) {
	t.Parallel()
	r := New()
	l := r.Create("room-1", KindDevice)
	got := make(chan error, 1)
	pending := make(chan struct{})
	var name string
	go func() {
		var err error
		_, name, err = r.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice, Key: "k", Label: "chrome-macos"}, func(string) { close(pending) })
		got <- err
	}()
	select {
	case <-pending:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pending claim")
	}
	c, ok := l.Pending()
	if !ok || c.Label != "chrome-macos" {
		t.Fatalf("pending = (%+v, %v), want chrome-macos", c, ok)
	}
	// Single use: a second claim fails while the first waits.
	if _, _, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice, Key: "k2"}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("second claim: %v", err)
	}
	if err := l.Approve(func(c Claim) (string, error) { return "chrome-macos", nil }); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil || name != "chrome-macos" {
		t.Fatalf("claim: %q %v", name, err)
	}
	if !l.Done() {
		t.Fatal("link still usable")
	}
	if _, _, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("reuse: %v", err)
	}
}

func TestDenyCancelExpire(t *testing.T) {
	t.Parallel()
	r := New()
	for _, c := range []struct {
		act  func(*Link)
		want error
	}{
		{(*Link).Deny, ErrDenied},
		{(*Link).Cancel, ErrCanceled},
	} {
		l := r.Create("room-1", KindDevice)
		got := make(chan error, 1)
		go func() {
			_, _, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice}, func(string) { c.act(l) })
			got <- err
		}()
		if err := <-got; !errors.Is(err, c.want) {
			t.Fatalf("got %v want %v", err, c.want)
		}
	}

	now := time.Now()
	r.now = func() time.Time { return now }
	l := r.Create("room-1", KindDevice)
	now = now.Add(TTL + time.Second)
	if _, _, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired: %v", err)
	}
	if !l.Done() {
		t.Fatal("expired link not done")
	}
	// The claimer going away frees nothing and ends the link.
	r.now = time.Now
	l = r.Create("room-1", KindDevice)
	ctx, cancel := context.WithCancel(context.Background())
	if _, _, err := r.Claim(ctx, l.Secret, Claim{Kind: KindDevice}, func(string) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx: %v", err)
	}
	if !l.Done() {
		t.Fatal("link usable after the claimer left")
	}
}

// A node invite is the same link with a typed code: it waits, approves and is
// single use, and the code is forgiving to type.
func TestNodeInvite(t *testing.T) {
	t.Parallel()
	r := New()
	l := r.Create("room-1", KindNode)
	if l.Kind != KindNode || len(l.Secret) != codeLen {
		t.Fatalf("node link: %+v", l)
	}
	if left := time.Until(l.Expires); left < NodeTTL-time.Minute || left > NodeTTL {
		t.Fatalf("node link TTL %v, want ~%v", left, NodeTTL)
	}
	got := make(chan error, 1)
	pending := make(chan struct{})
	var name string
	typed := strings.ToLower(GroupCode(l.Secret)) // as typed: lower case, dashed
	go func() {
		var err error
		_, name, err = r.Claim(context.Background(), typed, Claim{Kind: KindNode, Key: "node-key"}, func(string) { close(pending) })
		got <- err
	}()
	select {
	case <-pending:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pending node claim")
	}
	c, ok := l.Pending()
	if !ok || c.Key != "node-key" {
		t.Fatalf("pending = (%+v, %v), want node-key", c, ok)
	}
	if err := l.Approve(func(c Claim) (string, error) { return "gpu-1", nil }); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil || name != "gpu-1" {
		t.Fatalf("node claim: %q %v", name, err)
	}
	if _, _, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindNode}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("reuse: %v", err)
	}
}

// A node code cannot pair a browser, and a pairing link cannot enroll a node.
func TestKindDoesNotCross(t *testing.T) {
	t.Parallel()
	r := New()
	node := r.Create("room-1", KindNode)
	if _, _, err := r.Claim(context.Background(), node.Secret, Claim{Kind: KindDevice}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("device claiming a node code: %v", err)
	}
	if node.Done() {
		t.Fatal("a wrong-kind claim must not consume the link")
	}
	dev := r.Create("room-1", KindDevice)
	if _, _, err := r.Claim(context.Background(), dev.Secret, Claim{Kind: KindNode}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("node claiming a pairing link: %v", err)
	}
}

func TestCodeFormat(t *testing.T) {
	t.Parallel()
	for i := 0; i < 100; i++ {
		c := NewCode()
		if len(c) != codeLen {
			t.Fatalf("code %q: length %d", c, len(c))
		}
		for _, r := range c {
			if !strings.ContainsRune(crockford, r) {
				t.Fatalf("code %q: %q is outside the alphabet", c, r)
			}
			if strings.ContainsRune("ILOU", r) {
				t.Fatalf("code %q contains the ambiguous %q", c, r)
			}
		}
		if g := GroupCode(c); g != c[:5]+"-"+c[5:] {
			t.Fatalf("GroupCode(%q) = %q", c, g)
		}
	}
	for in, want := range map[string]string{
		"k7qw2-9xm4t":  "K7QW29XM4T",
		"K7QW2 9XM4T":  "K7QW29XM4T",
		" K7qw2-9XM4t": "K7QW29XM4T",
	} {
		if got := NormalizeCode(in); got != want {
			t.Errorf("NormalizeCode(%q) = %q, want %q", in, got, want)
		}
	}
}
