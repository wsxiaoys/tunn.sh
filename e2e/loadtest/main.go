// Command loadtest is tunn.sh's local edge load harness: it stands up one
// real edge (cmd/tunn.sh) on an in-process miniredis, connects real cmd/tunn
// node binaries to it, and ramps a separate generator process (e2e/loadgen)
// until the edge saturates. It prints the six numbers the capacity table
// needs — tunnels held, concurrent spliced sessions, MB/s, packets/s, CPU%,
// RSS — plus the edge's syscalls/s, and needs no Fly account.
//
// The generator is a child process on purpose: locally it shares the machine
// with the edge, but the shape (a separate process driving one edge over
// TCP) is exactly what the remote measurement puts on a second Fly machine,
// so nothing has to be rewritten to take it off this host:
//
//	--redis URL   keep the room in a real Redis instead of a miniredis
//	--server ADDR drive an edge already running at ADDR (no local edge, no pid)
//
// That is what the Fly generator runs (.prod/fly.load-gen.toml, image built by
// scripts/loadtest-fly/Dockerfile): the edge's own machine samples its /proc
// (scripts/loadtest-fly/sampler.sh) and the two halves are joined afterwards.
//
//	go run ./e2e/loadtest            # after `make build` (or: make loadtest)
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

// clockTicks is the kernel's USER_HZ: /proc/<pid>/stat reports utime/stime in
// these ticks. 100 on every Linux this runs on.
const clockTicks = 100.0

func main() {
	var (
		binDir   = flag.String("bin", "bin", "directory holding tunn.sh, tunn and loadgen")
		loadgen  = flag.String("loadgen", "", "loadgen binary (default <bin>/loadgen)")
		nodes    = flag.Int("nodes", 4, "node binaries to connect to the edge (tunnels held)")
		steps    = flag.String("steps", "", "explicit comma-separated session counts; default doubles --start up to --max")
		start    = flag.Int("start", 1, "first session count of the doubling ramp")
		maxSess  = flag.Int("max", 16, "largest session count of the ramp")
		warmup   = flag.Duration("warmup", 3*time.Second, "settle time per step, excluded from the rates")
		dur      = flag.Duration("duration", 10*time.Second, "measured window per step")
		packet   = flag.Int("packet", 4096, "application frame size in bytes (the unit of packets/s)")
		target   = flag.Float64("cpu-target", 85, "stop ramping once the edge is at this CPU% of one core")
		redisURL = flag.String("redis", "", "keep the rooms in this Redis (redis://…) instead of an in-process miniredis")
		server   = flag.String("server", "", "drive an edge already running at HOST:PORT instead of starting one locally (the Fly generator)")
		edgeID   = flag.String("edge-id", "", "the --server edge's id; empty counts the tunn:node:* leases instead")
		dir      = flag.String("dir", "", "keep the harness state here instead of a temporary directory")
		out      = flag.String("json", "", "write the run's full result JSON here")
		keep     = flag.Bool("keep", false, "keep the state directory")
		quiet    = flag.Bool("quiet", false, "suppress the generators' own output")
	)
	flag.Parse()

	if *loadgen == "" {
		*loadgen = filepath.Join(*binDir, "loadgen")
	}
	h, err := newHarness(harnessOpts{
		Bin: *binDir, Loadgen: *loadgen, Nodes: *nodes, Dir: *dir,
		Redis: *redisURL, Server: *server, EdgeID: *edgeID,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadtest:", err)
		os.Exit(1)
	}
	defer h.cleanup(*keep)

	run := runSpec{Warmup: *warmup, Duration: *dur, Packet: *packet, CPUPercent: *target}
	run.Steps = stepList(*steps, *start, *maxSess)
	h.quiet = *quiet
	id := h.edgeID
	if id == "" {
		id = "remote"
	}
	fmt.Printf("edge %s on %s · %d node tunnels\n", id, h.addr, len(h.nodes))

	rr := &harnessResult{Nodes: len(h.nodes), EdgeID: h.edgeID, Server: h.addr, Packet: *packet}
	for i, n := range run.Steps {
		st, err := h.step(n, run)
		if err != nil {
			fmt.Fprintf(os.Stderr, "loadtest: step %d: %v\n", n, err)
			if len(rr.Steps) == 0 {
				os.Exit(1)
			}
			break
		}
		rr.Steps = append(rr.Steps, st)
		printStep(st)
		if st.EdgeCPUPercent >= run.CPUPercent && i > 0 {
			fmt.Printf("→ edge saturated: %.0f%% CPU at %d sessions\n", st.EdgeCPUPercent, n)
			break
		}
		if i == 0 && st.EdgeCPUPercent >= run.CPUPercent {
			fmt.Printf("→ one session already takes %.0f%% CPU on this host; ramping anyway to show how the cost scales\n", st.EdgeCPUPercent)
		}
		if st.Established < n {
			fmt.Printf("→ edge stopped accepting: %d/%d sessions up; not ramping further\n", st.Established, n)
			break
		}
	}
	if len(rr.Steps) == 0 {
		fmt.Fprintln(os.Stderr, "loadtest: no step completed")
		os.Exit(1)
	}
	if *out != "" {
		b, _ := json.MarshalIndent(rr, "", "  ")
		if err := os.WriteFile(*out, append(b, '\n'), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "loadtest:", err)
			os.Exit(1)
		}
	}
	fmt.Println()
	printSummary(rr)
}

