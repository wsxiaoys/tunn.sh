package integration

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tunnmesh "tunn.sh/internal/mesh"
)

// The per-node rate limit with stock OpenSSH: all `ssh -J` data streams to a
// node share one token bucket of size mesh.DefaultNodeBurst refilling at
// --node-rate bytes per second, both directions together. Different nodes
// have independent buckets. The rate is set well above the default so the test
// stays fast; the burst is the real one.
func TestNodeRateLimit(t *testing.T) {
	const bytesPerSec = 10_000_000
	const burst = tunnmesh.DefaultNodeBurst
	const past = 2 * bytesPerSec // 2 s shaped at bytesPerSec
	m := newMeshOpts(t, func(ms []member) []member { return ms }, false,
		"--node-rate", strconv.Itoa(bytesPerSec))
	m.connect("gpu")
	m.connect("auto") // node-auto: independent second node

	// uploadTo pushes n bytes to target through one session and returns how
	// long the session took.
	uploadTo := func(target string, n int) time.Duration {
		t.Helper()
		start := time.Now()
		r := m.run("mac", "ssh", strings.Repeat("x", n), "-J", host, target, "wc -c")
		d := time.Since(start)
		if got, _ := strconv.Atoi(strings.TrimSpace(r.stdout)); r.code != 0 || got != n {
			t.Fatalf("upload %d bytes to %s: %+v", n, target, r)
		}
		return d
	}
	upload := func(n int) time.Duration {
		t.Helper()
		return uploadTo("gpu.tunn", n)
	}
	shaped := func(what string, d time.Duration, wantBytes int) {
		t.Helper()
		want := time.Duration(wantBytes) * time.Second / bytesPerSec
		t.Logf("%s: %s (want ≈ %s for %d B at %d B/s)",
			what, d.Round(time.Millisecond), want, wantBytes, bytesPerSec)
		if d < want*3/4 || d > want*5/2 {
			t.Fatalf("%s took %s; want ≈ %s", what, d, want)
		}
	}

	// Run under-burst on node-auto so gpu's bucket stays completely full for the
	// shaped-upload measurement below without waiting 1.2s to refill. By the time
	// the last subtest checks node-auto (~9s later), node-auto's 1s bucket has
	// fully refilled.
	t.Run("under the burst is not delayed", func(t *testing.T) {
		n := burst * 3 / 4
		d := uploadTo("node-auto.tunn", n)
		t.Logf("upload: %d KB in %s (under %d KB burst)", n/1_000, d.Round(time.Millisecond), burst/1_000)
		if d > 1500*time.Millisecond {
			t.Fatalf("upload of %d bytes under the %d byte burst took %s; want no shaping", n, burst, d)
		}
	})

	t.Run("upload past the burst is shaped", func(t *testing.T) {
		shaped("upload", upload(burst+past), past)
	})

	// Immediately after the previous subtest, gpu's bucket is empty: a new
	// session cannot harvest a fresh burst.
	t.Run("rapid sequential sessions do not get a fresh burst", func(t *testing.T) {
		d := upload(burst)
		shaped("sequential burst-sized upload on empty bucket", d, burst)
	})

	// Bucket is still empty: downloading past bytes takes past/bytesPerSec.
	t.Run("download past the burst is shaped", func(t *testing.T) {
		n := past
		start := time.Now()
		r := m.run("mac", "ssh", "", "-J", host, "gpu.tunn", fmt.Sprintf("head -c %d /dev/zero", n))
		d := time.Since(start)
		if r.code != 0 || len(r.stdout) != n {
			t.Fatalf("download %d bytes: code %d, got %d bytes, %s", n, r.code, len(r.stdout), r.stderr)
		}
		shaped("download", d, past)
	})

	// Bucket is empty: two concurrent uploads of past bytes each (2×past total)
	// share one bucket, so wall-clock completion is ≈ 2×past/bytesPerSec (4 s).
	t.Run("concurrent sessions to the same node share one bucket", func(t *testing.T) {
		start := time.Now()
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { upload(past) })
		}
		wg.Wait()
		shaped("2 concurrent uploads sharing one bucket", time.Since(start), 2*past)
	})

	// While gpu's bucket is depleted, a different node (node-auto) still has
	// its own full burst and finishes promptly.
	t.Run("different nodes have independent buckets", func(t *testing.T) {
		n := burst * 3 / 4
		d := uploadTo("node-auto.tunn", n)
		t.Logf("upload to node-auto while gpu depleted: %d KB in %s", n/1_000, d.Round(time.Millisecond))
		if d > 1500*time.Millisecond {
			t.Fatalf("upload to node-auto took %s; want own independent burst", d)
		}
	})
}
