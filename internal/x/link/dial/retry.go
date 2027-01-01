package dial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"time"
)

// defaultColdStartBackoff is the retry schedule for transient cold-start
// failures (before a session is established), e.g. DNS or TCP blips right after
// laptop wake or a network switch. Two retries at 250ms and 1s add at most
// ~1.25s, keeping within the ~1s per-retry ceiling and the <= ~2s total added
// latency cap so a genuinely dead target still fails fast.
var defaultColdStartBackoff = []time.Duration{
	250 * time.Millisecond,
	time.Second,
}

// ErrNoDirectPath is matched by errors.Is when a transport race finishes
// without any candidate path answering (e.g. direct / direct-wan UDP is
// blocked).
var ErrNoDirectPath = errors.New("no path")

// noPathError is returned by a transport race when no candidate answered and
// the relay failed without a specific message of its own (e.g. a bare EOF or a
// silently timed-out connect). Keeping it typed lets callers and the cold-start
// retry loop recognize it via errors.Is(err, ErrNoDirectPath) without string
// matching while preserving the exact user-visible error text.
type noPathError struct {
	target   string
	rejected bool
}

func (e *noPathError) Error() string {
	return fmt.Sprintf("tunn.sh: no path to %s (no candidate answered and the relay failed)", e.target)
}

func (e *noPathError) Is(target error) bool {
	return target == ErrNoDirectPath
}

func (r *runner) coldStartBackoff() []time.Duration {
	if r.cfg.ColdStartBackoff != nil {
		return r.cfg.ColdStartBackoff
	}
	return defaultColdStartBackoff
}

// coldStartRetry reports whether a cold-start failure on the given 0-based
// attempt should be retried and how long to wait before the next attempt.
// Refusals, non-transient errors, and attempts past the backoff budget return
// (0, false).
func (r *runner) coldStartRetry(err error, attempt int) (time.Duration, bool) {
	backoff := r.coldStartBackoff()
	if attempt < 0 || attempt >= len(backoff) || !transientDialError(err) {
		return 0, false
	}
	d := backoff[attempt]
	if r.cfg.ColdStartBackoff == nil && r.newTimer == nil && r.cfg.newTimer == nil {
		d = jitterBackoff(d)
	}
	return d, true
}

// transientSSHSubstrings are the ssh(1) and resolver stderr phrasings for
// transient network failures. The relay transport surfaces ssh's stderr text
// verbatim as a plain error, so matching these exact phrasings is the only way
// to classify them without broadening into generic words or server refusals.
var transientSSHSubstrings = []string{
	"temporary failure in name resolution",
	"resource temporarily unavailable",
	"could not resolve hostname",
	"connection refused",
	"connection timed out",
	"operation timed out",
	"no route to host",
	"network is unreachable",
	"connection reset by peer",
}

// transientDialError reports whether err represents a transient cold-start
// network failure worth retrying. Classification is intentionally conservative:
// caller cancellations, deadlines, and definitive server refusals
// (unknown/offline/denied) are never transient.
func transientDialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if definitiveRefusal(err) {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && (dnsErr.IsTemporary || dnsErr.IsTimeout) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.ECONNRESET) ||
		isOSTransientDialErr(err) {
		return true
	}
	var npe *noPathError
	if errors.As(err, &npe) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, sub := range transientSSHSubstrings {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}