func stepList(explicit string, start, max int) []int {
	if explicit != "" {
		var out []int
		for _, p := range strings.Split(explicit, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 {
				out = append(out, n)
			}
		}
		return out
	}
	var out []int
	for n := start; n <= max; n *= 2 {
		out = append(out, n)
	}
	if len(out) == 0 {
		out = []int{start}
	}
	return out
}

// ── harness ────────────────────────────────────────────────────────────────

type harness struct {
	dir     string
	bin     string
	loadgen string

	mr   *miniredis.Miniredis
	rdb  *redis.Client // the real Redis, when --redis is set (for the leases)
	st   store.Store
	room string

	hostKeyPath string
	adminKey    string
	host        string
	port        int
	addr        string

	edge    *exec.Cmd
	edgeLog string
	edgeID  string
	pid     int
	quiet   bool

	nodes []*nodeProc
	tmp   bool
}

// harnessOpts is one run's shape. The zero value is the local harness: an
// in-process miniredis, a local edge started from --bin, and this host's
// /proc for the edge's cost. The Fly measurement (.prod/fly.load-gen.toml)
// sets Redis, Server and EdgeID and starts no edge at all: the edge runs on
// its own machine and samples its own /proc there.
type harnessOpts struct {
	Bin     string
	Loadgen string
	Nodes   int
	Dir     string

	// Redis is a real Redis URL (redis://…); empty starts a miniredis.
	Redis string
	// Server is an edge already running at HOST:PORT; empty starts a local one.
	Server string
	// EdgeID names the --server edge's lease space (tunn:edge:<id>:nodes);
	// empty counts the tunn:node:* leases, which is the same number when the
	// store holds only this run's nodes.
	EdgeID string
}

type nodeProc struct {
	name    string
	key     string // member key
	keyPath string // its private key file
	cmd     *exec.Cmd
	home    string
	cache   string
}

