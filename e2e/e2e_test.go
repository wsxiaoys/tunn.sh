// Package e2e drives the whole mesh with stock OpenSSH: it builds the tunn.sh
// server and node binaries, starts the server, connects a box and an agent
// with `ssh … connect | sh`, and then uses `ssh -J`, `scp -J` and `sftp -J`
// exactly as a user or coding agent would.
//
// Requires ssh, ssh-keygen, scp and sftp on PATH.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var serverBin, clientBin string

func TestMain(m *testing.M) {
	root, _ := filepath.Abs("..")
	dir, err := os.MkdirTemp("", "tunn-e2e-bin")
	if err != nil {
		panic(err)
	}
	serverBin = filepath.Join(dir, "tunn.sh")
	clientBin = filepath.Join(dir, "tunn")
	for _, b := range [][]string{
		{"build", "-o", serverBin, "./cmd/tunn.sh"},
		{"build", "-o", clientBin, "./cmd/tunn"},
	} {
		cmd := exec.Command("go", b...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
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

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// newMesh starts a server with one room: admin, agent "mac", box "gpu".
func newMesh(t *testing.T) *mesh { return newMeshWith(t, "") }

// newMeshWith is newMesh where the admin key also has a node role.
func newMeshWith(t *testing.T, adminNodeRole string) *mesh {
	t.Helper()
	m := &mesh{t: t, dir: t.TempDir(), port: freePort(t),
		cfg: map[string]string{}, pub: map[string]string{}, logs: map[string]*syncBuf{}}

	for _, id := range []string{"admin", "agent", "box", "stranger"} {
		key := filepath.Join(m.dir, id)
		run(t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", id+"@e2e", "-f", key)
		b, _ := os.ReadFile(key + ".pub")
		m.pub[id] = strings.TrimSpace(string(b))
		cfg := filepath.Join(m.dir, id+".ssh_config")
		os.WriteFile(cfg, []byte(fmt.Sprintf(`Host %s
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
`, host, m.port, key)), 0o600)
		m.cfg[id] = cfg
	}

	type member struct {
		Name  string `json:"name"`
		Key   string `json:"key"`
		Role  string `json:"role,omitempty"`
		Admin bool   `json:"admin,omitempty"`
	}
	strip := func(k string) string { f := strings.Fields(k); return f[0] + " " + f[1] }
	room := map[string]any{
		"id": "test-room-01",
		"members": []member{
			{"admin", strip(m.pub["admin"]), adminNodeRole, true},
			{"mac", strip(m.pub["agent"]), "agent", false},
			{"gpu", strip(m.pub["box"]), "box", false},
		},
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
	srv := exec.Command(serverBin,
		"--addr", fmt.Sprintf("127.0.0.1:%d", m.port),
		"--rooms", data,
		"--key", filepath.Join(m.dir, "host_ed25519"),
		"--clients", clients,
		"--public", host)
	srv.Stdout, srv.Stderr = srvLog, srvLog
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Process.Signal(syscall.SIGTERM)
		srv.Wait()
		if t.Failed() {
			t.Logf("server log:\n%s", srvLog)
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", m.port))
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start:\n%s", srvLog)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return m
}

// connect runs `ssh tunnsrv connect | sh` as identity and waits for it.
func (m *mesh) connect(id string, extraEnv ...string) *exec.Cmd {
	m.t.Helper()
	log := &syncBuf{}
	m.logs[id] = log
	cmd := exec.Command("sh", "-c", fmt.Sprintf("ssh -F %s %s connect | sh", m.cfg[id], host))
	cmd.Env = append(os.Environ(),
		"TUNN_SSH=ssh -F "+m.cfg[id],
		"TUNN_CACHE="+filepath.Join(m.dir, "cache-"+id))
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		cmd.Wait()
		if m.t.Failed() {
			m.t.Logf("%s log:\n%s", id, log)
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(log.String(), "✔") {
		if time.Now().After(deadline) {
			m.t.Fatalf("%s did not connect:\n%s", id, log)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cmd
}

type result struct {
	stdout, stderr string
	code           int
}

// ssh runs a stock OpenSSH tool as identity.
func (m *mesh) run(id, tool string, stdin string, args ...string) result {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, append([]string{"-F", m.cfg[id]}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		m.t.Fatalf("%s %v: %v", tool, args, err)
	}
	return result{out.String(), errb.String(), code}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

// ── tests ──────────────────────────────────────────────────────────────────

func TestMesh(t *testing.T) {
	m := newMesh(t)
	m.connect("box")
	m.connect("agent", "TUNN_MUX=shell")

	t.Run("info", func(t *testing.T) {
		r := m.run("admin", "ssh", "", host, "info")
		if r.code != 0 || !strings.Contains(r.stdout, "gpu") || !strings.Contains(r.stdout, "online") ||
			!strings.Contains(r.stdout, "mac") || !strings.Contains(r.stdout, "ssh -J tunnsrv box+gpu") {
			t.Fatalf("admin info: %+v", r)
		}
		r = m.run("agent", "ssh", "", host, "info")
		if r.code != 0 || !strings.Contains(r.stdout, "gpu") || strings.Contains(r.stdout, "agent:") {
			t.Fatalf("agent info should list boxes only: %+v", r)
		}
		for _, id := range []string{"box", "stranger"} {
			if r := m.run(id, "ssh", "", host, "info"); r.code == 0 {
				t.Fatalf("%s info should be denied: %+v", id, r)
			}
		}
	})

	t.Run("download clients", func(t *testing.T) {
		want, err := os.ReadFile(filepath.Join(m.dir, "clients", fmt.Sprintf("tunn-%s-%s", runtime.GOOS, runtime.GOARCH)))
		if err != nil {
			t.Fatal(err)
		}
		for _, platform := range []string{"linux/amd64", "linux/arm64", "darwin/arm64"} {
			r := m.run("agent", "ssh", "", host, "download", platform)
			if r.code != 0 || !bytes.Equal([]byte(r.stdout), want) {
				t.Fatalf("download %s: code=%d bytes=%d", platform, r.code, len(r.stdout))
			}
		}
		r := m.run("agent", "ssh", "", host, "download", "windows/amd64")
		if r.code == 0 || !strings.Contains(r.stderr, "no tunn client for windows/amd64") {
			t.Fatalf("download windows/amd64 should fail: %+v", r)
		}
	})

	t.Run("exec", func(t *testing.T) {
		for _, id := range []string{"agent", "admin"} {
			r := m.run(id, "ssh", "", "-J", host, "box+gpu", "echo out; echo err >&2; exit 7")
			if r.stdout != "out\n" || r.stderr != "err\n" || r.code != 7 {
				t.Fatalf("%s exec: %+v", id, r)
			}
		}
	})

	t.Run("stdin script", func(t *testing.T) {
		r := m.run("agent", "ssh", "echo $((6*7))\nexit 0\n", "-J", host, "box+gpu", "sh -s")
		if r.code != 0 || strings.TrimSpace(r.stdout) != "42" {
			t.Fatalf("sh -s: %+v", r)
		}
	})

	t.Run("pty", func(t *testing.T) {
		r := m.run("agent", "ssh", "", "-tt", "-J", host, "box+gpu", "test -t 0 && echo tty-$TERM")
		if r.code != 0 || !strings.Contains(r.stdout, "tty-") {
			t.Fatalf("pty exec: %+v", r)
		}
	})

	t.Run("scp", func(t *testing.T) {
		src := filepath.Join(m.dir, "src.bin")
		payload := bytes.Repeat([]byte("tunn.sh e2e "), 50_000)
		os.WriteFile(src, payload, 0o600)
		remote := filepath.Join(m.dir, "remote.bin")
		back := filepath.Join(m.dir, "back.bin")
		if r := m.run("agent", "scp", "", "-J", host, src, "box+gpu:"+remote); r.code != 0 {
			t.Fatalf("scp in: %+v", r)
		}
		if r := m.run("agent", "scp", "", "-J", host, "box+gpu:"+remote, back); r.code != 0 {
			t.Fatalf("scp out: %+v", r)
		}
		if got, _ := os.ReadFile(back); !bytes.Equal(got, payload) {
			t.Fatalf("scp round trip mismatch: %d bytes", len(got))
		}
	})

	t.Run("scp home and rsync", func(t *testing.T) {
		name := fmt.Sprintf(".tunn-e2e-%d", time.Now().UnixNano())
		defer m.run("agent", "ssh", "", "-J", host, "box+gpu", "rm -rf ~/"+name+" ~/"+name+".d")
		if r := m.run("agent", "scp", "", "-J", host, m.cfg["agent"], "box+gpu:~/"+name); r.code != 0 {
			t.Fatalf("scp ~/: %+v", r)
		}
		if r := m.run("agent", "ssh", "", "-J", host, "box+gpu", "test -f ~/"+name); r.code != 0 {
			t.Fatalf("file not in home: %+v", r)
		}
		if _, err := exec.LookPath("rsync"); err != nil {
			return
		}
		src := filepath.Join(m.dir, "tree")
		os.MkdirAll(filepath.Join(src, "sub"), 0o700)
		os.WriteFile(filepath.Join(src, "sub", "f"), []byte("rsync"), 0o600)
		cmd := exec.Command("rsync", "-az", "-e", "ssh -F "+m.cfg["agent"]+" -J "+host, src+"/", "box+gpu:"+name+".d/")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("rsync: %v\n%s", err, out)
		}
		if r := m.run("agent", "ssh", "", "-J", host, "box+gpu", "cat ~/"+name+".d/sub/f"); r.stdout != "rsync" {
			t.Fatalf("rsync result: %+v", r)
		}
	})

	t.Run("sftp", func(t *testing.T) {
		dir := filepath.Join(m.dir, "sftpdir")
		batch := fmt.Sprintf("mkdir %s\nput %s %s/x\nls %s\n", dir, m.cfg["agent"], dir, dir)
		bf := filepath.Join(m.dir, "batch")
		os.WriteFile(bf, []byte(batch), 0o600)
		r := m.run("agent", "sftp", "", "-J", host, "-b", bf, "box+gpu")
		if r.code != 0 || !strings.Contains(r.stdout, "/x") {
			t.Fatalf("sftp: %+v", r)
		}
	})

	t.Run("agent attach", func(t *testing.T) {
		r := m.run("admin", "ssh", "echo AG$((40+2))\nexit\n", "-tt", "-J", host, "agent")
		if !strings.Contains(r.stdout, "AG42") {
			t.Fatalf("agent attach: %+v", r)
		}
		r = m.run("admin", "ssh", "", "-J", host, "agent", "echo hi")
		if r.code == 0 || strings.Contains(r.stdout, "hi") || !strings.Contains(r.stderr, "only the terminal attach") {
			t.Fatalf("agent exec must be refused: %+v", r)
		}
	})

	t.Run("permissions", func(t *testing.T) {
		for _, c := range []struct{ id, target string }{
			{"box", "box+gpu"}, // boxes can't see each other
			{"box", "agent"},   // nor the agent
			{"agent", "agent"}, // agents can't attach to agents
			{"stranger", "box+gpu"},
			{"admin", "box+nope"},
			{"admin", "example.com"},
		} {
			r := m.run(c.id, "ssh", "", "-J", host, c.target, "echo pwned")
			if r.code == 0 || strings.Contains(r.stdout, "pwned") {
				t.Errorf("%s → %s should fail: %+v", c.id, c.target, r)
			}
		}
	})

	t.Run("unauthorized connect", func(t *testing.T) {
		cmd := exec.Command("sh", "-c", fmt.Sprintf("ssh -F %s %s connect | sh", m.cfg["stranger"], host))
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "not authorized") ||
			!strings.Contains(string(out), strings.Fields(m.pub["stranger"])[1]) {
			t.Fatalf("stranger connect: %v\n%s", err, out)
		}
	})

	t.Run("relay is blind", func(t *testing.T) {
		// The server must never see inner plaintext; its log must not
		// contain anything we sent through the tunnel.
		m.run("agent", "ssh", "", "-J", host, "box+gpu", "echo SECRET-PLAINTEXT-123")
		if strings.Contains(m.logs["server"].String(), "SECRET-PLAINTEXT") {
			t.Fatal("plaintext leaked into server log")
		}
	})
}

// A second tunnel with the same key replaces the first; the replaced node
// exits instead of fighting for the slot.
func TestReplaceAndReconnect(t *testing.T) {
	m := newMesh(t)
	first := m.connect("box")
	firstLog := m.logs["box"]
	m.connect("box")
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("replaced node did not exit:\n%s", firstLog)
	}
	if !strings.Contains(firstLog.String(), "replaced") {
		t.Fatalf("replaced node log:\n%s", firstLog)
	}
	r := m.run("agent", "ssh", "", "-J", host, "box+gpu", "echo still-here")
	if strings.TrimSpace(r.stdout) != "still-here" {
		t.Fatalf("exec after replace: %+v", r)
	}
	// The cached binary and host key are reused.
	entries, _ := os.ReadDir(filepath.Join(m.dir, "cache-box"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !strings.Contains(strings.Join(names, " "), "host_ed25519") {
		t.Fatalf("cache dir: %v", names)
	}
}

// The agent attach is create-or-attach on a dedicated tmux socket: the
// session outlives the SSH connection and the next attach resumes it.
func TestAgentTmux(t *testing.T) {
	// tmux refuses to start when TERM is "dumb" (as on some CI runners).
	t.Setenv("TERM", "xterm-256color")
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	m := newMesh(t)
	tmpdir, err := os.MkdirTemp("", "tunn-tmux") // short path: unix socket limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := exec.Command(tmux, "-L", "tunn", "kill-server")
		c.Env = append(os.Environ(), "TMUX_TMPDIR="+tmpdir)
		c.Run()
		os.RemoveAll(tmpdir)
	})
	m.connect("agent", "TUNN_MUX=tmux", "TMUX_TMPDIR="+tmpdir)

	marker := filepath.Join(m.dir, "first-attach")
	r := m.run("admin", "ssh", "touch "+marker+"; tmux detach\n", "-tt", "-J", host, "agent")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("first attach did not run in the session: %+v", r)
	}
	has := exec.Command(tmux, "-L", "tunn", "has-session", "-t", "default")
	has.Env = append(os.Environ(), "TMUX_TMPDIR="+tmpdir)
	if err := has.Run(); err != nil {
		t.Fatalf("tmux session did not survive the disconnect: %v", err)
	}
	r = m.run("admin", "ssh", "tmux display -p 'sessions=#{server_sessions}' ; tmux detach\n", "-tt", "-J", host, "agent")
	if !strings.Contains(r.stdout, "sessions=1") {
		t.Fatalf("second attach should resume the same session: %+v", r)
	}
}

// One key, node role + admin: the admin's own laptop is also the agent. It connects
// as the agent and the same key then attaches to it.
func TestAdminKeyIsAgent(t *testing.T) {
	m := newMeshWith(t, "agent")
	m.connect("admin", "TUNN_MUX=shell")
	if !strings.Contains(m.logs["admin"].String(), "as agent  admin") {
		t.Fatalf("connect log:\n%s", m.logs["admin"])
	}
	r := m.run("admin", "ssh", "echo SELF$((20+1))\nexit\n", "-tt", "-J", host, "agent")
	if !strings.Contains(r.stdout, "SELF21") {
		t.Fatalf("self attach: %+v", r)
	}
}
