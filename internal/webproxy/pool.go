package webproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/winconsole"
)

const (
	// coldStartTimeout bounds how long a fresh ssh child may take to open its
	// dynamic-forward listener before the request is failed.
	coldStartTimeout = 10 * time.Second
	// readyPollInterval is how often the freshly picked loopback port is probed
	// while waiting for ssh to bind it.
	readyPollInterval = 20 * time.Millisecond
	// execWaitDelay bounds how long cmd.Wait waits for inherited stdio pipes
	// after the ssh child exits, as defense-in-depth alongside Job Object /
	// process-group teardown.
	execWaitDelay = 2 * time.Second
	// maxBindRetries bounds how many fresh ephemeral loopback ports pool.start
	// tries when a port is claimed between freeLoopbackPort and child bind.
	maxBindRetries = 5
)

// process is a spawned dynamic-forward backend: a real `ssh -N -D` child in
// production, or an in-process fake in tests.
type process interface {
	// Wait blocks until the process exits and returns its exit error.
	Wait() error
	// Kill terminates the process.
	Kill() error
	// Stderr returns the stderr captured so far.
	Stderr() string
}

// spawnFunc launches a dynamic-forward backend that listens on
// 127.0.0.1:socksPort for node and returns once the child has been started. It
// is the seam tests replace to run without ssh.
type spawnFunc func(node string, socksPort int) (process, error)

// DialError reports a failure to reach a node's loopback target through its
// pooled backend. Stderr carries whatever ssh wrote, for diagnostics.
type DialError struct {
	Node   string
	Stderr string
	Err    error
}

func (e *DialError) Error() string {
	msg := fmt.Sprintf("webproxy: node %s: %v", e.Node, e.Err)
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += ": " + s
	}
	return msg
}

func (e *DialError) Unwrap() error { return e.Err }

// subscribeNetmon returns the process-wide shared netmon change stream: the web
// pool shares one poll loop with every other consumer in the process. A var so a
// test can inject a controllable source of change events.
var subscribeNetmon = netmon.Subscribe

// pool keeps one `ssh -N -D` backend per node, spawning lazily, deduplicating
// concurrent cold starts, reaping idle children, and respawning after a crash.
type pool struct {
	idle  time.Duration
	spawn spawnFunc
	logf  func(format string, args ...any)

	// watch reports userspace network changes (a Wi-Fi switch, a wake from
	// sleep); each event flushes idle backends so the next request spawns a
	// fresh `ssh -N -D` on the new network instead of reusing a half-open one.
	// watchStop releases the shared netmon subscription when the pool closes.
	watch     <-chan netmon.Change
	watchStop func()

	mu      sync.Mutex
	nodes   map[string]*nodeBackend
	closing bool
	stop    chan struct{}
}

func newPool(idle time.Duration, spawn spawnFunc, logf func(string, ...any)) *pool {
	p := &pool{
		idle:  idle,
		spawn: spawn,
		logf:  logf,
		nodes: make(map[string]*nodeBackend),
		stop:  make(chan struct{}),
	}
	go p.reapLoop()
	p.startNetWatch()
	return p
}

// nodeBackend is the pooled state for a single node.
type nodeBackend struct {
	node      string
	socksPort int
	proc      process

	ready    chan struct{} // closed once start settles (success or failure)
	startErr error         // set before ready is closed
	stderr   string        // spawn stderr snapshot for failure diagnostics

	mu       sync.Mutex
	active   int
	lastUsed time.Time
	dead     bool
}

// socksAddr is the loopback address of the node's dynamic-forward listener.
func (b *nodeBackend) socksAddr() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(b.socksPort))
}

// started reports whether the backend finished starting successfully.
func (b *nodeBackend) started() bool {
	select {
	case <-b.ready:
		return b.startErr == nil
	default:
		return false
	}
}

func (b *nodeBackend) stderrSnapshot() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stderr
}

