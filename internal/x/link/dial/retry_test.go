package dial

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
)

// retryScriptTransport is a scripted RelayTransport whose DialRelay callback
// receives the 1-based call count so a test can fail the first attempt with a
// transient error and succeed on the retry.
type retryScriptTransport struct {
	*stubRelayTransport
	dials atomic.Int32
}

func newRetryScriptTransport(punchErr error, dialFn func(call int32) (duplex, error)) *retryScriptTransport {
	t := &retryScriptTransport{}
	t.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(link.PunchReq) (link.PunchResp, error) {
					return link.PunchResp{}, punchErr
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (duplex, error) {
			n := t.dials.Add(1)
			return dialFn(n)
		},
		RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
			return link.RelayResp{}, errors.New("no peer relay")
		},
	}
	return t
}

// TestColdStartRetriesTransientRelayFailure proves that a transient TCP or DNS
// failure on the initial cold-start relay dial is retried and succeeds once
// the relay recovers.
func TestColdStartRetriesTransientRelayFailure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		firstErr error
	}{
		{"tcp_conn_refused", errors.New("ssh: connect to host relay port 22: Connection refused")},
		{"dns_temporary", &net.DNSError{Err: "server misbehaving", Name: "tunn.sh", IsTemporary: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := newRetryScriptTransport(
				errors.New("ssh: dial tcp: i/o timeout"),
				func(call int32) (duplex, error) {
					if call == 1 {
						return nil, tc.firstErr
					}
					return eofDuplex{}, nil
				},
			)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := Dial(ctx, errSurfaceConfig(t, tr))
			if err != nil {
				t.Fatalf("Dial returned %v; want nil after retrying transient failure", err)
			}
			_ = conn.Close()
			if n := tr.dials.Load(); n != 2 {
				t.Fatalf("DialRelay called %d time(s), want 2", n)
			}
		})
	}
}

// TestColdStartNoRetryOnRelayRefusal proves that a definitive server refusal
// surfaced by the relay (unknown/offline/denied) is never retried and fails
// immediately with the exact server message.
func TestColdStartNoRetryOnRelayRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		code string
		msg  string
	}{
		{link.ErrCodeNotFound, `tunn.sh: unknown node "gpu2"`},
		{link.ErrCodeOffline, `tunn.sh: gpu is offline`},
		{link.ErrCodeDenied, `tunn.sh: permission denied`},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			tr := newErrSurfaceTransport(
				errors.New("ssh: dial tcp: i/o timeout"),
				link.NewSignalError(tc.code, tc.msg),
				nil,
			)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := Dial(ctx, errSurfaceConfig(t, tr))
			if err == nil {
				t.Fatalf("Run returned nil; want refusal %q", tc.msg)
			}
			if err.Error() != tc.msg {
				t.Fatalf("Run error = %q, want %q", err.Error(), tc.msg)
			}
			if n := tr.dials.Load(); n != 1 {
				t.Fatalf("DialRelay called %d time(s), want 1 (refusal must not retry)", n)
			}
		})
	}
}

// TestColdStartBackoffBudget verifies that an empty non-nil ColdStartBackoff
// disables retries and that a persistently transient failure stops once the
// backoff schedule is exhausted.
func TestColdStartBackoffBudget(t *testing.T) {
	t.Parallel()
	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		tr := newErrSurfaceTransport(
			errors.New("ssh: dial tcp: i/o timeout"),
			syscall.ECONNREFUSED,
			nil,
		)
		cfg := errSurfaceConfig(t, tr)
		cfg.ColdStartBackoff = []time.Duration{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := Dial(ctx, cfg)
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("Run error = %v, want ECONNREFUSED", err)
		}
		if n := tr.dials.Load(); n != 1 {
			t.Fatalf("DialRelay called %d time(s), want 1 when retries are disabled", n)
		}
	})
	t.Run("exhausted", func(t *testing.T) {
		t.Parallel()
		tr := newErrSurfaceTransport(
			errors.New("ssh: dial tcp: i/o timeout"),
			syscall.ECONNREFUSED,
			nil,
		)
		cfg := errSurfaceConfig(t, tr)
		cfg.ColdStartBackoff = []time.Duration{2 * time.Millisecond, 2 * time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := Dial(ctx, cfg)
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("Run error = %v, want ECONNREFUSED", err)
		}
		if n := tr.dials.Load(); n != 3 {
			t.Fatalf("DialRelay called %d time(s), want 3 (1 initial + 2 retries)", n)
		}
	})
}

