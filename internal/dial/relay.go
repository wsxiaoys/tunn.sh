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
	"strings"
	"sync"
	"time"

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
	// outbound :22). Empty means a direct TCP connection to the relay.
	proxyCmd string

	// resumeFallback is set by the runner when the node supports resume: the
	// fallback stream is then marked to open the resume stream kind and offered
	// without reading the node's banner (a resume caller speaks first, and the
	// node never speaks first on a resume stream).
	resumeFallback bool

	// signalOK is whether the persistent signal path is usable (TUNN_SIGNAL=1
	// and not recently learned unsupported). When set, resolve/punch/relay try
	// the warm `_signal` proxy first and fall back to the per-call ssh on
	// proto.ErrSignalUnsupported.
	signalOK bool
}

// SetResumeFallback implements resumeFallbackTransport.
func (t *sshCLI) SetResumeFallback(v bool) { t.resumeFallback = v }

// newSSHCLI builds the desktop transport from a Config.
func newSSHCLI(cfg Config, port string) *sshCLI {
	sshCmd := cfg.SSH
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	t := &sshCLI{sshCmd: sshCmd, relay: cfg.Relay, target: cfg.Target, port: port}
	// When :22 is blocked (or the policy forces it), tunnel the relay ssh
	// through the :443 WebSocket endpoint instead.
	if pc, ok := ssh443Proxy(cfg); ok {
		t.proxyCmd = pc
	}
	t.signalOK = signalEnabled()
	return t
}

// useSignal reports whether this transport should try the persistent signal path
// now: it is enabled (TUNN_SIGNAL, not Windows) and the process has not recently
// learned the peer does not support it. Re-checking signalEnabled keeps a
// concluded-unsupported peer from paying one ssh handshake per op.
func (t *sshCLI) useSignal() bool { return t.signalOK && signalEnabled() }

// StartPunch begins the punch signaling channel. With the signal path usable it
// is a no-op that defers the exchange to the warm `_signal` proxy; otherwise it
// starts the legacy `ssh <relay> punch` child.
func (t *sshCLI) StartPunch(ctx context.Context) (RelayPunch, error) {
	if t.useSignal() {
		return &signalRelayPunch{t: t, ctx: ctx}, nil
	}
	return t.startPunchLegacy(ctx)
}

// signalRelayPunch is a punch channel served by the signal proxy. Exchange
// issues the punch over the proxy and, if the signal path turns out unusable
// (an old server), transparently falls back to the legacy ssh punch.
type signalRelayPunch struct {
	t   *sshCLI
	ctx context.Context
}

func (p *signalRelayPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	if !p.t.useSignal() {
		return p.t.punchLegacy(p.ctx, req)
	}
	resp, err := signalRequest(p.ctx, p.t.relay, proto.SignalOpPunch, p.t.target, req)
	if errors.Is(err, proto.ErrSignalUnsupported) {
		return p.t.punchLegacy(p.ctx, req)
	}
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

// punchLegacy runs the legacy `ssh <relay> punch <target>` exchange: start the
// child, write the PunchReq, read the PunchResp.
func (t *sshCLI) punchLegacy(ctx context.Context, req proto.PunchReq) (proto.PunchResp, error) {
	lp, err := t.startPunchLegacy(ctx)
	if err != nil {
		return proto.PunchResp{}, err
	}
	defer lp.Close()
	return lp.Exchange(req)
}

// startPunchLegacy starts the `ssh <relay> punch <target>` child process.
func (t *sshCLI) startPunchLegacy(ctx context.Context) (RelayPunch, error) {
	pctx, cancel := context.WithTimeout(ctx, punchTimeout)
	args := t.punchArgs()
	cmd := exec.CommandContext(pctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), args...)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	errb := &syncBuffer{}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &sshPunch{cmd: cmd, cancel: cancel, stdin: stdin, stdout: stdout, errb: errb}, nil
}

// sshPunch is the live `ssh <relay> punch <target>` process: its stdin carries
// the PunchReq and its stdout the PunchResp.
type sshPunch struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	stdin  io.WriteCloser
	stdout io.ReadCloser
	errb   *syncBuffer
}

func (p *sshPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	if err := proto.WritePunchLine(p.stdin, req); err != nil {
		return proto.PunchResp{}, err
	}
	_ = p.stdin.Close()
	var resp proto.PunchResp
	err := proto.ReadPunchLine(p.stdout, &resp)
	if err != nil {
		if msg := strings.TrimSpace(p.errb.String()); msg != "" {
			return resp, errors.New(msg)
		}
	}
	return resp, err
}

