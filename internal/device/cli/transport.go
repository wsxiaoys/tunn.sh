// Package cli implements the desktop CLI subprocess transport for
// internal/x/link/dial: stock ssh ControlMaster / `ssh -W` relay fallback, the warm
// `tunn _signal` Unix-socket proxy, SSH-over-HTTPS :443 ProxyCommand bridging,
// and detached `tunn _sync` spawning.
//
// Keeping all os/exec machinery in this package lets internal/x/link/dial and
// cmd/libtunn stay pure Go without linking os/exec.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/device"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/env"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/winconsole"
	"tunn.sh/internal/x/link"
)

const (
	relayStartTimeout = 8 * time.Second // the relay's first byte (readiness)
	// relayStderrGrace bounds how long DialRelay waits for the `ssh -W` child
	// to flush its stderr (the relay's refusal line) after a failed readiness
	// peek, so a definitive server error is surfaced instead of a bare EOF.
	relayStderrGrace = 2 * time.Second
	// controlMasterProbeTimeout bounds each best-effort ControlMaster probe
	// (`ssh -O check` / `ssh -O stop`) so a hung socket can never stall a dial.
	controlMasterProbeTimeout = 5 * time.Second
)

// TransportConfig configures the desktop stock-ssh Transport.
type TransportConfig struct {
	Relay  string   // relay ssh host (or host:port): "tunn.sh"
	Target string   // the node as ProxyCommand named it: "gpu.tunn"
	Port   string   // inner ssh port (default "22")
	SSH    []string // ssh command prefix (TUNN_SSH), default ["ssh"]
	// HideWindow suppresses creating a visible console window for DialRelay
	// children on Windows (CREATE_NO_WINDOW). Leave false for interactive CLI
	// callers (`tunn dial`) so OpenSSH can still prompt for key passphrases or
	// FIDO2 touch when attached to a console; console-less parents still hide
	// automatically via winconsole.HasConsoleWindow.
	HideWindow bool
}

// Transport is the desktop link.RelayTransport and diagnostic transport: it runs
// stock ssh as a child process, so the caller's existing SSH identity (agent,
// Keychain, FIDO2) and their ~/.ssh/config keep working with zero extra
// handshake — the punch connection and the relay fallback share one
// short-lived ControlMaster socket.
type Transport struct {
	sshCmd     []string
	relay      string
	target     string
	port       string
	hideWindow bool

	// hasConsoleWindow overrides winconsole.HasConsoleWindow in tests.
	hasConsoleWindow func() bool

	// proxyCmd, when set, is an ssh ProxyCommand that tunnels every relay ssh
	// through the relay's :443 SSH-over-HTTPS endpoint (a network that blocks
	// outbound :22). Empty means a direct TCP connection to the relay. Resolved
	// lazily on first relay use (when lazyProxy is true, set by NewTransport)
	// so construction and roam invalidation do zero network I/O and never stall
	// warm LAN 0-RTT or mDNS discovery behind a :22 blackhole. Guarded by
	// proxyMu so resume roaming can re-evaluate :22 reachability across network
	// changes without racing baseArgs/DialRelay.
	proxyMu            sync.Mutex
	lazyProxy          bool
	proxyResolved      bool
	proxyResolvedAt    time.Time
	proxyEverResolved  bool
	proxyGen           uint64
	proxyCmd           string
	resetControlMaster bool

	// resumeFallback is set by the runner when the node supports resume: the
	// fallback stream is then marked to open the resume stream kind and offered
	// without reading the node's banner (a resume caller speaks first, and the
	// node never speaks first on a resume stream).
	resumeFallback atomic.Bool

	// signal configures the caller-side `_signal` proxy client. Zero value uses
	// production defaults.
	signal signalClient

	// Test seams for DialRelay readiness timeout handling.
	startTimeout     time.Duration
	skipPipeDeadline bool
	stderrSeen       chan struct{}
}

var (
	_ link.RelayTransport       = (*Transport)(nil)
	_ link.RelayStreamTransport = (*Transport)(nil)
)