func newHarness(o harnessOpts) (*harness, error) {
	remote := o.Server != ""
	for _, b := range []string{"tunn"} {
		if _, err := os.Stat(filepath.Join(o.Bin, b)); err != nil {
			return nil, fmt.Errorf("%s: %w (run `make build`)", filepath.Join(o.Bin, b), err)
		}
	}
	if !remote {
		if _, err := os.Stat(filepath.Join(o.Bin, "tunn.sh")); err != nil {
			return nil, fmt.Errorf("%s: %w (run `make build`)", filepath.Join(o.Bin, "tunn.sh"), err)
		}
	}
	if _, err := os.Stat(o.Loadgen); err != nil {
		return nil, fmt.Errorf("%s: %w (make loadtest builds it)", o.Loadgen, err)
	}
	h := &harness{bin: o.Bin, loadgen: o.Loadgen, host: "127.0.0.1"}
	h.tmp = o.Dir == ""
	dir := o.Dir
	if dir == "" {
		d, err := os.MkdirTemp("", "tunn-loadtest")
		if err != nil {
			return nil, err
		}
		dir = d
	}
	h.dir = dir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	// The room lives in a real Redis when --redis is set (the Fly measurement
	// shares the scratch store with the edge) and in a miniredis otherwise.
	// The miniredis is also how the local harness reads the leases; a real
	// Redis is read through the same go-redis client the store uses.
	if o.Redis != "" {
		st, err := store.OpenRedis(o.Redis)
		if err != nil {
			return nil, fmt.Errorf("redis: %w", err)
		}
		rdb, err := store.ConnectRedis(o.Redis)
		if err != nil {
			return nil, fmt.Errorf("redis: %w", err)
		}
		h.st, h.rdb = st, rdb
	} else {
		mr, err := miniredis.Run()
		if err != nil {
			return nil, fmt.Errorf("miniredis: %w", err)
		}
		h.mr = mr
		st, err := store.OpenRedis("redis://" + mr.Addr())
		if err != nil {
			mr.Close()
			return nil, fmt.Errorf("store: %w", err)
		}
		h.st = st
	}

	// The room: an admin (the generator's caller) and one member per node.
	adminKey, adminMember, err := h.writeKey("admin", "admin@loadtest")
	if err != nil {
		return nil, err
	}
	h.adminKey = adminKey
	h.hostKeyPath = filepath.Join(h.dir, "host_ed25519")
	if _, _, err := h.writeKey("host", "host@loadtest"); err != nil {
		return nil, err
	}
	room, err := h.st.CreateRoom(adminMember)
	if err != nil {
		return nil, fmt.Errorf("create room: %w", err)
	}
	h.room = room.ID

	for i := range o.Nodes {
		name := fmt.Sprintf("node%d", i+1)
		keyPath, member, err := h.writeKey(name, name+"@loadtest")
		if err != nil {
			return nil, err
		}
		if _, err := h.st.AddMember(h.room, member, name, store.Access{Node: true, Reachable: true}); err != nil {
			return nil, fmt.Errorf("add member %s: %w", name, err)
		}
		h.nodes = append(h.nodes, &nodeProc{
			name:    name,
			key:     member,
			keyPath: keyPath,
			home:    filepath.Join(h.dir, "home-"+name),
			cache:   filepath.Join(h.dir, "cache-"+name),
		})
	}
	if remote {
		host, portStr, err := net.SplitHostPort(o.Server)
		if err != nil {
			return nil, fmt.Errorf("--server %q: %w", o.Server, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, fmt.Errorf("--server %q: %w", o.Server, err)
		}
		h.host, h.port, h.addr, h.edgeID = host, port, o.Server, o.EdgeID
	} else if err := h.startEdge(); err != nil {
		return nil, err
	}
	if err := h.startNodes(); err != nil {
		return nil, err
	}
	return h, nil
}

// writeKey generates an ed25519 key written OpenSSH-style at <dir>/<name>
// (so both stock ssh and golang.org/x/crypto/ssh read it) and returns the
// path and its member key line.
func (h *harness) writeKey(name, comment string) (path, member string, err error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	block, err := gossh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return "", "", err
	}
	path = filepath.Join(h.dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return "", "", err
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		return "", "", err
	}
	return path, store.KeyString(signer.PublicKey()), nil
}

