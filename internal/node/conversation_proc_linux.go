//go:build linux

package node

import (
	"os"
	"strconv"
	"strings"
)

const isLinux = true

// userHZ is Linux's USER_HZ: the clock-tick rate /proc reports start times in.
const userHZ = 100

// snapshotProc walks /proc once, collecting each process's parent, executable,
// command line, working directory and start time. A process that exits during
// the walk simply does not appear.
func snapshotProc() []procInfo {
	btime := procBtime()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var list []procInfo
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		p := procInfo{PID: pid}
		if b, err := os.ReadFile("/proc/" + e.Name() + "/stat"); err == nil {
			if ppid, start, ok := procStatFields(string(b)); ok {
				p.PPID = ppid
				if btime > 0 {
					p.Start = btime + start/userHZ
				}
			}
		}
		if exe, err := os.Readlink("/proc/" + e.Name() + "/exe"); err == nil {
			p.Exe = exe
		}
		if b, err := os.ReadFile("/proc/" + e.Name() + "/cmdline"); err == nil {
			for _, a := range strings.Split(strings.TrimRight(string(b), "\x00"), "\x00") {
				if a != "" {
					p.Argv = append(p.Argv, a)
				}
			}
		}
		if cwd, err := os.Readlink("/proc/" + e.Name() + "/cwd"); err == nil {
			p.Cwd = cwd
		}
		list = append(list, p)
	}
	return list
}

// procStatFields reads a process's ppid and start time out of /proc/pid/stat.
// The comm field is parenthesized and may itself hold spaces or parentheses,
// so the fields are counted from after the LAST ')'.
func procStatFields(stat string) (ppid int, start int64, ok bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 || i+2 > len(stat) {
		return 0, 0, false
	}
	f := strings.Fields(stat[i+1:])
	// f[0] is state; ppid is the second field, starttime the twentieth.
	if len(f) < 20 {
		return 0, 0, false
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil {
		return 0, 0, false
	}
	start, err = strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return ppid, start, true
}

// procBtime is the system boot time in Unix seconds, so a process's start
// time can be expressed as an absolute instant.
func procBtime() int64 {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err == nil {
				return n
			}
		}
	}
	return 0
}

// procStart reads one process's start time (Unix seconds) from /proc/<pid>/stat.
func procStart(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	btime := procBtime()
	if btime <= 0 {
		return 0
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	_, start, ok := procStatFields(string(b))
	if !ok {
		return 0
	}
	return btime + start/userHZ
}

// procOpenFiles lists the target paths of open file descriptors for pid.
func procOpenFiles(pid int) []string {
	if pid <= 0 {
		return nil
	}
	dir := "/proc/" + strconv.Itoa(pid) + "/fd"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if target, err := os.Readlink(dir + "/" + e.Name()); err == nil && strings.HasPrefix(target, "/") {
			out = append(out, target)
		}
	}
	return out
}
