// Package dial implements `tunn dial`, the caller-side ProxyCommand agent for
// direct links. OpenSSH execs it as the `ProxyCommand` of the managed
// `Host <relay>+*` block and talks to its stdin/stdout; everything tunn adds on
// the wire is the versioned, UDP/QUIC direct link (proto).
//
// It runs in three steps:
//
//  1. punch — shell out to stock ssh (`ssh <relay> punch <target>`) over a
//     short-lived ControlMaster. The node answers with its current direct
//     candidates and its inner SSH host key, and records a one-time punch token
//     the caller must present on the direct link. In parallel the caller
//     gathers its own server-reflexive mapping with STUN (a dual-STUN check
//     detects a symmetric NAT), so it can offer the node a WAN candidate.
//  2. race — dial the candidates over QUIC on the caller's own UDP socket
//     (shared with STUN and the punch probes, so LAN and WAN use the same NAT
//     mapping). Stage 1 races the node's host (LAN) candidates with a short
//     head start; stage 2, only when both ends are non-symmetric and have a
//     srflx, sprays punch probes and races the srflx (WAN) candidates; the
//     `ssh -W` relay fallback starts once the windows elapse (or at once when
//     WAN punching cannot help). The first path ready wins, the losers closed.
//  3. pipe — copy the caller's stdin/stdout to the winning path, byte for byte.
//     The bytes are the caller's own end-to-end SSH stream; tunn never parses
//     them.
//
// The node's QUIC certificate is pinned against the host key learned over the
// relay, so a LAN or WAN impostor is rejected without trusting the network.
package dial

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// DefaultHeadStart is how long the direct LAN candidates get before the race
// escalates (to WAN punching, or straight to the relay). On a real LAN
// (1–20ms) a candidate answers well within it, so the relay is never touched.
const DefaultHeadStart = 150 * time.Millisecond

// DefaultWanWindow is how long WAN punching gets (spray + QUIC) before the
// relay fallback starts. It is only spent when both ends are punchable; a
// symmetric NAT skips it entirely.
const DefaultWanWindow = 700 * time.Millisecond

const (
	candidateDialTimeout = 4 * time.Second // one QUIC candidate: handshake + preface
	prefaceTimeout       = 5 * time.Second // the direct-link preface exchange (rung 2)
	punchTimeout         = 8 * time.Second // the punch signaling exchange (ssh)
	relayStartTimeout    = 8 * time.Second // the relay's first byte (readiness)
	// stunGatherTimeout bounds the caller's STUN gather so a slow or
	// unreachable STUN server never delays the LAN race for long: the caller
	// punches with whatever mapping (if any) it has by then.
	stunGatherTimeout = 700 * time.Millisecond
	// punchSprayInterval paces the caller's punch probes at the node's WAN
	// candidates while it tries to open its own NAT pinhole.
	punchSprayInterval = 150 * time.Millisecond
)

// Config configures one `tunn dial` run.
type Config struct {
	Relay         string   // relay ssh host (or host:port): "tunn.sh"
	Target        string   // the node as ProxyCommand named it: "tunn.sh+gpu"
	Port          string   // inner ssh port (default "22")
	SSH           []string // ssh command prefix (TUNN_SSH), default ["ssh"]
	CacheDir      string   // ControlMaster socket + default cache (TUNN_CACHE)
	StunPrimary   string   // STUN mapping server (TUNN_STUN); "" derives, "off" disables
	StunSecondary string   // second STUN server for symmetric-NAT detection
	Log           io.Writer
	Stdin         io.Reader // default os.Stdin (set by cmd/tunn)
	Stdout        io.Writer // default os.Stdout (set by cmd/tunn)
	HeadStart     time.Duration
	WanWindow     time.Duration

	// Test seams. Nil in production, where Run wires the real implementations.
	newSocket    func() (net.PacketConn, error)
	learnPeer    func(ctx context.Context) (peer, error)
	startRelayFn func(ctx context.Context, ch chan<- *winner)
}

// peer is what the caller learned about the node over the relay: its direct
// candidates, its pinned host key, and whether WAN punching is worth trying.
type peer struct {
	cands   []proto.Candidate
	hostPub ed25519.PublicKey
	wan     bool
}

// duplex is one live path: a byte stream to the node's inner sshd with a
// half-close (OpenSSH's channel CloseWrite).
type duplex interface {
	io.Reader
	io.Writer
	io.Closer
	CloseWrite() error
}

