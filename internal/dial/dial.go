// Package dial implements `tunn dial`, the caller-side ProxyCommand agent for
// rung-1 (LAN direct) links. OpenSSH execs it as the `ProxyCommand` of the
// managed `Host <relay>+*` block and talks to its stdin/stdout; everything
// tunn adds on the wire is the versioned direct-link preface (proto).
//
// It runs in three steps:
//
//  1. resolve — shell out to stock ssh (`ssh <relay> resolve <target>`) to read
//     the node's host candidates as one JSON line. No candidates (or a failed
//     resolve) goes straight to the relay.
//  2. race — dial the candidates over TCP and exchange the direct-link preface
//     (proto.WriteDirectHello → proto.ReadDirectAck). Same-subnet candidates
//     first. If none is ready within a short head start (~175ms, Happy
//     Eyeballs), start the relay fallback (`ssh -W <target>:<port> <relay>`,
//     reusing the resolve ControlMaster socket) in parallel; the first path to
//     become ready wins and the losers are closed.
//  3. pipe — copy the caller's stdin/stdout to the winning path, byte for byte.
//     The bytes are the caller's own end-to-end SSH stream; tunn never parses
//     them.
package dial

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

// DefaultHeadStart is how long the direct candidates get before the relay
// fallback starts. On a real LAN (1–20ms) a candidate answers well within it,
// so the relay is never touched; on an unreachable candidate the relay starts
// right after it instead of waiting out a long TCP timeout.
const DefaultHeadStart = 175 * time.Millisecond

const (
	candidateDialTimeout = 4 * time.Second // one candidate: connect + preface
	prefaceTimeout       = 5 * time.Second // the direct-link preface exchange
	resolveTimeout       = 8 * time.Second // `ssh <relay> resolve`
	relayStartTimeout    = 8 * time.Second // the relay's first byte (readiness)
)

// Config configures one `tunn dial` run.
type Config struct {
	Relay     string   // relay ssh host (or host:port): "tunn.sh"
	Target    string   // the node as ProxyCommand named it: "tunn.sh+gpu"
	Port      string   // inner ssh port (default "22")
	SSH       []string // ssh command prefix (TUNN_SSH), default ["ssh"]
	CacheDir  string   // ControlMaster socket + default cache (TUNN_CACHE)
	Log       io.Writer
	Stdin     io.Reader // default os.Stdin (set by cmd/tunn)
	Stdout    io.Writer // default os.Stdout (set by cmd/tunn)
	HeadStart time.Duration
}

// duplex is one live path: a byte stream to the node's inner sshd with a
// half-close (OpenSSH's channel CloseWrite).
type duplex interface {
	io.Reader
	io.Writer
	io.Closer
	CloseWrite() error
}

// Run resolves the target, races a direct link against the relay fallback, and
// pipes stdin/stdout to the winner until it ends.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	sshCmd := cfg.SSH
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	port := cfg.Port
	if port == "" {
		port = "22"
	}
	r := &runner{cfg: cfg, sshCmd: sshCmd, port: port, count: newCounter()}
	return r.run(ctx)
}

type runner struct {
	cfg    Config
	sshCmd []string
	port   string

	mu       sync.Mutex
	attempts []*attempt
	chosen   atomic.Pointer[winner]
	count    counter
}

// counter tracks launched vs finished attempts and whether the relay fallback
// has been reached, so the race can report "no path to the node" instead of
// blocking forever when every candidate and the relay fail.
type counter struct {
	mu        sync.Mutex
	launched  int
	finished  int
	relayDone bool
	closed    bool
	done      chan struct{}
}

func newCounter() counter { return counter{done: make(chan struct{})} }

func (c *counter) launch() {
	c.mu.Lock()
	c.launched++
	c.mu.Unlock()
}

func (c *counter) finish() {
	c.mu.Lock()
	c.finished++
	c.maybeDone()
	c.mu.Unlock()
}

func (c *counter) relayStarted() {
	c.mu.Lock()
	c.relayDone = true
	c.maybeDone()
	c.mu.Unlock()
}

func (c *counter) maybeDone() {
	if !c.closed && c.relayDone && c.finished >= c.launched {
		c.closed = true
		close(c.done)
	}
}

// winner is a ready path.
type winner struct {
	kind string
	rw   duplex
}

type attempt struct {
	cancel context.CancelFunc
	w      atomic.Pointer[winner]
	conn   atomic.Pointer[net.Conn]
	proc   atomic.Pointer[process]
}

// process wraps an *exec.Cmd so the attempt can kill it without a raw pointer.
type process struct{ cmd *exec.Cmd }

