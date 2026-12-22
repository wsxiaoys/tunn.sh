package node

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"tunn.sh/internal/winconsole"
)

var (
	labelsOnce sync.Once
	labelsVal  []string
)

// labels describes the machine: os/arch, CPUs, memory, GPUs.
func labels() []string {
	labelsOnce.Do(func() {
		l := []string{runtime.GOOS + "/" + runtime.GOARCH, fmt.Sprintf("%d cpu", runtime.NumCPU())}
		if mem := memBytes(); mem > 0 {
			l = append(l, fmt.Sprintf("%dG", (mem+(1<<29))>>30))
		}
		if g := gpus(); g != "" {
			l = append(l, "gpu="+g)
		}
		labelsVal = l
	})
	return labelsVal
}

func memBytes() int64 {
	switch runtime.GOOS {
	case "linux":
		f, err := os.Open("/proc/meminfo")
		if err != nil {
			return 0
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) >= 2 && fields[0] == "MemTotal:" {
				kb, _ := strconv.ParseInt(fields[1], 10, 64)
				return kb * 1024
			}
		}
	case "darwin":
		out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
		if err == nil {
			n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			return n
		}
	}
	return 0
}

func nvidiaSMICmd() *exec.Cmd {
	cmd := exec.Command("nvidia-smi", "--query-gpu=name", "--format=csv,noheader")
	winconsole.HideWindow(cmd)
	return cmd
}

// gpus summarizes NVIDIA GPUs ("2xA100"), if nvidia-smi is available.
func gpus() string {
	out, err := nvidiaSMICmd().Output()
	if err != nil {
		return ""
	}
	counts := map[string]int{}
	var order []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		for _, p := range []string{"NVIDIA ", "GeForce ", "Tesla "} {
			name = strings.TrimPrefix(name, p)
		}
		if f := strings.Fields(name); len(f) > 0 {
			name = f[0]
		}
		if counts[name] == 0 {
			order = append(order, name)
		}
		counts[name]++
	}
	var parts []string
	for _, n := range order {
		parts = append(parts, fmt.Sprintf("%dx%s", counts[n], n))
	}
	return strings.Join(parts, ",")
}