// Run resolves the target, races a direct (QUIC) link against the relay
// fallback, and pipes stdin/stdout to the winner until it ends.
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
	token  string

	pc     net.PacketConn
	stunPC *stunConn
	stunCh chan datagram
	tr     *quic.Transport
	tlsx   *tls.Config

	mu       sync.Mutex
	attempts []*attempt
	chosen   atomic.Pointer[winner]
	count    counter
}

// datagram is one UDP payload the demux routed to a consumer.
type datagram struct {
	data []byte
	addr net.Addr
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
	quic   atomic.Pointer[quic.Conn]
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
	pc, err := r.bind()
	if err != nil {
		// No local UDP socket: the relay is the only path.
		_, rerr := r.race(ctx, peer{})
		return rerr
	}
	r.pc = pc
	// The raw UDP socket goes straight to quic.Transport, so the transport owns
	// every read: it decodes QUIC packets natively and hands the rest back
	// through ReadNonQUICPacket (readNonQUIC feeds the STUN client). On exit,
	// close the transport first (unblocking its reader) and then the socket.
	r.tr = &quic.Transport{Conn: pc}
	closed := make(chan struct{})
	defer func() {
		close(closed)
		_ = r.tr.Close()
		_ = pc.Close()
	}()

	r.stunCh = make(chan datagram, 32)
	r.stunPC = &stunConn{tr: r.tr, ch: r.stunCh, closed: closed}
	go r.readNonQUIC(ctx)

	r.token = newToken()

	learn := r.cfg.learnPeer
	if learn == nil {
		learn = r.learnPeer
	}
	p, perr := learn(ctx)
	if perr == nil {
		// The punch succeeded, so the relay master is warm: refresh the
		// caller's client, ssh config and skill in the background.
		r.spawnSync()
	}
	if perr != nil && os.Getenv("TUNN_DEBUG") != "" {
		fmt.Fprintf(r.cfg.Log, "tunn.sh: punch: %v (using the relay)\n", perr)
	}
	if p.hostPub != nil {
		r.tlsx = pinTLS(p.hostPub)
	}

	w, err := r.race(ctx, p)
	if err != nil {
		return err
	}
	if os.Getenv("TUNN_DEBUG") != "" {
		fmt.Fprintf(r.cfg.Log, "tunn.sh: %s link\n", w.kind)
	}
	return r.pipe(w)
}

// bind returns the caller's local UDP socket: the shared transport for STUN,
// punch probes and QUIC, so LAN and WAN see the same NAT mapping.
func (r *runner) bind() (net.PacketConn, error) {
	if r.cfg.newSocket != nil {
		return r.cfg.newSocket()
	}
	return net.ListenUDP("udp", &net.UDPAddr{})
}

// readNonQUIC drains the datagrams quic.Transport classifies as non-QUIC (both
// leading bits of the first byte clear), forwarding STUN replies to the STUN
// client view. A punch pong from the node needs no handling — the caller only
// needs the probes it sends out, which open its own NAT pinhole — so a
// non-STUN datagram is dropped.
func (r *runner) readNonQUIC(ctx context.Context) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := r.tr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		if !stun.IsPacket(buf[:n]) {
			continue
		}
		b := make([]byte, n)
		copy(b, buf[:n])
		select {
		case r.stunCh <- datagram{data: b, addr: addr}:
		default:
		}
	}
}

// ── peer discovery (punch) ──────────────────────────────────────────────────

// learnPeer runs the punch signaling over the relay and gathers the caller's
// own srflx in parallel, returning the node's endpoint. Any failure means "no
// direct link" and the race falls back to the relay.
func (r *runner) learnPeer(ctx context.Context) (peer, error) {
	// Start ssh (ControlMaster + punch stream) first so its handshake overlaps
	// the local STUN gather.
	pch, err := r.startPunch(ctx)
	if err != nil {
		return peer{}, err
	}
	defer pch.kill()
	srflx, symmetric := r.gatherStun(ctx)
	resp, err := pch.exchange(r.token, r.callerCandidates(srflx))
	if err != nil {
		return peer{}, err
	}
	if !resp.OK {
		msg := resp.Error
		if msg == "" {
			msg = "punch refused"
		}
		return peer{}, errors.New(msg)
	}
	pub, err := parseHostKey(resp.HostKey)
	if err != nil {
		return peer{}, fmt.Errorf("punch host key: %w", err)
	}
	p := peer{cands: resp.Candidates, hostPub: pub}
	p.wan = !symmetric && srflx != nil && hasCandidateType(resp.Candidates, "srflx")
	return p, nil
}

