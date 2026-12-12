package dial

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/proto"
)

// RelayTransport is the relay-side half of `tunn dial`: the punch signaling
// channel and the relay fallback stream. The desktop client implements it by
// shelling out to stock ssh (sshCLI), which inherits ssh-agent, the Keychain,
// 1Password, FIDO2 and ~/.ssh/config; the embedded app bridge implements it
// in-process with golang.org/x/crypto/ssh (RelayClient), which cannot exec.
//
// It is a three-method seam on purpose: everything the race needs from the
// relay is "open the signaling channel", "open the fallback stream" and "ask
// the relay to pair me with an in-room peer". The direct link itself (STUN,
// punch probes, the QUIC race) stays entirely in this package, so the transport
// never sees candidate addresses or the pinned node host key.
type RelayTransport interface {
	// StartPunch begins the relay-authenticated punch signaling channel to the
	// target. It returns once the channel is opening, without sending the
	// request, so the caller can overlap the connection handshake with its own
	// local STUN gather.
	StartPunch(ctx context.Context) (RelayPunch, error)
	// DialRelay opens the relay fallback byte stream to the target's inner ssh
	// port and blocks until the path is ready, or fails.
	DialRelay(ctx context.Context) (duplex, error)
	// Relay runs the in-room peer-relay signaling (`ssh <relay> relay <target>`)
	// on the relay-authenticated path: the caller offers its own candidates and
	// the relay answers the in-room relays it may race (their candidates, host
	// keys and one-time tokens). A room with no eligible relay answers with
	// !OK after a single round trip, so the caller can skip its peer-relay
	// window and fall straight back to the central relay. It carries no key
	// material and never touches the relay's data plane.
	Relay(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error)
}

// resumeFallbackTransport is implemented by a RelayTransport that can open its
// fallback stream marked as a resume stream without first reading the node's
// banner. A resume caller speaks first (its engine writes the resume magic), and
// the node never speaks first on a resume stream, so a banner-readiness wait
// would block: sshCLI honors this switch, and the embedded RelayClient marks the
// target directly.
type resumeFallbackTransport interface{ SetResumeFallback(bool) }

// stalePoolRetirer is implemented by RelayClient (to retire its cached
// RelayPool connection if it predates the current detach cutoff without
// cancelling in-flight dials or touching other pool keys, so a resume redial
// after a network switch dials fresh instead of stalling on a half-open TCP
// socket while concurrent reconnects coalesce onto one fresh dial) and by
// sshCLI (to re-evaluate :22 vs :443 ProxyCommand reachability on roam and
// tear down any stale ControlMaster when the transport mode changes).
type stalePoolRetirer interface{ RetireStalePool(before time.Time) }

// DiagTransport is the optional relay-side capability the diagnostic runner
// (`tunn ping`) needs beyond RelayTransport: a per-node metadata lookup and the
// central-relay diagnostic stream. Both the desktop sshCLI and the embedded
// RelayClient implement it, so `tunn ping` works wherever `tunn dial` does; a
// RelayTransport that does not is reported as "diagnostics unavailable".
type DiagTransport interface {
	// Resolve asks the relay for the target's direct candidates, host key and
	// diagnostic metadata (NAT class, holding-edge region, served stream
	// kinds) — one `resolve <target>` line on the relay-authenticated path.
	Resolve(ctx context.Context) (proto.ResolveInfo, error)
	// DialDiag opens the relay diagnostic stream (`ssh <relay> diag <target>`)
	// and returns once the session has started; the caller then speaks the
	// internal/diag protocol over it (echo pings and bounded bandwidth phases).
	DialDiag(ctx context.Context) (DiagStream, error)
}

// DiagStream is a live central-relay diagnostic stream. It is a duplex byte
// pipe, plus Reason, which reports any transport diagnostic (the relay's
// stderr) once the session has ended — the node's client being too old for
// StreamDiag surfaces there, so `tunn ping` can report it instead of a bare
// timeout.
type DiagStream interface {
	duplex
	Reason() string
}

// RelayPunch is one live punch signaling channel: the caller writes a PunchReq
// (its one-time token and its own candidates) and reads the node's PunchResp.
type RelayPunch interface {
	Exchange(req proto.PunchReq) (proto.PunchResp, error)
	Close() error
}

// syncBuffer is an io.Writer over a bytes.Buffer guarded by a mutex. ssh (the
// exec.Cmd stderr copier and the x/crypto/ssh session stderr) writes to it from
// a goroutine, so reading the captured diagnostics back while the session may
// still be live needs synchronization.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ── desktop transport: stock ssh ────────────────────────────────────────────

