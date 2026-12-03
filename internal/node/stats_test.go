package node

import "testing"

func TestPercentUsed(t *testing.T) {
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