// gatherStun learns the caller's server-reflexive mapping and whether its NAT
// is symmetric. A disabled or failing STUN returns (nil, false): the caller
// still punches for a LAN link, it just offers no WAN candidate.
func (r *runner) gatherStun(ctx context.Context) (*proto.Candidate, bool) {
	primary := r.stunServer(r.cfg.StunPrimary, "TUNN_STUN")
	if disabledStun(primary) {
		return nil, false
	}
	paddr, err := net.ResolveUDPAddr("udp", primary)
	if err != nil {
		return nil, false
	}
	secondary := r.stunServer(r.cfg.StunSecondary, "TUNN_STUN_SECONDARY")
	var saddr *net.UDPAddr
	if !disabledStun(secondary) {
		saddr, _ = net.ResolveUDPAddr("udp", secondary)
	}
	sctx, cancel := context.WithTimeout(ctx, stunGatherTimeout)
	defer cancel()
	mapped, symmetric, err := stun.DetectSymmetric(sctx, r.stunPC, paddr, saddr)
	if err != nil {
		return nil, symmetric
	}
	if symmetric {
		return nil, true
	}
	return &proto.Candidate{Type: "srflx", Host: mapped.Addr().String(), Port: int(mapped.Port())}, false
}

// stunServer resolves a STUN server: the explicit value, else the environment,
// else (primary) the relay host at :3478 — or "off" for a loopback relay, where
// no public STUN can exist — and (secondary) a public fallback.
func (r *runner) stunServer(explicit, env string) string {
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv(env); v != "" {
		return v
	}
	if env == "TUNN_STUN_SECONDARY" {
		return "stun.cloudflare.com:3478"
	}
	host, _ := splitRelay(r.cfg.Relay)
	if host != "" && !isLoopbackHost(host) {
		return net.JoinHostPort(host, "3478")
	}
	return "off"
}

func disabledStun(s string) bool { return s == "" || s == "off" }

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsLoopback()
	}
	return false
}

// callerCandidates is the set of candidates the caller sends the node so it can
// spray its probes back: the caller's srflx (when known) and its host
// addresses, all on the shared socket's port.
func (r *runner) callerCandidates(srflx *proto.Candidate) []proto.Candidate {
	port := 0
	if ua, ok := r.pc.LocalAddr().(*net.UDPAddr); ok {
		port = ua.Port
	}
	var out []proto.Candidate
	if srflx != nil {
		out = append(out, *srflx)
	}
	for _, a := range netiface.List() {
		out = append(out, proto.Candidate{Type: "host", Host: a.IP.String(), Port: port})
	}
	return out
}

// punchConn is the live `ssh <relay> punch <target>` process: its stdin carries
// the PunchReq and its stdout the PunchResp.
type punchConn struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	stdin  io.WriteCloser
	stdout io.ReadCloser
	errb   *bytes.Buffer
}

// startPunch launches the punch ssh process without writing the request yet, so
// its connection handshake overlaps the STUN gather.
func (r *runner) startPunch(ctx context.Context) (*punchConn, error) {
	pctx, cancel := context.WithTimeout(ctx, punchTimeout)
	args := r.punchArgs()
	cmd := exec.CommandContext(pctx, r.sshCmd[0], append(append([]string(nil), r.sshCmd[1:]...), args...)...)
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
	errb := &bytes.Buffer{}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &punchConn{cmd: cmd, cancel: cancel, stdin: stdin, stdout: stdout, errb: errb}, nil
}