// writeNodeConfig writes node i's ssh config: the edge's address is the only
// host, and the node's identity is its generated key.
func (h *harness) writeNodeConfig(name, keyPath string) (string, error) {
	cfg := filepath.Join(h.dir, name+".ssh_config")
	body := fmt.Sprintf(`Host %s
  HostName %s
  Port %d
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
  ConnectTimeout 10
`, h.host, h.host, h.port, keyPath)
	return cfg, os.WriteFile(cfg, []byte(body), 0o600)
}

func (h *harness) startEdge() error {
	port, err := freePort()
	if err != nil {
		return err
	}
	h.port = port
	h.addr = fmt.Sprintf("127.0.0.1:%d", port)
	h.edgeLog = filepath.Join(h.dir, "edge.log")
	f, err := os.Create(h.edgeLog)
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(h.bin, "tunn.sh"),
		"--addr", h.addr,
		"--key", h.hostKeyPath,
		"--public", h.addr,
		"--session-rate", "0", // measure the relay, not the per-session policy
	)
	cmd.Env = append(os.Environ(), "TUNN_REDIS_URL=redis://"+h.mr.Addr())
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start edge: %w", err)
	}
	h.edge, h.pid = cmd, cmd.Process.Pid
	if err := waitTCP(h.addr, 15*time.Second); err != nil {
		return fmt.Errorf("edge never listened: %w\n%s", err, tailFile(h.edgeLog))
	}
	log, _ := os.ReadFile(h.edgeLog)
	m := regexp.MustCompile(`redis \(edge (\S+?)[,)]`).FindSubmatch(log)
	if m == nil {
		return fmt.Errorf("edge logged no id:\n%s", log)
	}
	h.edgeID = string(m[1])
	return nil
}

func (h *harness) startNodes() error {
	for _, n := range h.nodes {
		if _, err := h.writeNodeConfig(n.name, n.keyPath); err != nil {
			return err
		}
		cfg := filepath.Join(h.dir, n.name+".ssh_config")
		cmd := exec.Command(filepath.Join(h.bin, "tunn"), "connect", "--server", h.addr)
		cmd.Env = append(os.Environ(),
			"TUNN_SSH=ssh -F "+cfg,
			"TUNN_CACHE="+n.cache,
			"HOME="+n.home)
		logPath := filepath.Join(h.dir, n.name+".log")
		f, err := os.Create(logPath)
		if err != nil {
			return err
		}
		cmd.Stdout, cmd.Stderr = f, f
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("start %s: %w", n.name, err)
		}
		n.cmd = cmd
		if err := h.waitNode(n, 30*time.Second); err != nil {
			return fmt.Errorf("%s never registered: %w\n%s", n.name, err, tailFile(logPath))
		}
	}
	return nil
}

