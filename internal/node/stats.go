package node

import (
	"bufio"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// sysStats is the web terminal status bar's sample: percentages (0–100) of
// CPU busy, memory used, and used space on the filesystem holding the home
// directory. A part that can't be read is -1.
type sysStats struct {
	CPU  int `json:"cpu"`
	Mem  int `json:"mem"`
	Disk int `json:"disk"`
}

// stats samples the machine for a web terminal's status bar. It is best
// effort: an unknown part is -1, and an old node that never answers is fine.
func stats() sysStats {
	return sysStats{CPU: cpuPercent(), Mem: memPercent(), Disk: diskPercent()}
}

// percentUsed is used/total as a rounded percentage; -1 is nonsense.
func percentUsed(total, avail uint64) int {
	if total == 0 || avail > total {
		return -1
	}
	return int(((total-avail)*100 + total/2) / total)
}

// ── CPU ────────────────────────────────────────────────────────────────────

var (
	cpuMu   sync.Mutex
	cpuPrev cpuSample
	cpuHave bool
)

type cpuSample struct{ total, idle uint64 }

// cpuPercent is CPU busy since the last call, or -1 when there is no
// previous sample (the first request after a node starts).
func cpuPercent() int {
	if runtime.GOOS == "darwin" {
		return cpuPercentDarwin()
	}
	return cpuPercentLinux()
}

// cpuPercentLinux reads the cumulative counters in /proc/stat and diffs them
// against the previous call.
func cpuPercentLinux() int {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return -1
	}
	line, _, _ := strings.Cut(string(b), "\n")
	s, ok := parseProcStat(line)
	if !ok {
		return -1
	}
	cpuMu.Lock()
	have, prev := cpuHave, cpuPrev
	cpuPrev, cpuHave = s, true
	cpuMu.Unlock()
	if !have || s.total <= prev.total {
		return -1
	}
	total := s.total - prev.total
	idle := s.idle - prev.idle
	if idle > total {
		idle = total
	}
	return int(((total-idle)*100 + total/2) / total)
}

// parseProcStat reads the aggregate `cpu` line of /proc/stat. Fields are
// user, nice, system, idle, iowait, irq, softirq, steal, …; idle is idle +
// iowait, everything sums to total.
func parseProcStat(line string) (cpuSample, bool) {
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return cpuSample{}, false
	}
	var total, idle uint64
	for i, v := range f[1:] {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			break
		}
		total += n
		if i == 3 || i == 4 { // idle, iowait
			idle += n
		}
	}
	if total == 0 {
		return cpuSample{}, false
	}
	return cpuSample{total: total, idle: idle}, true
}

// cpuPercentDarwin takes two iostat samples (a second apart) and reads the
// idle column of the last one; macOS has no cheap cumulative CPU counters.
func cpuPercentDarwin() int {
	out, err := exec.Command("iostat", "-c", "2").Output()
	if err != nil {
		return -1
	}
	return parseIostatCPU(string(out))
}

// parseIostatCPU reads the CPU idle column of the last data line. The row is
// one KB/t tps MB/s group per disk, then the CPU group (us sy id) and the three
// load-average columns — so idle is the fourth field from the end, whatever the
// number of disks iostat listed.
func parseIostatCPU(out string) int {
	var last []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 6 {
			if _, err := strconv.ParseFloat(f[0], 64); err == nil {
				last = f
			}
		}
	}
	if last == nil {
		return -1
	}
	idle, err := strconv.ParseFloat(last[len(last)-4], 64)
	if err != nil {
		return -1
	}
	return int(100 - idle + 0.5)
}

// ── memory ─────────────────────────────────────────────────────────────────

func memPercent() int {
	if runtime.GOOS == "darwin" {
		return memPercentDarwin()
	}
	return memPercentLinux()
}

// memPercentLinux is (MemTotal − MemAvailable) / MemTotal.
func memPercentLinux() int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return -1
	}
	defer f.Close()
	var total, avail uint64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = v * 1024
		case "MemAvailable:":
			avail = v * 1024
		}
	}
	return percentUsed(total, avail)
}

// memPercentDarwin estimates used memory from `vm_stat` against hw.memsize.
func memPercentDarwin() int {
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return -1
	}
	raw, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return -1
	}
	total, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || total == 0 {
		return -1
	}
	return parseVMStat(string(out), total)
}

// parseVMStat estimates used memory as active + wired + compressed pages,
// over the machine's total. It reads the page size off the first line.
func parseVMStat(out string, total uint64) int {
	pageSize := uint64(4096)
	vals := map[string]uint64{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "page size of "); i >= 0 {
			if n, err := strconv.ParseUint(strings.Fields(line[i+len("page size of "):])[0], 10, 64); err == nil {
				pageSize = n
			}
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(strings.TrimSuffix(strings.TrimSpace(v), "."))
		if len(fields) == 0 {
			continue
		}
		if n, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
			vals[strings.TrimSpace(k)] = n
		}
	}
	used := (vals["Pages active"] + vals["Pages wired down"] + vals["Pages occupied by compressor"]) * pageSize
	if total == 0 {
		return -1
	}
	if used > total {
		used = total
	}
	return int((used*100 + total/2) / total)
}

// ── disk ───────────────────────────────────────────────────────────────────

// diskPercent is used space on the filesystem holding the home directory
// (the one a web shell starts in, and where uploads land).
func diskPercent() int {
	dir, err := os.UserHomeDir()
	if err != nil || dir == "" {
		dir = "/"
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return -1
	}
	return percentUsed(st.Blocks, st.Bavail)
}