// sshCLI is the desktop RelayTransport: it runs stock ssh as a child process,
// so the caller's existing SSH identity (agent, Keychain, FIDO2) and their
// ~/.ssh/config keep working with zero extra handshake — the punch connection
// and the relay fallback share one short-lived ControlMaster socket.
type sshCLI struct {
	sshCmd []string
	relay  string
	target string
	port   string

	// proxyCmd, when set, is an ssh ProxyCommand that tunnels every relay ssh
	// through the relay's :443 SSH-over-HTTPS endpoint (a network that blocks
	// outbound :22). Empty means a direct TCP connection to the relay. Resolved
	// lazily on first relay use (when lazyProxy is true, set by newSSHCLI) so
	// construction and roam invalidation do zero network I/O and never stall
	// warm LAN 0-RTT or mDNS discovery behind a :22 blackhole. Guarded by
	// proxyMu so resume roaming can re-evaluate :22 reachability across network
	// changes without racing baseArgs/DialRelay.
	proxyMu            sync.Mutex
	lazyProxy          bool
	proxyResolved      bool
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
}

func (t *sshCLI) readinessTimeout() time.Duration {
	if t.startTimeout > 0 {
		return t.startTimeout
	}
	return relayStartTimeout
}

// SetResumeFallback implements resumeFallbackTransport.
func (t *sshCLI) SetResumeFallback(v bool) { t.resumeFallback.Store(v) }

// RetireStalePool implements stalePoolRetirer: on a transport drop / network
// roam, invalidate the cached :22 vs :443 ProxyCommand decision so the next
// actual relay dial re-probes reachability and tears down any stale
// ControlMaster if the transport mode changed. Does no network I/O here so a
// roam onto a LAN path is never stalled by a :22 blackhole.
func (t *sshCLI) RetireStalePool(time.Time) {
	t.proxyMu.Lock()
	t.proxyResolved = false
	t.proxyGen++
	t.proxyMu.Unlock()
}

func (t *sshCLI) resolveProxyCmd(ctx context.Context) string {
	for {
		t.proxyMu.Lock()
		if !t.lazyProxy || t.proxyResolved {
			pc := t.proxyCmd
			t.proxyMu.Unlock()
			return pc
		}
		gen := t.proxyGen
		t.proxyMu.Unlock()

		pc, _ := ssh443Proxy(ctx, Config{Relay: t.relay, SSH: t.sshCmd})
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
		t.proxyEverResolved = true
		t.proxyMu.Unlock()
		return pc
	}
}

// newSSHCLI builds the desktop transport from a Config. It performs zero
// network I/O; :22 vs :443 ProxyCommand resolution happens lazily on first
// relay use so warm LAN 0-RTT and mDNS discovery are never stalled by a :22
// blackhole.
func newSSHCLI(cfg Config, port string) *sshCLI {
	sshCmd := cfg.SSH
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	t := &sshCLI{
		sshCmd:    sshCmd,
		relay:     cfg.Relay,
		target:    cfg.Target,
		port:      port,
		lazyProxy: true,
	}
	if cfg.signal != nil {
		t.signal = *cfg.signal
	}
	return t
}

// StartPunch begins the punch signaling channel, deferring the exchange to the
// warm `_signal` proxy.
func (t *sshCLI) StartPunch(ctx context.Context) (RelayPunch, error) {
	return &signalRelayPunch{t: t, ctx: ctx}, nil
}

// signalRelayPunch is a punch channel served by the signal proxy.
type signalRelayPunch struct {
	t   *sshCLI
	ctx context.Context
}

func (p *signalRelayPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	resp, err := p.t.signal.request(p.ctx, p.t.relay, proto.SignalOpPunch, p.t.target, req)
	if err != nil {
		return proto.PunchResp{}, err
	}
	if !resp.OK {
		return proto.PunchResp{}, proto.NewSignalError(resp.Code, resp.Error)
	}
	var out proto.PunchResp
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return out, err
	}
	return out, nil
}

func (p *signalRelayPunch) Close() error { return nil }

// relaySignalTimeout bounds the peer-relay signaling exchange.
const relaySignalTimeout = 8 * time.Second

// Relay runs the in-room peer-relay signaling over the warm `_signal` proxy.
func (t *sshCLI) Relay(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error) {
	resp, err := t.signal.request(ctx, t.relay, proto.SignalOpRelay, t.target, req)
	if err != nil {
		return proto.RelayResp{}, err
	}
	if !resp.OK {
		return proto.RelayResp{}, proto.NewSignalError(resp.Code, resp.Error)
	}
	var out proto.RelayResp
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return proto.RelayResp{}, fmt.Errorf("relay: %w", err)
	}
	return out, nil
}

