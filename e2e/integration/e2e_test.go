// Package integration drives the whole mesh with stock OpenSSH: it builds the tunn.sh
// server and node binaries, starts the server, connects nodes with
// `ssh … connect | sh`, and then uses `ssh -J`, `scp -J` and `sftp -J`
// exactly as a user or coding agent would.
//
// Requires ssh, ssh-keygen, scp and sftp on PATH.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/testport"
)

var serverBin, clientBin string

func TestMain(m *testing.M) {
	if os.Getenv(signalShimEnv) != "" {
		runSignalShim()
		os.Exit(0)
	}
	root, _ := filepath.Abs("../..")
	dir, err := os.MkdirTemp("", "tunn-e2e-bin")
	if err != nil {
		panic(err)
	}
	serverBin = filepath.Join(dir, "tunn.sh")
	clientBin = filepath.Join(dir, "tunn")
	builds := [][]string{
		{"build", "-o", serverBin, "./cmd/tunn.sh"},
		{"build", "-o", clientBin, "./cmd/tunn"},
	}
	errs := make([]error, len(builds))
	var wg sync.WaitGroup
	for i, b := range builds {
		wg.Add(1)
		go func(i int, args []string) {
			defer wg.Done()
			cmd := exec.Command("go", args...)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			errs[i] = cmd.Run()
		}(i, b)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			fmt.Fprintln(os.Stderr, "build failed:", err)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// ── harness ────────────────────────────────────────────────────────────────

type mesh struct {
	t    *testing.T
	dir  string
	port int
	web  int               // tunn.sh (HTTP/WebSocket) port
	cfg  map[string]string // identity → ssh config file
	pub  map[string]string // identity → public key line
	logs map[string]*syncBuf
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

const host = "tunnsrv" // resolved via the per-identity ssh config

// freePort returns a loopback port no concurrent test process can be drawing
// and that is free right now, and releases it back to the block when the test
// that owns it ends. The port comes from a per-process block below the kernel's
// ephemeral range rather than a `net.Listen(":0")` draw: the server that binds
// it is a separate process, so a drawn-and-closed ephemeral number is up for
// grabs by any other `go test` (the release run, a dispatcher worker's own
// worktree) until that server binds it — the TOCTOU behind the "relay: bind:
// address already in use" / "server did not start" flakes. See internal/testport.
func freePort(t *testing.T) int {
	t.Helper()
	return testport.FreeTCPPort(t)
}

// writeExecFile writes an executable script while holding syscall.ForkLock so
// no concurrent exec.Command fork in a sibling t.Parallel test can inherit the
// open write-fd and trigger Linux ETXTBSY ("text file busy", golang/go#22315)
// when the script is immediately executed.
func writeExecFile(path string, data []byte) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	return os.WriteFile(path, data, 0o755)
}

// startServer runs the server binary with args (and any extra env), capturing
// its log, and waits until its full startup log line is flushed into log and
// it accepts connections on port. Waiting for the log line closes the race
// where the TCP listener accepts before os/exec's stdout/stderr copy goroutine
// has written the startup banner into syncBuf. It is stopped with the test.
func startServer(t *testing.T, log *syncBuf, port int, env []string, args ...string) *exec.Cmd {
	t.Helper()
	srv := exec.Command(serverBin, args...)
	if env != nil {
		srv.Env = append(os.Environ(), env...)
	}
	srv.Stdout, srv.Stderr = log, log
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Process.Signal(syscall.SIGTERM)
		srv.Wait()
		if t.Failed() {
			t.Logf("server log:\n%s", log)
		}
	})
	ready := func() bool {
		if log != nil {
			s := log.String()
			i := strings.Index(s, `msg="tunn.sh listening"`)
			if i < 0 || strings.IndexByte(s[i:], '\n') < 0 {
				return false
			}
		}
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			c.Close()
			return true
		}
		return false
	}
	if ready() {
		return srv
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if ready() {
				return srv
			}
		case <-timer.C:
			if ready() {
				return srv
			}
			t.Fatalf("server did not start:\n%s", log)
		}
	}
}

// waitGrace bounds how long a harness command may keep its stdout/stderr pipes
// open after it exits or its context is done. A grandchild (rsync's ssh, say)
// that outlives the killed `sh -c` otherwise holds the pipe open and blocks
// cmd.Wait forever — the CI 10m package timeout.
const waitGrace = 5 * time.Second

