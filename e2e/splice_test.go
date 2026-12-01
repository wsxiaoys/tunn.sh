// The two-edge gate of the inter-edge splice: two
// real cmd/tunn.sh edges on one in-process miniredis, the real `tunn` node
// binary on edge B, and callers on edge A — the stock OpenSSH client over
// `ssh -J` and the real webclient over the browser's Noise terminal.
//
// A reads the Redis through a proxy that rewrites B's advertised inter-edge
// address to a tap's (equal length, so RESP stays valid); the tap forwards
// to B and records every byte of the inter-edge TCP stream. So the edge
// stays blind is checked on the wire, and "no inter-edge hop" by counting
// the yamux streams A opened on it.
package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/store"
	"tunn.sh/internal/webclient"
	"tunn.sh/internal/webproto"
)

// spliceTeardownBound is how long a revocation may take to end a live
// spliced session, from the admin's confirming key press to the caller's
// session ending. Measured: well under a second on one host (the node
// kick's 200 ms flush dominates); the bound leaves room for a loaded CI.
const spliceTeardownBound = 5 * time.Second

// A and B, the two edges.
const (
	edgeA = 0
	edgeB = 1
)

type spliceHarness struct {
	t        *testing.T
	dir      string
	mr       *miniredis.Miniredis
	st       store.Store // the test's own client of the shared store
	room     string
	ssh      [2]int    // edges' SSH ports
	edge     [2]string // edges' inter-edge addresses
	edgeID   [2]string
	srv      [2]*exec.Cmd
	logs     [2]*syncBuf
	web      int // A's relay port
	tap      *interTap
	adminCfg string // admin: tunnsrv = A, tunnsrv-b = B
	admin    string // admin's private key file
	gpuKey   string // gpu's member key
	gpuCfg   string // the node's ssh config: tunn.sh and tunnsrv → its edge
	device   ed25519.PrivateKey
	node     *exec.Cmd
	nodeLog  *syncBuf
	nodeEdge int // the edge the node's ssh config points at
}

