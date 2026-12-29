package node

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestPercentUsed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		total, avail uint64
		want         int
	}{
		{100, 55, 45},
		{100, 100, 0},
		{100, 0, 100},
		{3, 1, 67},
		{0, 0, -1},   // unknown
		{10, 20, -1}, // nonsense
	}
	for _, c := range cases {
		if got := percentUsed(c.total, c.avail); got != c.want {
			t.Errorf("percentUsed(%d,%d) = %d, want %d", c.total, c.avail, got, c.want)
		}
	}
}

func TestParseProcStat(t *testing.T) {
	t.Parallel()
	s, ok := parseProcStat("cpu  10 20 30 40 50 60 70 80 90 100")
	if !ok {
		t.Fatal("valid line rejected")
	}
	if s.total != 550 { // 10+20+30+40+50+60+70+80+90+100
		t.Errorf("total = %d, want 550", s.total)
	}
	if s.idle != 90 { // idle 40 + iowait 50
		t.Errorf("idle = %d, want 90", s.idle)
	}
	for _, bad := range []string{"", "intr 5", "cpu 1 2", "cpu a b c d"} {
		if _, ok := parseProcStat(bad); ok {
			t.Errorf("parseProcStat(%q) accepted", bad)
		}
	}
}

func TestParseIostatCPU(t *testing.T) {
	t.Parallel()
	out := "              disk0       cpu    load average\n" +
		"    KB/t  tps  MB/s  us sy id   1m   5m   15m\n" +
		"    8.50  382  3.17   8  5 87  4.62 3.14 3.05\n" +
		"    7.16   19  0.13  12  8 80  4.62 3.14 3.05\n"
	if got := parseIostatCPU(out); got != 20 {
		t.Errorf("parseIostatCPU = %d, want 20 (100-80)", got)
	}
	// Two disks shift the CPU group to the right; idle is not column 6 here.
	multi := "              disk0               disk4       cpu    load average\n" +
		"    KB/t  tps  MB/s     KB/t  tps  MB/s  us sy id   1m   5m   15m\n" +
		"    8.17 2412 19.25    36.57    0  0.00   9  6 85  3.23 2.46 2.04\n" +
		"    7.63 8019 59.77     0.00    0  0.00  13  6 81  3.23 2.46 2.04\n"
	if got := parseIostatCPU(multi); got != 19 {
		t.Errorf("parseIostatCPU(multi-disk) = %d, want 19 (100-81)", got)
	}
	if got := parseIostatCPU("no samples here"); got != -1 {
		t.Errorf("parseIostatCPU(garbage) = %d, want -1", got)
	}
}

func TestParseVMStat(t *testing.T) {
	t.Parallel()
	out := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\n" +
		"Pages free:                                   305318.\n" +
		"Pages active:                                2725685.\n" +
		"Pages inactive:                              2728581.\n" +
		"Pages speculative:                              8448.\n" +
		"Pages wired down:                             363580.\n" +
		"Pages occupied by compressor:                1375616.\n"
	// 8,000,000 pages total; used = 2725685 + 363580 + 1375616 = 4,464,881 pages.
	total := uint64(16384) * 8_000_000
	got := parseVMStat(out, total)
	want := (4_464_881*100 + 8_000_000/2) / 8_000_000 // ≈ 56%
	if got != want {
		t.Errorf("parseVMStat = %d, want %d", got, want)
	}
	if parseVMStat(out, 0) != -1 {
		t.Error("parseVMStat with zero total should be -1")
	}
}

func TestDarwinStatsCacheNonBlockingAndTTL(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var nowMu sync.Mutex
		now := time.Unix(1000, 0)
		getNow := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			nowMu.Lock()
			now = now.Add(d)
			nowMu.Unlock()
		}

		var calls atomic.Int32
		started := make(chan int32, 4)
		release := make(chan struct{})
		done := make(chan struct{}, 4)

		var nextMu sync.Mutex
		nextCPU, nextMem := 42, 68

		cache := newDarwinStatsCache(2*time.Second, time.Second, getNow, func(ctx context.Context) (int, int) {
			n := calls.Add(1)
			started <- n
			<-release
			nextMu.Lock()
			c, m := nextCPU, nextMem
			nextMu.Unlock()
			defer func() { done <- struct{}{} }()
			return c, m
		})

		// First call returns immediately with (-1, -1) and starts 1 background refresh.
		t0 := time.Now()
		cpu, mem := cache.get()
		if time.Since(t0) > 50*time.Millisecond {
			t.Fatalf("first get() blocked for %v", time.Since(t0))
		}
		if cpu != -1 || mem != -1 {
			t.Fatalf("first get() = (%d, %d), want (-1, -1)", cpu, mem)
		}
		<-started

		// Concurrent call while refresh is in-flight must not start a duplicate refresh.
		cpu, mem = cache.get()
		if cpu != -1 || mem != -1 {
			t.Fatalf("in-flight get() = (%d, %d), want (-1, -1)", cpu, mem)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("sample calls while refreshing = %d, want 1", got)
		}

		// Complete first refresh; synctest.Wait ensures cache.refresh stores
		// the sample and exits before checking.
		release <- struct{}{}
		<-done
		synctest.Wait()
		cpu, mem = cache.get()
		if cpu != 42 || mem != 68 {
			t.Fatalf("post-refresh get() = (%d, %d), want (42, 68)", cpu, mem)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("fresh get() triggered extra sample: calls = %d", got)
		}

		// Advance past TTL: returns stale (42, 68) immediately and starts one refresh.
		nextMu.Lock()
		nextCPU, nextMem = 15, 70
		nextMu.Unlock()
		advance(3 * time.Second)

		t0 = time.Now()
		cpu, mem = cache.get()
		if time.Since(t0) > 50*time.Millisecond {
			t.Fatalf("stale get() blocked for %v", time.Since(t0))
		}
		if cpu != 42 || mem != 68 {
			t.Fatalf("stale get() = (%d, %d), want stale (42, 68)", cpu, mem)
		}
		<-started
		release <- struct{}{}
		<-done
		synctest.Wait()

		cpu, mem = cache.get()
		if cpu != 15 || mem != 70 {
			t.Fatalf("second refresh get() = (%d, %d), want (15, 70)", cpu, mem)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("total sample calls = %d, want 2", got)
		}
	})
}

func TestStatsDoesNotBlockOnDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only non-blocking check")
	}
	t0 := time.Now()
	st := stats()
	if elapsed := time.Since(t0); elapsed > 800*time.Millisecond {
		t.Fatalf("stats() took %v on darwin, want non-blocking (<800ms)", elapsed)
	}
	for name, v := range map[string]int{"cpu": st.CPU, "mem": st.Mem, "disk": st.Disk} {
		if v < -1 || v > 100 {
			t.Errorf("%s = %d, want -1..100", name, v)
		}
	}
}

// Verbatim excerpt around "HIDIdleTime" from a real macOS `ioreg -c IOHIDSystem`
// capture (/opt/data/cache/scratch/t_fed23ca3-ioreg-sample.txt, lines 2781-2791).
const ioregHIDSampleExcerpt = `    | | |   "IOMatchedAtBoot" = Yes
    | | |   "HIDServiceGlobalModifiersUsage" = 1
    | | |   "IOProviderClass" = "IOResources"
    | | |   "IOReportLegendPublic" = Yes
    | | |   "IOProbeScore" = 0
    | | |   "HIDIdleTime" = 153482500
    | | |   "HIDScrollCountIgnoreMomentumScrolls" = Yes
    | | |   "HIDScrollCountAccelerationFactor" = 163840
    | | |   "HIDServiceSupport" = Yes
    | | |   "HIDScrollCountMouseCanReset" = Yes
    | | |   "IOCFPlugInTypes" = {"0516B563-B15B-11DA-96EB-0014519758EF"="IOHIDFamily.kext/Contents/PlugIns/IOHIDNXEventRouter.plugin"}
`

func TestParseHIDIdleTime(t *testing.T) {
	t.Parallel()

	got, ok := parseHIDIdleTime([]byte(ioregHIDSampleExcerpt))
	want := 153482500 * time.Nanosecond
	if !ok || got != want {
		t.Fatalf("parseHIDIdleTime(sample) = (%v, %v), want (%v, true)", got, ok, want)
	}

	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "missing_property", in: "    | | |   \"IOProbeScore\" = 0\n"},
		{name: "non_numeric", in: "    | | |   \"HIDIdleTime\" = bogus\n"},
		{name: "negative", in: "    | | |   \"HIDIdleTime\" = -42\n"},
		{name: "missing_equals", in: "    | | |   \"HIDIdleTime\" 153482500\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if d, ok := parseHIDIdleTime([]byte(tc.in)); ok || d != 0 {
				t.Fatalf("parseHIDIdleTime(%q) = (%v, %v), want (0, false)", tc.in, d, ok)
			}
		})
	}
}

func TestParseXprintidle(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   string
		want time.Duration
	}{
		{name: "zero", in: "0\n", want: 0},
		{name: "milliseconds", in: "15250\n", want: 15250 * time.Millisecond},
		{name: "trimmed", in: "  4200 \r\n", want: 4200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseXprintidle([]byte(tc.in))
			if !ok || got != tc.want {
				t.Fatalf("parseXprintidle(%q) = (%v, %v), want (%v, true)", tc.in, got, ok, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "whitespace", in: "   \n"},
		{name: "non_numeric", in: "error: cannot open display\n"},
		{name: "negative", in: "-100\n"},
		{name: "overflow", in: "9999999999999999999\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if d, ok := parseXprintidle([]byte(tc.in)); ok || d != 0 {
				t.Fatalf("parseXprintidle(%q) = (%v, %v), want (0, false)", tc.in, d, ok)
			}
		})
	}
}