// boundedCmd is exec.CommandContext with the whole process tree taken down on
// cancel: the child leads its own process group, and a cancel SIGKILLs the
// group rather than only the direct child. WaitDelay then bounds Wait even if a
// grandchild survives and keeps the pipes open.
func boundedCmd(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != syscall.ESRCH {
			return err
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = waitGrace
	return cmd
}

// member is a room-file member: a seeded device, node, or both.
type member struct {
	Name   string `json:"name"`
	Key    string `json:"key"`
	Note   string `json:"note,omitempty"`
	Node   bool   `json:"node,omitempty"`
	Device bool   `json:"device,omitempty"`
}

// newMesh starts a server with one room: admin "admin", nodes "mac", "gpu",
// and "node-auto".
func newMesh(t *testing.T) *mesh {
	return newMeshWith(t, func(ms []member) []member { return ms })
}

// configDir is identity id's tunn.sh config directory. Children get it as
// TUNN_CONFIG so an ambient XDG_CONFIG_HOME on the runner cannot redirect
// the node away from its per-identity HOME.
func (m *mesh) configDir(id string) string {
	return filepath.Join(m.dir, "home-"+id, ".config", "tunn.sh")
}

// newMeshNoWeb is newMesh with the browser relay off (no --web-addr), so
// a test can prove node invites work without it.
func newMeshNoWeb(t *testing.T) *mesh {
	return newMeshOpts(t, func(ms []member) []member { return ms }, false)
}

// newMeshWith is newMesh with the room's members adjusted by edit.
func newMeshWith(t *testing.T, edit func([]member) []member) *mesh {
	return newMeshOpts(t, edit, true)
}

// shortTempDir returns t.TempDir(), or a short unique directory under /tmp
// when t.TempDir() + maxSuffixLen would approach macOS's 104-byte sun_path
// limit for daemon.sock.
func shortTempDir(t *testing.T, maxSuffixLen int) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" || len(dir)+maxSuffixLen < 100 {
		return dir
	}
	short, err := os.MkdirTemp("/tmp", "tunn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	return short
}