// newSpliceHarness starts edges A and B on one miniredis, seeds a room with
// an admin, node gpu (reachable) and a paired browser, and connects gpu to
// B.
func newSpliceHarness(t *testing.T) *spliceHarness {
	t.Helper()
	h := &spliceHarness{t: t, dir: t.TempDir(), mr: miniredis.RunT(t)}
	redisURL := "redis://" + h.mr.Addr()
	for i := range h.ssh {
		h.ssh[i] = freePort(t)
	}
	h.web = freePort(t)
	h.edge[edgeA] = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	h.edge[edgeB] = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	h.tap = newInterTap(t, h.edge[edgeB])
	aRedis := redisRewriteProxy(t, h.mr.Addr(), h.edge[edgeB], h.tap.addr)

	var adminMember string
	h.admin, adminMember = h.keyFile("admin")
	gpuFile, gpuMember := h.keyFile("gpu")
	h.gpuKey = gpuMember
	_, h.device, _ = ed25519.GenerateKey(rand.Reader)

	st, err := store.OpenRedis(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	h.st = st
	room, err := st.CreateRoom(adminMember)
	if err != nil {
		t.Fatal(err)
	}
	h.room = room.ID
	h.seedNode()
	h.seedDevice()

	clients := filepath.Join(h.dir, "clients")
	os.MkdirAll(clients, 0o700)
	clientData, err := os.ReadFile(clientBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clients, "tunn-"+runtime.GOOS+"-"+runtime.GOARCH), clientData, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range h.ssh {
		h.logs[i] = &syncBuf{}
		redis := redisURL
		args := []string{"--addr", fmt.Sprintf("127.0.0.1:%d", h.ssh[i]),
			"--key", filepath.Join(h.dir, fmt.Sprintf("host-%d", i)),
			"--clients", clients, "--public", "tunn.sh", "--edge-addr", h.edge[i]}
		if i == edgeA {
			redis = "redis://" + aRedis
			args = append(args, "--web-addr", fmt.Sprintf("127.0.0.1:%d", h.web), "--web-origins", webOrigin)
		}
		h.srv[i] = startServer(t, h.logs[i], h.ssh[i], []string{"TUNN_REDIS_URL=" + redis}, args...)
		m := regexp.MustCompile(`redis \(edge (\S+)\)`).FindStringSubmatch(h.logs[i].String())
		if m == nil {
			t.Fatalf("edge %d logged no edge id:\n%s", i, h.logs[i])
		}
		h.edgeID[i] = m[1]
	}

	h.adminCfg = h.callerConfig("admin", h.admin)
	h.gpuCfg = filepath.Join(h.dir, "gpu.ssh_config")
	h.pointNodeAt(edgeB, gpuFile)
	os.MkdirAll(filepath.Join(h.dir, "home-gpu"), 0o700)
	h.connectNode()
	return h
}

// keyFile generates the ed25519 key id in the harness dir and returns its
// private key file and its member key, "ssh-ed25519 AAAA…".
func (h *spliceHarness) keyFile(id string) (path, member string) {
	h.t.Helper()
	path = filepath.Join(h.dir, id)
	run(h.t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", id+"@e2e", "-f", path)
	b, _ := os.ReadFile(path + ".pub")
	f := strings.Fields(string(b))
	return path, f[0] + " " + f[1]
}

// callerConfig writes the ssh config of caller name, whose key is keyFile:
// tunnsrv is edge A, tunnsrv-b is edge B, so the caller pins the edge its
// session lands on.
func (h *spliceHarness) callerConfig(name, keyFile string) string {
	h.t.Helper()
	cfg := filepath.Join(h.dir, name+".ssh_config")
	writeFile(h.t, cfg, fmt.Sprintf(`Host tunnsrv
  HostName 127.0.0.1
  Port %d
  LogLevel INFO
Host tunnsrv-b
  HostName 127.0.0.1
  Port %d
  LogLevel INFO
Host *
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
  ConnectTimeout 10
`, h.ssh[edgeA], h.ssh[edgeB], keyFile))
	return cfg
}

// seedNode (re)adds node gpu, reachable, to the room.
func (h *spliceHarness) seedNode() {
	h.t.Helper()
	if _, err := h.st.AddMember(h.room, h.gpuKey, "gpu", store.Access{Node: true, Reachable: true}); err != nil {
		h.t.Fatal(err)
	}
}

// seedDevice (re)pairs the browser with the room.
func (h *spliceHarness) seedDevice() {
	h.t.Helper()
	if _, err := h.st.AddDevice(h.room, h.browser().AuthorizedKey(), "chrome-e2e"); err != nil {
		h.t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// pointNodeAt writes the node's ssh config so tunn.sh (the node's server,
// from --public) and tunnsrv are edge e: the node's next (re)connect goes
// there.
func (h *spliceHarness) pointNodeAt(e int, keyFile string) {
	h.t.Helper()
	h.nodeEdge = e
	if keyFile == "" {
		keyFile = filepath.Join(h.dir, "gpu")
	}
	writeFile(h.t, h.gpuCfg, fmt.Sprintf(`Host tunn.sh tunnsrv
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
`, h.ssh[e], keyFile))
}

// connectNode runs `ssh tunnsrv connect | sh` as gpu and waits until gpu's
// lease names the edge its config points at.
func (h *spliceHarness) connectNode() {
	h.t.Helper()
	log := &syncBuf{}
	cmd := exec.Command("sh", "-c", fmt.Sprintf("ssh -F %s tunnsrv connect --foreground | sh", h.gpuCfg))
	cmd.Env = append(os.Environ(),
		"TUNN_SSH=ssh -F "+h.gpuCfg,
		"TUNN_CACHE="+filepath.Join(h.dir, "cache-gpu"),
		"TUNN_STATE="+filepath.Join(h.dir, "cache-gpu"),
		"TUNN_DATA="+filepath.Join(h.dir, "data-gpu"),
		"HOME="+filepath.Join(h.dir, "home-gpu"))
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitGrace
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		cmd.Wait()
		if h.t.Failed() {
			h.t.Logf("node log:\n%s", log)
		}
	})
	h.node, h.nodeLog = cmd, log
	waitLog(h.t, log, "✔", 20*time.Second)
	h.waitLease(h.nodeEdge)
}

// waitLease waits until gpu's lease names edge e.
func (h *spliceHarness) waitLease(e int) {
	h.t.Helper()
	pollUntil(h.t, "gpu's lease names edge "+h.edgeID[e], 10*time.Second, func() bool {
		raw, _ := h.mr.Get("tunn:node:" + h.gpuKey)
		var l struct {
			EdgeID string `json:"edge_id"`
		}
		return json.Unmarshal([]byte(raw), &l) == nil && l.EdgeID == h.edgeID[e]
	})
}

// stopNode ends the node process and waits until its lease is gone.
func (h *spliceHarness) stopNode() {
	h.t.Helper()
	syscall.Kill(-h.node.Process.Pid, syscall.SIGTERM)
	h.node.Wait()
	pollUntil(h.t, "gpu's lease deleted", 10*time.Second, func() bool { return !h.mr.Exists("tunn:node:" + h.gpuKey) })
}

func pollUntil(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// run runs stock ssh as the admin with the given stdin.
func (h *spliceHarness) run(stdin io.Reader, args ...string) result {
	h.t.Helper()
	return h.runAs(h.adminCfg, stdin, args...)
}

// runAs runs stock ssh with the ssh config cfg and the given stdin.
func (h *spliceHarness) runAs(cfg string, stdin io.Reader, args ...string) result {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := boundedCmd(ctx, "ssh", append([]string{"-F", cfg}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Stdin = &out, &errb, stdin
	return finish(h.t, cmd, "ssh", args, &out, &errb)
}

// jump runs cmd on gpu through edge A (`ssh -J tunnsrv node+gpu cmd`).
func (h *spliceHarness) jump(stdin io.Reader, cmd string) result {
	h.t.Helper()
	return h.run(stdin, "-J", "tunnsrv", "node+gpu", cmd)
}

func (h *spliceHarness) browser() webclient.Device {
	return webclient.Device{Key: h.device, Relay: fmt.Sprintf("ws://127.0.0.1:%d", h.web), Origin: webOrigin}
}

// nodeHostKey is gpu's host key, "ssh-ed25519 AAAA…": the key the inner SSH
// server and the Noise responder present, which callers pin. It lives in the
// node's data dir ($data, TUNN_DATA in connectNode), not the state/cache tree.
func (h *spliceHarness) nodeHostKey() string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.dir, "data-gpu", "host_ed25519"))
	if err != nil {
		h.t.Fatal(err)
	}
	k, err := gossh.ParseRawPrivateKey(b)
	if err != nil {
		h.t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(k)
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(signer.PublicKey())))
}

// splices counts the splices A opened through the tap and the splice log
// lines on both edges: the observable inter-edge hops.
func (h *spliceHarness) splices() (tapStreams, logLines int) {
	n := strings.Count(h.logs[edgeA].String(), "inter-edge: splice to edge") +
		strings.Count(h.logs[edgeB].String(), "inter-edge: splice from edge")
	return h.tap.streams(), n
}

// ── a live terminal through the browser path ───────────────────────────────

// webTerm is an open browser web terminal on gpu through A.
type webTerm struct {
	t    *testing.T
	term *webclient.Terminal
	out  *syncBuf
	code int
	done chan struct{} // closed when the session ends
}

func (h *spliceHarness) openWeb(ctx context.Context) (*webTerm, error) {
	term, err := h.browser().Open(ctx, "gpu", h.nodeHostKey(), webproto.Size{Cols: 100, Rows: 30})
	if err != nil {
		return nil, err
	}
	w := &webTerm{t: h.t, term: term, out: &syncBuf{}, code: -1, done: make(chan struct{})}
	h.t.Cleanup(term.Close)
	go func() {
		defer close(w.done)
		for f := range term.Frames {
			switch f.Type {
			case webproto.FrameData:
				w.out.Write(f.Payload)
			case webproto.FrameExit:
				w.code, _ = webproto.DecodeExit(f.Payload)
			}
		}
	}()
	return w, nil
}

// ready waits until the shell is interactive: a typed probe is echoed back
// evaluated, so input typed after it is never discarded.
func (w *webTerm) ready() {
	w.t.Helper()
	probe := "READY$((6*7))"
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(w.out.String(), "READY42") {
		w.term.WriteFrame(webproto.FrameData, []byte("echo "+probe+"\n"))
		w.waitOutputUntil("READY42", 2*time.Second)
		if time.Now().After(deadline) {
			w.t.Fatalf("shell never answered:\n%s", w.out)
		}
	}
}

func (w *webTerm) waitOutputUntil(sub string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for !strings.Contains(w.out.String(), sub) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

func (w *webTerm) send(s string) { w.term.WriteFrame(webproto.FrameData, []byte(s)) }

// ended waits up to d for the session to end and reports how long it took.
func (w *webTerm) ended(d time.Duration) (time.Duration, bool) {
	start := time.Now()
	select {
	case <-w.done:
		return 0, true
	default:
	}
	select {
	case <-w.done:
		return time.Since(start), true
	case <-time.After(d):
		return d, false
	}
}

// ── a live ssh -J session ──────────────────────────────────────────────────

type liveSSH struct {
	out   *syncBuf
	stdin *os.File
	done  chan struct{}
}

// startLiveSSH runs `ssh -J tunnsrv node+gpu 'echo up; cat'` as the admin
// with its stdin held open, and waits until the session is up.
func (h *spliceHarness) startLiveSSH() *liveSSH {
	h.t.Helper()
	return h.startLiveSSHAs(h.adminCfg, "tunnsrv")
}

// startLiveSSHAs is startLiveSSH with the ssh config cfg, through the edge
// called jump.
func (h *spliceHarness) startLiveSSHAs(cfg, jump string) *liveSSH {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	h.t.Cleanup(cancel)
	r, w, err := os.Pipe()
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { w.Close() })
	l := &liveSSH{out: &syncBuf{}, stdin: w, done: make(chan struct{})}
	cmd := boundedCmd(ctx, "ssh", "-F", cfg, "-J", jump, "node+gpu", "echo up; cat")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r, l.out, l.out
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	r.Close()
	go func() { cmd.Wait(); close(l.done) }()
	waitLog(h.t, l.out, "up\n", 20*time.Second)
	return l
}

func (l *liveSSH) ended(d time.Duration) (time.Duration, bool) {
	start := time.Now()
	select {
	case <-l.done:
		return 0, true
	default:
	}
	select {
	case <-l.done:
		return time.Since(start), true
	case <-time.After(d):
		return d, false
	}
}

// ── the admin TUI on an edge ───────────────────────────────────────────────

type edgeTUI struct {
	t   *testing.T
	pty *os.File
	out *syncBuf
}

// openTUI opens the admin TUI on the edge called alias and brings it,
// deterministically, to the nodes tab in normal mode: a key during the
// intro only skips it, so `?` is pressed until the help shows, and `1` then
// leaves the help (or, were it closed again, selects the nodes tab).
func (h *spliceHarness) openTUI(alias string) *edgeTUI {
	h.t.Helper()
	out := &syncBuf{}
	cmd := exec.Command("ssh", "-F", h.adminCfg, "-tt", alias)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 120, Rows: 40})
	if err != nil {
		h.t.Fatal(err)
	}
	go func() { _, _ = io.Copy(out, f) }()
	h.t.Cleanup(func() {
		f.Close()
		cmd.Process.Kill()
		cmd.Wait()
		if h.t.Failed() {
			h.t.Logf("tui on %s:\n%s", alias, ansi.Strip(out.String()))
		}
	})
	u := &edgeTUI{t: h.t, pty: f, out: out}
	u.wait("[1] nodes", 20*time.Second)
	for i := 0; !u.shows("copy files", time.Second); i++ {
		if i == 20 {
			h.t.Fatalf("TUI help never showed:\n%s", ansi.Strip(out.String()))
		}
		u.send("?")
	}
	u.send("1")
	return u
}