func (p *process) Kill() {
	if p != nil && p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (r *runner) run(ctx context.Context) error {
	cands, err := r.resolve(ctx)
	if err != nil && os.Getenv("TUNN_DEBUG") != "" {
		fmt.Fprintf(r.cfg.Log, "tunn.sh: resolve: %v (using the relay)\n", err)
	}
	w, err := r.race(ctx, cands)
	if err != nil {
		return err
	}
	if os.Getenv("TUNN_DEBUG") != "" {
		fmt.Fprintf(r.cfg.Log, "tunn.sh: %s link\n", w.kind)
	}
	return r.pipe(w)
}

// resolve runs `ssh <relay> resolve <target>` and parses the one JSON line.
func (r *runner) resolve(ctx context.Context) ([]proto.Candidate, error) {
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	args := r.resolveArgs()
	cmd := exec.CommandContext(rctx, r.sshCmd[0], append(append([]string(nil), r.sshCmd[1:]...), args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	line := lastJSONLine(out.Bytes())
	if len(line) == 0 {
		return nil, errors.New("empty resolve output")
	}
	var res struct {
		Candidates []proto.Candidate `json:"candidates"`
	}
	if err := json.Unmarshal(line, &res); err != nil {
		return nil, fmt.Errorf("resolve output: %w", err)
	}
	return res.Candidates, nil
}

// lastJSONLine returns the last non-empty line of b.
func lastJSONLine(b []byte) []byte {
	lines := bytes.Split(bytes.TrimRight(b, "\n"), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if len(bytes.TrimSpace(lines[i])) > 0 {
			return lines[i]
		}
	}
	return nil
}

// race dials the candidates in parallel and, after the head start with no
// direct winner, the relay fallback. The first path to become ready wins and
// every other attempt is closed.
func (r *runner) race(ctx context.Context, cands []proto.Candidate) (*winner, error) {
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	ch := make(chan *winner, len(cands)+1)

	for _, c := range orderCandidates(cands) {
		actx, acancel := context.WithTimeout(ctx, candidateDialTimeout)
		a := r.register(acancel)
		r.count.launch()
		go r.probeDirect(actx, a, c, ch)
	}

	headStart := r.cfg.HeadStart
	if headStart <= 0 {
		headStart = DefaultHeadStart
	}
	go func() {
		if len(cands) == 0 {
			r.startRelay(ctx, ch)
			return
		}
		t := time.NewTimer(headStart)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r.startRelay(ctx, ch)
	}()

	select {
	case w := <-ch:
		r.chosen.Store(w)
		r.abortLosers(w)
		return w, nil
	case <-r.count.done:
		// A winner may have claimed at the same instant every attempt
		// finished; prefer it over reporting no path.
		select {
		case w := <-ch:
			r.chosen.Store(w)
			r.abortLosers(w)
			return w, nil
		default:
		}
		return nil, fmt.Errorf("tunn.sh: no path to %s (no candidate answered and the relay failed)", r.cfg.Target)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *runner) startRelay(ctx context.Context, ch chan<- *winner) {
	if r.chosen.Load() != nil {
		return
	}
	a := r.register(func() {})
	r.count.launch()
	r.count.relayStarted()
	if r.chosen.Load() != nil {
		return
	}
	go r.probeRelay(a, ch)
}

func (r *runner) register(cancel context.CancelFunc) *attempt {
	a := &attempt{cancel: cancel}
	r.mu.Lock()
	r.attempts = append(r.attempts, a)
	r.mu.Unlock()
	return a
}

// abortLosers closes every attempt except the chosen winner.
func (r *runner) abortLosers(chosen *winner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.attempts {
		if w := a.w.Load(); w != nil && w == chosen {
			continue
		}
		a.cancel()
		if c := a.conn.Load(); c != nil {
			_ = (*c).Close()
		}
		if p := a.proc.Load(); p != nil {
			p.Kill()
		}
		if w := a.w.Load(); w != nil {
			_ = w.rw.Close()
		}
	}
}

// probeDirect connects to one candidate, exchanges the direct-link preface, and
// offers the link as a winner. The preface (not an SSH banner) is the readiness
// signal, so the same probe survives the transport becoming QUIC in rung 2.
func (r *runner) probeDirect(ctx context.Context, a *attempt, c proto.Candidate, ch chan<- *winner) {
	defer r.count.finish()
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return
	}
	a.conn.Store(&conn)
	if r.chosen.Load() != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Now().Add(prefaceTimeout))
	if err := proto.WriteDirectHello(conn, proto.DirectVersion); err != nil {
		_ = conn.Close()
		return
	}
	if _, err := proto.ReadDirectAck(conn); err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})
	w := &winner{kind: "direct", rw: &tcpPipe{conn: conn.(*net.TCPConn)}}
	if !r.chosen.CompareAndSwap(nil, w) {
		_ = w.rw.Close()
		return
	}
	a.w.Store(w)
	ch <- w
}