// newMeshOpts builds the harness; web controls whether the relay is served,
// and serverArgs are added to the server's flags.
func newMeshOpts(t *testing.T, edit func([]member) []member, web bool, serverArgs ...string) *mesh {
	t.Helper()
	m := &mesh{t: t, dir: shortTempDir(t, 32), port: freePort(t), web: freePort(t),
		cfg: map[string]string{}, pub: map[string]string{}, logs: map[string]*syncBuf{}}

	for _, id := range []string{"admin", "mac", "gpu", "auto", "stranger", "joiner", "browser"} {
		key := filepath.Join(m.dir, id)
		run(t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", id+"@e2e", "-f", key)
		b, _ := os.ReadFile(key + ".pub")
		m.pub[id] = strings.TrimSpace(string(b))
		// Each identity's config lives in its own HOME so `tunn connect`
		// (which writes the skill and the managed ssh block) never touches
		// the developer's real ~/. A `Host tunn.sh` alias lets the skill's
		// commands run against this server.
		cfg := filepath.Join(m.dir, "home-"+id, ".ssh", "config")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(cfg, []byte(fmt.Sprintf(`Host tunn.sh
  HostName 127.0.0.1
  Port %d
Host %s
  HostName 127.0.0.1
  Port %d
Host *
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
  ConnectTimeout 10
`, m.port, host, m.port, key)), 0o600)
		m.cfg[id] = cfg

		// ssh ignores $HOME (it uses the passwd home), and scp/sftp call a
		// compile-time ssh, so tests that read the config `tunn connect`
		// writes point the tools at it: PATH wrappers add -F <cfg>, exactly
		// as a real default config would be found.
		bindir := filepath.Join(m.dir, "home-"+id, "bin")
		if err := os.MkdirAll(bindir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"ssh", "scp", "sftp"} {
			real, err := exec.LookPath(tool)
			if err != nil {
				t.Fatal(err)
			}
			wrapper := "#!/bin/sh\nexec " + real + " -F '" + cfg + "' \"$@\"\n"
			if err := writeExecFile(filepath.Join(bindir, tool), []byte(wrapper)); err != nil {
				t.Fatal(err)
			}
		}
	}

	notesPath := filepath.Join(m.configDir("gpu"), "NOTES.md")
	if err := os.MkdirAll(filepath.Dir(notesPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notesPath, []byte("---\ndescription: gpu: training\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	strip := func(k string) string { f := strings.Fields(k); return f[0] + " " + f[1] }
	entries := edit([]member{
		{Name: "admin", Key: strip(m.pub["admin"]), Device: true},
		{Name: "mac", Key: strip(m.pub["mac"]), Node: true},
		{Name: "gpu", Key: strip(m.pub["gpu"]), Node: true},
		{Name: "node-auto", Key: strip(m.pub["auto"]), Node: true},
		{Name: "chrome-e2e", Key: strip(m.pub["browser"]), Device: true},
	})
	type diskDevice struct {
		Name string `json:"name"`
		Key  string `json:"key"`
	}
	type diskNode struct {
		Name string `json:"name"`
		Key  string `json:"key"`
	}
	var devices []diskDevice
	var nodes []diskNode
	for _, e := range entries {
		if e.Device {
			devices = append(devices, diskDevice{Name: e.Name, Key: e.Key})
		}
		if e.Node {
			nodes = append(nodes, diskNode{Name: e.Name, Key: e.Key})
		}
	}
	room := map[string]any{
		"id":      "test-room-01",
		"devices": devices,
		"nodes":   nodes,
	}
	b, _ := json.Marshal(room)
	data := filepath.Join(m.dir, "data")
	os.MkdirAll(data, 0o700)
	os.WriteFile(filepath.Join(data, "room-test-room-01.json"), b, 0o600)

	// Serve the client from a --clients directory, like the container does.
	// All three names carry the same host-built binary: the test only needs
	// the host platform to connect, and the download command can serve any
	// of them.
	clients := filepath.Join(m.dir, "clients")
	os.MkdirAll(clients, 0o700)
	clientData, err := os.ReadFile(clientBin)
	if err != nil {
		t.Fatal(err)
	}
	for _, platform := range []string{"linux/amd64", "linux/arm64", "darwin/arm64"} {
		name := "tunn-" + strings.ReplaceAll(platform, "/", "-")
		if err := os.WriteFile(filepath.Join(clients, name), clientData, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srvLog := &syncBuf{}
	m.logs["server"] = srvLog
	args := []string{
		"--addr", fmt.Sprintf("127.0.0.1:%d", m.port),
		"--rooms", data,
		"--key", filepath.Join(m.dir, "host_ed25519"),
		"--clients", clients,
		"--public", "tunn.sh",
	}
	if web {
		args = append(args, "--web-addr", fmt.Sprintf("127.0.0.1:%d", m.web))
	}
	startServer(t, srvLog, m.port, nil, append(args, serverArgs...)...)
	return m
}

// connect runs `ssh tunnsrv connect | sh` as identity and waits for it.
func (m *mesh) connect(id string, extraEnv ...string) *exec.Cmd {
	m.t.Helper()
	return m.connectArgs(id, "", extraEnv...)
}

// seedPanelPort pre-populates <dataDir>/prefs.json with a free loopback
// panel_port if one is not already configured, so parallel test daemons
// started via `connect --foreground` never collide on the default panel port.
func seedPanelPort(t *testing.T, dataDir string) {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	prefsPath := filepath.Join(dataDir, "prefs.json")
	var raw map[string]any
	if b, err := os.ReadFile(prefsPath); err == nil {
		if err := json.Unmarshal(b, &raw); err == nil {
			if p, ok := raw["panel_port"].(float64); ok && p >= 1 && p <= 65534 {
				return
			}
		}
	}
	if raw == nil {
		raw = map[string]any{}
	}
	raw["panel_port"] = freePort(t)
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prefsPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// tailDaemonLog polls <stateDir>/daemon.log and appends new bytes to dst
// until the returned stop function is called. Calling stop performs one final
// drain so lines written just before process exit are captured.
func tailDaemonLog(t *testing.T, stateDir string, dst *syncBuf) func() {
	t.Helper()
	logPath := filepath.Join(stateDir, "daemon.log")
	var offset int64
	if info, err := os.Stat(logPath); err == nil {
		offset = info.Size()
	}
	readNew := func() {
		f, err := os.Open(logPath)
		if err != nil {
			return
		}
		defer f.Close()
		if info, err := f.Stat(); err == nil && info.Size() < offset {
			offset = 0
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return
		}
		b, _ := io.ReadAll(f)
		if len(b) > 0 {
			offset += int64(len(b))
			_, _ = dst.Write(b)
		}
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				readNew()
			case <-stopCh:
				readNew()
				return
			}
		}
	}()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
	t.Cleanup(stop)
	return stop
}

// connectArgs is connect with flags, as typed in a local shell after
// `ssh tunnsrv connect`.
func (m *mesh) connectArgs(id, flags string, extraEnv ...string) *exec.Cmd {
	m.t.Helper()
	log := &syncBuf{}
	m.logs[id] = log
	stateDir := filepath.Join(m.dir, "cache-"+id)
	dataDir := filepath.Join(m.dir, "data-"+id)
	seedPanelPort(m.t, dataDir)
	stopTail := tailDaemonLog(m.t, stateDir, log)
	cmd := exec.Command("sh", "-c", fmt.Sprintf("ssh -F %s %s connect --foreground %s | sh", m.cfg[id], host, flags))
	cmd.Env = append(os.Environ(),
		"TUNN_SSH=ssh -F "+m.cfg[id],
		"TUNN_CACHE="+stateDir,
		"TUNN_STATE="+stateDir,
		"TUNN_DATA="+dataDir,
		"TUNN_CONFIG="+m.configDir(id),
		"HOME="+filepath.Join(m.dir, "home-"+id))
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitGrace
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		cmd.Wait()
		stopTail()
		if m.t.Failed() {
			m.t.Logf("%s log:\n%s", id, log)
		}
	})
	waitLog(m.t, log, "✔", 20*time.Second)
	return cmd
}

type result struct {
	stdout, stderr string
	code           int
}

// infoJSON is the shape `ssh tunn.sh info --json` prints, for the harness to
// decode.
type infoJSON struct {
	Room  string         `json:"room"`
	Self  string         `json:"self"`
	Nodes []infoNodeJSON `json:"nodes"`
}

type infoNodeJSON struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	Platform string `json:"platform"`
	Note     string `json:"note"`
	HostKey  string `json:"host_key"`
}

// ssh runs a stock OpenSSH tool as identity.
func (m *mesh) run(id, tool string, stdin string, args ...string) result {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := boundedCmd(ctx, tool, append([]string{"-F", m.cfg[id]}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	return finish(m.t, cmd, tool, args, &out, &errb)
}

// finish runs cmd and classifies its outcome. ErrWaitDelay after a clean exit
// means the command itself succeeded but a grandchild held the pipes open, so
// it is not a failure.
func finish(t *testing.T, cmd *exec.Cmd, tool string, args []string, out, errb *bytes.Buffer) result {
	t.Helper()
	code := 0
	switch err := cmd.Run(); {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
	default:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			t.Fatalf("%s %v: %v", tool, args, err)
		}
	}
	return result{out.String(), errb.String(), code}
}

// listDir returns the entry names of dir, for assertions on what a step wrote
// where. It fails the test when dir is unreadable.
func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names
}

// runHome runs a stock OpenSSH tool as identity with HOME set to the
// identity's node home and its `ssh` wrapper on PATH, so it reads the
// ~/.ssh/config `tunn connect` wrote.
func (m *mesh) runHome(id, tool, stdin string, args ...string) result {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	home := filepath.Join(m.dir, "home-"+id)
	cmd := boundedCmd(ctx, tool, args...)
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	return finish(m.t, cmd, tool, args, &out, &errb)
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

// ── tests ──────────────────────────────────────────────────────────────────

func TestMesh(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	m.connect("gpu")
	m.connect("mac")
	if !strings.Contains(m.logs["gpu"].String(), "as gpu") ||
		!strings.Contains(m.logs["mac"].String(), "as mac") {
		t.Fatalf("connect lines:\n%s\n%s", m.logs["gpu"], m.logs["mac"])
	}

	t.Run("info", func(t *testing.T) {
		r := m.run("admin", "ssh", "", host, "info")
		if r.code != 0 || !strings.Contains(r.stdout, "ssh gpu.tunn") ||
			!strings.Contains(r.stdout, "ssh mac.tunn") || !strings.Contains(r.stdout, "node-auto") ||
			!strings.Contains(r.stdout, "gpu: training") {
			t.Fatalf("admin info: %+v", r)
		}
		// A node sees every other node in the room, not itself.
		r = m.run("mac", "ssh", "", host, "info")
		if r.code != 0 || !strings.Contains(r.stdout, "ssh gpu.tunn") ||
			!strings.Contains(r.stdout, "node-auto") || strings.Contains(r.stdout, "ssh mac.tunn") {
			t.Fatalf("mac info: %+v", r)
		}
		r = m.run("gpu", "ssh", "", host, "info")
		if r.code != 0 || !strings.Contains(r.stdout, "ssh mac.tunn") ||
			!strings.Contains(r.stdout, "node-auto") || strings.Contains(r.stdout, "ssh gpu.tunn") {
			t.Fatalf("gpu info: %+v", r)
		}
		if r := m.run("stranger", "ssh", "", host, "info"); r.code == 0 {
			t.Fatalf("stranger info should be denied: %+v", r)
		}
	})

	t.Run("info --json", func(t *testing.T) {
		var out infoJSON
		if r := m.run("admin", "ssh", "", host, "info", "--json"); r.code != 0 {
			t.Fatalf("admin info --json: %+v", r)
		} else if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
			t.Fatalf("info --json is not one JSON object: %v\n%s", err, r.stdout)
		}
		if out.Room != "test-room-01" || out.Self != "admin" {
			t.Fatalf("info --json header: %+v", out)
		}
		byName := map[string]infoNodeJSON{}
		for _, n := range out.Nodes {
			byName[n.Name] = n
		}
		if len(byName) != 3 || byName["gpu"].Status != "online" || byName["mac"].Status != "online" || byName["node-auto"].Status != "offline" {
			t.Fatalf("admin nodes: %+v", out.Nodes)
		}
		// gpu is a node this test starts on the host, so its reported
		// platform is the host's, not one fixed at write time (linux/amd64).
		if gpu := byName["gpu"]; gpu.Platform != runtime.GOOS+"/"+runtime.GOARCH || gpu.Note != "gpu: training" ||
			gpu.HostKey == "" {
			t.Fatalf("admin gpu: %+v", gpu)
		}
		if auto := byName["node-auto"]; auto.Platform != "" || auto.HostKey != "" {
			t.Fatalf("offline node-auto: %+v", auto)
		}

		// A plain node sees every other node — gpu and node-auto, not itself.
		out = infoJSON{}
		if r := m.run("mac", "ssh", "", host, "info", "--json"); r.code != 0 {
			t.Fatalf("mac info --json: %+v", r)
		} else if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Nodes) != 2 || out.Nodes[0].Name != "gpu" || out.Nodes[1].Name != "node-auto" {
			t.Fatalf("mac nodes: %+v", out.Nodes)
		}

		if r := m.run("stranger", "ssh", "", host, "info", "--json"); r.code == 0 {
			t.Fatalf("stranger info --json should be denied: %+v", r)
		}
	})

	t.Run("download clients", func(t *testing.T) {
		want, err := os.ReadFile(filepath.Join(m.dir, "clients", fmt.Sprintf("tunn-%s-%s", runtime.GOOS, runtime.GOARCH)))
		if err != nil {
			t.Fatal(err)
		}
		for _, platform := range []string{"linux/amd64", "linux/arm64", "darwin/arm64"} {
			r := m.run("mac", "ssh", "", host, "download", platform)
			if r.code != 0 || !bytes.Equal([]byte(r.stdout), want) {
				t.Fatalf("download %s: code=%d bytes=%d", platform, r.code, len(r.stdout))
			}
		}
		r := m.run("mac", "ssh", "", host, "download", "windows/amd64")
		if r.code == 0 || !strings.Contains(r.stderr, "no tunn client for windows/amd64") {
			t.Fatalf("download windows/amd64 should fail: %+v", r)
		}
	})

	t.Run("exec", func(t *testing.T) {
		for _, c := range []struct{ id, target string }{{"mac", "gpu"}, {"admin", "gpu"}, {"admin", "mac"}} {
			r := m.run(c.id, "ssh", "", "-J", host, c.target+".tunn", "echo out; echo err >&2; exit 7")
			if r.stdout != "out\n" || r.stderr != "err\n" || r.code != 7 {
				t.Fatalf("%s → %s exec: %+v", c.id, c.target, r)
			}
		}
		// The bare name is the documented -J form: no prefix needed.
		r := m.run("mac", "ssh", "", "-J", host, "gpu", "echo out; echo err >&2; exit 7")
		if r.stdout != "out\n" || r.stderr != "err\n" || r.code != 7 {
			t.Fatalf("mac → gpu bare exec: %+v", r)
		}
	})

	// A `Host gpu` block in ssh_config rewrites the forward target; the
	// `<name>.tunn` form is immune, while the bare name follows the rewrite, so
	// the relay sees `4.tcp.example.invalid` and refuses it as a bad node name.
	// Legacy plus-prefixed forms (`tunn.sh+gpu`, `node+gpu`) are also refused.
	t.Run("ssh_config clash", func(t *testing.T) {
		base, _ := os.ReadFile(m.cfg["mac"])
		cfg := filepath.Join(m.dir, "clash.ssh_config")
		os.WriteFile(cfg, append([]byte("LogLevel INFO\nHost gpu\n  HostName 4.tcp.example.invalid\n  Port 12795\n"), base...), 0o600)
		run := func(target string) result {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var out, errb bytes.Buffer
			cmd := exec.CommandContext(ctx, "ssh", "-F", cfg, "-J", host, target, "echo via-dot-tunn")
			cmd.Stdout, cmd.Stderr = &out, &errb
			err := cmd.Run()
			code := 0
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
			return result{out.String(), errb.String(), code}
		}
		if r := run("gpu"); r.code == 0 || !strings.Contains(r.stderr, "4.tcp.example.invalid") ||
			!strings.Contains(r.stderr, ".tunn") {
			t.Fatalf("bare name with a clash should explain itself: %+v", r)
		}
		if r := run("gpu.tunn"); r.code != 0 || r.stdout != "via-dot-tunn\n" {
			t.Fatalf("gpu.tunn: %+v", r)
		}
		for _, legacy := range []string{"tunn.sh+gpu", "node+gpu"} {
			if r := run(legacy); r.code == 0 {
				t.Fatalf("legacy target %q should be rejected: %+v", legacy, r)
			}
		}
	})

	t.Run("stdin script", func(t *testing.T) {
		r := m.run("mac", "ssh", "echo $((6*7))\nexit 0\n", "-J", host, "gpu.tunn", "sh -s")
		if r.code != 0 || strings.TrimSpace(r.stdout) != "42" {
			t.Fatalf("sh -s: %+v", r)
		}
	})

	t.Run("pty", func(t *testing.T) {
		r := m.run("mac", "ssh", "", "-tt", "-J", host, "gpu.tunn", "test -t 0 && echo tty-$TERM")
		if r.code != 0 || !strings.Contains(r.stdout, "tty-") {
			t.Fatalf("pty exec: %+v", r)
		}
	})

	t.Run("login shell", func(t *testing.T) {
		r := m.run("admin", "ssh", "echo AG$((40+2))\nexit\n", "-tt", "-J", host, "mac.tunn")
		if !strings.Contains(r.stdout, "AG42") {
			t.Fatalf("login: %+v", r)
		}
	})

	t.Run("scp", func(t *testing.T) {
		src := filepath.Join(m.dir, "src.bin")
		payload := bytes.Repeat([]byte("tunn.sh e2e "), 50_000)
		os.WriteFile(src, payload, 0o600)
		remote := filepath.Join(m.dir, "remote.bin")
		back := filepath.Join(m.dir, "back.bin")
		if r := m.run("mac", "scp", "", "-J", host, src, "gpu.tunn:"+remote); r.code != 0 {
			t.Fatalf("scp in: %+v", r)
		}
		if r := m.run("mac", "scp", "", "-J", host, "gpu.tunn:"+remote, back); r.code != 0 {
			t.Fatalf("scp out: %+v", r)
		}
		if got, _ := os.ReadFile(back); !bytes.Equal(got, payload) {
			t.Fatalf("scp round trip mismatch: %d bytes", len(got))
		}
	})

	t.Run("scp home and rsync", func(t *testing.T) {
		name := fmt.Sprintf(".tunn-e2e-%d", time.Now().UnixNano())
		defer m.run("mac", "ssh", "", "-J", host, "gpu.tunn", "rm -rf ~/"+name+" ~/"+name+".d")
		if r := m.run("mac", "scp", "", "-J", host, m.cfg["mac"], "gpu.tunn:~/"+name); r.code != 0 {
			t.Fatalf("scp ~/: %+v", r)
		}
		if r := m.run("mac", "ssh", "", "-J", host, "gpu.tunn", "test -f ~/"+name); r.code != 0 {
			t.Fatalf("file not in home: %+v", r)
		}
		if _, err := exec.LookPath("rsync"); err != nil {
			return
		}
		src := filepath.Join(m.dir, "tree")
		os.MkdirAll(filepath.Join(src, "sub"), 0o700)
		os.WriteFile(filepath.Join(src, "sub", "f"), []byte("rsync"), 0o600)
		cmd := exec.Command("rsync", "-az", "-e", "ssh -F "+m.cfg["mac"]+" -J "+host, src+"/", "gpu.tunn:"+name+".d/")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("rsync: %v\n%s", err, out)
		}
		if r := m.run("mac", "ssh", "", "-J", host, "gpu.tunn", "cat ~/"+name+".d/sub/f"); r.stdout != "rsync" {
			t.Fatalf("rsync result: %+v", r)
		}
	})

	t.Run("sftp", func(t *testing.T) {
		dir := filepath.Join(m.dir, "sftpdir")
		batch := fmt.Sprintf("mkdir %s\nput %s %s/x\nls %s\n", dir, m.cfg["mac"], dir, dir)
		bf := filepath.Join(m.dir, "batch")
		os.WriteFile(bf, []byte(batch), 0o600)
		r := m.run("admin", "sftp", "", "-J", host, "-b", bf, "mac.tunn")
		if r.code != 0 || !strings.Contains(r.stdout, "/x") {
			t.Fatalf("sftp: %+v", r)
		}
	})

	t.Run("permissions", func(t *testing.T) {
		// Denied targets reach Resolve and are refused.
		for _, c := range []struct{ id, target string }{
			{"gpu", "gpu.tunn"},  // not itself
			{"mac", "mac.tunn"},  // ditto
			{"gpu", "nope.tunn"}, // unknown names look the same as denied ones
			{"stranger", "gpu.tunn"},
			{"admin", "node-auto.tunn"}, // offline
			{"admin", "nope.tunn"},
		} {
			r := m.run(c.id, "ssh", "", "-J", host, c.target, "echo pwned")
			if r.code == 0 || strings.Contains(r.stdout, "pwned") {
				t.Errorf("%s → %s should fail: %+v", c.id, c.target, r)
			}
		}
		// An allowed .tunn target reaches Resolve and runs.
		if r := m.run("admin", "ssh", "", "-J", host, "gpu.tunn", "echo pwned"); r.code != 0 || !strings.Contains(r.stdout, "pwned") {
			t.Errorf("admin → gpu.tunn should run: %+v", r)
		}
		// A bare name is the documented `-J` form: it reaches Resolve like a
		// prefixed one (the clash test above covers the rewritten-host case).
		if r := m.run("admin", "ssh", "", "-J", host, "gpu", "echo pwned"); r.code != 0 || !strings.Contains(r.stdout, "pwned") {
			t.Errorf("admin → bare gpu should run: %+v", r)
		}
		if r := m.run("gpu", "ssh", "", "-J", host, "mac", "echo pwned"); r.code != 0 || !strings.Contains(r.stdout, "pwned") {
			t.Errorf("gpu → bare mac should run: %+v", r)
		}
		// Other prefixes are refused too (the old forms are gone).
		for _, target := range []string{"example.com", "agent", "box+gpu"} {
			r := m.run("admin", "ssh", "", "-J", host, target, "echo pwned")
			if r.code == 0 || strings.Contains(r.stdout, "pwned") {
				t.Errorf("admin → %s should fail: %+v", target, r)
			}
		}
	})

	t.Run("unauthorized connect", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", fmt.Sprintf("ssh -F %s %s connect --foreground | sh", m.cfg["stranger"], host))
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "not authorized") ||
			!strings.Contains(string(out), "connect --code") {
			t.Fatalf("stranger connect: %v\n%s", err, out)
		}
	})

	t.Run("relay is blind", func(t *testing.T) {
		// The server must never see inner plaintext; its log must not
		// contain anything we sent through the tunnel.
		m.run("mac", "ssh", "", "-J", host, "gpu.tunn", "echo SECRET-PLAINTEXT-123")
		if strings.Contains(m.logs["server"].String(), "SECRET-PLAINTEXT") {
			t.Fatal("plaintext leaked into server log")
		}
	})
}