// exchange writes the caller's PunchReq and waits for the node's PunchResp.
func (p *punchConn) exchange(token string, cands []proto.Candidate) (proto.PunchResp, error) {
	if err := proto.WritePunchLine(p.stdin, proto.PunchReq{Token: token, Candidates: cands}); err != nil {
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

// kill stops a punch process that is still running (e.g. exchange never ran).
func (p *punchConn) kill() {
	if p.cancel != nil {
		p.cancel()
	}
	_ = p.stdin.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	go func() { _ = p.cmd.Wait() }()
}

// ── race ────────────────────────────────────────────────────────────────────

// race dials the candidates in parallel and, after each stage's window with no
// winner, escalates: LAN head start → WAN punch window → relay fallback. The
// first path to become ready wins and every other attempt is closed.
func (r *runner) race(ctx context.Context, p peer) (*winner, error) {
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	ch := make(chan *winner, 8)

	lan := candidatesOfType(p.cands, "host")
	for _, c := range orderCandidates(lan) {
		r.launchProbe(ctx, c, "direct", ch)
	}

	go func() {
		if len(lan) > 0 {
			if !sleepCtx(ctx, r.headStart()) {
				return
			}
			if r.chosen.Load() != nil {
				return
			}
		}
		wan := candidatesOfType(p.cands, "srflx")
		if p.wan && len(wan) > 0 {
			r.launchSpray(ctx, wan)
			for _, c := range orderCandidates(wan) {
				r.launchProbe(ctx, c, "direct-wan", ch)
			}
			if !sleepCtx(ctx, r.wanWindow()) {
				return
			}
			if r.chosen.Load() != nil {
				return
			}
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

func (r *runner) headStart() time.Duration {
	if r.cfg.HeadStart > 0 {
		return r.cfg.HeadStart
	}
	return DefaultHeadStart
}

func (r *runner) wanWindow() time.Duration {
	if r.cfg.WanWindow > 0 {
		return r.cfg.WanWindow
	}
	return DefaultWanWindow
}

func (r *runner) launchProbe(ctx context.Context, c proto.Candidate, kind string, ch chan<- *winner) {
	actx, acancel := context.WithTimeout(ctx, candidateDialTimeout)
	a := r.register(acancel)
	r.count.launch()
	go r.probeQUIC(actx, a, c, kind, ch)
}

// probeQUIC opens a QUIC connection to one candidate, pins the node's host key,
// exchanges the rung-2 preface (which carries the punch token), and offers the
// stream as a winner.
func (r *runner) probeQUIC(ctx context.Context, a *attempt, c proto.Candidate, kind string, ch chan<- *winner) {
	defer r.count.finish()
	if r.tr == nil || r.tlsx == nil {
		r.dbg("probe %s: no transport", c.Host)
		return
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		r.dbg("probe %s: %v", c.Host, err)
		return
	}
	qconn, err := r.tr.Dial(ctx, addr, r.tlsx, &quic.Config{MaxIdleTimeout: 60 * time.Second, KeepAlivePeriod: 25 * time.Second})
	if err != nil {
		r.dbg("probe %s: dial: %v", c.Host, err)
		return
	}
	a.quic.Store(qconn)
	if r.chosen.Load() != nil {
		_ = qconn.CloseWithError(0, "")
		return
	}
	sctx, cancel := context.WithTimeout(ctx, prefaceTimeout)
	st, err := qconn.OpenStreamSync(sctx)
	cancel()
	if err != nil {
		r.dbg("probe %s: open stream: %v", c.Host, err)
		_ = qconn.CloseWithError(0, "")
		return
	}
	_ = st.SetDeadline(time.Now().Add(prefaceTimeout))
	if err := proto.WriteDirectHello2(st, r.token); err != nil {
		r.dbg("probe %s: hello: %v", c.Host, err)
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return
	}
	if err := proto.ReadDirectAck2(st); err != nil {
		r.dbg("probe %s: ack: %v", c.Host, err)
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return
	}
	_ = st.SetDeadline(time.Time{})
	w := &winner{kind: kind, rw: &quicPipe{st: st, conn: qconn}}
	if !r.chosen.CompareAndSwap(nil, w) {
		_ = w.rw.Close()
		return
	}
	a.w.Store(w)
	ch <- w
}

// dbg logs a diagnostic when TUNN_DEBUG is set (never on stdout).
func (r *runner) dbg(format string, args ...any) {
	if os.Getenv("TUNN_DEBUG") != "" {
		fmt.Fprintf(r.cfg.Log, "tunn.sh: "+format+"\n", args...)
	}
}

// launchSpray sends punch probes at the node's WAN candidates for the WAN
// window, so the caller's own NAT pinhole opens while the node does the same.
func (r *runner) launchSpray(ctx context.Context, cands []proto.Candidate) {
	if r.pc == nil {
		return
	}
	var addrs []*net.UDPAddr
	for _, c := range cands {
		if a, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port))); err == nil {
			addrs = append(addrs, a)
		}
	}
	if len(addrs) == 0 {
		return
	}
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, r.token)
	go func() {
		fire := func() {
			for _, a := range addrs {
				_, _ = r.tr.WriteTo(pkt, a)
			}
		}
		fire()
		t := time.NewTicker(punchSprayInterval)
		defer t.Stop()
		deadline := time.NewTimer(r.wanWindow())
		defer deadline.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-deadline.C:
				return
			case <-t.C:
				fire()
			}
		}
	}()
}