// NewTransport builds the desktop transport from cfg. It performs zero network
// I/O; :22 vs :443 ProxyCommand resolution happens lazily on first relay use
// so warm LAN 0-RTT and mDNS discovery are never stalled by a :22 blackhole.
func NewTransport(cfg TransportConfig) *Transport {
	sshCmd := cfg.SSH
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	port := cfg.Port
	if port == "" {
		port = "22"
	}
	return &Transport{
		sshCmd:     sshCmd,
		relay:      cfg.Relay,
		target:     cfg.Target,
		port:       port,
		hideWindow: cfg.HideWindow,
		lazyProxy:  true,
		signal:     signalClient{sshCmd: sshCmd},
	}
}

func (t *Transport) readinessTimeout() time.Duration {
	if t.startTimeout > 0 {
		return t.startTimeout
	}
	return relayStartTimeout
}

// SetResumeFallback toggles whether DialRelay opens a resume stream without
// waiting for the node's SSH banner.
func (t *Transport) SetResumeFallback(v bool) { t.resumeFallback.Store(v) }

// RetireStalePool invalidates the cached :22 vs :443 ProxyCommand decision and
// marks the shared ControlMaster for reset when before is zero or the cached
// decision does not postdate before, and asks any stale warm `_signal` proxy
// for this relay/identity to retire. Does no TCP :22 probing here so a roam
// onto a LAN path is never stalled by a :22 blackhole.
func (t *Transport) RetireStalePool(before time.Time) {
	t.proxyMu.Lock()
	if before.IsZero() || !t.proxyResolvedAt.After(before) {
		t.proxyResolved = false
		t.proxyGen++
		t.resetControlMaster = true
	}
	t.proxyMu.Unlock()
	t.signal.retire(t.relay, before)
}

func (t *Transport) resolveProxyCmd(ctx context.Context) string {
	for {
		t.proxyMu.Lock()
		if !t.lazyProxy || t.proxyResolved {
			pc := t.proxyCmd
			t.proxyMu.Unlock()
			return pc
		}
		gen := t.proxyGen
		t.proxyMu.Unlock()

		pc, _ := ssh443ProxyForHost(ctx, t.relay, sshresolve.TargetIdentityHost(t.target), t.sshCmd)
		if ctx.Err() != nil {
			return ""
		}

		t.proxyMu.Lock()
		if t.proxyResolved {
			cur := t.proxyCmd
			t.proxyMu.Unlock()
			return cur
		}
		if t.proxyGen != gen {
			// RetireStalePool fired while this probe was in flight; discard
			// the stale pre-roam result and re-probe under the new generation.
			t.proxyMu.Unlock()
			continue
		}
		if t.proxyEverResolved && pc != t.proxyCmd {
			t.resetControlMaster = true
		}
		t.proxyCmd = pc
		t.proxyResolved = true
		t.proxyResolvedAt = time.Now()
		t.proxyEverResolved = true
		t.proxyMu.Unlock()
		return pc
	}
}

// errPunchClosed is returned by a signalRelayPunch used after Close.
var errPunchClosed = errors.New("tunn.sh: relay punch closed before use")

// StartPunch begins the punch signaling channel, warming the `_signal` proxy
// in the background so the caller can overlap proxy setup with local STUN
// gather. Any setup error surfaces verbatim from Exchange.
func (t *Transport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	sctx, cancel := context.WithCancel(ctx)
	p := &signalRelayPunch{
		t:      t,
		ctx:    sctx,
		cancel: cancel,
		ready:  make(chan struct{}),
	}
	go func() {
		err := t.signal.warm(sctx, t.relay)
		p.mu.Lock()
		p.warmErr = err
		p.mu.Unlock()
		close(p.ready)
	}()
	return p, nil
}

// signalRelayPunch is a punch channel served by the signal proxy whose warm
// proxy setup runs in the background.
type signalRelayPunch struct {
	t      *Transport
	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{}

	mu      sync.Mutex
	warmErr error
	closed  bool
}

func (p *signalRelayPunch) Exchange(req link.PunchReq) (link.PunchResp, error) {
	<-p.ready
	p.mu.Lock()
	warmErr, closed := p.warmErr, p.closed
	p.mu.Unlock()
	if closed {
		return link.PunchResp{}, errPunchClosed
	}
	if warmErr != nil {
		return link.PunchResp{}, warmErr
	}
	ctx, cancel := context.WithTimeout(p.ctx, link.PunchTimeout)
	defer cancel()
	resp, err := p.t.signal.request(ctx, p.t.relay, proto.SignalOpPunch, p.t.target, req)
	if err != nil {
		return link.PunchResp{}, err
	}
	return device.DecodePunchResp(resp)
}

