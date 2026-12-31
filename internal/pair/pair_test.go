package pair

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

func TestLocalGetAndState(t *testing.T) {
	t.Parallel()
	r := New()
	now := time.Now()
	r.now = func() time.Time { return now }

	// Waiting -> pending -> approved (node code lookup is case/dash forgiving).
	nl := r.Create("room-1", KindNode)
	if _, err := r.Get("room-2", nl.Secret); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong room Get = %v, want ErrInvalid", err)
	}
	if _, err := r.Get("room-1", "unknown-secret"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown secret Get = %v, want ErrInvalid", err)
	}

	typed := strings.ToLower(GroupCode(nl.Secret))
	got, err := r.Get("room-1", typed)
	if err != nil || got.Secret != nl.Secret {
		t.Fatalf("Get(%q) = (%+v, %v), want %s", typed, got, err, nl.Secret)
	}
	if st, _, hasClaim, name := got.State(); st != StateWaiting || hasClaim || name != "" {
		t.Fatalf("initial State = (%q, %v, %q), want waiting", st, hasClaim, name)
	}

	pending := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := r.Claim(context.Background(), typed, Claim{Kind: KindNode, Key: "k1", Fingerprint: "SHA256:fp1", Label: "gpu"}, func(string) { close(pending) })
		done <- err
	}()
	<-pending

	st, cl, hasClaim, name := got.State()
	if st != StatePending || !hasClaim || cl.Fingerprint != "SHA256:fp1" || cl.Label != "gpu" || name != "" {
		t.Fatalf("pending State = (%q, %+v, %v, %q)", st, cl, hasClaim, name)
	}
	if err := got.Approve(func(Claim) (string, error) { return "gpu-1", nil }); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Decided link stays readable via Get and reports approved + name.
	gotAfter, err := r.Get("room-1", typed)
	if err != nil {
		t.Fatalf("Get after approve = %v", err)
	}
	if st, _, hasClaim, name := gotAfter.State(); st != StateApproved || hasClaim || name != "gpu-1" {
		t.Fatalf("approved State = (%q, %v, %q), want approved/gpu-1", st, hasClaim, name)
	}

	// Device secret is case-sensitive (not uppercased by Get).
	dl := r.Create("room-1", KindDevice)
	if _, err := r.Get("room-1", dl.Secret); err != nil {
		t.Fatalf("exact device Get = %v", err)
	}
	altCase := strings.ToUpper(dl.Secret)
	if altCase == dl.Secret {
		altCase = strings.ToLower(dl.Secret)
	}
	if _, err := r.Get("room-1", altCase); !errors.Is(err, ErrInvalid) {
		t.Fatalf("altered-case device Get(%q vs %q) = %v, want ErrInvalid", altCase, dl.Secret, err)
	}

	// Denied and canceled states persist via Get.
	dl.Deny()
	gotDenied, err := r.Get("room-1", dl.Secret)
	if err != nil {
		t.Fatalf("Get after Deny = %v", err)
	}
	if st, _, _, _ := gotDenied.State(); st != StateDenied {
		t.Fatalf("denied State = %q, want %q", st, StateDenied)
	}

	cl2 := r.Create("room-1", KindDevice)
	cl2.Cancel()
	gotCanceled, err := r.Get("room-1", cl2.Secret)
	if err != nil {
		t.Fatalf("Get after Cancel = %v", err)
	}
	if st, _, _, _ := gotCanceled.State(); st != StateCanceled {
		t.Fatalf("canceled State = %q, want %q", st, StateCanceled)
	}

	// Expired undecided link returns ErrInvalid from Get.
	el := r.Create("room-1", KindDevice)
	now = now.Add(TTL + time.Second)
	if _, err := r.Get("room-1", el.Secret); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired Get = %v, want ErrInvalid", err)
	}
	if st, _, _, _ := el.State(); st != StateExpired {
		t.Fatalf("expired Link.State = %q, want %q", st, StateExpired)
	}
}

func TestCreateDeviceSecretNoLeadingDash(t *testing.T) {
	t.Parallel()
	r := New()
	for i := 0; i < 2048; i++ {
		l := r.Create("room-1", KindDevice)
		if len(l.Secret) != 22 {
			t.Fatalf("device secret %q: len = %d, want 22", l.Secret, len(l.Secret))
		}
		if strings.HasPrefix(l.Secret, "-") {
			t.Fatalf("device secret %q starts with '-'", l.Secret)
		}
		raw, err := base64.RawURLEncoding.DecodeString(l.Secret)
		if err != nil || len(raw) != 16 {
			t.Fatalf("device secret %q: decode = (%d bytes, %v), want 16 bytes", l.Secret, len(raw), err)
		}
		if base64.RawURLEncoding.EncodeToString(raw) != l.Secret {
			t.Fatalf("device secret %q: not canonical base64url", l.Secret)
		}
	}
}

func TestIsNormalizedCodeAndClaimHostKeyJSON(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{"K7QW29XM4T", "0123456789", NewCode()} {
		if !IsNormalizedCode(valid) {
			t.Errorf("IsNormalizedCode(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{
		"",
		"k7qw29xm4t",  // lowercase
		"K7QW2-9XM4T", // hyphenated
		"K7QW2 9XM4T", // space
		" K7QW29XM4T", // leading space
		"K7QW29XM4",   // too short
		"K7QW29XM4TA", // too long
		"K7QW29XM4I",  // ambiguous I
		"K7QW29XM4L",  // ambiguous L
		"K7QW29XM4O",  // ambiguous O
		"K7QW29XM4U",  // ambiguous U
	} {
		if IsNormalizedCode(invalid) {
			t.Errorf("IsNormalizedCode(%q) = true, want false", invalid)
		}
	}

	// Claim.HostKey marshals with omitempty and round-trips cleanly.
	noHK, err := json.Marshal(Claim{Kind: KindNode, Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(noHK), "host_key") {
		t.Fatalf("empty HostKey should be omitted: %s", noHK)
	}
	withHK := Claim{Kind: KindNode, Key: "k", HostKey: "ssh-ed25519 AAAA", Fingerprint: "SHA256:x", Label: "box"}
	b, err := json.Marshal(withHK)
	if err != nil {
		t.Fatal(err)
	}
	var got Claim
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got != withHK {
		t.Fatalf("Claim JSON round-trip = %+v, want %+v", got, withHK)
	}
}