// waitNode waits until the node's lease is in the directory: the edge holds
// its tunnel.
func (h *harness) waitNode(n *nodeProc, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		if h.leaseHeld(n.key) {
			return nil
		}
		if n.cmd.ProcessState != nil {
			return fmt.Errorf("node exited")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// leaseHeld reports whether the edge holds node key's tunnel.
func (h *harness) leaseHeld(key string) bool {
	if h.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := h.rdb.Exists(ctx, "tunn:node:"+key).Result()
		return err == nil && n > 0
	}
	return h.mr.Exists("tunn:node:" + key)
}

func (h *harness) cleanup(keep bool) {
	for _, n := range h.nodes {
		if n.cmd != nil && n.cmd.Process != nil {
			_ = syscall.Kill(-n.cmd.Process.Pid, syscall.SIGTERM)
			_ = n.cmd.Wait()
		}
	}
	if h.edge != nil && h.edge.Process != nil {
		_ = syscall.Kill(-h.edge.Process.Pid, syscall.SIGTERM)
		_ = h.edge.Wait()
	}
	if h.mr != nil {
		h.mr.Close()
	}
	if h.tmp && !keep {
		_ = os.RemoveAll(h.dir)
	} else if h.dir != "" {
		fmt.Fprintf(os.Stderr, "loadtest: state kept in %s\n", h.dir)
	}
}

// ── one ramp step ──────────────────────────────────────────────────────────

type runSpec struct {
	Steps      []int
	Warmup     time.Duration
	Duration   time.Duration
	Packet     int
	CPUPercent float64
}

type stepResult struct {
	Sessions int `json:"sessions"`

	TunnelsHeld int `json:"tunnels_held"`

	Established int `json:"established"`
	Failed      int `json:"failed"`

	MBps          float64 `json:"mb_per_s"`
	PacketsPerSec float64 `json:"packets_per_s"`
	BytesOut      int64   `json:"bytes_out"`
	BytesIn       int64   `json:"bytes_in"`

	EdgeCPUPercent float64 `json:"edge_cpu_percent"`
	EdgeRSSKB      int64   `json:"edge_rss_kb"`
	EdgePeakRSSKB  int64   `json:"edge_peak_rss_kb"`
	EdgeSyscallsPS float64 `json:"edge_syscalls_per_s"`
	EdgeMBps       float64 `json:"edge_read_write_mb_per_s"`
	EdgeCPUPerSess float64 `json:"edge_cpu_percent_per_session"`
	SyscallsPerPkt float64 `json:"edge_syscalls_per_packet"`
	MBpsPerCore    float64 `json:"edge_mb_per_s_per_core"`

	WindowSeconds float64 `json:"window_s"`
	// The measured window's wall clock, on the generator's own clock: the
	// edge's /proc is sampled on the edge's machine (scripts/loadtest-fly), so
	// these are what an offline capture is joined on.
	WindowStartNS int64 `json:"window_start_unix_nano"`
	WindowEndNS   int64 `json:"window_end_unix_nano"`
}

func (h *harness) step(sessions int, spec runSpec) (*stepResult, error) {
	outFile := filepath.Join(h.dir, fmt.Sprintf("loadgen-%d.json", sessions))
	cmd := exec.Command(h.loadgen,
		"--server", h.addr,
		"--key", h.adminKey,
		"--node", h.nodeNames(),
		"--sessions", strconv.Itoa(sessions),
		"--warmup", spec.Warmup.String(),
		"--duration", spec.Duration.String(),
		"--packet", strconv.Itoa(spec.Packet),
		"--out", outFile)
	// The generator's result comes back through --out; its stdout would only
	// duplicate it, so keep the ramp's own output readable.
	cmd.Stdout = io.Discard
	cmd.Stderr = os.Stderr
	if h.quiet {
		cmd.Stderr = io.Discard
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	stop := make(chan struct{})
	var (
		mu      sync.Mutex
		samples []procSample
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A remote edge (--server) runs on another host: there is no pid to
		// read here, and its /proc is sampled by scripts/loadtest-fly/sampler.sh
		// on the edge's own machine.
		if h.pid <= 0 {
			return
		}
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if s, err := sampleProc(h.pid); err == nil {
					mu.Lock()
					samples = append(samples, s)
					mu.Unlock()
				}
			}
		}
	}()

	guard := time.After(spec.Warmup + spec.Duration + 2*time.Minute)
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	select {
	case err := <-waitErr:
		close(stop)
		<-done
		if err != nil {
			if len(samples) == 0 {
				return nil, fmt.Errorf("loadgen: %w", err)
			}
		}
	case <-guard:
		_ = cmd.Process.Kill()
		close(stop)
		<-done
		return nil, fmt.Errorf("loadgen timed out")
	}

	var lg loadgenResult
	b, err := os.ReadFile(outFile)
	if err != nil {
		return nil, fmt.Errorf("loadgen output: %w", err)
	}
	if err := json.Unmarshal(b, &lg); err != nil {
		return nil, fmt.Errorf("loadgen output: %w", err)
	}

	st := &stepResult{
		Sessions:      sessions,
		TunnelsHeld:   h.tunnelsHeld(),
		Established:   lg.Established,
		Failed:        lg.Failed,
		MBps:          lg.MBps,
		PacketsPerSec: lg.PacketsPerSec,
		BytesOut:      lg.BytesOut,
		BytesIn:       lg.BytesIn,
		WindowSeconds: lg.WindowSeconds,
		WindowStartNS: lg.WindowStartNS,
		WindowEndNS:   lg.WindowEndNS,
	}
	mu.Lock()
	st.EdgeCPUPercent, st.EdgeRSSKB, st.EdgePeakRSSKB, st.EdgeSyscallsPS, st.EdgeMBps = windowStats(samples, lg.WindowStartNS, lg.WindowEndNS)
	mu.Unlock()
	if lg.Established > 0 {
		st.EdgeCPUPerSess = st.EdgeCPUPercent / float64(lg.Established)
	}
	if st.EdgeCPUPercent > 0 {
		st.MBpsPerCore = lg.MBps / (st.EdgeCPUPercent / 100)
	}
	if lg.Packets > 0 {
		st.SyscallsPerPkt = st.EdgeSyscallsPS * lg.WindowSeconds / float64(lg.Packets)
	}
	return st, nil
}