// connectDeclined is the exit code of a `connect` refused by the running
// node's single-instance lock: 0, deliberately. The refusal is reported on
// stderr, and the exit code says "nothing left to do" so that each supervisor's
// restart-on-failure rule (systemd Restart=on-failure, launchd
// KeepAlive{SuccessfulExit:false}) leaves the node down. See cmd/tunn.runDaemon.
const connectDeclined = 0

// refusedConnect is a second `connect --foreground` for id against the cache
// dir its node is already in — the "connect again on a live machine" path. The
// bootstrapper still fetches the client and the client still rewrites the
// managed ssh block; the daemon then refuses the single-instance lock
// (internal/node lockDaemon) instead of restarting the running node. It returns
// the pipeline's result and everything it printed. It deliberately does NOT
// touch m.logs, so the caller can still read the running node's own log.
func (m *mesh) refusedConnect(id string) (result, string) {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := boundedCmd(ctx, "sh", "-c", fmt.Sprintf("ssh -F %s %s connect --foreground | sh", m.cfg[id], host))
	cmd.Env = append(os.Environ(),
		"TUNN_SSH=ssh -F "+m.cfg[id],
		"TUNN_CACHE="+filepath.Join(m.dir, "cache-"+id),
		"TUNN_STATE="+filepath.Join(m.dir, "cache-"+id),
		"TUNN_DATA="+filepath.Join(m.dir, "data-"+id),
		"TUNN_CONFIG="+m.configDir(id),
		"HOME="+filepath.Join(m.dir, "home-"+id))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	return finish(m.t, cmd, "connect --foreground", nil, &out, &errb), out.String() + errb.String()
}