func (u *edgeTUI) shows(sub string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for !strings.Contains(ansi.Strip(u.out.String()), sub) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// showsSince reports whether the TUI output after offset off shows sub
// within d.
func (u *edgeTUI) showsSince(off int, sub string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for !strings.Contains(ansi.Strip(u.out.String()[off:]), sub) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

func (u *edgeTUI) wait(sub string, d time.Duration) {
	u.t.Helper()
	if !u.shows(sub, d) {
		u.t.Fatalf("TUI never showed %q:\n%s", sub, ansi.Strip(u.out.String()))
	}
}

func (u *edgeTUI) send(keys string) {
	u.t.Helper()
	if _, err := u.pty.WriteString(keys); err != nil {
		u.t.Fatal(err)
	}
}

// confirm presses keys, waits for the confirmation dialog titled title, and
// returns the moment it pressed y.
func (u *edgeTUI) confirm(keys, title string) time.Time {
	u.t.Helper()
	u.send(keys)
	u.wait(title, 10*time.Second)
	at := time.Now()
	u.send("y")
	return at
}

// ── the inter-edge tap ─────────────────────────────────────────────────────

// interTap is a TCP forwarder in front of edge B's inter-edge listener that
// records both directions of every connection.
type interTap struct {
	addr string
	mu   sync.Mutex
	conn []*tapConn
}

type tapConn struct{ toB, fromB syncBuf }

// newInterTap listens on a loopback address as long as target, forwarding
// to it.
func newInterTap(t *testing.T, target string) *interTap {
	t.Helper()
	var ln net.Listener
	for {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Addr().String()) == len(target) {
			ln = l
			break
		}
		l.Close()
	}
	tap := &interTap{addr: ln.Addr().String()}
	var mu sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range open {
			c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			tc := &tapConn{}
			tap.mu.Lock()
			tap.conn = append(tap.conn, tc)
			tap.mu.Unlock()
			b, err := net.Dial("tcp", target)
			if err != nil {
				c.Close() // B is down: A's hello fails
				continue
			}
			mu.Lock()
			open = append(open, c, b)
			mu.Unlock()
			go func() { io.Copy(io.MultiWriter(b, &tc.toB), c); b.Close() }()
			go func() { io.Copy(io.MultiWriter(c, &tc.fromB), b); c.Close() }()
		}
	}()
	return tap
}