func (h *harness) nodeNames() string {
	var names []string
	for _, n := range h.nodes {
		names = append(names, n.name)
	}
	return strings.Join(names, ",")
}

// tunnelsHeld is the number of node tunnels the edge holds: the cardinality
// of tunn:edge:<id>:nodes, the lease space. With a real Redis and no edge id
// (--server without --edge-id) it counts the tunn:node:* leases instead,
// which is the same number in a scratch store that holds only this run.
func (h *harness) tunnelsHeld() int {
	if h.rdb == nil {
		n, err := h.mr.SCard("tunn:edge:" + h.edgeID + ":nodes")
		if err != nil {
			return 0
		}
		return n
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if h.edgeID != "" {
		n, err := h.rdb.SCard(ctx, "tunn:edge:"+h.edgeID+":nodes").Result()
		if err == nil {
			return int(n)
		}
	}
	n := 0
	iter := h.rdb.Scan(ctx, 0, "tunn:node:*", 100).Iterator()
	for iter.Next(ctx) {
		n++
	}
	return n
}

// ── process sampling ───────────────────────────────────────────────────────

type procSample struct {
	Ns     int64
	CPU    float64 // utime+stime, in clock ticks
	RSSKB  int64
	PeakKB int64
	Syscr  int64
	Syscw  int64
	Rchar  int64
	Wchar  int64
}

func sampleProc(pid int) (procSample, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return procSample{}, err
	}
	i := strings.LastIndexByte(string(stat), ')')
	if i < 0 {
		return procSample{}, fmt.Errorf("stat: no comm")
	}
	f := strings.Fields(string(stat)[i+1:])
	if len(f) < 13 {
		return procSample{}, fmt.Errorf("stat: short")
	}
	ut, _ := strconv.ParseFloat(f[11], 64)
	st, _ := strconv.ParseFloat(f[12], 64)

	s := procSample{Ns: time.Now().UnixNano(), CPU: ut + st}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
				s.RSSKB = kbField(v)
			} else if v, ok := strings.CutPrefix(line, "VmHWM:"); ok {
				s.PeakKB = kbField(v)
			}
		}
	}
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/io", pid)); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			switch {
			case strings.HasPrefix(line, "syscr:"):
				s.Syscr, _ = strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "syscr:")), 10, 64)
			case strings.HasPrefix(line, "syscw:"):
				s.Syscw, _ = strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "syscw:")), 10, 64)
			case strings.HasPrefix(line, "rchar:"):
				s.Rchar, _ = strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "rchar:")), 10, 64)
			case strings.HasPrefix(line, "wchar:"):
				s.Wchar, _ = strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "wchar:")), 10, 64)
			}
		}
	}
	return s, nil
}

func kbField(v string) int64 {
	f := strings.Fields(strings.TrimSpace(v))
	if len(f) == 0 {
		return 0
	}
	n, _ := strconv.ParseInt(f[0], 10, 64)
	return n
}

