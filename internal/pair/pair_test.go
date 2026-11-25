package pair

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestApprove(t *testing.T) {
	r := New()
	l := r.Create("room-1")
	got := make(chan error, 1)
	var name string
	go func() {
		var err error
		_, name, err = r.Claim(context.Background(), l.Secret, Claim{Key: "k", Label: "chrome-macos"}, nil)
		got <- err
	}()
	for {
		if c, ok := l.Pending(); ok {
			if c.Label != "chrome-macos" {
				t.Fatal(c)
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	// Single use: a second claim fails while the first waits.
	if _, _, err := r.Claim(context.Background(), l.Secret, Claim{Key: "k2"}, nil); !errors.Is(err, ErrInvalid) {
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
	if _, _, err := r.Claim(context.Background(), l.Secret, Claim{}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("reuse: %v", err)
	}
}

func TestDenyCancelExpire(t *testing.T) {
	r := New()
	for _, c := range []struct {
		act  func(*Link)
		want error
	}{
		{(*Link).Deny, ErrDenied},
		{(*Link).Cancel, ErrCanceled},
	} {
		l := r.Create("room-1")
		got := make(chan error, 1)
		go func() {
			_, _, err := r.Claim(context.Background(), l.Secret, Claim{}, func(string) { c.act(l) })
			got <- err
		}()
		if err := <-got; !errors.Is(err, c.want) {
			t.Fatalf("got %v want %v", err, c.want)
		}
	}

	now := time.Now()
	r.now = func() time.Time { return now }
	l := r.Create("room-1")
	now = now.Add(TTL + time.Second)
	if _, _, err := r.Claim(context.Background(), l.Secret, Claim{}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired: %v", err)
	}
	if !l.Done() {
		t.Fatal("expired link not done")
	}
	// The claimer going away frees nothing and ends the link.
	r.now = time.Now
	l = r.Create("room-1")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(10 * time.Millisecond); cancel() }()
	if _, _, err := r.Claim(ctx, l.Secret, Claim{}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx: %v", err)
	}
	if !l.Done() {
		t.Fatal("link usable after the claimer left")
	}
}