func (p *signalRelayPunch) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	<-p.ready
	return nil
}

// RelayStream runs peer-relay / AMP signaling over the warm `_signal` proxy,
// invoking onOffer for each offer as it streams in from the relay.
func (t *Transport) RelayStream(ctx context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
	ctx, cancel := context.WithTimeout(ctx, link.RelaySignalTimeout)
	defer cancel()
	term, _, err := device.RelayStream(func(onFrame func(proto.SignalResp) bool) error {
		return t.signal.requestStream(ctx, t.relay, proto.SignalOpRelay, t.target, req, onFrame)
	}, onOffer)
	return term, err
}

// Relay runs peer-relay / AMP signaling over the warm `_signal` proxy,
// aggregating all streamed offers until the terminal response.
func (t *Transport) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	return device.AggregateRelayOffers(ctx, req, t.RelayStream)
}

// DialRelay starts the relay fallback (`ssh -W`) and blocks until the path is
// ready. For a legacy caller it waits for the node's first byte (its sshd
// banner): it is the trusted path, so reading the banner for readiness is fine
// and bufio keeps the bytes for replay. For a resume caller — which speaks
// first, writing the resume magic — it offers the stream at once (the node
// never speaks first on a resume stream, so a banner wait would block), and the
// resume marker on the target opens the resume stream kind so the node routes
// it explicitly.
func (t *Transport) DialRelay(ctx context.Context) (link.Duplex, error) {
	pc := t.resolveProxyCmd(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.ensureControlMaster(ctx)
	// CommandContext so a loser's dial is reaped when its attempt is canceled;
	// the winner's context is never canceled, so the process outlives the race.
	cmd := t.dialRelayCmd(ctx, pc)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// An explicit os.Pipe, not cmd.StdoutPipe: StdoutPipe's contract forbids
	// calling Wait before all reads complete, and a short-lived `ssh -W` (its
	// remote side closes at once) exits while the caller is still draining, so a
	// background Wait would close the read end under the reader — surfacing as
	// "read |0: file already closed". With cmd.Stdout set to our own write end,
	// Wait only reaps the child and never touches pr; we close pr in Close.
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = pw
	errb := &syncBuffer{}
	if t.stderrSeen != nil {
		ch := t.stderrSeen
		errb.onFirstWrite = func() { close(ch) }
	}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	// Close the parent's copy of the write end so pr reads EOF once the child
	// exits (the child holds its own dup of the descriptor).
	_ = pw.Close()
	// Always reap the child so a killed loser does not linger as a zombie for
	// the lifetime of a long-lived direct session. waited is closed once the
	// reaper returns, i.e. once the child's stderr has been fully copied: the
	// readiness failure below waits on it so the server's refusal line is
	// flushed into errb before we read it.
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()
	p := &process{cmd: cmd}
	br := bufio.NewReader(pr)
	if !t.resumeFallback.Load() {
		// Test seam: when set, the readiness countdown is armed only after the
		// child's first complete stderr line has landed in errb, so a test can
		// order the child's diagnostic before the timer instead of racing a
		// re-exec'd helper's process startup against it. Production leaves
		// stderrSeen nil and behaves exactly as before.
		if t.stderrSeen != nil {
			select {
			case <-t.stderrSeen:
			case <-waited:
			case <-ctx.Done():
			case <-time.After(relayStderrGrace):
			}
		}
		timeout := t.readinessTimeout()
		if !t.skipPipeDeadline {
			_ = pr.SetReadDeadline(time.Now().Add(timeout))
		}
		// On Windows, os.Pipe does not support read deadlines (SetReadDeadline
		// returns os.ErrNoDeadline), so a stalled `ssh -W` would block Peek(1)
		// forever. Guard it with an explicit timer that kills the child and
		// closes the read end once timeout elapses.
		var timedOut atomic.Bool
		var killOnce sync.Once
		killAndClose := func() {
			killOnce.Do(func() {
				p.Kill()
				_ = pr.Close()
			})
		}
		timer := time.AfterFunc(timeout, func() {
			timedOut.Store(true)
			killAndClose()
		})
		_, err := br.Peek(1)
		stopped := timer.Stop()
		if err != nil || !stopped {
			killAndClose()
			_ = stdin.Close()
			// The path never became ready: `ssh -W` (or the relay behind it)
			// refused or timed out. Reap the child so its stderr is fully
			// copied, then surface that server/ssh message instead of a bare
			// io.EOF — the relay already said exactly why (unknown/offline/denied
			// target).
			select {
			case <-waited:
			case <-time.After(relayStderrGrace):
			}
			isTimeout := timedOut.Load() || !stopped || errors.Is(err, os.ErrDeadlineExceeded)
			if isTimeout {
				// Retire a potentially half-open ControlMaster with `-O stop`
				// (unlinking the socket for subsequent callers without killing
				// unrelated live sessions) so a zombie master cannot trap later
				// invocations for the full ControlPersist window.
				t.stopControlMaster(ctx)
			}
			if msg := strings.TrimSpace(errb.String()); msg != "" {
				return nil, errors.New(msg)
			}
			if isTimeout {
				return nil, context.DeadlineExceeded
			}
			return nil, err
		}
		if !t.skipPipeDeadline {
			_ = pr.SetReadDeadline(time.Time{})
		}
	}
	return &relayPipe{br: br, w: stdin, rd: pr, proc: p, waited: waited}, nil
}

// baseArgs builds the common ssh flags shared by punch and the relay fallback,
// including the short-lived ControlMaster socket on Unix so the fallback reuses
// the punch connection with no extra SSH handshake. Win32-OpenSSH does not
// support ControlMaster, so those flags are omitted on Windows.
func (t *Transport) baseArgs(batch bool, proxyCmd string) []string {
	return t.baseArgsFor(runtime.GOOS, batch, proxyCmd)
}

func (t *Transport) baseArgsFor(goos string, batch bool, proxyCmd string) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=2",
	}
	if goos != "windows" {
		args = append(args,
			"-o", "ControlMaster=auto",
			"-o", "ControlPath="+t.controlPath(),
			"-o", "ControlPersist=300",
		)
	}
	if proxyCmd != "" {
		args = append(args, "-o", "ProxyCommand="+proxyCmd)
	} else {
		args = append(args, "-o", "ProxyCommand=none")
	}
	if batch {
		args = append(args, "-o", "BatchMode=yes")
	}
	_, port := ssh443.SplitRelay(t.relay)
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	return args
}