// streams counts the yamux streams A opened through the tap: the SYN frames
// after each connection's hello line.
func (tap *interTap) streams() int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	n := 0
	for _, c := range tap.conn {
		n += yamuxSYNs([]byte(c.toB.String()))
	}
	return n
}

// bytes is everything the tap saw, both directions.
func (tap *interTap) bytes() []byte {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	var b []byte
	for _, c := range tap.conn {
		b = append(b, c.toB.String()...)
		b = append(b, c.fromB.String()...)
	}
	return b
}

// yamuxSYNs counts the stream-opening frames in a dialer's side of an
// inter-edge connection: the hello line, then yamux frames (12-byte header
// version, type, flags, stream id, length; only data frames carry a body).
func yamuxSYNs(b []byte) int {
	i := bytes.IndexByte(b, '\n')
	if i < 0 {
		return 0
	}
	b = b[i+1:]
	n := 0
	for len(b) >= 12 {
		typ, flags, length := b[1], binary.BigEndian.Uint16(b[2:4]), binary.BigEndian.Uint32(b[8:12])
		if (typ == 0 || typ == 1) && flags&1 != 0 {
			n++
		}
		b = b[12:]
		if typ == 0 {
			if uint32(len(b)) < length {
				break
			}
			b = b[length:]
		}
	}
	return n
}