// Close stops a punch process (whether or not Exchange ever ran). Killing the
// ssh child does not kill the ControlMaster, so the relay fallback still reuses
// the warm connection.
func (p *sshPunch) Close() error {
	if p.cancel != nil {
		p.cancel()
	}
	_ = p.stdin.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	go func() { _ = p.cmd.Wait() }()
	return nil
}

// relaySignalTimeout bounds the peer-relay signaling exchange (ssh).
const relaySignalTimeout = 8 * time.Second

// Relay runs the in-room peer-relay signaling (`ssh <relay> relay <target>`):
// with the signal path usable it issues the exchange over the warm `_signal`
// proxy (reusing the one persistent stream); otherwise it falls back to the
// per-call ssh exec below, sharing the ControlMaster the punch and fallback use
// (zero extra handshake). Either way it writes one RelayReq line and reads one
// RelayResp line, and a relay that answers on stderr and exits (a resolve
// failure with no line) surfaces that message as the error.
func (t *sshCLI) Relay(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error) {
	if t.useSignal() {
		if resp, err := signalRequest(ctx, t.relay, proto.SignalOpRelay, t.target, req); err == nil {
			if !resp.OK {
				return proto.RelayResp{}, proto.NewSignalError(resp.Code, resp.Error)
			}
			var out proto.RelayResp
			if err := json.Unmarshal(resp.Payload, &out); err != nil {
				return proto.RelayResp{}, fmt.Errorf("relay: %w", err)
			}
			return out, nil
		}
	}
	return t.relayLegacy(ctx, req)
}

// relayLegacy runs `ssh [opts] <host> relay <target>` over the ControlMaster the
// punch and fallback share (zero extra handshake): it writes one RelayReq line
// and reads one RelayResp line. A relay that answers on stderr and exits (a
// resolve failure with no line) surfaces that message as the error.
func (t *sshCLI) relayLegacy(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error) {
	rctx, cancel := context.WithTimeout(ctx, relaySignalTimeout)
	args := t.relaySignalArgs()
	cmd := exec.CommandContext(rctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), args...)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return proto.RelayResp{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return proto.RelayResp{}, err
	}
	errb := &syncBuffer{}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		cancel()
		return proto.RelayResp{}, err
	}
	defer func() {
		cancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		go func() { _ = cmd.Wait() }()
	}()
	var resp proto.RelayResp
	if werr := proto.WriteRelayLine(stdin, req); werr != nil {
		return resp, werr
	}
	_ = stdin.Close()
	err = proto.ReadRelayLine(stdout, &resp)
	if err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return resp, errors.New(msg)
		}
	}
	return resp, err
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
	args := t.relayArgs()
	// CommandContext so a loser's dial is reaped when its attempt is canceled;
	// the winner's context is never canceled, so the process outlives the race.
	cmd := exec.CommandContext(ctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), args...)...)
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
	if !t.resumeFallback {
		_ = pr.SetReadDeadline(time.Now().Add(relayStartTimeout))
		if _, err := br.Peek(1); err != nil {
			p.Kill()
			_ = pr.Close()
			// The path never became ready: `ssh -W` (or the relay behind it)
			// refused. Reap the child so its stderr is fully copied, then
			// surface that server/ssh message instead of a bare io.EOF — the
			// relay already said exactly why (unknown/offline/denied target).
			select {
			case <-waited:
			case <-time.After(relayStderrGrace):
			}
			if msg := strings.TrimSpace(errb.String()); msg != "" {
				return nil, errors.New(msg)
			}
			return nil, err
		}
		_ = pr.SetReadDeadline(time.Time{})
	}
	return &relayPipe{br: br, w: stdin, rd: pr, proc: p}, nil
}