// relayArgs builds `ssh [opts] -W <target>:<port> <host>`. `-W` is an ssh flag
// and must precede <host> (BSD/macOS getopt stops parsing options at <host>).
// A resume caller prefixes the target with the resume marker, so the relay
// opens a StreamSSHResume node stream and the node routes it without a preface
// sniff.
func (t *Transport) relayArgs(proxyCmd string) []string {
	host, _ := ssh443.SplitRelay(t.relay)
	dest := t.target
	if t.resumeFallback.Load() {
		dest = proto.ResumeTargetPrefix + dest
	}
	return append(t.baseArgs(false, proxyCmd), "-W", dest+":"+t.port, host)
}

func (t *Transport) shouldHideRelayWindow() bool {
	if t.hideWindow {
		return true
	}
	hasConsole := t.hasConsoleWindow
	if hasConsole == nil {
		hasConsole = winconsole.HasConsoleWindow
	}
	return !hasConsole()
}

func (t *Transport) dialRelayCmd(ctx context.Context, proxyCmd string) *exec.Cmd {
	args := t.relayArgs(proxyCmd)
	cmd := exec.CommandContext(ctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), args...)...)
	cmd.Env = env.SubprocessEnv()
	if t.shouldHideRelayWindow() {
		winconsole.HideWindow(cmd)
	}
	return cmd
}

// controlPath is the ControlMaster socket ssh invocations share.
func (t *Transport) controlPath() string { return ControlSocketPath() }

// ensureControlMaster probes the shared ControlMaster socket and tears it down
// if it is dead so the following ssh invocation builds a fresh master instead
// of hanging on a stale socket after a lid-close or network switch. Best-effort
// only: probe errors never abort the dial.
func (t *Transport) ensureControlMaster(ctx context.Context) {
	t.ensureControlMasterFor(runtime.GOOS, ctx)
}

func (t *Transport) runControlMasterOp(goos string, ctx context.Context, op string) error {
	if goos == "windows" || len(t.sshCmd) == 0 {
		return nil
	}
	ctrlPath := t.controlPath()
	host, port := ssh443.SplitRelay(t.relay)
	pctx, cancel := context.WithTimeout(ctx, controlMasterProbeTimeout)
	defer cancel()
	args := make([]string, 0, len(t.sshCmd)-1+7)
	args = append(args, t.sshCmd[1:]...)
	args = append(args, "-O", op, "-o", "ControlPath="+ctrlPath)
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, host)
	cmd := exec.CommandContext(pctx, t.sshCmd[0], args...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	return cmd.Run()
}