// dial opens a connection to localhost:port on the target node, routed through
// that node's pooled SOCKS5 listener. A failure that is not the target port
// refusing the connection (a stale or half-open child, an ssh transport that
// died while the laptop slept) evicts the backend and retries once on a fresh
// spawn; a connection refusal is definitive — nothing is listening on the node
// — and is returned as-is.
func (p *pool) dial(ctx context.Context, node string, port int) (net.Conn, error) {
	conn, b, err := p.dialBackend(ctx, node, port)
	if err == nil {
		return conn, nil
	}
	if b == nil || !retryableDialErr(ctx, err) {
		return nil, err
	}
	p.logf("webproxy: node %s backend dial failed (%v); evicting and retrying once", node, err)
	p.evict(b)
	conn, _, err = p.dialBackend(ctx, node, port)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// dialBackend runs one acquire + handshake attempt, returning the backend used
// (even on handshake failure) so the caller can evict it.
func (p *pool) dialBackend(ctx context.Context, node string, port int) (net.Conn, *nodeBackend, error) {
	b, err := p.acquire(ctx, node)
	if err != nil {
		return nil, nil, err
	}
	conn, err := socks5Dial(ctx, b.socksAddr(), "localhost", port)
	if err != nil {
		p.release(b)
		return nil, b, &DialError{Node: node, Stderr: b.stderrSnapshot(), Err: err}
	}
	return &poolConn{Conn: conn, pool: p, backend: b}, b, nil
}

// retryableDialErr reports whether a failed handshake through a live backend
// warrants evicting it and retrying: not a definitive connection refusal (the
// target port is simply not listening on the node) and not a cancelled context.
func retryableDialErr(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var re *ReplyError
	if errors.As(err, &re) && re.Rep == socks5RepConnRefused {
		return false
	}
	return true
}

// evict removes b from the pool (if it is still the current backend for its
// node) and kills its child, so the next request spawns a fresh one.
func (p *pool) evict(b *nodeBackend) {
	if b == nil {
		return
	}
	p.mu.Lock()
	if p.nodes[b.node] == b {
		delete(p.nodes, b.node)
	}
	p.mu.Unlock()
	b.mu.Lock()
	b.dead = true
	proc := b.proc
	b.mu.Unlock()
	if proc != nil {
		_ = proc.Kill()
	}
}

// acquire returns a ready backend for node with one use registered, spawning it
// if necessary. The caller must release it when done.
func (p *pool) acquire(ctx context.Context, node string) (*nodeBackend, error) {
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return nil, &DialError{Node: node, Err: fmt.Errorf("proxy is shutting down")}
	}
	b := p.nodes[node]
	if b == nil {
		b = &nodeBackend{
			node:     node,
			ready:    make(chan struct{}),
			lastUsed: time.Now(),
			active:   1,
		}
		p.nodes[node] = b
		p.mu.Unlock()
		p.logf("webproxy: spawning ssh -N -D backend for node %s", node)
		go p.start(b)
	} else {
		b.mu.Lock()
		b.active++
		b.lastUsed = time.Now()
		b.mu.Unlock()
		p.mu.Unlock()
	}

	select {
	case <-b.ready:
	case <-ctx.Done():
		p.release(b)
		return nil, &DialError{Node: node, Err: ctx.Err()}
	}
	if b.startErr != nil {
		stderr := b.stderrSnapshot()
		p.release(b)
		return nil, &DialError{Node: node, Stderr: stderr, Err: b.startErr}
	}
	return b, nil
}

// activeConns returns the total number of in-flight connections across all
// pooled node backends.
func (p *pool) activeConns() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, b := range p.nodes {
		b.mu.Lock()
		n += b.active
		b.mu.Unlock()
	}
	return n
}

// release drops one registered use of a backend.
func (p *pool) release(b *nodeBackend) {
	b.mu.Lock()
	if b.active > 0 {
		b.active--
	}
	b.lastUsed = time.Now()
	b.mu.Unlock()
}

// isStopping reports whether the pool is shutting down or b has already been
// evicted/killed.
func (p *pool) isStopping(b *nodeBackend) bool {
	p.mu.Lock()
	closing := p.closing
	p.mu.Unlock()
	if closing {
		return true
	}
	b.mu.Lock()
	dead := b.dead
	b.mu.Unlock()
	return dead
}