// Connecting again on a machine whose node is already running updates what it
// can (the fetched client, the managed ssh block) and leaves the node alone:
// the newcomer is refused by the single-instance lock, so there is no second
// registration, no replace and no restart. Only a node that is actually gone
// gets started again by a connect. The refusal exits 0 — the stderr line is
// what reports it — so this test keys on the message, not the code.
func TestReconnectUpdatesWithoutRestarting(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	m.connect("gpu")
	firstLog := m.logs["gpu"]

	res, output := m.refusedConnect("gpu")
	if res.code != connectDeclined {
		t.Fatalf("second connect: code %d, want %d:\n%s", res.code, connectDeclined, output)
	}
	if !strings.Contains(output, "another node is already running") {
		t.Fatalf("second connect did not name the running node:\n%s", output)
	}
	// Not restarted: the room never saw a second registration of the same key,
	// so it never replaced the first connection.
	if strings.Contains(firstLog.String(), "replaced by a newer connection") {
		t.Fatalf("the running node was replaced:\n%s", firstLog)
	}
	// It still serves.
	if r := m.run("mac", "ssh", "", "-J", host, "gpu.tunn", "echo still-here"); strings.TrimSpace(r.stdout) != "still-here" {
		t.Fatalf("exec after a refused reconnect: %+v", r)
	}
	// Updated anyway: the managed config was rewritten by the refused connect,
	// and only once.
	cfg, err := os.ReadFile(filepath.Join(m.dir, "home-gpu", ".ssh", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(cfg), "config.d/tunn.conf"); n != 1 {
		t.Fatalf("%d Include lines after a refused reconnect:\n%s", n, cfg)
	}
	incCfg, err := os.ReadFile(filepath.Join(m.dir, "home-gpu", ".ssh", "config.d", "tunn.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(incCfg), ">>> tunn.sh connect (managed) >>>"); n != 1 {
		t.Fatalf("%d managed blocks after a refused reconnect:\n%s", n, incCfg)
	}
	// The cached binary is reused; the host key lives in $data (never the
	// state/cache tree, so clearing $state cannot destroy the identity).
	cache := listDir(t, filepath.Join(m.dir, "cache-gpu"))
	if !strings.Contains(strings.Join(cache, " "), "tunn") {
		t.Fatalf("cache dir: %v", cache)
	}
	data := listDir(t, filepath.Join(m.dir, "data-gpu"))
	if !strings.Contains(strings.Join(data, " "), "host_ed25519") {
		t.Fatalf("data dir: %v", data)
	}
}

// `connect --shell` replaces plain interactive logins only; exec is
// untouched. TUNN_SHELL on the sh side does the same; the flag wins.
func TestConnectShell(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	// As typed by a user: ssh joins the words, the server re-assembles them.
	m.connectArgs("gpu", `--shell 'echo CUSTOM-LOGIN $((20+1))'`)
	m.connectArgs("mac", `--shell 'echo FLAG-WINS'`, "TUNN_SHELL=echo ENV-SHELL")
	if !strings.Contains(m.logs["gpu"].String(), "shell: echo CUSTOM-LOGIN $((20+1))") {
		t.Fatalf("connect line:\n%s", m.logs["gpu"])
	}

	r := m.run("admin", "ssh", "", "-tt", "-J", host, "gpu.tunn")
	if !strings.Contains(r.stdout, "CUSTOM-LOGIN 21") {
		t.Fatalf("--shell login: %+v", r)
	}
	r = m.run("admin", "ssh", "", "-J", host, "gpu.tunn", "echo plain")
	if r.code != 0 || r.stdout != "plain\n" {
		t.Fatalf("exec must ignore --shell: %+v", r)
	}
	// An explicit command with a pty still gets a plain shell.
	r = m.run("admin", "ssh", "", "-tt", "-J", host, "gpu.tunn", "echo explicit")
	if !strings.Contains(r.stdout, "explicit") || strings.Contains(r.stdout, "CUSTOM") {
		t.Fatalf("explicit command: %+v", r)
	}
	r = m.run("admin", "ssh", "", "-tt", "-J", host, "mac.tunn")
	if !strings.Contains(r.stdout, "FLAG-WINS") {
		t.Fatalf("flag vs TUNN_SHELL: %+v", r)
	}

	// TUNN_SHELL alone.
	m2 := newMesh(t)
	m2.connect("gpu", "TUNN_SHELL=echo ENV-SHELL")
	r = m2.run("admin", "ssh", "", "-tt", "-J", host, "gpu.tunn")
	if !strings.Contains(r.stdout, "ENV-SHELL") {
		t.Fatalf("TUNN_SHELL login: %+v", r)
	}
}

// One key, device + node: the room's ssh device is also a node. It connects
// and the same key then logs into it.
func TestDeviceKeyIsNode(t *testing.T) {
	t.Parallel()
	m := newMeshWith(t, func(ms []member) []member {
		ms[0].Node = true
		return ms
	})
	m.connect("admin")
	if !strings.Contains(m.logs["admin"].String(), "as admin") {
		t.Fatalf("connect log:\n%s", m.logs["admin"])
	}
	r := m.run("admin", "ssh", "echo SELF$((20+1))\nexit\n", "-tt", "-J", host, "admin.tunn")
	if !strings.Contains(r.stdout, "SELF21") {
		t.Fatalf("self login: %+v", r)
	}
}

// `ssh -L`/`-W` reach any loopback port on a node, and only loopback.
func TestLoopbackForward(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, "hello-loopback")
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	m.connect("gpu")
	m.connect("mac")

	probe := "hello\n"
	for _, c := range []struct {
		id, dest string
		ok       bool
	}{
		{"admin", fmt.Sprintf("127.0.0.1:%d", port), true},
		{"admin", fmt.Sprintf("localhost:%d", port), true},
		{"mac", fmt.Sprintf("127.0.0.1:%d", port), true},
		{"admin", fmt.Sprintf("10.255.255.1:%d", port), false},
		{"admin", fmt.Sprintf("example.com:%d", port), false},
	} {
		r := m.run(c.id, "ssh", probe, "-J", host, "-W", c.dest, "gpu.tunn")
		if got := r.code == 0 && strings.Contains(r.stdout, "hello-loopback"); got != c.ok {
			t.Errorf("%s -W %s: ok=%v want %v: %+v", c.id, c.dest, got, c.ok, r)
		}
	}
	// gpu → gpu is denied at the outer hop already (a node cannot reach itself).
	if r := m.run("gpu", "ssh", probe, "-J", host, "-W", fmt.Sprintf("127.0.0.1:%d", port), "gpu.tunn"); r.code == 0 {
		t.Errorf("gpu → gpu forward should fail: %+v", r)
	}

	// The real thing: ssh -N -L, then a plain connection to the local port.
	local := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", "-F", m.cfg["admin"], "-N",
		"-L", fmt.Sprintf("%d:127.0.0.1:%d", local, port), "-J", host, "gpu.tunn")
	var errb syncBuf
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	var lastErr error
	tryForward := func() bool {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", local))
		lastErr = err
		if err == nil {
			b, _ := io.ReadAll(c)
			c.Close()
			if strings.Contains(string(b), "hello-loopback") {
				return true
			}
		}
		return false
	}
	if tryForward() {
		return
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if tryForward() {
				return
			}
		case <-timer.C:
			if tryForward() {
				return
			}
			t.Fatalf("ssh -L never worked: %v\n%s", lastErr, errb.String())
		}
	}
}