func (t *Transport) stopControlMaster(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Detach caller cancellation so `-O stop` still retires a zombie
	// ControlMaster when ctx expired concurrently with DialRelay's readiness
	// timeout; runControlMasterOp still bounds it with controlMasterProbeTimeout.
	_ = t.runControlMasterOp(runtime.GOOS, context.WithoutCancel(ctx), "stop")
}

func (t *Transport) ensureControlMasterFor(goos string, ctx context.Context) {
	if goos == "windows" || len(t.sshCmd) == 0 {
		return
	}
	t.proxyMu.Lock()
	forceReset := t.resetControlMaster
	t.resetControlMaster = false
	t.proxyMu.Unlock()

	// Always use `-O stop` (MUX_C_STOP_LISTENING), never `-O exit`, so retiring
	// a stale master unlinks the socket for new callers without killing
	// unrelated live SSH/SCP/SFTP/diag sessions sharing the master.
	if forceReset {
		_ = t.runControlMasterOp(goos, ctx, "stop")
		return
	}
	if err := t.runControlMasterOp(goos, ctx, "check"); err != nil {
		_ = t.runControlMasterOp(goos, ctx, "stop")
	}
}

// diagArgs builds `ssh [opts] <host> diag <target>`: the relay proxies this
// session's bytes to the node's StreamDiag, so a caller can run the
// internal/diag protocol over it.
func (t *Transport) diagArgs(proxyCmd string) []string {
	host, _ := ssh443.SplitRelay(t.relay)
	return append(t.baseArgs(true, proxyCmd), host, "diag", t.target)
}

func (t *Transport) dialDiagCmd(ctx context.Context, proxyCmd string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), t.diagArgs(proxyCmd)...)...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	return cmd
}

// Resolve asks the relay for the target's metadata over the warm `_signal` proxy.
func (t *Transport) Resolve(ctx context.Context) (proto.ResolveInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, diag.ResolveTimeout)
	defer cancel()
	resp, err := t.signal.request(ctx, t.relay, proto.SignalOpResolve, t.target, nil)
	if err != nil {
		return proto.ResolveInfo{}, err
	}
	if !resp.OK {
		return proto.ResolveInfo{}, link.NewSignalError(resp.Code, resp.Error)
	}
	var info proto.ResolveInfo
	if err := json.Unmarshal(resp.Payload, &info); err != nil {
		return proto.ResolveInfo{}, fmt.Errorf("resolve: %w", err)
	}
	return info, nil
}

// DialDiag starts the relay diagnostic session (`ssh <relay> diag <target>`) and
// returns its stdin/stdout as a duplex. The child is reaped in the background; a
// killed loser does not linger as a zombie.
func (t *Transport) DialDiag(ctx context.Context) (diag.Stream, error) {
	pc := t.resolveProxyCmd(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.ensureControlMaster(ctx)
	cmd := t.dialDiagCmd(ctx, pc)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// An explicit os.Pipe (not cmd.StdoutPipe) so a background Wait only reaps
	// the child and never closes the read end under an in-flight Read; see
	// DialRelay. pr is closed by diagProcess.Close.
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = pw
	errb := &syncBuffer{}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	_ = pw.Close()
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()
	return &diagProcess{stdin: stdin, stdout: pr, errb: errb, proc: &process{cmd: cmd}, waited: waited}, nil
}

// diagProcess is the desktop central-relay diagnostic stream: the `ssh <relay>
// diag` child's stdin is the write side and its stdout the read side.
type diagProcess struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	errb   *syncBuffer
	proc   *process
	waited <-chan struct{}
}

func (d *diagProcess) Read(b []byte) (int, error)  { return d.stdout.Read(b) }
func (d *diagProcess) Write(b []byte) (int, error) { return d.stdin.Write(b) }
func (d *diagProcess) CloseWrite() error           { return d.stdin.Close() }
func (d *diagProcess) Close() error {
	err := d.stdin.Close()
	d.proc.Kill()
	if d.stdout != nil {
		_ = d.stdout.Close()
	}
	return err
}
func (d *diagProcess) Reason() string { return strings.TrimSpace(d.errb.String()) }