// probeRelay starts the relay fallback (`ssh -W`) and offers it once the node's
// first byte has arrived. It is the trusted path, so reading the node's banner
// for readiness is fine — bufio keeps the bytes and the pipe replays them.
func (r *runner) probeRelay(a *attempt, ch chan<- *winner) {
	defer r.count.finish()
	args := r.relayArgs()
	cmd := exec.Command(r.sshCmd[0], append(append([]string(nil), r.sshCmd[1:]...), args...)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return
	}
	// Always reap the child so a killed loser does not linger as a zombie for
	// the lifetime of a long-lived direct session.
	go func() { _ = cmd.Wait() }()
	p := &process{cmd: cmd}
	a.proc.Store(p)
	if r.chosen.Load() != nil {
		p.Kill()
		return
	}
	if f, ok := stdout.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = f.SetReadDeadline(time.Now().Add(relayStartTimeout))
	}
	br := bufio.NewReader(stdout)
	if _, err := br.Peek(1); err != nil {
		p.Kill()
		return
	}
	if f, ok := stdout.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = f.SetReadDeadline(time.Time{})
	}
	w := &winner{kind: "relay", rw: &relayPipe{br: br, w: stdin, proc: p}}
	if !r.chosen.CompareAndSwap(nil, w) {
		_ = w.rw.Close()
		return
	}
	a.w.Store(w)
	ch <- w
}

// pipe copies the caller's stdin/stdout to the winning path until the remote
// side closes. It does not wait for the stdin copy goroutine after remote EOF:
// on an abrupt disconnect (e.g. revocation), OpenSSH will not close stdin until
// the ProxyCommand exits and closes stdout.
func (r *runner) pipe(w *winner) error {
	go func() {
		_, _ = io.Copy(w.rw, r.cfg.Stdin)
		_ = w.rw.CloseWrite()
	}()
	_, err := io.Copy(r.cfg.Stdout, w.rw)
	_ = w.rw.Close()
	return err
}

// baseSSHArgs builds the common ssh flags shared by resolve and the relay
// fallback, including the short-lived ControlMaster socket so the fallback
// reuses the resolve connection with no extra SSH handshake.
func (r *runner) baseSSHArgs(batch bool) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + r.controlPath(),
		"-o", "ControlPersist=60",
	}
	if batch {
		args = append(args, "-o", "BatchMode=yes")
	}
	_, port := splitRelay(r.cfg.Relay)
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	return args
}

// resolveArgs builds `ssh [opts] <host> resolve <target>` (remote command after
// the host).
func (r *runner) resolveArgs() []string {
	host, _ := splitRelay(r.cfg.Relay)
	return append(r.baseSSHArgs(true), host, "resolve", r.cfg.Target)
}

// relayArgs builds `ssh [opts] -W <target>:<port> <host>`. `-W` is an ssh flag
// and must precede <host> (BSD/macOS getopt stops parsing options at <host>).
func (r *runner) relayArgs() []string {
	host, _ := splitRelay(r.cfg.Relay)
	return append(r.baseSSHArgs(false), "-W", r.cfg.Target+":"+r.port, host)
}

// controlPath is the ControlMaster socket both ssh invocations share. It lives
// in a short directory (a Unix domain socket path is capped near 100 bytes) and
// uses ssh's %C token — a hash of the connection's local host, remote host,
// port and user — so the resolve connection and the `ssh -W` fallback resolve
// to the same socket with no extra handshake.
func (r *runner) controlPath() string {
	dir := filepath.Join(os.TempDir(), "tunn-cm-"+strconv.Itoa(os.Getuid()))
	_ = os.MkdirAll(dir, 0o700)
	return filepath.Join(dir, "%C")
}

// splitRelay splits an ssh host ("tunn.sh") from an optional port.
func splitRelay(s string) (host, port string) {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return h, p
	}
	return s, ""
}

// orderCandidates sorts the candidates so the ones sharing a subnet with a
// local address come first (far likelier to answer); the rest follow. ICE's
// publish-all, match-at-the-agent pattern, done in the dialer.
func orderCandidates(cands []proto.Candidate) []proto.Candidate {
	local := netiface.List()
	out := append([]proto.Candidate(nil), cands...)
	sort.SliceStable(out, func(i, j int) bool {
		return rank(local, out[i]) < rank(local, out[j])
	})
	return out
}

func rank(local []netiface.Addr, c proto.Candidate) int {
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return 2
	}
	if _, ok := netiface.SameSubnet(local, ip); ok {
		return 0
	}
	return 1
}

// ── duplex paths ───────────────────────────────────────────────────────────

// tcpPipe is a direct TCP link with a half-close.
type tcpPipe struct{ conn *net.TCPConn }

func (t *tcpPipe) Read(p []byte) (int, error)  { return t.conn.Read(p) }
func (t *tcpPipe) Write(p []byte) (int, error) { return t.conn.Write(p) }
func (t *tcpPipe) Close() error                { return t.conn.Close() }
func (t *tcpPipe) CloseWrite() error           { return t.conn.CloseWrite() }

// relayPipe is the `ssh -W` fallback: the process's stdout is the read side and
// its stdin the write side. br is a buffered reader so the readiness peek's
// bytes are not lost (io.Copy emits them first).
type relayPipe struct {
	br   *bufio.Reader
	w    io.WriteCloser
	proc *process
}

func (p *relayPipe) Read(b []byte) (int, error)  { return p.br.Read(b) }
func (p *relayPipe) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *relayPipe) CloseWrite() error           { return p.w.Close() }
func (p *relayPipe) Close() error {
	err := p.w.Close()
	if p.proc != nil {
		p.proc.Kill()
	}
	return err
}