// start spawns the backend for b and waits until its listener accepts (or the
// child exits early). Transient loopback port bind collisions (TOCTOU between
// freeLoopbackPort and child bind) are retried up to maxBindRetries times on
// fresh ports. It closes b.ready exactly once when it settles.
func (p *pool) start(b *nodeBackend) {
	for attempt := 0; attempt < maxBindRetries; attempt++ {
		if p.isStopping(b) {
			p.failStart(b, errors.New("proxy is shutting down"), "")
			return
		}

		port, err := freeLoopbackPort()
		if err != nil {
			p.failStart(b, err, "")
			return
		}
		b.socksPort = port
		proc, err := p.spawn(b.node, port)
		if err != nil {
			if p.isStopping(b) {
				p.failStart(b, errors.New("proxy is shutting down"), "")
				return
			}
			if isAddrInUse(err, "") && attempt+1 < maxBindRetries {
				p.logf("webproxy: node %s bind collision on port %d (%v); retrying", b.node, port, err)
				continue
			}
			p.failStart(b, err, "")
			return
		}
		b.mu.Lock()
		if b.dead {
			b.mu.Unlock()
			_ = proc.Kill()
			_ = proc.Wait()
			p.failStart(b, errors.New("proxy is shutting down"), "")
			return
		}
		b.proc = proc
		b.mu.Unlock()
		exit := make(chan error, 1)
		go func() { exit <- proc.Wait() }()

		exited, err := waitForAccept(port, exit)
		if err != nil {
			_ = proc.Kill()
			if !exited {
				<-exit
			}
			stderr := proc.Stderr()
			b.mu.Lock()
			if b.proc == proc {
				b.proc = nil
			}
			b.mu.Unlock()
			if p.isStopping(b) {
				p.failStart(b, errors.New("proxy is shutting down"), stderr)
				return
			}
			if exited && isAddrInUse(err, stderr) && attempt+1 < maxBindRetries {
				p.logf("webproxy: node %s bind collision on port %d (%v); retrying", b.node, port, err)
				continue
			}
			p.failStart(b, err, stderr)
			return
		}
		b.mu.Lock()
		if b.dead {
			b.mu.Unlock()
			_ = proc.Kill()
			<-exit
			p.failStart(b, errors.New("proxy is shutting down"), "")
			return
		}
		b.lastUsed = time.Now()
		b.stderr = proc.Stderr()
		b.mu.Unlock()
		close(b.ready)
		go p.monitor(b, exit)
		return
	}
}

// failStart records a start failure, removes the backend from the pool so the
// next request retries, and unblocks any waiters.
func (p *pool) failStart(b *nodeBackend, err error, stderr string) {
	b.mu.Lock()
	b.stderr = stderr
	b.dead = true
	b.mu.Unlock()
	b.startErr = err

	p.mu.Lock()
	if p.nodes[b.node] == b {
		delete(p.nodes, b.node)
	}
	p.mu.Unlock()
	close(b.ready)
}

// monitor clears a backend's slot when its child exits, so the next request
// transparently respawns it.
func (p *pool) monitor(b *nodeBackend, exit <-chan error) {
	err := <-exit
	p.logf("webproxy: ssh backend for node %s exited (%v)", b.node, err)
	p.mu.Lock()
	if p.nodes[b.node] == b {
		delete(p.nodes, b.node)
	}
	p.mu.Unlock()
	b.mu.Lock()
	b.dead = true
	b.mu.Unlock()
}

// startNetWatch begins delivering network-change events to the pool. Each event
// flushes the idle backends so the next request respawns on the new network.
func (p *pool) startNetWatch() {
	changes, unsub := subscribeNetmon(context.Background())
	p.watch = changes
	p.watchStop = unsub
	go func() {
		for {
			select {
			case <-p.stop:
				return
			case <-p.watch:
				p.flushIdleBackends()
			}
		}
	}()
}

// flushIdleBackends evicts and kills every idle (started, no active
// connection) backend, leaving in-flight ones untouched. It runs on a
// userspace network change or a wake from sleep, so a browser request right
// after a Wi-Fi switch spawns a fresh `ssh -N -D` instead of reusing a
// half-open child that would hang for the ssh dead window.
func (p *pool) flushIdleBackends() {
	var kill []*nodeBackend
	p.mu.Lock()
	for name, b := range p.nodes {
		if !b.started() {
			continue
		}
		b.mu.Lock()
		idle := b.active == 0 && !b.dead
		if idle {
			b.dead = true
		}
		b.mu.Unlock()
		if idle {
			delete(p.nodes, name)
			kill = append(kill, b)
		}
	}
	p.mu.Unlock()

	for _, b := range kill {
		p.logf("webproxy: network change: dropping idle ssh backend for node %s", b.node)
		b.mu.Lock()
		proc := b.proc
		b.mu.Unlock()
		if proc != nil {
			_ = proc.Kill()
		}
	}
}

// reapLoop periodically evicts idle node children.
func (p *pool) reapLoop() {
	tick := p.idle / 4
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	if tick > time.Minute {
		tick = time.Minute
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-t.C:
			p.reap()
		}
	}
}