func (r *runner) startRelay(ctx context.Context, ch chan<- *winner) {
	if r.chosen.Load() != nil {
		return
	}
	start := r.cfg.startRelayFn
	if start == nil {
		start = r.startRelaySSH
	}
	start(ctx, ch)
}

// startRelaySSH starts the relay fallback (`ssh -W`) and offers it once the
// node's first byte has arrived. It is the trusted path, so reading the node's
// banner for readiness is fine — bufio keeps the bytes and the pipe replays
// them.
func (r *runner) startRelaySSH(_ context.Context, ch chan<- *winner) {
	a := r.register(func() {})
	r.count.launch()
	r.count.relayStarted()
	if r.chosen.Load() != nil {
		r.count.finish()
		return
	}
	go func() {
		defer r.count.finish()
		args := r.relayArgs()
		// Not CommandContext: the relay process must outlive the race context
		// (which is canceled the moment the winner is chosen); it is killed
		// explicitly as a loser or on Close.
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
		// Always reap the child so a killed loser does not linger as a zombie
		// for the lifetime of a long-lived direct session.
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
	}()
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
		if c := a.quic.Load(); c != nil {
			_ = c.CloseWithError(0, "")
		}
		if p := a.proc.Load(); p != nil {
			p.Kill()
		}
		if w := a.w.Load(); w != nil {
			_ = w.rw.Close()
		}
	}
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
	// A QUIC application close with code 0 is the peer's normal end-of-stream
	// (both ends use it); read it as a clean EOF, not a failure.
	var ae *quic.ApplicationError
	if errors.As(err, &ae) && ae.ErrorCode == 0 {
		err = nil
	}
	_ = w.rw.Close()
	return err
}

// ── ssh arguments ───────────────────────────────────────────────────────────

// spawnSync starts `tunn sync` in its own session (detached), so it survives
// the caller closing this ProxyCommand and never blocks or writes to the
// caller's stdout/stderr — this process is OpenSSH's byte pipe. It reuses the
// warm relay ControlMaster to refresh the client, the ssh config block and the
// room skill. Best effort: any failure is silent. TUNN_NO_SYNC disables it.
func (r *runner) spawnSync() {
	if os.Getenv("TUNN_NO_SYNC") != "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	// Only the tunn client binary understands the `sync` subcommand; a test
	// binary (or any other host) must not be re-run with it.
	if base := filepath.Base(exe); base != "tunn" && base != "tunn.exe" {
		return
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "sync", "--relay", r.cfg.Relay, "--cache", r.cfg.CacheDir)
	cmd.Env = os.Environ()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		devnull.Close()
		return
	}
	go func() {
		_ = cmd.Wait() // reap the detached child
		devnull.Close()
	}()
}

// baseSSHArgs builds the common ssh flags shared by punch and the relay
// fallback, including the short-lived ControlMaster socket so the fallback
// reuses the punch connection with no extra SSH handshake.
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

// punchArgs builds `ssh [opts] <host> punch <target>` (remote command after the
// host).
func (r *runner) punchArgs() []string {
	host, _ := splitRelay(r.cfg.Relay)
	return append(r.baseSSHArgs(true), host, "punch", r.cfg.Target)
}

// relayArgs builds `ssh [opts] -W <target>:<port> <host>`. `-W` is an ssh flag
// and must precede <host> (BSD/macOS getopt stops parsing options at <host>).
func (r *runner) relayArgs() []string {
	host, _ := splitRelay(r.cfg.Relay)
	return append(r.baseSSHArgs(false), "-W", r.cfg.Target+":"+r.port, host)
}

// controlPath is the ControlMaster socket both ssh invocations share. It lives
// in a short directory (a Unix domain socket path is capped at 104 bytes on
// macOS, and ssh appends a 40-char %C hash plus a ~17-byte temp bind suffix)
// so the punch connection and the `ssh -W` fallback resolve to the same socket
// with no extra handshake. On Unix we prefer /tmp over os.TempDir() because
// macOS sets $TMPDIR to /var/folders/.../T/ (~49 bytes), which overflows
// sun_path.
func (r *runner) controlPath() string { return controlSocketPath() }