// redisRewriteProxy forwards connections to the Redis at target, replacing
// from with to in every reply: edge A reads B's advertised address as the
// tap's. The two are the same length, so RESP lengths stay valid.
func redisRewriteProxy(t *testing.T, target, from, to string) string {
	t.Helper()
	if len(from) != len(to) {
		t.Fatalf("rewrite %q → %q changes the length", from, to)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range open {
			c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			mu.Lock()
			open = append(open, c, s)
			mu.Unlock()
			go func() { io.Copy(s, c); s.Close() }()
			go func() { rewriteCopy(c, s, []byte(from), []byte(to)); c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// rewriteCopy copies src to dst replacing from with to, holding back only a
// tail that could start a match (never a RESP reply's closing CRLF).
func rewriteCopy(dst io.Writer, src io.Reader, from, to []byte) {
	var pending []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		pending = bytes.ReplaceAll(append(pending, buf[:n]...), from, to)
		hold := 0
		if err == nil {
			for k := min(len(from)-1, len(pending)); k > 0; k-- {
				if bytes.HasSuffix(pending, from[:k]) {
					hold = k
					break
				}
			}
		}
		if _, werr := dst.Write(pending[:len(pending)-hold]); werr != nil {
			return
		}
		pending = append([]byte(nil), pending[len(pending)-hold:]...)
		if err != nil {
			return
		}
	}
}

func randomMarker(t *testing.T) string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "MARK" + hex.EncodeToString(b)
}

// ── the gate ───────────────────────────────────────────────────────────────

// A caller on edge A reaches node gpu, held by edge B, on both paths: a
// command, a -L forward and a browser terminal round-trip; the inner host
// key the caller pins is the node's; a marker typed into either session
// never crosses the inter-edge TCP stream in the clear; half-close works
// both ways; and a caller on B reaches gpu with no inter-edge hop.
func TestSpliceGate(t *testing.T) {
	h := newSpliceHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t.Run("works", func(t *testing.T) {
		taps, lines := h.splices()
		r := h.jump(nil, "echo out; echo err >&2; exit 7")
		// The jump hop logs at INFO (so a refusal is visible): only the
		// node's own stderr ends the caller's.
		if r.stdout != "out\n" || !strings.HasSuffix(r.stderr, "\nerr\n") || r.code != 7 {
			t.Fatalf("ssh -J through the splice: %+v", r)
		}
		if t2, l2 := h.splices(); t2 != taps+1 || l2 != lines+2 {
			t.Fatalf("splices: tap %d→%d, log lines %d→%d; want one splice A→B", taps, t2, lines, l2)
		}

		// -L to a loopback port on the node.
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
		local := freePort(t)
		fctx, fcancel := context.WithCancel(ctx)
		defer fcancel()
		fwd := boundedCmd(fctx, "ssh", "-F", h.adminCfg, "-N",
			"-L", fmt.Sprintf("%d:%s", local, ln.Addr()), "-J", "tunnsrv", "node+gpu")
		var ferr syncBuf
		fwd.Stderr = &ferr
		if err := fwd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { fcancel(); fwd.Wait() }()
		pollUntil(t, "ssh -L through the splice", 20*time.Second, func() bool {
			c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", local))
			if err != nil {
				return false
			}
			defer c.Close()
			b, _ := io.ReadAll(c)
			return string(b) == "hello-loopback"
		})

		// The browser terminal.
		w, err := h.openWeb(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w.ready()
		w.send("echo WEB$((40+2)); exit 5\n")
		if _, ok := w.ended(20 * time.Second); !ok || !strings.Contains(w.out.String(), "WEB42") || w.code != 5 {
			t.Fatalf("browser terminal through the splice: code %d output %q", w.code, w.out)
		}
	})

	t.Run("end-to-end encrypted", func(t *testing.T) {
		// The inner host key the caller pins is the node's: strict checking
		// against the node's key passes, against any other key fails.
		pinned := func(hostKey string) result {
			known := filepath.Join(h.dir, "known_hosts")
			writeFile(t, known, "node+gpu "+hostKey+"\n")
			cfg := filepath.Join(h.dir, "pinned.ssh_config")
			base, _ := os.ReadFile(h.adminCfg)
			writeFile(t, cfg, "Host node+gpu\n  StrictHostKeyChecking yes\n  UserKnownHostsFile "+known+"\n"+string(base))
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			cmd := boundedCmd(ctx, "ssh", "-F", cfg, "-J", "tunnsrv", "node+gpu", "echo pinned")
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb
			return finish(t, cmd, "ssh", nil, &out, &errb)
		}
		if r := pinned(h.nodeHostKey()); r.code != 0 || r.stdout != "pinned\n" {
			t.Fatalf("pinned to the node's host key: %+v", r)
		}
		adminPub, _ := os.ReadFile(h.admin + ".pub")
		f := strings.Fields(string(adminPub))
		if r := pinned(f[0] + " " + f[1]); r.code == 0 || r.stdout != "" {
			t.Fatalf("pinned to another key, the session still opened: %+v", r)
		}

		// A random marker, typed into both sessions, crosses the inter-edge
		// stream only as ciphertext. The tap does see the splice's open
		// line in the clear — so it is on the path and would see plaintext.
		before := len(h.tap.bytes())
		marker := randomMarker(t)
		if r := h.jump(strings.NewReader(marker+"\n"), "cat"); r.stdout != marker+"\n" {
			t.Fatalf("ssh -J cat: %+v", r)
		}
		w, err := h.openWeb(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w.ready()
		w.send("echo " + marker + "-web; exit\n")
		if _, ok := w.ended(20 * time.Second); !ok || !strings.Contains(w.out.String(), marker+"-web") {
			t.Fatalf("browser echo: %q", w.out)
		}
		wire := h.tap.bytes()
		if bytes.Contains(wire, []byte(marker)) {
			t.Fatal("the marker crossed the inter-edge stream in the clear")
		}
		for _, clear := range []string{`"kind":"ssh"`, `"kind":"web"`, h.room} {
			if !bytes.Contains(wire, []byte(clear)) {
				t.Fatalf("the tap never saw %q: it is not on the inter-edge path", clear)
			}
		}
		for i, l := range h.logs {
			if strings.Contains(l.String(), marker) {
				t.Fatalf("edge %d logged the marker", i)
			}
		}
		t.Logf("tap: %d bytes of the inter-edge stream carried the marker's sessions; marker absent", len(wire)-before)
	})

	t.Run("half-close", func(t *testing.T) {
		// The caller's EOF reaches the node; the node's output still drains.
		payload := strings.Repeat("tunn.sh splice ", 70_000) // ~1 MB, past every window
		file := filepath.Join(h.dir, "x")
		r := h.jump(strings.NewReader(payload), "cat >"+file+"; wc -c <"+file)
		if r.code != 0 || strings.TrimSpace(r.stdout) != strconv.Itoa(len(payload)) {
			t.Fatalf("cat >x; wc -c <x: %+v (want %d)", r, len(payload))
		}
		// The node's EOF ends the caller cleanly, its stdin still open.
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pw.Close()
		r = h.jump(pr, "echo bye; exit 3")
		pr.Close()
		if r.code != 3 || r.stdout != "bye\n" {
			t.Fatalf("node ends first: %+v", r)
		}
	})

	t.Run("local fast path", func(t *testing.T) {
		taps, lines := h.splices()
		r := h.run(nil, "-J", "tunnsrv-b", "node+gpu", "echo local")
		if r.code != 0 || r.stdout != "local\n" {
			t.Fatalf("caller on B: %+v", r)
		}
		if t2, l2 := h.splices(); t2 != taps || l2 != lines {
			t.Fatalf("local caller made an inter-edge hop: tap %d→%d, log lines %d→%d", taps, t2, lines, l2)
		}
	})
}

// A revocation ends a live spliced session within spliceTeardownBound: the
// target node removed in the TUI on A (B learns it by event) and on B (a
// local kick), the browser device removed, and the room closed.
func TestSpliceRevocation(t *testing.T) {
	h := newSpliceHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	// A web terminal opened right after the browser is (re)paired races the
	// key propagation: the store edit reaches the node through the edge's
	// subscription, and only then does the node accept the browser's Noise
	// handshake. An open inside that window is refused (the node has no such
	// authorized key yet), so the stream is closed and the browser sees a bare
	// EOF. Retry until the node completes the handshake — the only observable
	// that it has learned the key.
	liveWeb := func() *webTerm {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			w, err := h.openWeb(ctx)
			if err == nil {
				w.ready()
				return w
			}
			if !errors.Is(err, webclient.ErrNoise) || time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	ends := func(what string, at time.Time, done ...func(time.Duration) (time.Duration, bool)) {
		t.Helper()
		for _, d := range done {
			if _, ok := d(time.Until(at.Add(spliceTeardownBound))); !ok {
				t.Fatalf("%s: a live session outlived %v", what, spliceTeardownBound)
			}
			t.Logf("%s: session ended %v after the key press", what, time.Since(at).Round(time.Millisecond))
		}
	}
	nodeExits := func() {
		t.Helper()
		done := make(chan struct{})
		go func() { h.node.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("revoked node did not exit")
		}
		if !strings.Contains(h.nodeLog.String(), "revoked") {
			t.Fatalf("node log:\n%s", h.nodeLog)
		}
	}

	for _, on := range []string{"tunnsrv", "tunnsrv-b"} {
		s, w := h.startLiveSSH(), liveWeb()
		at := h.openTUI(on).confirm("d", "Revoke gpu?")
		ends("node revoked on "+on, at, s.ended, w.ended)
		nodeExits()
		h.seedNode()
		h.connectNode()
	}

	w := liveWeb()
	at := h.openTUI("tunnsrv-b").confirm("2jd", "Revoke chrome-e2e?")
	ends("browser revoked on B", at, w.ended)
	h.seedDevice()

	s, w := h.startLiveSSH(), liveWeb()
	at = h.openTUI("tunnsrv").confirm("x", "Close room")
	ends("room closed on A", at, s.ended, w.ended)
}

// Failure: a lease naming B for a node B no longer holds gives the caller
// offline at once, on both paths; B killed gives offline until the node
// reconnects to A, then the same command succeeds through the local fast
// path, with no inter-edge hop.
func TestSpliceFailure(t *testing.T) {
	h := newSpliceHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const cmd = "echo same-command"
	if r := h.jump(nil, cmd); r.stdout != "same-command\n" {
		t.Fatalf("through the splice: %+v", r)
	}
	offline := func(what string) {
		t.Helper()
		start := time.Now()
		r := h.jump(nil, cmd)
		if r.code == 0 || !strings.Contains(r.stderr, "offline") {
			t.Fatalf("%s: ssh -J = %+v; want offline", what, r)
		}
		_, err := h.browser().Open(ctx, "gpu", h.nodeHostKey(), webproto.Size{Cols: 80, Rows: 24})
		var werr *webclient.Error
		if !errors.As(err, &werr) || werr.Code != webproto.CodeOffline {
			t.Fatalf("%s: browser open = %v; want %s", what, err, webproto.CodeOffline)
		}
		t.Logf("%s: both callers told offline in %v", what, time.Since(start).Round(time.Millisecond))
	}

	// The node leaves B; a lease naming B is left behind. B answers
	// offline, A reads the same lease again: offline, no hang.
	h.stopNode()
	offline("no lease")
	lease, _ := json.Marshal(map[string]any{"edge_id": h.edgeID[edgeB], "edge_addr": h.edge[edgeB],
		"epoch": "0", "kinds": []string{"ssh", "web"}})
	h.mr.Set("tunn:node:"+h.gpuKey, string(lease))
	before := strings.Count(h.logs[edgeB].String(), "gpu: offline")
	offline("stale lease naming B")
	if n := strings.Count(h.logs[edgeB].String(), "gpu: offline"); n != before+2 {
		t.Fatalf("B answered offline %d times; want 2 (one per caller, no retry)", n-before)
	}

	// B dies with the node on it: offline until the node reconnects to A.
	h.connectNode()
	if r := h.jump(nil, cmd); r.stdout != "same-command\n" {
		t.Fatalf("through the splice: %+v", r)
	}
	h.srv[edgeB].Process.Kill()
	h.srv[edgeB].Wait()
	waitLog(t, h.nodeLog, "disconnected", 10*time.Second)
	offline("B killed")

	h.pointNodeAt(edgeA, "")
	waitLog(t, h.nodeLog, "reconnected to", 60*time.Second)
	h.waitLease(edgeA)
	taps, lines := h.splices()
	if r := h.jump(nil, cmd); r.code != 0 || r.stdout != "same-command\n" {
		t.Fatalf("after the node moved to A: %+v", r)
	}
	w, err := h.openWeb(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.ready()
	w.send("exit\n")
	if _, ok := w.ended(20 * time.Second); !ok {
		t.Fatal("browser terminal on A did not end")
	}
	if t2, l2 := h.splices(); t2 != taps || l2 != lines {
		t.Fatalf("local fast path made an inter-edge hop: tap %d→%d, log lines %d→%d", taps, t2, lines, l2)
	}
}

// ── the splice's authorization boundary ────────────────────────────────────

// memberKey is a fresh ed25519 member key, "ssh-ed25519 AAAA…".
func memberKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk)))
}

// probeSplice opens a splice on the inter-edge listener at addr with the
// Open line o, as an edge would, and returns the result and what was relayed
// after it: the caller's bytes, an SSH client's banner, are written once the
// result is in, and everything that comes back until the stream ends (or,
// accepted, the node's banner) is what the holding edge relayed.
func probeSplice(t *testing.T, pool *interedge.Pool, addr string, o interedge.Open) (result string, relayed []byte) {
	t.Helper()
	sess, err := pool.Session(addr)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetDeadline(time.Now().Add(10 * time.Second))
	if err := interedge.WriteOpen(st, o); err != nil {
		t.Fatal(err)
	}
	if result, err = interedge.ReadResult(st); err != nil {
		t.Fatalf("%+v: %v", o, err)
	}
	st.Write([]byte("SSH-2.0-probe\r\n"))
	buf := make([]byte, 256)
	for !bytes.Contains(relayed, []byte("SSH-2.0-")) {
		n, err := st.Read(buf)
		relayed = append(relayed, buf[:n]...)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("%+v: after %q: %v (want the stream ended by the holding edge)", o, result, err)
			}
			break
		}
	}
	return result, relayed
}