// windowStats reduces the samples to the edge's cost over [t0,t1]: the CPU%
// of one core, the peak RSS, and the syscalls/s between the samples bracketing
// the generator's measured window.
func windowStats(samples []procSample, t0, t1 int64) (cpuPct float64, rssKB, peakKB int64, sysPS, mbps float64) {
	if len(samples) == 0 {
		return 0, 0, 0, 0, 0
	}
	a, b := samples[0], samples[len(samples)-1]
	for _, s := range samples {
		if s.Ns <= t0 {
			a = s
		}
	}
	for i := len(samples) - 1; i >= 0; i-- {
		if samples[i].Ns >= t1 {
			b = samples[i]
		}
	}
	if b.Ns <= a.Ns {
		a, b = samples[0], samples[len(samples)-1]
	}
	secs := float64(b.Ns-a.Ns) / 1e9
	if secs > 0 {
		cpuPct = (b.CPU - a.CPU) / (secs * clockTicks) * 100
		sysPS = float64((b.Syscr-a.Syscr)+(b.Syscw-a.Syscw)) / secs
		// The edge's own read/write byte counts, a cross-check on the
		// generator's tally: the payload crosses the edge twice per
		// direction (outer SSH in, node tunnel out, and back).
		mbps = float64((b.Rchar-a.Rchar)+(b.Wchar-a.Wchar)) / secs / 1e6
	}
	for _, s := range samples {
		if s.RSSKB > rssKB {
			rssKB = s.RSSKB
		}
		if s.PeakKB > peakKB {
			peakKB = s.PeakKB
		}
	}
	return cpuPct, rssKB, peakKB, sysPS, mbps
}

// ── output ─────────────────────────────────────────────────────────────────

type loadgenResult struct {
	Requested     int     `json:"requested"`
	Established   int     `json:"established"`
	Failed        int     `json:"failed"`
	WindowSeconds float64 `json:"window_s"`
	WindowStartNS int64   `json:"window_start_unix_nano"`
	WindowEndNS   int64   `json:"window_end_unix_nano"`
	BytesOut      int64   `json:"bytes_out"`
	BytesIn       int64   `json:"bytes_in"`
	Packets       int64   `json:"packets"`
	PacketsPerSec float64 `json:"packets_per_s"`
	MBps          float64 `json:"mb_per_s"`
}

type harnessResult struct {
	EdgeID string        `json:"edge_id"`
	Server string        `json:"server"`
	Nodes  int           `json:"nodes"`
	Packet int           `json:"packet"`
	Steps  []*stepResult `json:"steps"`
}

func printStep(s *stepResult) {
	fmt.Printf("%4d sessions | tunnels %2d | %7.1f MB/s | %9.0f pkt/s | CPU %5.1f%% | RSS %5.1f MB | %7.0f syscalls/s | %.2f%% CPU/sess | edge io %6.0f MB/s\n",
		s.Sessions, s.TunnelsHeld, s.MBps, s.PacketsPerSec, s.EdgeCPUPercent,
		float64(s.EdgeRSSKB)/1024, s.EdgeSyscallsPS, s.EdgeCPUPerSess, s.EdgeMBps)
}

func printSummary(r *harnessResult) {
	fmt.Printf("edge %s · %d node tunnels held · %d step(s)\n", r.EdgeID, r.Nodes, len(r.Steps))
	last := r.Steps[len(r.Steps)-1]
	fmt.Printf("peak: %d sessions · %.1f MB/s · %.0f packets/s · CPU %.0f%% (%.2f%%/session) · RSS %.0f MB peak · %.0f syscalls/s\n",
		last.Established, last.MBps, last.PacketsPerSec, last.EdgeCPUPercent, last.EdgeCPUPerSess,
		float64(last.EdgePeakRSSKB)/1024, last.EdgeSyscallsPS)
}

// ── small helpers ──────────────────────────────────────────────────────────

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func waitTCP(addr string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no listener on %s", addr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func tailFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return strings.Join(lines, "\n")
}
