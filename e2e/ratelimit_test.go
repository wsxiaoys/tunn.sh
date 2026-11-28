package e2e

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tunnmesh "tunn.sh/internal/mesh"
)

// The per-session rate limit with stock OpenSSH: each `ssh -J` session to a
// node moves its burst (mesh.DefaultSessionBurst; it has no flag) unshaped,
// then --session-rate bytes per second, both directions together, and every
// session has its own bucket. The rate is set well above the default so the
// test stays fast; the burst is the real one.
func TestSessionRateLimit(t *testing.T) {
	const bytesPerSec = 1_000_000
	const burst = tunnmesh.DefaultSessionBurst
	const past = 2 * bytesPerSec // bytes past the burst: 2 s shaped
	m := newMeshOpts(t, func(ms []member) []member { return ms }, false,
		"--session-rate", strconv.Itoa(bytesPerSec))
	m.connect("gpu")

	// upload pushes n bytes to the node through one session and returns
	// how long the session took.
	upload := func(n int) time.Duration {
		t.Helper()
		start := time.Now()
		r := m.run("mac", "ssh", strings.Repeat("x", n), "-J", host, "node+gpu", "wc -c")
		d := time.Since(start)
		if got, _ := strconv.Atoi(strings.TrimSpace(r.stdout)); r.code != 0 || got != n {
			t.Fatalf("upload %d bytes: %+v", n, r)
		}
		return d
	}
	shapedRate := func(d time.Duration) float64 { return past / d.Seconds() }
	// Shaped ≈ the rate: past/rate seconds, plus the handshake and the
	// SSH framing, which spend the bucket too.
	shaped := func(what string, d time.Duration) {
		t.Helper()
		t.Logf("%s: %d MB in %s ⇒ %.0f B/s past the burst (rate %d B/s)",
			what, (burst+past)/1_000_000, d.Round(time.Millisecond), shapedRate(d), bytesPerSec)
		if d < 1500*time.Millisecond || d > 5*time.Second {
			t.Fatalf("%s took %s; want ≈ %s, %d bytes past the burst at %d B/s", what, d, time.Duration(past/bytesPerSec)*time.Second, past, bytesPerSec)
		}
	}

	t.Run("upload past the burst is shaped", func(t *testing.T) {
		shaped("upload", upload(burst+past))
	})

	t.Run("download past the burst is shaped", func(t *testing.T) {
		n := burst + past
		start := time.Now()
		r := m.run("mac", "ssh", "", "-J", host, "node+gpu", fmt.Sprintf("head -c %d /dev/zero", n))
		d := time.Since(start)
		if r.code != 0 || len(r.stdout) != n {
			t.Fatalf("download %d bytes: code %d, got %d bytes, %s", n, r.code, len(r.stdout), r.stderr)
		}
		shaped("download", d)
	})

	t.Run("under the burst is not delayed", func(t *testing.T) {
		n := burst * 3 / 4
		d := upload(n)
		t.Logf("upload: %d MB in %s (shaped from an empty bucket it would take %s)",
			n/1_000_000, d.Round(time.Millisecond), time.Duration(n/bytesPerSec)*time.Second)
		if d > 2*time.Second {
			t.Fatalf("upload of %d bytes under the %d byte burst took %s; want no shaping", n, burst, d)
		}
	})

	t.Run("concurrent sessions have their own buckets", func(t *testing.T) {
		// Sharing one bucket, two sessions would take 2×burst+2×past
		// less one burst at the rate: 12 s, not 2.
		var wg sync.WaitGroup
		ds := make([]time.Duration, 2)
		for i := range ds {
			wg.Go(func() { ds[i] = upload(burst + past) })
		}
		wg.Wait()
		for i, d := range ds {
			shaped(fmt.Sprintf("concurrent upload %d", i+1), d)
		}
	})
}