// TestTransientDialError pins the conservative classification of cold-start
// errors into retryable transport blips vs non-retryable refusals,
// cancellations, and unknown failures.
func TestTransientDialError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"dns_temporary", &net.DNSError{Err: "server misbehaving", Name: "tunn.sh", IsTemporary: true}, true},
		{"dns_timeout", &net.DNSError{Err: "i/o timeout", Name: "tunn.sh", IsTimeout: true}, true},
		{"dns_permanent", &net.DNSError{Err: "no such host", Name: "tunn.sh", IsNotFound: true}, false},
		{"econnrefused", syscall.ECONNREFUSED, true},
		{"etimedout", syscall.ETIMEDOUT, true},
		{"ehostunreach", syscall.EHOSTUNREACH, true},
		{"enetunreach", syscall.ENETUNREACH, true},
		{"econnreset", syscall.ECONNRESET, true},
		{"ssh_dns_temporary", errors.New("ssh: Could not resolve hostname relay: Temporary failure in name resolution"), true},
		{"ssh_conn_refused", errors.New("ssh: connect to host relay port 22: connection refused"), true},
		{"ssh_op_timed_out", errors.New("ssh: connect to host relay port 22: Operation timed out"), true},
		{"ssh_no_route", errors.New("ssh: connect to host relay port 22: No route to host"), true},
		{"ssh_net_unreach", errors.New("ssh: connect to host relay port 22: Network is unreachable"), true},
		{"ssh_conn_reset", errors.New("kex_exchange_identification: read: Connection reset by peer"), true},
		{"no_path", &noPathError{target: "gpu2.tunn"}, true},
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline_exceeded", context.DeadlineExceeded, false},
		{"refusal_offline", link.NewSignalError(link.ErrCodeOffline, "tunn.sh: gpu is offline"), false},
		{"refusal_not_found", link.NewSignalError(link.ErrCodeNotFound, `tunn.sh: unknown node "gpu2"`), false},
		{"refusal_denied", link.NewSignalError(link.ErrCodeDenied, "tunn.sh: permission denied"), false},
		{"plain_unknown_node", errors.New(`tunn.sh: unknown node "gpu2"`), false},
		{"exit_255", errors.New("exit status 255"), false},
		{"unsupported", errors.New("tunn.sh: unsupported: the node's tunn client is too old for punch streams; update it"), false},
	}
	for _, tc := range cases {
		if got := transientDialError(tc.err); got != tc.want {
			t.Errorf("transientDialError(%s: %v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

func TestNoPathErrorMatchesErrNoDirectPath(t *testing.T) {
	t.Parallel()
	err := &noPathError{target: "gpu2.tunn"}
	if !errors.Is(err, ErrNoDirectPath) {
		t.Fatalf("errors.Is(%v, ErrNoDirectPath) = false, want true", err)
	}
	if !strings.Contains(err.Error(), "no path to gpu2.tunn") {
		t.Fatalf("noPathError.Error() = %q, want substring %q", err.Error(), "no path to gpu2.tunn")
	}
}

func TestBackoffJitterBoundsAndDeterminism(t *testing.T) {
	t.Parallel()

	// Non-positive durations are untouched.
	if got := jitterBackoff(0); got != 0 {
		t.Fatalf("jitterBackoff(0) = %v, want 0", got)
	}
	if got := jitterBackoff(-time.Second); got != -time.Second {
		t.Fatalf("jitterBackoff(-1s) = %v, want -1s", got)
	}

	// Default backoffs jitter within ±20% and vary across calls.
	base := time.Second
	lo := time.Duration(float64(base) * 0.8)
	hi := time.Duration(float64(base) * 1.2)
	seen := make(map[time.Duration]struct{})
	for i := 0; i < 64; i++ {
		d := jitterBackoff(base)
		if d < lo || d > hi {
			t.Fatalf("jitterBackoff(%v) = %v, outside [%v, %v]", base, d, lo, hi)
		}
		seen[d] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("jitterBackoff produced only %d distinct value(s), expected variation", len(seen))
	}

	// Runner default schedules stay within ±20% of their defaults.
	rDefault := &runner{}
	for i := 0; i < 32; i++ {
		d, ok := rDefault.coldStartRetry(syscall.ECONNREFUSED, 0)
		if !ok {
			t.Fatal("coldStartRetry(ECONNREFUSED, 0) = false, want true")
		}
		want := defaultColdStartBackoff[0]
		if d < want*4/5 || d > want*6/5 {
			t.Fatalf("coldStartRetry = %v, outside ±20%% of %v", d, want)
		}

		ud := rDefault.upgradeBackoff(0)
		uWant := DefaultUpgradeBackoff[0]
		if ud < uWant*4/5 || ud > uWant*6/5 {
			t.Fatalf("upgradeBackoff = %v, outside ±20%% of %v", ud, uWant)
		}

		dd := rDefault.degradeBackoff(0)
		dWant := DefaultDegradeBackoff[0]
		if dd < dWant*4/5 || dd > dWant*6/5 {
			t.Fatalf("degradeBackoff = %v, outside ±20%% of %v", dd, dWant)
		}
	}

	// Explicit custom backoff overrides remain deterministic.
	rCustom := &runner{
		cfg: Config{
			ColdStartBackoff: []time.Duration{17 * time.Millisecond},
			UpgradeBackoff:   []time.Duration{23 * time.Millisecond},
			DegradeBackoff:   []time.Duration{29 * time.Millisecond},
		},
	}
	for i := 0; i < 16; i++ {
		if d, ok := rCustom.coldStartRetry(syscall.ECONNREFUSED, 0); !ok || d != 17*time.Millisecond {
			t.Fatalf("custom coldStartRetry = (%v, %v), want (17ms, true)", d, ok)
		}
		if d := rCustom.upgradeBackoff(0); d != 23*time.Millisecond {
			t.Fatalf("custom upgradeBackoff = %v, want 23ms", d)
		}
		if d := rCustom.degradeBackoff(0); d != 29*time.Millisecond {
			t.Fatalf("custom degradeBackoff = %v, want 29ms", d)
		}
	}
}