// DialRelay starts the relay fallback (`ssh -W`) and blocks until the path is
// ready. For a legacy caller it waits for the node's first byte (its sshd
// banner): it is the trusted path, so reading the banner for readiness is fine
// and bufio keeps the bytes for replay. For a resume caller — which speaks
// first, writing the resume magic — it offers the stream at once (the node
// never speaks first on a resume stream, so a banner wait would block), and the
// resume marker on the target opens the resume stream kind so the node routes
// it explicitly.
func (t *sshCLI) DialRelay(ctx context.Context) (duplex, error) {
	pc := t.resolveProxyCmd(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.ensureControlMaster(ctx)
	args := t.relayArgs(pc)
	// CommandContext so a loser's dial is reaped when its attempt is canceled;
	// the winner's context is never canceled, so the process outlives the race.
	cmd := exec.CommandContext(ctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), args...)...)
	cmd.Env = env.SubprocessEnv()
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
			if msg := strings.TrimSpace(errb.String()); msg != "" {
				return nil, errors.New(msg)
			}
			if timedOut.Load() || !stopped {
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
func (t *sshCLI) baseArgs(batch bool, proxyCmd string) []string {
	return t.baseArgsFor(runtime.GOOS, batch, proxyCmd)
}

func (t *sshCLI) baseArgsFor(goos string, batch bool, proxyCmd string) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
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
	_, port := splitRelay(t.relay)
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
func (t *sshCLI) relayArgs(proxyCmd string) []string {
	host, _ := splitRelay(t.relay)
	dest := t.target
	if t.resumeFallback.Load() {
		dest = proto.ResumeTargetPrefix + dest
	}
	return append(t.baseArgs(false, proxyCmd), "-W", dest+":"+t.port, host)
}

// controlPath is the ControlMaster socket ssh invocations share.
func (t *sshCLI) controlPath() string { return ControlSocketPath() }

// controlMasterProbeTimeout bounds each best-effort ControlMaster probe
// (`ssh -O check` / `ssh -O exit`) so a hung socket can never stall a dial.
const controlMasterProbeTimeout = 5 * time.Second

// ensureControlMaster probes the shared ControlMaster socket and tears it down
// if it is dead so the following ssh invocation builds a fresh master instead
// of hanging on a stale socket after a lid-close or network switch. Best-effort
// only: probe errors never abort the dial.
func (t *sshCLI) ensureControlMaster(ctx context.Context) {
	t.ensureControlMasterFor(runtime.GOOS, ctx)
}

func (t *sshCLI) ensureControlMasterFor(goos string, ctx context.Context) {
	if goos != "windows" {
		if len(t.sshCmd) == 0 {
			return
		}
		t.proxyMu.Lock()
		forceReset := t.resetControlMaster
		t.resetControlMaster = false
		t.proxyMu.Unlock()

		ctrlPath := t.controlPath()
		host, port := splitRelay(t.relay)
		run := func(op string) error {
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
			return cmd.Run()
		}
		if forceReset {
			_ = run("exit")
			return
		}
		if err := run("check"); err != nil {
			_ = run("exit")
		}
	}
}

// resolveTimeout bounds the resolve metadata lookup.
const resolveTimeout = 8 * time.Second

// diagArgs builds `ssh [opts] <host> diag <target>`: the relay proxies this
// session's bytes to the node's StreamDiag, so a caller can run the
// internal/diag protocol over it.
func (t *sshCLI) diagArgs(proxyCmd string) []string {
	host, _ := splitRelay(t.relay)
	return append(t.baseArgs(true, proxyCmd), host, "diag", t.target)
}

// Resolve asks the relay for the target's metadata over the warm `_signal` proxy.
func (t *sshCLI) Resolve(ctx context.Context) (proto.ResolveInfo, error) {
	resp, err := t.signal.request(ctx, t.relay, proto.SignalOpResolve, t.target, nil)
	if err != nil {
		return proto.ResolveInfo{}, err
	}
	if !resp.OK {
		return proto.ResolveInfo{}, proto.NewSignalError(resp.Code, resp.Error)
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
func (t *sshCLI) DialDiag(ctx context.Context) (DiagStream, error) {
	pc := t.resolveProxyCmd(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.ensureControlMaster(ctx)
	cmd := exec.CommandContext(ctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), t.diagArgs(pc)...)...)
	cmd.Env = env.SubprocessEnv()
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