// A node's known_hosts pins the server's host key, so two servers booted from
// the same TUNN_HOST_KEY (with no key file on disk) must present the identical
// key — a stateless edge cannot mint its own.
func TestHostKeyInlineStateless(t *testing.T) {
	t.Parallel()
	keyscan, err := exec.LookPath("ssh-keyscan")
	if err != nil {
		t.Skip("ssh-keyscan not found")
	}
	// Generate a key, then keep only its text: the servers get no file.
	gen := t.TempDir()
	keyPath := filepath.Join(gen, "host_ed25519")
	run(t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", "", "-f", keyPath)
	pem, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gen); err != nil {
		t.Fatal(err)
	}

	ports := []int{freePort(t), freePort(t)}
	dirs := []string{t.TempDir(), t.TempDir()}
	for i, port := range ports {
		log := &syncBuf{}
		startServer(t, log, port, []string{"TUNN_HOST_KEY=" + string(pem)},
			"--addr", fmt.Sprintf("127.0.0.1:%d", port),
			"--rooms", dirs[i],
			"--public", "tunn.sh")
	}

	want := strings.Join(strings.Fields(string(pub))[:2], " ")
	for i, port := range ports {
		if got := scanHostKey(t, keyscan, port); got != want {
			t.Fatalf("server %d presents %q; want %q", i, got, want)
		}
		// Nothing was written: that is what makes the boot stateless.
		entries, err := os.ReadDir(dirs[i])
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), "host_ed25519") {
				t.Fatalf("server %d wrote a host key file: %s", i, e.Name())
			}
		}
	}
}

// scanHostKey returns "<type> <base64>" for the ed25519 host key on port.
func scanHostKey(t *testing.T, keyscan string, port int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := boundedCmd(ctx, keyscan, "-T", "5", "-t", "ed25519", "-p", strconv.Itoa(port), "127.0.0.1").Output()
	if err != nil {
		t.Fatalf("ssh-keyscan -p %d: %v", port, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[1] == "ssh-ed25519" {
			return f[1] + " " + f[2]
		}
	}
	t.Fatalf("ssh-keyscan -p %d found no ed25519 host key:\n%s", port, out)
	return ""
}