// The holding edge's re-check is the splice's authorization: a
// crafted Open line on edge B's inter-edge listener, as any machine on the
// private network could send, is answered with the exact result for each
// case, and on every refusal B never relays a byte: the stream
// ends right after the result, and the node's inner SSH server, which
// answers the accepted control with its banner, never sees the stream.
// B's answer does not tell an unauthorized caller whether a node is
// connected, and does not tell an authorized one whether it is connected
// to another edge.
func TestSpliceAuthorization(t *testing.T) {
	h := newSpliceHarness(t)
	adminPub, _ := os.ReadFile(h.admin + ".pub")
	admin := strings.Join(strings.Fields(string(adminPub))[:2], " ")

	// In gpu's room: node idle (allowed for the admin, never connected) and
	// node peer (it may reach only reachable nodes; idle is not one).
	idle, peer := memberKey(t), memberKey(t)
	for name, k := range map[string]string{"idle": idle, "peer": peer} {
		if _, err := h.st.AddMember(h.room, k, name, store.Access{Node: true}); err != nil {
			t.Fatal(err)
		}
	}
	// Another room, whose admin outsider is no member of gpu's.
	outsider := memberKey(t)
	other, err := h.st.CreateRoom(outsider)
	if err != nil {
		t.Fatal(err)
	}

	pool := interedge.NewPool("probe-edge")
	defer pool.Close()
	splice := func(o interedge.Open) (string, []byte) { t.Helper(); return probeSplice(t, pool, h.edge[edgeB], o) }

	ok, banner := splice(interedge.Open{Room: h.room, Target: h.gpuKey, Kind: "ssh", Caller: admin})
	if ok != interedge.ResultOK || !bytes.HasPrefix(banner, []byte("SSH-2.0-")) {
		t.Fatalf("control: the admin's splice to gpu = %q, relayed %q; want ok and the node's banner", ok, banner)
	}

	for _, c := range []struct {
		what string
		open interedge.Open
		want string
	}{
		{"no such room", interedge.Open{Room: "no-such-room-00", Target: h.gpuKey, Kind: "ssh", Caller: admin}, interedge.ResultDenied},
		{"target not a member", interedge.Open{Room: h.room, Target: memberKey(t), Kind: "ssh", Caller: admin}, interedge.ResultDenied},
		{"target not a node", interedge.Open{Room: h.room, Target: admin, Kind: "ssh", Caller: admin}, interedge.ResultDenied},
		{"caller not a member", interedge.Open{Room: h.room, Target: h.gpuKey, Kind: "ssh", Caller: memberKey(t)}, interedge.ResultDenied},
		{"no caller", interedge.Open{Room: h.room, Target: h.gpuKey, Kind: "ssh"}, interedge.ResultDenied},
		{"caller in another room", interedge.Open{Room: h.room, Target: h.gpuKey, Kind: "ssh", Caller: outsider}, interedge.ResultDenied},
		{"caller's room named, target held by B in another", interedge.Open{Room: other.ID, Target: h.gpuKey, Kind: "ssh", Caller: outsider}, interedge.ResultDenied},
		{"target's room named, caller in another", interedge.Open{Room: other.ID, Target: h.gpuKey, Kind: "ssh", Caller: admin}, interedge.ResultDenied},
		{"not allowed: a node on itself", interedge.Open{Room: h.room, Target: h.gpuKey, Kind: "ssh", Caller: h.gpuKey}, interedge.ResultDenied},
		{"not allowed: a node on an unreachable node", interedge.Open{Room: h.room, Target: idle, Kind: "ssh", Caller: peer}, interedge.ResultDenied},
		{"unauthorized, target not connected", interedge.Open{Room: h.room, Target: idle, Kind: "ssh", Caller: outsider}, interedge.ResultDenied},
		{"B does not hold the target", interedge.Open{Room: h.room, Target: idle, Kind: "ssh", Caller: admin}, interedge.ResultOffline},
		{"kind the node does not serve", interedge.Open{Room: h.room, Target: h.gpuKey, Kind: "bogus", Caller: admin}, interedge.ResultUnsupported},
	} {
		got, relayed := splice(c.open)
		if got != c.want || len(relayed) != 0 {
			t.Errorf("%s: B answered %q and relayed %q; want %q and nothing", c.what, got, relayed, c.want)
		}
	}

	// A lease naming edge A for idle changes nothing B tells: offline.
	lease, _ := json.Marshal(map[string]any{"edge_id": h.edgeID[edgeA], "edge_addr": h.edge[edgeA],
		"epoch": "0", "kinds": []string{"ssh", "web"}, "room": h.room})
	h.mr.Set("tunn:node:"+idle, string(lease))
	if got, relayed := splice(interedge.Open{Room: h.room, Target: idle, Kind: "ssh", Caller: admin}); got != interedge.ResultOffline || len(relayed) != 0 {
		t.Errorf("idle leased by A: B answered %q and relayed %q; want offline and nothing", got, relayed)
	}

	// The node saw one stream: the control.
	if n := strings.Count(h.logs[edgeB].String(), "inter-edge: splice from edge probe-edge: ssh gpu: ok"); n != 1 {
		t.Fatalf("B accepted %d splices from the probe; want 1 (the control)", n)
	}
}