// baseArgs builds the common ssh flags shared by punch and the relay fallback,
// including the short-lived ControlMaster socket so the fallback reuses the
// punch connection with no extra SSH handshake.
func (t *sshCLI) baseArgs(batch bool) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + t.controlPath(),
		"-o", "ControlPersist=300",
	}
	if t.proxyCmd != "" {
		args = append(args, "-o", "ProxyCommand="+t.proxyCmd)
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

// punchArgs builds `ssh [opts] <host> punch <target>` (remote command after the
// host).
func (t *sshCLI) punchArgs() []string {
	host, _ := splitRelay(t.relay)
	return append(t.baseArgs(true), host, "punch", t.target)
}

// relayArgs builds `ssh [opts] -W <target>:<port> <host>`. `-W` is an ssh flag
// and must precede <host> (BSD/macOS getopt stops parsing options at <host>).
// A resume caller prefixes the target with the resume marker, so the relay
// opens a StreamSSHResume node stream and the node routes it without a preface
// sniff.
func (t *sshCLI) relayArgs() []string {
	host, _ := splitRelay(t.relay)
	dest := t.target
	if t.resumeFallback {
		dest = proto.ResumeTargetPrefix + dest
	}
	return append(t.baseArgs(false), "-W", dest+":"+t.port, host)
}

// relaySignalArgs builds `ssh [opts] <host> relay <target>` (remote command
// after the host, like punch).
func (t *sshCLI) relaySignalArgs() []string {
	host, _ := splitRelay(t.relay)
	return append(t.baseArgs(true), host, "relay", t.target)
}

// controlPath is the ControlMaster socket both ssh invocations share.
func (t *sshCLI) controlPath() string { return controlSocketPath() }

// resolveTimeout bounds the resolve metadata lookup (ssh).
const resolveTimeout = 8 * time.Second

// resolveArgs builds `ssh [opts] <host> resolve <target>` (remote command after
// the host, like punch), reusing the warm ControlMaster.
func (t *sshCLI) resolveArgs() []string {
	host, _ := splitRelay(t.relay)
	return append(t.baseArgs(true), host, "resolve", t.target)
}

// diagArgs builds `ssh [opts] <host> diag <target>`: the relay proxies this
// session's bytes to the node's StreamDiag, so a caller can run the
// internal/diag protocol over it.
func (t *sshCLI) diagArgs() []string {
	host, _ := splitRelay(t.relay)
	return append(t.baseArgs(true), host, "diag", t.target)
}

// Resolve asks the relay for the target's metadata: with the signal path usable
// it issues the lookup over the warm `_signal` proxy; otherwise it runs
// `ssh <relay> resolve <target>` and decodes the one JSON line. Either way a
// relay that answers on stderr and exits (an unknown/offline/denied target with
// no line) surfaces that message as the error.
func (t *sshCLI) Resolve(ctx context.Context) (proto.ResolveInfo, error) {
	if t.useSignal() {
		if resp, err := signalRequest(ctx, t.relay, proto.SignalOpResolve, t.target, nil); err == nil {
			if !resp.OK {
				return proto.ResolveInfo{}, proto.NewSignalError(resp.Code, resp.Error)
			}
			var info proto.ResolveInfo
			if err := json.Unmarshal(resp.Payload, &info); err != nil {
				return proto.ResolveInfo{}, fmt.Errorf("resolve: %w", err)
			}
			return info, nil
		}
	}
	return t.resolveLegacy(ctx)
}

// resolveLegacy runs `ssh <relay> resolve <target>` and decodes the one JSON
// line.
func (t *sshCLI) resolveLegacy(ctx context.Context) (proto.ResolveInfo, error) {
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), t.resolveArgs()...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return proto.ResolveInfo{}, errors.New(msg)
		}
		return proto.ResolveInfo{}, err
	}
	var info proto.ResolveInfo
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &info); err != nil {
		return proto.ResolveInfo{}, fmt.Errorf("resolve: %w", err)
	}
	return info, nil
}

// DialDiag starts the relay diagnostic session (`ssh <relay> diag <target>`) and
// returns its stdin/stdout as a duplex. The child is reaped in the background; a
// killed loser does not linger as a zombie.
func (t *sshCLI) DialDiag(ctx context.Context) (DiagStream, error) {
	cmd := exec.CommandContext(ctx, t.sshCmd[0], append(append([]string(nil), t.sshCmd[1:]...), t.diagArgs()...)...)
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
	go func() { _ = cmd.Wait() }()
	return &diagProcess{stdin: stdin, stdout: pr, errb: errb, proc: &process{cmd: cmd}}, nil
}

// diagProcess is the desktop central-relay diagnostic stream: the `ssh <relay>
// diag` child's stdin is the write side and its stdout the read side.
type diagProcess struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	errb   *syncBuffer
	proc   *process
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