// reap kills node children that have had no active connections for IdleTimeout.
func (p *pool) reap() {
	now := time.Now()
	var kill []*nodeBackend
	p.mu.Lock()
	for name, b := range p.nodes {
		if !b.started() {
			continue
		}
		b.mu.Lock()
		idle := b.active == 0 && !b.dead && now.Sub(b.lastUsed) >= p.idle
		if idle {
			b.dead = true
		}
		b.mu.Unlock()
		if idle {
			delete(p.nodes, name)
			kill = append(kill, b)
		}
	}
	p.mu.Unlock()

	for _, b := range kill {
		p.logf("webproxy: reaping idle ssh backend for node %s", b.node)
		b.mu.Lock()
		proc := b.proc
		b.mu.Unlock()
		if proc != nil {
			_ = proc.Kill()
		}
	}
}

// close terminates every pooled child and stops the reaper and the network
// watcher.
func (p *pool) close() {
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return
	}
	p.closing = true
	close(p.stop)
	var procs []process
	for name, b := range p.nodes {
		delete(p.nodes, name)
		b.mu.Lock()
		b.dead = true
		proc := b.proc
		b.mu.Unlock()
		if proc != nil {
			procs = append(procs, proc)
		}
	}
	p.mu.Unlock()

	if p.watchStop != nil {
		p.watchStop()
	}
	for _, pr := range procs {
		_ = pr.Kill()
	}
}

// poolConn releases the backend use when the proxied connection closes.
type poolConn struct {
	net.Conn
	pool    *pool
	backend *nodeBackend
	once    sync.Once
}

func (c *poolConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.pool.release(c.backend) })
	return err
}

// CloseWrite forwards a half-close to the embedded connection so
// httprewrite.Splice delivers a clean EOF to the node instead of a hard close.
func (c *poolConn) CloseWrite() error {
	if hc, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return c.Close()
}

// execProcess is the production process implementation backed by `ssh`.
type execProcess struct {
	cmd    *exec.Cmd
	stderr *syncBuffer
	ctrl   *procController
}

func startExecProcess(cmd *exec.Cmd, errb *syncBuffer) (*execProcess, error) {
	setProcGroup(cmd)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = execWaitDelay
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProcess{
		cmd:    cmd,
		stderr: errb,
		ctrl:   attachProcController(cmd),
	}, nil
}

func (p *execProcess) Wait() error {
	err := p.cmd.Wait()
	p.ctrl.Finish()
	return err
}

func (p *execProcess) Kill() error {
	return p.ctrl.Kill()
}

func (p *execProcess) Stderr() string { return p.stderr.String() }

// spawnSSH launches `ssh -N -o BatchMode=yes -o ExitOnForwardFailure=yes
// -o ServerAliveInterval=30 -D 127.0.0.1:<socksPort> -- <node>.tunn`.
func (h *Handler) spawnSSH(node string, socksPort int) (process, error) {
	args := append([]string(nil), h.cfg.SSH[1:]...)
	args = append(args,
		"-N",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=30",
		"-D", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)),
		"--",
		node+naming.TargetSuffix,
	)
	cmd := exec.Command(h.cfg.SSH[0], args...)
	errb := &syncBuffer{}
	cmd.Stderr = errb
	cmd.Stdout = io.Discard
	winconsole.HideWindow(cmd)
	return startExecProcess(cmd, errb)
}

// freeLoopbackPort picks an unused loopback port for a new dynamic-forward
// listener.
func freeLoopbackPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// isAddrInUse reports whether err or child stderr indicates a loopback port
// bind collision (EADDRINUSE / WSAEADDRINUSE).
func isAddrInUse(err error, stderr string) bool {
	if isAddrInUseErr(err) {
		return true
	}
	if err != nil && containsAddrInUse(err.Error()) {
		return true
	}
	return containsAddrInUse(stderr)
}

func containsAddrInUse(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	return strings.Contains(lower, "address already in use") ||
		strings.Contains(lower, "only one usage of each socket address")
}

// waitForAccept polls 127.0.0.1:port until it accepts a connection, the child
// exits early, or coldStartTimeout elapses. The boolean reports whether the
// child's exit channel was consumed.
func waitForAccept(port int, exit <-chan error) (bool, error) {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(coldStartTimeout)
	for {
		select {
		case err := <-exit:
			return true, fmt.Errorf("ssh exited before its forward was ready: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("timed out waiting for ssh dynamic forward on %s", addr)
		}
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return false, nil
		}
		select {
		case err := <-exit:
			return true, fmt.Errorf("ssh exited before its forward was ready: %v", err)
		case <-time.After(readyPollInterval):
		}
	}
}

// syncBuffer is a concurrency-safe bytes.Buffer for capturing child stderr.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