// controlSocketPath is the shared ControlMaster socket path pattern (ssh's
// %C). `tunn sync` reuses it so its background ssh reuses the dial agent's warm
// master instead of opening a new handshake.
func controlSocketPath() string {
	base := os.TempDir()
	if runtime.GOOS != "windows" {
		if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
			base = "/tmp"
		}
	}
	dir := filepath.Join(base, "tunn-"+strconv.Itoa(os.Getuid()))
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

// ── TLS pinning ─────────────────────────────────────────────────────────────

// parseHostKey parses the node's inner SSH host key (authorized_keys format)
// and returns its ed25519 public key: the value the QUIC certificate must carry.
func parseHostKey(line string) (ed25519.PublicKey, error) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(line)))
	if err != nil {
		return nil, err
	}
	cpk, ok := key.(ssh.CryptoPublicKey)
	if !ok {
		return nil, errors.New("host key is not a crypto key")
	}
	pub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("host key is not ed25519")
	}
	return pub, nil
}

// pinTLS builds the QUIC client TLS config: the node's certificate is accepted
// only when its leaf key equals hostPub, so an impostor (LAN or WAN, first
// connect included) is rejected. SNI/hostname verification is not used — the
// pin is the whole identity.
func pinTLS(hostPub ed25519.PublicKey) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN},
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("direct: no certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPub) {
				return errors.New("direct: node certificate does not match its host key")
			}
			return nil
		},
	}
}

// newToken is a one-time punch token (16 random bytes, hex).
func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// ── candidate helpers ───────────────────────────────────────────────────────

// candidatesOfType returns the candidates of one ICE type, in input order.
func candidatesOfType(cands []proto.Candidate, typ string) []proto.Candidate {
	var out []proto.Candidate
	for _, c := range cands {
		if c.Type == typ {
			out = append(out, c)
		}
	}
	return out
}

func hasCandidateType(cands []proto.Candidate, typ string) bool {
	for _, c := range cands {
		if c.Type == typ {
			return true
		}
	}
	return false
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

// sleepCtx sleeps for d unless ctx ends first, reporting whether the full sleep
// elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ── duplex paths ────────────────────────────────────────────────────────────

// quicPipe is a QUIC direct link: the stream carries the caller's end-to-end
// SSH bytes, the connection is closed with it.
type quicPipe struct {
	st   *quic.Stream
	conn *quic.Conn
}

func (p *quicPipe) Read(b []byte) (int, error)  { return p.st.Read(b) }
func (p *quicPipe) Write(b []byte) (int, error) { return p.st.Write(b) }

// CloseWrite half-closes the stream (OpenSSH's channel CloseWrite); QUIC's
// Stream.Close ends the write direction.
func (p *quicPipe) CloseWrite() error { return p.st.Close() }

// Close terminates both directions of the stream and the connection, so a
// blocked read against a stalled peer unblocks.
func (p *quicPipe) Close() error {
	p.st.CancelRead(0)
	err := p.st.Close()
	_ = p.conn.CloseWithError(0, "")
	return err
}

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

// ── demux views ─────────────────────────────────────────────────────────────

// stunConn is the STUN client's view of the caller's shared UDP socket. The raw
// socket now belongs to quic.Transport, so reads come from the non-QUIC channel
// that readNonQUIC fills and writes go through the transport (tr.WriteTo); this
// lets the STUN client gather on the same NAT mapping QUIC uses without either
// reading the other's datagrams. It satisfies stun.PacketConn.
type stunConn struct {
	tr     *quic.Transport
	ch     chan datagram
	closed <-chan struct{}

	mu       sync.Mutex
	deadline time.Time
}

func (c *stunConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.mu.Lock()
	dl := c.deadline
	c.mu.Unlock()
	var timeout <-chan time.Time
	if !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case d := <-c.ch:
		n := copy(p, d.data)
		return n, d.addr, nil
	case <-timeout:
		return 0, nil, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

func (c *stunConn) WriteTo(p []byte, addr net.Addr) (int, error) { return c.tr.WriteTo(p, addr) }

func (c *stunConn) Close() error { return nil } // the shared socket is closed by runner

func (c *stunConn) LocalAddr() net.Addr { return c.tr.Conn.LocalAddr() }

func (c *stunConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *stunConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *stunConn) SetWriteDeadline(time.Time) error { return nil }