// ── Redis unavailable ──────────────────────────────────────────────────────

// redisOutageRefusalBound is how long a new grant may take to be refused
// while Redis is down. Measured: ~1 s against a stopped Redis (go-redis
// retries the refused dial with backoff before the store gives up); the
// bound leaves room for a loaded CI. A Redis that blackholes instead of
// refusing is bounded by the store's own timeout, not by this.
const redisOutageRefusalBound = 5 * time.Second

// redisRecoveryBound is how long, once Redis is back, a new splice may take
// to succeed again, with no restart. Measured: well under 100 ms.
const redisRecoveryBound = 10 * time.Second

// Redis stopped mid-session: the live spliced session keeps flowing (the
// splice touches no Redis per byte); every new grant is refused within
// redisOutageRefusalBound and told the room directory is unavailable —
// never denied, not in a room, removed or closed; B answers a splice
// unavailable; the admin TUI keeps its view with gpu offline (fail closed);
// and once Redis is back a new splice succeeds without a restart.
func TestSpliceRedisOutage(t *testing.T) {
	h := newSpliceHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	adminPub, _ := os.ReadFile(h.admin + ".pub")
	admin := strings.Join(strings.Fields(string(adminPub))[:2], " ")
	unavailable := store.ErrUnavailable.Error()

	taps, _ := h.splices()
	live := h.startLiveSSH()
	if t2, _ := h.splices(); t2 != taps+1 {
		t.Fatalf("the live session made %d inter-edge hops; want 1", t2-taps)
	}
	ctl, err := h.browser().Connect(ctx, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	if m, err := ctl.Next(ctx); err != nil || len(m.Nodes) != 1 || !m.Nodes[0].Online {
		t.Fatalf("room snapshot before the outage: %+v %v", m, err)
	}
	tui := h.openTUI("tunnsrv")
	tui.wait("● online", 10*time.Second)
	mark := len(tui.out.String())

	h.mr.Close()
	down := time.Now()

	// The established session: real output keeps flowing for 5 s.
	echoed := 0
	for time.Since(down) < 5*time.Second {
		line := fmt.Sprintf("%s-%d\n", randomMarker(t), echoed)
		live.stdin.WriteString(line)
		pollUntil(t, "the live session to echo "+strings.TrimSpace(line)+" with Redis down", 5*time.Second,
			func() bool { return strings.Contains(live.out.String(), line) })
		echoed++
	}
	t.Logf("live spliced session: %d lines echoed over %v with Redis down", echoed, time.Since(down).Round(time.Millisecond))

	// The open browser room socket: closed as unavailable, not revoked.
	for err == nil {
		_, err = ctl.Next(ctx)
	}
	var werr *webclient.Error
	if !errors.As(err, &werr) || werr.Code != webproto.CodeUnavailable || werr.Msg != unavailable {
		t.Errorf("room socket with Redis down: %v; want %s: %s", err, webproto.CodeUnavailable, unavailable)
	}

	// A new ssh -J: refused fast, as a connection failure, not a denial.
	start := time.Now()
	r := h.jump(nil, "echo new")
	took := time.Since(start)
	if r.code == 0 || !strings.Contains(r.stderr, "open failed: connect failed: "+unavailable) ||
		strings.Contains(r.stderr, "prohibited") || strings.Contains(r.stderr, "denied") || took > redisOutageRefusalBound {
		t.Errorf("new ssh -J with Redis down, in %v: %+v; want connect failed: %s within %v", took, r, unavailable, redisOutageRefusalBound)
	}
	t.Logf("new ssh -J refused in %v: %q", took.Round(time.Millisecond), strings.TrimSpace(lastLine(r.stderr, "open failed")))

	// A new browser terminal: unavailable, not "not paired".
	start = time.Now()
	_, err = h.browser().Open(ctx, "gpu", h.nodeHostKey(), webproto.Size{Cols: 80, Rows: 24})
	took = time.Since(start)
	if !errors.As(err, &werr) || werr.Code != webproto.CodeUnavailable || werr.Msg != unavailable || took > redisOutageRefusalBound {
		t.Errorf("new browser terminal with Redis down, in %v: %v; want %s: %s within %v", took, err, webproto.CodeUnavailable, unavailable, redisOutageRefusalBound)
	}
	t.Logf("new browser terminal refused in %v: %v", took.Round(time.Millisecond), err)

	// info: unavailable, not "not in a room".
	start = time.Now()
	r = h.run(nil, "tunnsrv", "info")
	took = time.Since(start)
	if r.code != 1 || !strings.Contains(r.stderr, "tunn.sh: "+unavailable+"\n") || strings.Contains(r.stderr, "not in a room") {
		t.Errorf("info with Redis down: %+v; want tunn.sh: %s", r, unavailable)
	}
	t.Logf("info refused in %v", took.Round(time.Millisecond))

	// B, asked for a splice it cannot authorize, answers unavailable and
	// relays nothing.
	pool := interedge.NewPool("probe-edge")
	defer pool.Close()
	if got, relayed := probeSplice(t, pool, h.edge[edgeB], interedge.Open{Room: h.room, Target: h.gpuKey, Kind: "ssh", Caller: admin}); got != interedge.ResultUnavailable || len(relayed) != 0 {
		t.Errorf("B with Redis down answered %q and relayed %q; want %q and nothing", got, relayed, interedge.ResultUnavailable)
	}

	// The admin TUI keeps its view, says why, and reads gpu offline.
	if !tui.showsSince(mark, "error: "+unavailable, 10*time.Second) || !tui.showsSince(mark, "○ offline", 10*time.Second) {
		t.Errorf("TUI with Redis down:\n%s", ansi.Strip(tui.out.String()[mark:]))
	}
	if tui.showsSince(mark, "room was closed", 0) || tui.showsSince(mark, "revoked", 0) {
		t.Errorf("TUI told an outage as a decision:\n%s", ansi.Strip(tui.out.String()[mark:]))
	}

	// Redis back: a new splice succeeds, with no restart.
	if err := h.mr.Restart(); err != nil {
		t.Fatal(err)
	}
	up := time.Now()
	for {
		r := h.jump(nil, "echo back")
		if r.code == 0 && r.stdout == "back\n" {
			break
		}
		if time.Since(up) > redisRecoveryBound {
			t.Fatalf("no splice %v after Redis returned: %+v", redisRecoveryBound, r)
		}
	}
	t.Logf("first successful splice %v after Redis returned", time.Since(up).Round(time.Millisecond))
	line := randomMarker(t) + "\n"
	live.stdin.WriteString(line)
	pollUntil(t, "the live session to echo after Redis returned", 5*time.Second,
		func() bool { return strings.Contains(live.out.String(), line) })
	if strings.Contains(h.nodeLog.String(), "revoked") || strings.Contains(h.nodeLog.String(), "room closed") {
		t.Fatalf("the outage refused the node:\n%s", h.nodeLog)
	}
}

// lastLine is the last line of s containing sub.
func lastLine(s, sub string) string {
	out := ""
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = l
		}
	}
	return out
}