// relayPipe is the `ssh -W` fallback: the process's stdout is the read side and
// its stdin the write side. br is a buffered reader so the readiness peek's
// bytes are not lost (io.Copy emits them first). rd is the raw stdout, so the
// resume engine's handshake deadline can be set on the child's pipe; it is an
// explicit os.Pipe read end (not cmd.StdoutPipe) so the child's reaper never
// closes it, and Close closes it here.
type relayPipe struct {
	br     *bufio.Reader
	w      io.WriteCloser
	rd     io.ReadCloser
	proc   *process
	waited <-chan struct{}

	// Optional test hook overriding p.proc.Kill; always called at most once
	// via killOnce to prevent post-reap PID-reuse kills.
	killFn        func()
	killOnce      sync.Once
	closeReadOnce sync.Once
	closeWriteMu  sync.Mutex
	writeClosed   bool

	// Fallback read/write deadline timers and lifecycle state for platforms
	// where os.Pipe SetReadDeadline / SetWriteDeadline returns os.ErrNoDeadline
	// (e.g. Windows). All timer, generation, closed, and fired fields are
	// serialized by rdMu.
	rdMu          sync.Mutex
	closed        bool
	rdTimer       *time.Timer
	rdGen         uint64
	readFired     bool
	wdTimer       *time.Timer
	wdGen         uint64
	writeFired    bool
	readTimedOut  atomic.Bool
	writeTimedOut atomic.Bool
}

func (p *relayPipe) killProc() {
	p.killOnce.Do(func() {
		if p.killFn != nil {
			p.killFn()
			return
		}
		if p.proc != nil {
			p.proc.Kill()
		}
	})
}

func (p *relayPipe) closeRead() {
	p.closeReadOnce.Do(func() {
		if p.rd != nil {
			_ = p.rd.Close()
		}
	})
}

func (p *relayPipe) closeWrite() error {
	p.closeWriteMu.Lock()
	if p.writeClosed {
		p.closeWriteMu.Unlock()
		return nil
	}
	p.writeClosed = true
	p.closeWriteMu.Unlock()
	if p.w != nil {
		return p.w.Close()
	}
	return nil
}

func (p *relayPipe) fireReadTimeout() {
	p.killProc()
	p.closeRead()
}

func (p *relayPipe) fireWriteTimeout() {
	// Kill the child process before closing stdin so any blocked Windows
	// synchronous pipe write / grandchild reader is torn down cleanly.
	p.killProc()
	_ = p.closeWrite()
}

func (p *relayPipe) Read(b []byte) (int, error) {
	if p.readTimedOut.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := p.br.Read(b)
	if n == 0 && err != nil && p.readTimedOut.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	return n, err
}

func (p *relayPipe) Write(b []byte) (int, error) {
	if p.writeTimedOut.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := p.w.Write(b)
	if err != nil && p.writeTimedOut.Load() {
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

func (p *relayPipe) CloseWrite() error { return p.closeWrite() }

func (p *relayPipe) Close() error {
	p.rdMu.Lock()
	alreadyClosed := p.closed
	p.closed = true
	p.rdGen++
	p.wdGen++
	if p.rdTimer != nil {
		p.rdTimer.Stop()
		p.rdTimer = nil
	}
	if p.wdTimer != nil {
		p.wdTimer.Stop()
		p.wdTimer = nil
	}
	p.rdMu.Unlock()
	if alreadyClosed {
		return nil
	}
	err := p.closeWrite()
	p.killProc()
	p.closeRead()
	return err
}

// SetDeadline forwards the resume handshake deadline to the ssh child's pipes,
// so a relay that accepts the connection but never speaks does not stall the
// handshake until the OS gives up.
func (p *relayPipe) SetDeadline(t time.Time) error {
	rerr := p.SetReadDeadline(t)
	werr := p.SetWriteDeadline(t)
	if rerr != nil {
		return rerr
	}
	return werr
}

func (p *relayPipe) SetReadDeadline(t time.Time) error {
	p.rdMu.Lock()
	if p.closed {
		p.rdMu.Unlock()
		return net.ErrClosed
	}
	if p.readFired {
		p.rdMu.Unlock()
		return os.ErrDeadlineExceeded
	}
	p.rdMu.Unlock()

	d, ok := p.rd.(interface{ SetReadDeadline(time.Time) error })
	if !ok {
		return nil
	}
	err := d.SetReadDeadline(t)
	if !errors.Is(err, os.ErrNoDeadline) {
		return err
	}
	// Fallback when p.rd does not support SetReadDeadline (e.g. os.Pipe on
	// Windows): arm a timer that kills the child and closes the read end when
	// the deadline expires so a blocked Read unblocks with os.ErrDeadlineExceeded.
	p.rdMu.Lock()
	if p.closed {
		p.rdMu.Unlock()
		return net.ErrClosed
	}
	if p.readFired {
		p.rdMu.Unlock()
		return os.ErrDeadlineExceeded
	}
	p.rdGen++
	gen := p.rdGen
	if p.rdTimer != nil {
		p.rdTimer.Stop()
		p.rdTimer = nil
	}
	if t.IsZero() {
		p.rdMu.Unlock()
		return nil
	}
	dur := time.Until(t)
	if dur <= 0 {
		p.readFired = true
		p.readTimedOut.Store(true)
		p.rdMu.Unlock()
		p.fireReadTimeout()
		return nil
	}
	p.rdTimer = time.AfterFunc(dur, func() {
		p.rdMu.Lock()
		if p.closed || p.readFired || p.rdGen != gen {
			p.rdMu.Unlock()
			return
		}
		p.rdTimer = nil
		p.readFired = true
		p.readTimedOut.Store(true)
		p.rdMu.Unlock()
		p.fireReadTimeout()
	})
	p.rdMu.Unlock()
	return nil
}

func (p *relayPipe) SetWriteDeadline(t time.Time) error {
	p.rdMu.Lock()
	if p.closed {
		p.rdMu.Unlock()
		return net.ErrClosed
	}
	if p.writeFired {
		p.rdMu.Unlock()
		return os.ErrDeadlineExceeded
	}
	p.rdMu.Unlock()

	d, ok := p.w.(interface{ SetWriteDeadline(time.Time) error })
	if !ok {
		return nil
	}
	err := d.SetWriteDeadline(t)
	if !errors.Is(err, os.ErrNoDeadline) {
		return err
	}
	// Fallback when p.w does not support SetWriteDeadline (e.g. os.Pipe on
	// Windows): arm a timer that kills the child and closes the write end when
	// the deadline expires so a blocked Write unblocks with os.ErrDeadlineExceeded.
	p.rdMu.Lock()
	if p.closed {
		p.rdMu.Unlock()
		return net.ErrClosed
	}
	if p.writeFired {
		p.rdMu.Unlock()
		return os.ErrDeadlineExceeded
	}
	p.wdGen++
	gen := p.wdGen
	if p.wdTimer != nil {
		p.wdTimer.Stop()
		p.wdTimer = nil
	}
	if t.IsZero() {
		p.rdMu.Unlock()
		return nil
	}
	dur := time.Until(t)
	if dur <= 0 {
		p.writeFired = true
		p.writeTimedOut.Store(true)
		p.rdMu.Unlock()
		p.fireWriteTimeout()
		return nil
	}
	p.wdTimer = time.AfterFunc(dur, func() {
		p.rdMu.Lock()
		if p.closed || p.writeFired || p.wdGen != gen {
			p.rdMu.Unlock()
			return
		}
		p.wdTimer = nil
		p.writeFired = true
		p.writeTimedOut.Store(true)
		p.rdMu.Unlock()
		p.fireWriteTimeout()
	})
	p.rdMu.Unlock()
	return nil
}

// process wraps an *exec.Cmd so the attempt can kill it without a raw pointer.
type process struct{ cmd *exec.Cmd }

func (p *process) Kill() {
	if p != nil && p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

// syncBuffer is an io.Writer over a bytes.Buffer guarded by a mutex. The
// optional onFirstWrite hook (test seam) fires once, after the first complete
// newline-terminated line has landed in the buffer.
type syncBuffer struct {
	mu           sync.Mutex
	b            bytes.Buffer
	onFirstWrite func()
	once         sync.Once
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	n, err := s.b.Write(p)
	seen := n > 0 && s.onFirstWrite != nil && bytes.IndexByte(s.b.Bytes(), '\n') >= 0
	s.mu.Unlock()
	if seen {
		s.once.Do(s.onFirstWrite)
	}
	return n, err
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
