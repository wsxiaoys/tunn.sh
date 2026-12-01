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
//     srflx, sprays punch probes and races the srflx (WAN) candidates; stage 3
//     asks the relay for in-room peer relays (`ssh <relay> relay <target>`) and
//     races the top ones, which splice the caller to the node without the
//     relay's data plane seeing a byte; the `ssh -W` relay fallback starts once
//     the windows elapse (or at once when WAN punching cannot help, or when the
//     relay names no in-room relay). The first path ready wins, the losers
//     closed. TUNN_PEER_RELAY=false disables stage 3.
//  3. pipe — copy the caller's stdin/stdout to the winning path, byte for byte.
//     The bytes are the caller's own end-to-end SSH stream; tunn never parses
//     them.
//
// The node's QUIC certificate is pinned against the host key learned over the
// relay, so a LAN or WAN impostor is rejected without trusting the network.
package dial

import (
	"bufio"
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

	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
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

// DefaultPeerRelayWindow is how long the in-room peer-relay stage gets (dial the
// top relays in parallel) before the central relay fallback starts. A room with
// no eligible relay answers the signaling after a single round trip, so the
// stage skips the wait entirely and the central relay starts at once.
const DefaultPeerRelayWindow = 600 * time.Millisecond

// maxPeerRelays is how many in-room relays the caller races in parallel: the
// server signals up to this many and the first whose leg completes wins.
const maxPeerRelays = 2

const (
	candidateDialTimeout = 4 * time.Second // one QUIC candidate: handshake + preface
	// lanDialTimeout bounds one LAN (host-candidate) dial: a same-LAN peer
	// answers in milliseconds, so a host candidate that does not is unreachable
	// and waiting the full WAN timeout per candidate only stalls the route.
	lanDialTimeout = 1 * time.Second
	prefaceTimeout = 5 * time.Second // the direct-link preface exchange (rung 2)
	// rttReportTimeout bounds how long a 0-RTT winner waits for its handshake
	// to settle before the route's RTT is published (see dialWinner); past it
	// the route is reported by the next race instead of a stale sample.
	rttReportTimeout  = 10 * time.Second
	punchTimeout      = 8 * time.Second // the punch signaling exchange (ssh)
	relayStartTimeout = 8 * time.Second // the relay's first byte (readiness)
	// stunGatherTimeout bounds the caller's STUN gather so a slow or
	// unreachable STUN server never delays the LAN race for long: the caller
	// punches with whatever mapping (if any) it has by then.
	stunGatherTimeout = 700 * time.Millisecond
	// punchSprayInterval paces the caller's punch probes at the node's WAN
	// candidates while it tries to open its own NAT pinhole.
	punchSprayInterval = 150 * time.Millisecond
)

// Route is the live path a dial session settled on. Kind is the UI vocabulary
// the race assigns to a winner ("direct", "direct-wan", "peer-relay", "relay");
// RTT is the candidate path's measured latency, 0 when unknown (the central
// relay carries no measurement).
type Route struct {
	Kind string
	RTT  time.Duration
}

// Config configures one `tunn dial` run.
type Config struct {
	Relay         string   // relay ssh host (or host:port): "tunn.sh"
	Target        string   // the node as ProxyCommand named it: "tunn.sh+gpu"
	Port          string   // inner ssh port (default "22")
	SSH           []string // ssh command prefix (TUNN_SSH), default ["ssh"]
	CacheDir      string   // ControlMaster socket + default cache (TUNN_CACHE)
	StateDir      string   // sync lock/stamp dir (TUNN_STATE); "" derives the default
	StunPrimary   string   // STUN mapping server (TUNN_STUN); "" derives, "off" disables
	StunSecondary string   // second STUN server for symmetric-NAT detection
	// NATCachePath overrides the interface-fingerprinted NAT cache file ("" =
	// $TUNN_CACHE/nat.json, falling back to $XDG_CACHE_HOME/tunn.sh or
	// ~/.cache/tunn.sh). Tests set it to keep the cache isolated; production
	// leaves it empty. See natcache.go.
	NATCachePath string
	// PeerCachePath overrides the local peer cache file ("" =
	// $TUNN_CACHE/peers.json, falling back to $XDG_CACHE_HOME/tunn.sh or
	// ~/.cache/tunn.sh). Tests set it to keep the cache isolated; production
	// leaves it empty. See peercache.go.
	PeerCachePath string
	// TicketCachePath overrides the TLS session-ticket cache file ("" =
	// $TUNN_CACHE/tlstickets.json, falling back to $XDG_CACHE_HOME/tunn.sh or
	// ~/.cache/tunn.sh). Tests set it to keep the cache isolated; production
	// leaves it empty. See ticketcache.go.
	TicketCachePath string
	Log             io.Writer
	Stdin           io.Reader // default os.Stdin (set by cmd/tunn)
	Stdout          io.Writer // default os.Stdout (set by cmd/tunn)
	HeadStart       time.Duration
	WanWindow       time.Duration
	// PeerRelayWindow is how long the in-room peer-relay stage gets before the
	// central relay fallback starts (0 = DefaultPeerRelayWindow).
	PeerRelayWindow time.Duration

	// UpgradeDelay is how long the background path upgrade waits after landing
	// on the relay before its first probe (0 = DefaultUpgradeDelay).
	UpgradeDelay time.Duration
	// UpgradeWindow bounds one background upgrade race (0 = DefaultUpgradeWindow).
	UpgradeWindow time.Duration
	// UpgradeBackoff is the retry schedule after a failed upgrade probe; the
	// last entry repeats (0 = DefaultUpgradeBackoff).
	UpgradeBackoff []time.Duration
	// UpgradeCooldown is the re-arm delay after the session is detached when a
	// probe is due (0 = DefaultUpgradeCooldown).
	UpgradeCooldown time.Duration

	// RelayTransport overrides the relay-side transport. Nil selects the
	// desktop default (stock ssh, sshCLI); the embedded app bridge sets an
	// in-process golang.org/x/crypto/ssh transport (RelayClient) instead.
	RelayTransport RelayTransport

	// OnRoute is called whenever the session's live path is set or changes: the
	// initial race winner, a resume reattach, and a background path upgrade. It
	// must not block (it runs on the race/upgrade goroutine).
	OnRoute func(Route)

	// OnLink is called with the resume transport's link state: true once the
	// session is ready on a live transport, false while it is detached and
	// redialing, and true again when it reattaches. It is level-triggered, so
	// only transitions are reported — the session survives the whole time and
	// the caller (the GUI bridge) renders "reconnecting", not "lost". It must
	// not block; nil disables it. It is never called for a session that does
	// not run on the resume engine.
	OnLink func(up bool)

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
	// resume is true when the node accepts a resume-magic preface on its
	// StreamSSH and direct-QUIC legs, so the caller may hold its session in a
	// resume.Client and survive a transport drop.
	resume bool
}

// duplex is one live path: a byte stream to the node's inner sshd with a
// half-close (OpenSSH's channel CloseWrite).
type duplex interface {
	io.Reader
	io.Writer
	io.Closer
	CloseWrite() error
}

// Duplex is the exported name for duplex, so a RelayTransport implemented
// outside this package (the embedded app bridge, a test) can name the stream
// type its DialRelay returns. It is a type alias: identical to duplex.
type Duplex = duplex

// Run resolves the target, races a direct (QUIC) link against the relay
// fallback, and pipes stdin/stdout to the winner until it ends.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	port := cfg.Port
	if port == "" {
		port = "22"
	}
	tr := cfg.RelayTransport
	if tr == nil {
		tr = newSSHCLI(cfg, port)
	}
	r := &runner{cfg: cfg, transport: tr, port: port, count: newCounter(), upgradeKick: make(chan struct{}, 1)}
	return r.run(ctx)
}

type runner struct {
	cfg       Config
	transport RelayTransport
	port      string
	token     string

	pc     net.PacketConn
	stunPC *stunConn
	stunCh chan datagram
	tr     *quic.Transport
	// waiter signals a route's goroutine when the node's direct PunchPing
	// arrives on the shared socket, before the relay's PunchResp returns.
	waiter punchWaiter
	tlsx   *tls.Config
	// dialFn overrides the QUIC dial in probeQUIC; nil uses tr.Dial. It exists
	// so a test can inject a slow handshake and pin the RTT measurement window
	// to the preface exchange that follows it.
	dialFn func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error)

	mu       sync.Mutex
	attempts []*attempt
	chosen   atomic.Pointer[winner]
	count    counter

	// raceMu serializes transport races (the resume reconnect and the
	// background path upgrade) so they never share the one-shot race state.
	raceMu sync.Mutex
	// logMu serializes writes to cfg.Log: several probe/relay goroutines call
	// dbg concurrently, and cfg.Log may be a non-thread-safe writer (a test's
	// *bytes.Buffer).
	logMu sync.Mutex
	// pathTier is the live session's current path tier (relay < peer-relay <
	// direct). The background upgrade loop reads it to decide what to probe —
	// and to stay idle when the session already rides the best path — while
	// redial and every successful swap update it. It replaces the old
	// upgraded bool: a fall back to a slower tier is what re-arms the probe.
	pathTier atomic.Int32
	// upgradeKick wakes the background upgrade loop immediately (buffered 1)
	// when the live path falls back to a slower tier, so the re-probe does not
	// wait out the loop's current backoff or cooldown. Nil when no loop is
	// running; kickUpgrade tolerates that.
	upgradeKick chan struct{}

	// resumeMode is set once the punch has confirmed the node supports the
	// resume engine: the caller then holds its stdio with a resume.Client and
	// re-races on every transport drop.
	resumeMode bool
	// lastPeer is the most recently learned peer, kept so a resume reconnect can
	// still try its known candidates when a re-punch fails (a transient relay
	// outage, or the caller having been revoked) rather than retrying the relay
	// until the grace window expires.
	lastPeer peer
	// earlyW is a winner learnPeer established from the local peer cache: the
	// node's direct PunchPing proved the path open before the relay's PunchResp
	// returned. run() takes it and skips the race; nil otherwise.
	earlyW *winner
	// srflx is the caller's own server-reflexive mapping (nil when absent or
	// symmetric), learned with the punch, so the peer-relay signaling can offer
	// it to the server for ranking and to R for its punch spray.
	srflx *proto.Candidate
}

// directFlags is the flags byte this caller writes in a direct-link hello:
// DirectFlagResume when it holds its stdio with the resume engine.
func (r *runner) directFlags() byte {
	var flags byte
	if r.resumeMode {
		flags = proto.DirectFlagResume
	}
	return flags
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

// reset returns the counter to its zero state for a new race (a resume
// reconnect), under the same lock every accessor uses, so the field itself is
// never swapped while a late goroutine from the previous race is still
// finishing.
func (c *counter) reset() {
	c.mu.Lock()
	c.launched = 0
	c.finished = 0
	c.relayDone = false
	c.closed = false
	c.done = make(chan struct{})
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
	// rtt is the candidate path's measured latency: the post-handshake direct
	// preface round trip (WriteDirectHello → ReadDirectAck) on the already
	// established QUIC connection, i.e. one end-to-end RTT. It deliberately
	// excludes the QUIC + TLS handshake so it is comparable to the live relay's
	// 1-RTT resume PING/PONG sample (resume.Client.SampleRTT), which the
	// background upgrade's speed-selection policy compares it against.
	rtt time.Duration
	// rttPending marks a winner whose rtt is not a latency sample yet: a 0-RTT
	// dial returns before the handshake settles, so its elapsed time is not the
	// path's RTT. The connect itself is done — the caller's first byte rode the
	// 0-RTT flight — so reportRoute defers the route report until the handshake
	// finishes and the real value is known (see dialWinner).
	rttPending bool
}

type attempt struct {
	cancel context.CancelFunc
	w      atomic.Pointer[winner]
	quic   atomic.Pointer[quic.Conn]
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

	p, perr := r.learn(ctx)
	if perr == nil {
		r.lastPeer = p
		// The punch succeeded, so the relay master is warm: refresh the
		// caller's client, ssh config and skill in the background.
		r.spawnSync()
	}
	if perr != nil {
		r.dbg("punch: %v (using the relay)", perr)
	}
	// Resume mode is opt-in per node (its punch names the capability) and per
	// run (TUNN_RESUME=false forces the legacy raw pipe). A punch failure is not a
	// resume-capable peer, so it keeps the exact previous behavior.
	r.resumeMode = p.resume && env.Bool("TUNN_RESUME", true)
	if p.hostPub != nil {
		// The direct dial carries the token and the hello flags in the QUIC
		// handshake (rung 3) when the node supports it, so the TLS config must
		// know the resume flag: build it after resumeMode.
		r.tlsx = r.directTLS(p.hostPub, r.token, r.directFlags())
	}

	// A peer-cache hit may have established the direct link already, from the
	// node's PunchPing rather than the relay's PunchResp; use it and skip the
	// race entirely.
	if w := r.takeEarlyWinner(); w != nil {
		r.dbg("%s link (early punch)", w.kind)
		r.reportRoute(w)
		if r.resumeMode {
			return r.pipeResume(ctx, w)
		}
		return r.pipe(w)
	}

	w, err := r.race(ctx, p)
	if err != nil {
		return err
	}
	r.dbg("%s link", w.kind)
	if r.resumeMode {
		return r.pipeResume(ctx, w)
	}
	return r.pipe(w)
}

// learn resolves the peer for one transport acquisition, honoring the test
// seam. It is called on the first dial and on every resume reconnect.
func (r *runner) learn(ctx context.Context) (peer, error) {
	if r.cfg.learnPeer != nil {
		return r.cfg.learnPeer(ctx)
	}
	return r.learnPeer(ctx)
}

// bind returns the caller's local UDP socket: the shared transport for STUN,
// punch probes and QUIC, so LAN and WAN see the same NAT mapping.
func (r *runner) bind() (net.PacketConn, error) {
	if r.cfg.newSocket != nil {
		return r.cfg.newSocket()
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	netwin.TuneUDPBuffers(pc)
	return pc, nil
}

// readNonQUIC drains the datagrams quic.Transport classifies as non-QUIC (both
// leading bits of the first byte clear), forwarding STUN replies to the STUN
// client view. A punch probe is the node's direct-path proof: it wakes the
// watcher registered for that token (so a route can dial without waiting for the
// relay's PunchResp) and, for a Ping, answers with a Pong so the node stops
// spraying early. An unregistered token is ignored — a probe the caller never
// asked for must not draw a reply.
func (r *runner) readNonQUIC(ctx context.Context) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := r.tr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		b := buf[:n]
		if proto.IsPunchProbe(b) {
			tok := proto.PunchToken(b)
			if tok == "" || !r.waiter.signalPunch(tok) {
				continue
			}
			if proto.PunchKind(b) == proto.PunchKindPing {
				_, _ = r.tr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPong, tok), addr)
			}
			continue
		}
		if !stun.IsPacket(b) {
			continue
		}
		cb := make([]byte, n)
		copy(cb, b)
		select {
		case r.stunCh <- datagram{data: cb, addr: addr}:
		default:
		}
	}
}

// ── peer discovery (punch) ──────────────────────────────────────────────────

// learnPeer runs the punch signaling over the relay and gathers the caller's
// own srflx in parallel, returning the node's endpoint. Any failure means "no
// direct link" and the race falls back to the relay.
//
// On a local peer-cache hit it additionally sprays the cached srflx candidates
// and races them as soon as the node's direct PunchPing arrives — before the
// relay's PunchResp returns — handing that winner to run() through r.earlyW. The
// PunchResp is still read (in the background once an early winner lands) to
// refresh the cache, and a stale cached candidate or rotated host key degrades
// harmlessly to the fresh PunchResp.
func (r *runner) learnPeer(ctx context.Context) (peer, error) {
	// Start ssh (ControlMaster + punch stream) first so its handshake overlaps
	// the local STUN gather.
	pch, err := r.transport.StartPunch(ctx)
	if err != nil {
		return peer{}, err
	}
	srflx, symmetric := r.gatherStun(ctx)
	r.srflx = srflx

	cache := r.peerCache()
	key := r.peerCacheKey()
	var cached peer
	hit := false
	// A cached hint is only usable when the caller itself has a non-symmetric
	// srflx (WAN punching is meaningful) and the entry names a srflx candidate
	// with a parseable host key.
	if cache != nil && !symmetric && srflx != nil {
		if e, ok := cache.get(key, time.Now()); ok && usablePeerCacheEntry(e) {
			if pub, err := parseHostKey(e.HostKey); err == nil {
				cached = peer{cands: candidatesOfType(e.Candidates, "srflx"), hostPub: pub, wan: true, resume: e.Resume}
				hit = true
			}
		}
	}

	earlyCtx, earlyCancel := context.WithCancel(ctx)
	defer earlyCancel()
	var earlyCh chan *winner
	if hit {
		seen := r.watchPunch(r.token)
		defer r.unwatchPunch(r.token)
		r.launchSpray(ctx, cached.cands, r.token, r.wanWindow())
		// Resume mode is initialized from the cached hint so the early dial's TLS
		// carries the right flags; a fresh PunchResp refreshes it below.
		r.resumeMode = cached.resume && env.Bool("TUNN_RESUME", true)
		earlyCh = make(chan *winner, 1)
		go func() { earlyCh <- r.earlyDirectRace(earlyCtx, cached.cands, cached.hostPub, r.token, seen) }()
	}

	// The punch exchange runs in its own goroutine so a cached-candidate win can
	// pre-empt the relay round trip.
	ech := make(chan punchResult, 1)
	go func() {
		resp, err := pch.Exchange(proto.PunchReq{Token: r.token, Candidates: r.callerCandidates(srflx)})
		ech <- punchResult{resp: resp, err: err}
	}()

	var res punchResult
	if hit {
		select {
		case w := <-earlyCh:
			if w != nil {
				// The direct path was proven before the relay answered: hand the
				// winner to run() and let the punch finish in the background to
				// refresh the cache.
				r.earlyW = w
				go func() {
					if r := <-ech; r.err == nil && r.resp.OK && cache != nil {
						cache.put(key, peerCacheEntry{Candidates: r.resp.Candidates, HostKey: r.resp.HostKey, Resume: r.resp.Resume})
					}
					_ = pch.Close()
				}()
				return cached, nil
			}
			res = <-ech
		case res = <-ech:
			// If earlyCh already completed at the same instant, take its winner
			// (it already consumed r.token on the node) rather than leaking it.
			select {
			case w := <-earlyCh:
				if w != nil {
					if res.err == nil && res.resp.OK {
						if cache != nil {
							cache.put(key, peerCacheEntry{Candidates: res.resp.Candidates, HostKey: res.resp.HostKey, Resume: res.resp.Resume})
						}
						r.earlyW = w
						_ = pch.Close()
						return cached, nil
					}
					_ = w.rw.Close()
				}
			default:
				earlyCancel()
				go func() {
					if w := <-earlyCh; w != nil {
						_ = w.rw.Close()
					}
				}()
			}
		}
	} else {
		res = <-ech
	}
	_ = pch.Close()
	if res.err != nil {
		r.warnPunchDenied(res.err)
		return peer{}, res.err
	}
	if !res.resp.OK {
		msg := res.resp.Error
		if msg == "" {
			msg = "punch refused"
		}
		r.warnPunchDenied(errors.New(msg))
		return peer{}, errors.New(msg)
	}
	pub, err := parseHostKey(res.resp.HostKey)
	if err != nil {
		return peer{}, fmt.Errorf("punch host key: %w", err)
	}
	p := peer{cands: res.resp.Candidates, hostPub: pub, resume: res.resp.Resume}
	p.wan = !symmetric && srflx != nil && hasCandidateType(res.resp.Candidates, "srflx")
	if cache != nil {
		cache.put(key, peerCacheEntry{Candidates: res.resp.Candidates, HostKey: res.resp.HostKey, Resume: res.resp.Resume})
	}
	return p, nil
}

// punchResult is one PunchResp (or its transport error), delivered on a channel
// so the exchange can overlap the early dial.
type punchResult struct {
	resp proto.PunchResp
	err  error
}

// resolveUDPPair resolves the primary and secondary STUN UDP addresses
// concurrently, so a slow lookup for one does not serialize the other. primary
// must resolve; the returned secondary is nil when secondary is disabled
// ("off"/empty) or fails to resolve — an absent second server must not block
// the gather.
func resolveUDPPair(primary, secondary string) (paddr, saddr *net.UDPAddr, err error) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		paddr, err = net.ResolveUDPAddr("udp", primary)
	}()
	if !disabledStun(secondary) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			saddr, _ = net.ResolveUDPAddr("udp", secondary)
		}()
	}
	wg.Wait()
	if err != nil {
		return nil, nil, err
	}
	return paddr, saddr, nil
}

// gatherStun learns the caller's server-reflexive mapping and whether its NAT
// is symmetric. A disabled or failing STUN returns (nil, false): the caller
// still punches for a LAN link, it just offers no WAN candidate.
//
// It consults the interface-fingerprinted short-TTL NAT cache first (see
// natcache.go): a repeat dial on the same network skips the dual-STUN wait that
// a blocked or throttled secondary server would otherwise cost every time.
func (r *runner) gatherStun(ctx context.Context) (*proto.Candidate, bool) {
	primary := r.stunServer(r.cfg.StunPrimary, "TUNN_STUN")
	if disabledStun(primary) {
		return nil, false
	}
	secondary := r.stunServer(r.cfg.StunSecondary, "TUNN_STUN_SECONDARY")
	paddr, saddr, err := resolveUDPPair(primary, secondary)
	if err != nil {
		return nil, false
	}

	// Consult the cache. The key mixes the local interface fingerprint with the
	// server pair, so a network switch (or a different STUN pair) misses it.
	cache := r.natCache()
	var key string
	var cached natCacheEntry
	var hit bool
	if cache != nil {
		sec := ""
		if saddr != nil {
			sec = saddr.String()
		}
		key = natCacheKey(ifaceFingerprint(), paddr.String(), sec)
		cached, hit = cache.get(key, time.Now())
	}
	if hit {
		switch cached.Class {
		case natCacheSymmetric:
			return nil, true
		case natCacheBlocked:
			return nil, false
		case natCacheCone, natCachePrimaryOnly:
			// Drop the secondary: query the primary only, which still yields the
			// new socket's fresh srflx port, while the blackholed secondary is
			// skipped instead of stalling the gather.
			saddr = nil
		}
	}
	sctx, cancel := context.WithTimeout(ctx, stunGatherTimeout)
	defer cancel()
	res, err := stun.DetectNAT(sctx, r.stunPC, paddr, saddr)
	if err != nil {
		// Only a canceled or expired context reaches here: no verdict to cache.
		return nil, false
	}
	if cache != nil {
		cacheClass(cache, key, res.Class, hit, cached)
	}
	return natCandidate(res), res.Class == stun.NATSymmetric
}

// natCandidate turns a NAT verdict into the srflx candidate the caller offers
// the node, or nil when no usable mapping was learned (a symmetric NAT, or a
// blocked/silent primary).
func natCandidate(res stun.NATResult) *proto.Candidate {
	if !res.Mapped.IsValid() || res.Class == stun.NATSymmetric {
		return nil
	}
	return &proto.Candidate{Type: "srflx", Host: res.Mapped.Addr().String(), Port: int(res.Mapped.Port())}
}

// cacheClass records the classification of a fresh dual-STUN probe under key.
// It never overwrites a "cone" entry with the weaker "primary_only" one while
// the primary is still answering: a primary-only hit re-probes with the same
// single-server shape and comes back NATUnknown, which must not erase the fact
// that the mapping was proven endpoint-independent.
func cacheClass(cache *natCache, key, class string, hit bool, cached natCacheEntry) {
	switch class {
	case stun.NATCone:
		cache.put(key, natCacheCone)
	case stun.NATSymmetric:
		cache.put(key, natCacheSymmetric)
	case stun.NATUDPBlocked, stun.NATStunTimeout:
		cache.put(key, natCacheBlocked)
	case stun.NATUnknown:
		if hit && cached.Class == natCacheCone {
			cache.put(key, natCacheCone)
			return
		}
		cache.put(key, natCachePrimaryOnly)
	}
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

// ── race ────────────────────────────────────────────────────────────────────

// race dials the candidates in parallel and, after each stage's window with no
// winner, escalates: LAN head start → WAN punch window → in-room peer-relay
// window → relay fallback. The first path to become ready wins and every other
// attempt is closed.
func (r *runner) race(ctx context.Context, p peer) (*winner, error) {
	return r.raceMode(ctx, p, true, true)
}

// raceMode is race with an explicit policy: allowRelay false omits the central
// relay fallback (the background upgrade races only direct and peer-relay
// paths, since the session already rides the relay) and lets the caller's
// bounded context end the race instead of a relay-start signal; allowPeerRelay
// false omits the peer-relay stage too, so an upgrade from an existing
// peer relay races only direct paths.
func (r *runner) raceMode(ctx context.Context, p peer, allowRelay, allowPeerRelay bool) (*winner, error) {
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	ch := make(chan *winner, 8)

	// Snapshot the per-race material once, so a reconnect's later mutation of
	// r.token / r.tlsx cannot race a probe goroutine still winding down from
	// this race.
	token := r.token
	tlsx := r.tlsx

	lan := candidatesOfType(p.cands, "host")
	// Whether any LAN candidate is one the caller can actually reach on its own
	// link (same subnet, or loopback for a same-host node). A node on another
	// network still advertises its private host interfaces, so `lan` is almost
	// always non-empty; only a local match justifies the head start below.
	lanLocal := hasLocalLan(netiface.List(), lan)
	for _, c := range orderCandidates(lan) {
		r.launchProbe(ctx, c, "direct", ch, token, tlsx)
	}

	// The caller's own candidates for the peer-relay signaling, snapshotted on
	// the race's goroutine before any attempt starts, so the stage-3 goroutine
	// never reads runner state a later reconnect might mutate. Computed only
	// when the stage can run; a direct win never touches the relay for it.
	var prCands []proto.Candidate
	peerRelay := allowPeerRelay && r.peerRelayEnabled()
	if peerRelay {
		prCands = r.callerCandidates(r.srflx)
	}

	go func() {
		// Give the LAN candidates a head start only when one of them is on the
		// caller's own link (see lanLocal). The probes were launched above
		// either way, so a routed VLAN/VPN candidate can still win the race;
		// waiting on a private address we cannot reach would just tax every
		// remote dial before WAN punching / the relay can begin.
		if lanLocal {
			if !sleepCtx(ctx, r.headStart()) {
				return
			}
			if r.chosen.Load() != nil {
				return
			}
		}
		wan := candidatesOfType(p.cands, "srflx")
		if p.wan && len(wan) > 0 {
			r.launchSpray(ctx, wan, token, r.wanWindow())
			for _, c := range orderCandidates(wan) {
				r.launchProbe(ctx, c, "direct-wan", ch, token, tlsx)
			}
			if !sleepCtx(ctx, r.wanWindow()) {
				return
			}
			if r.chosen.Load() != nil {
				return
			}
		}
		if peerRelay {
			// Fire the signaling only now (a direct/WAN win never reaches the
			// relay for a peer relay); the window below covers its round trip
			// and the relays' legs together.
			prCh := make(chan peerRelayResp, 1)
			go r.signalPeerRelay(ctx, prCh, prCands)
			r.peerRelayStage(ctx, prCh, ch)
			if r.chosen.Load() != nil {
				return
			}
		}
		if allowRelay {
			r.startRelay(ctx, ch)
		}
	}()

	select {
	case w := <-ch:
		r.chosen.Store(w)
		if allowRelay {
			r.reportRoute(w)
		}
		r.abortLosers(w)
		return w, nil
	case <-r.count.done:
		// A winner may have claimed at the same instant every attempt
		// finished; prefer it over reporting no path.
		select {
		case w := <-ch:
			r.chosen.Store(w)
			if allowRelay {
				r.reportRoute(w)
			}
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

// reportRoute hands a chosen path to Config.OnRoute. It is called for the
// initial race and a resume reattach (both race with allowRelay set), and by
// the upgrade loop once a background swap lands. The background upgrade probe
// races with allowRelay=false and is deliberately not reported here: its winner
// is only a candidate until SwapTransport succeeds, so surfacing it would show
// a route the session is not actually riding yet.
func (r *runner) reportRoute(w *winner) {
	if r.cfg.OnRoute == nil || w.rttPending {
		return
	}
	r.cfg.OnRoute(Route{Kind: w.kind, RTT: w.rtt})
}

func (r *runner) wanWindow() time.Duration {
	if r.cfg.WanWindow > 0 {
		return r.cfg.WanWindow
	}
	return DefaultWanWindow
}

func (r *runner) peerRelayWindow() time.Duration {
	if r.cfg.PeerRelayWindow > 0 {
		return r.cfg.PeerRelayWindow
	}
	return DefaultPeerRelayWindow
}

// peerRelayEnabled reports whether the in-room peer-relay stage runs: it needs
// a direct UDP path (r.tr) and is off when TUNN_PEER_RELAY=false.
func (r *runner) peerRelayEnabled() bool {
	return env.Bool("TUNN_PEER_RELAY", true) && r.tr != nil
}

// peerRelayResp is the in-room relay signaling result, delivered on a buffered
// channel so the signaling goroutine never blocks when the stage has already
// moved on to the central relay.
type peerRelayResp struct {
	resp proto.RelayResp
	err  error
}

// signalPeerRelay runs the in-room peer-relay signaling over the transport and
// delivers the answer on out. It offers the caller's own candidates so the
// server can rank relays by proximity and R can spray its probes back.
func (r *runner) signalPeerRelay(ctx context.Context, out chan<- peerRelayResp, cands []proto.Candidate) {
	req := proto.RelayReq{Version: 1, Candidates: cands}
	resp, err := r.transport.Relay(ctx, req)
	out <- peerRelayResp{resp: resp, err: err}
}

// peerRelayStage runs the in-room peer-relay stage: it waits for the signaling
// answer (fired in parallel with the LAN/WAN stages), dials the top relays it
// named, and holds the stage open for the rest of the window so a peer relay
// gets its chance before the central relay starts. A room with no eligible
// relay — an error, !OK, or no offers — returns at once, so the caller falls
// straight back to the central relay with no extra wait.
func (r *runner) peerRelayStage(ctx context.Context, prCh <-chan peerRelayResp, ch chan<- *winner) {
	timer := time.NewTimer(r.peerRelayWindow())
	defer timer.Stop()
	select {
	case pr := <-prCh:
		if pr.err != nil || !pr.resp.OK || len(pr.resp.Relays) == 0 {
			if pr.err != nil {
				r.dbg("peer-relay: signaling: %v (using the relay)", pr.err)
			} else {
				r.dbg("peer-relay: no relay offered (using the relay)")
			}
			return
		}
		offers := pr.resp.Relays
		if len(offers) > maxPeerRelays {
			offers = offers[:maxPeerRelays]
		}
		for _, off := range offers {
			r.launchPeerRelay(ctx, off, ch)
		}
	case <-timer.C:
		r.dbg("peer-relay: no signaling answer within %s (using the relay)", r.peerRelayWindow())
		return
	case <-ctx.Done():
		return
	}
	// Give the relays the rest of the window to answer before the central
	// relay starts, so a working peer relay keeps the relay data-plane empty.
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// launchPeerRelay dials one in-room relay R in parallel: it sprays punch probes
// at R's srflx candidates (so R's NAT opens toward the caller) and dials every
// one of R's candidates over QUIC pinned to R's host key, presenting the
// one-time token. The first candidate whose leg completes the preface wins.
func (r *runner) launchPeerRelay(ctx context.Context, off proto.RelayOffer, ch chan<- *winner) {
	pub, err := parseHostKey(off.HostKey)
	if err != nil || off.Token == "" {
		r.dbg("peer-relay %s: bad offer: %v", off.Name, err)
		return
	}
	r.dbg("peer-relay: dialing %s (%d candidate(s))", off.Name, len(off.Candidates))
	tlsx := pinTLS(pub)
	r.launchSpray(ctx, candidatesOfType(off.Candidates, "srflx"), off.Token, r.peerRelayWindow())
	for _, c := range orderCandidates(off.Candidates) {
		r.launchProbe(ctx, c, "peer-relay", ch, off.Token, tlsx)
	}
}

func (r *runner) launchProbe(ctx context.Context, c proto.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config) {
	actx, acancel := context.WithTimeout(ctx, candidateDialTimeout)
	a := r.register(acancel)
	r.count.launch()
	go r.probeQUIC(actx, a, c, kind, ch, token, tlsx)
}

// dialQUIC opens a QUIC connection to one candidate, using the runner's
// transport unless a test injected dialFn. When allow0RTT is true AND tlsx
// carries a client session cache (see pinTLSDirectCached) it uses DialEarly,
// so a cached ticket resumes in 0-RTT. Unverified candidates (e.g. LAN host
// addresses raced in r.race) pass allow0RTT=false: DialEarly returns before
// any packet arrives from the peer, so a blackhole IP would otherwise falsely
// "win" the race and cancel working WAN/relay legs. Plain Dial still mints and
// saves the session ticket via ClientSessionCache when the handshake succeeds.
func (r *runner) dialQUIC(ctx context.Context, addr net.Addr, tlsx *tls.Config, qc *quic.Config, allow0RTT bool) (*quic.Conn, error) {
	if r.dialFn != nil {
		return r.dialFn(ctx, addr, tlsx, qc)
	}
	if allow0RTT && tlsx.ClientSessionCache != nil {
		return r.tr.DialEarly(ctx, addr, tlsx, qc)
	}
	return r.tr.Dial(ctx, addr, tlsx, qc)
}

// probeQUIC opens a QUIC connection to one candidate, pins the node's host key,
// exchanges the rung-2 preface (which carries the punch token), and offers the
// stream as a winner.
func (r *runner) probeQUIC(ctx context.Context, a *attempt, c proto.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config) {
	defer r.count.finish()
	w, err := r.dialWinner(ctx, c, kind, token, tlsx, func(qc *quic.Conn) { a.quic.Store(qc) }, false)
	if err != nil {
		r.dbg("probe %s: %v", c.Host, err)
		return
	}
	if r.chosen.Load() != nil {
		_ = w.rw.Close()
		return
	}
	if !r.chosen.CompareAndSwap(nil, w) {
		_ = w.rw.Close()
		return
	}
	a.w.Store(w)
	ch <- w
}

// dialWinner dials one candidate over QUIC, pins the node's host key, exchanges
// the direct-link preface, and returns the ready winner. On a rung-3 leg the
// handshake IS the connect (the token and flags ride the TLS ClientHello), so its
// duration is the path's direct RTT sample; on rung 2 the preface round trip is.
// onConn, when non-nil, receives the raw QUIC connection as soon as the handshake
// completes, so a caller racing many candidates can tear down a loser still
// blocked in the preface. Callers own the returned winner and must close it on a
// loss.
func (r *runner) dialWinner(ctx context.Context, c proto.Candidate, kind, token string, tlsx *tls.Config, onConn func(*quic.Conn), allow0RTT bool) (*winner, error) {
	if r.tr == nil || tlsx == nil {
		return nil, errors.New("no transport")
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return nil, err
	}
	// dialStart marks the start of the QUIC handshake. On a rung-3 direct leg
	// the handshake IS the connect — the token and flags ride it — so its
	// duration is the path's direct RTT sample (≈1 RTT), directly comparable to
	// the live relay's 1-RTT resume PING/PONG.
	dialStart := time.Now()
	qconn, err := r.dialQUIC(ctx, addr, tlsx, quicConfig(), allow0RTT)
	if err != nil {
		return nil, err
	}
	if onConn != nil {
		onConn(qconn)
	}
	if directRung3(qconn, tlsx) {
		// Rung 3: the node already authenticated the token during the TLS
		// handshake, so there is no preface to write. Open the stream (local,
		// 0-RTT) and return it; rtt is the bare handshake.
		rtt := time.Since(dialStart)
		qconn, pipe, err := openDirectRung3(ctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
		if err != nil {
			_ = qconn.CloseWithError(0, "")
			return nil, err
		}
		w := &winner{kind: kind, rw: pipe, rtt: rtt}
		if !qconn.ConnectionState().TLS.HandshakeComplete {
			// A 0-RTT dial returns as soon as early data can be sent, so elapsed
			// time is not a latency sample. The connect is already done — the
			// caller's first byte went out in 0-RTT — so report the route's real
			// RTT once the handshake settles instead of an instantaneous 0.
			w.rttPending = true
			go func() {
				tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rttReportTimeout)
				defer cancel()
				select {
				case <-qconn.HandshakeComplete():
					r.reportRoute(&winner{kind: kind, rtt: time.Since(dialStart)})
				case <-tctx.Done():
				}
			}()
		}
		return w, nil
	}
	sctx, cancel := context.WithTimeout(ctx, prefaceTimeout)
	st, err := qconn.OpenStreamSync(sctx)
	cancel()
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	_ = st.SetDeadline(time.Now().Add(prefaceTimeout))
	// Time only the preface exchange, not the handshake before it. On a direct
	// or direct-wan candidate this is an exact 1-RTT end-to-end sample on the
	// already-established QUIC connection (WriteDirectHello → ReadDirectAck);
	// on a peer-relay leg it waits out R's rendezvous with B, so it measures
	// the true caller → B path once B is waiting, and at worst over-counts a
	// not-yet-arrived B's signaling rather than adding a spurious handshake
	// RTT. Either way it is comparable to the relay's 1-RTT resume PING/PONG.
	start := time.Now()
	if err := proto.WriteDirectHello(st, token, r.directFlags()); err != nil {
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	if _, err := proto.ReadDirectAck(st); err != nil {
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	_ = st.SetDeadline(time.Time{})
	return &winner{kind: kind, rw: &quicPipe{st: st, conn: qconn}, rtt: time.Since(start)}, nil
}

// directRung3 reports whether a freshly dialed QUIC connection must be served
// as tunn-direct/3 (no stream preface). A 0-RTT dial returns the connection as
// soon as early data can be sent, BEFORE the ALPN is negotiated, so
// NegotiatedProtocol is still empty on it; a cached session ticket exists only
// because a previous tunn-direct/3 handshake minted it, so an early connection
// carrying the token SNI is rung 3. A connection whose handshake is already
// complete is decided from the negotiated ALPN.
func directRung3(qconn *quic.Conn, tlsx *tls.Config) bool {
	st := qconn.ConnectionState()
	if st.TLS.NegotiatedProtocol == proto.DirectALPN3 {
		return true
	}
	return !st.TLS.HandshakeComplete && tlsx.ServerName != ""
}

// openDirectRung3 opens the caller's first stream on a rung-3 direct
// connection. When the dial attempted 0-RTT and the node rejected it before the
// stream opened (quic.Err0RTTRejected), it falls back to the connection's 1-RTT
// side via quic.Conn.NextConnection — the same *Conn, handshake now complete —
// and opens the stream there, so a node that rotated its ticket key costs one
// extra RTT and never a failed dial. early reports whether the returned pipe
// must keep recovering rejections while it runs (a 0-RTT attempt that opened
// its stream before the rejection was known); see earlylink.go.
func openDirectRung3(ctx context.Context, qconn *quic.Conn, early bool) (*quic.Conn, *quicPipe, error) {
	open := func(c *quic.Conn) (*quic.Stream, error) {
		sctx, cancel := context.WithTimeout(ctx, prefaceTimeout)
		defer cancel()
		return c.OpenStreamSync(sctx)
	}
	st, err := open(qconn)
	if errors.Is(err, quic.Err0RTTRejected) {
		nc, nerr := qconn.NextConnection(ctx)
		if nerr != nil {
			return qconn, nil, nerr
		}
		qconn = nc
		st, err = open(qconn)
	}
	if err != nil {
		return qconn, nil, err
	}
	pipe := &quicPipe{st: st, conn: qconn}
	if early {
		pipe.early = newEarlyLink(st, qconn)
	}
	return qconn, pipe, nil
}

// earlyDirectRace races the cached WAN candidates for one punch token, gated on
// seen (the node's direct PunchPing, proof both pinholes are open) so the dial
// starts with no QUIC Initial PTO loss. It returns the first winner, closing the
// losers; losers and losing candidates are torn down on return. It is isolated
// from the runner's main race state (chosen/attempts/count) because it may
// complete before run() decides whether to race at all.
func (r *runner) earlyDirectRace(ctx context.Context, cands []proto.Candidate, pub ed25519.PublicKey, tok string, seen <-chan struct{}) *winner {
	select {
	case <-seen:
	case <-ctx.Done():
		return nil
	}
	if len(cands) == 0 {
		return nil
	}
	tlsx := r.directTLS(pub, tok, r.directFlags())
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan *winner, len(cands))
	for _, c := range cands {
		go func(c proto.Candidate) {
			w, err := r.dialWinner(rctx, c, "direct-wan", tok, tlsx, nil, true)
			if err != nil {
				ch <- nil
				return
			}
			ch <- w
		}(c)
	}
	var first *winner
	for i := 0; i < len(cands); i++ {
		w := <-ch
		if w == nil {
			continue
		}
		if first == nil {
			first = w
			cancel() // stop the remaining candidates once one wins
			continue
		}
		_ = w.rw.Close()
	}
	return first
}

// dbg logs a diagnostic when TUNN_DEBUG is true (never on stdout).
func (r *runner) dbg(format string, args ...any) {
	if !env.Bool("TUNN_DEBUG", false) {
		return
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.cfg.Log, "tunn.sh: "+format+"\n", args...)
}

// warn logs a line unconditionally (never on stdout): for the few fallbacks
// whose reason a user has to see without TUNN_DEBUG.
func (r *runner) warn(format string, args ...any) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.cfg.Log, "tunn.sh: "+format+"\n", args...)
}

// warnPunchDenied reports a punch the relay refused for authorization. The dial
// falls back to the relay either way, but a denial says this caller may not
// reach that node at all (proto.ErrDenied: the key is in no room, or the target
// is not one it may reach) — a configuration fact, not a direct path that
// merely lost a race — so it is worth one visible line at default verbosity.
// Every other punch failure stays a dbg line, since a direct-path miss is
// routine. Without this, a denied punch relays in total silence and looks
// exactly like a slow direct path.
func (r *runner) warnPunchDenied(err error) {
	if err == nil || !strings.Contains(err.Error(), proto.ErrDenied) {
		return
	}
	r.warn("punch denied by the relay (%v); using the relay", err)
}

// launchSpray sends punch probes at cands for dur, so the caller's own NAT
// pinhole opens while the peer does the same. It is used for the WAN stage (the
// target's WAN candidates) and for each in-room relay (R's srflx candidates).
func (r *runner) launchSpray(ctx context.Context, cands []proto.Candidate, token string, dur time.Duration) {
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
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, token)
	go func() {
		fire := func() {
			for _, a := range addrs {
				_, _ = r.tr.WriteTo(pkt, a)
			}
		}
		fire()
		t := time.NewTicker(punchSprayInterval)
		defer t.Stop()
		deadline := time.NewTimer(dur)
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
	if start := r.cfg.startRelayFn; start != nil {
		start(ctx, ch)
		return
	}
	r.startRelayTransport(ch)
}

// startRelayTransport opens the relay fallback through the RelayTransport and
// offers it as a winner once the stream is ready. The dial runs on a detached
// context: the winner must outlive the race (which is canceled the moment a
// path is chosen), so a loser is torn down explicitly by abortLosers.
func (r *runner) startRelayTransport(ch chan<- *winner) {
	dctx, dcancel := context.WithCancel(context.Background())
	a := r.register(dcancel)
	r.count.launch()
	r.count.relayStarted()
	if r.chosen.Load() != nil {
		dcancel()
		r.count.finish()
		return
	}
	go func() {
		defer r.count.finish()
		// A resume node speaks second: the caller writes the resume magic first,
		// so tell a banner-gating transport to offer its stream without waiting
		// for the node's sshd banner (else the node falls through to legacy).
		if rt, ok := r.transport.(resumeFallbackTransport); ok {
			rt.SetResumeFallback(r.resumeMode)
		}
		rw, err := r.transport.DialRelay(dctx)
		if err != nil {
			r.dbg("relay: %v", err)
			return
		}
		w := &winner{kind: "relay", rw: rw}
		if !r.chosen.CompareAndSwap(nil, w) {
			_ = rw.Close()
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

// ── resume (transport-agnostic session survival) ─────────────────────────────

// pipeResume holds the caller's stdio with a resume.Client so the inner SSH
// session survives a transport drop. The first dial hands the already-raced
// winner to the client; every later dial re-punches and re-races, so the session
// can migrate across transports (LAN QUIC ↔ WAN QUIC ↔ relay) without the
// OpenSSH on the far end noticing. The session id, buffers and reattach HMAC
// live in the client/node resume engines; the relay stays a blind forwarder.
func (r *runner) pipeResume(ctx context.Context, w *winner) error {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mu sync.Mutex
	first := true
	dial := func() (net.Conn, error) {
		mu.Lock()
		if first {
			first = false
			mu.Unlock()
			return newTransportConn(w.rw), nil
		}
		mu.Unlock()
		return r.redial(rctx)
	}

	cl, err := resume.NewClient(dial, resume.ClientDefaults())
	if err != nil {
		_ = w.rw.Close()
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cl.Run(rctx) }()

	select {
	case <-cl.Ready():
	case rerr := <-done:
		return rerr
	case <-ctx.Done():
		return ctx.Err()
	}

	// A userspace network change or a wake from sleep can strand the live
	// transport on a dead path: watch for one and probe the transport at once,
	// so Run redials within the probe window instead of waiting the full
	// DeadTimeout.
	go r.probeOnNetworkChange(rctx, cl)

	// Report the link state to the caller for the life of the session. It is
	// started only now, after Ready(): before that the session is still being
	// established and the caller shows its own "connecting" state, so a
	// not-yet-up transport must not be reported as a drop.
	go r.watchLink(rctx, cl)

	// Always run the background path upgrade: a session that lands on direct
	// stays idle, one on peer-relay upgrades to direct when it appears, and a
	// later fall back to the relay re-arms the probe (redial kicks it). Record
	// the tier the session actually landed on first.
	r.setPathTier(tierForKind(w.kind))
	r.startUpgrade(rctx, cl)

	// End the session if the caller's context is cancelled, so the byte pipe
	// and Run unblock instead of lingering on an idle-but-live transport.
	go func() {
		<-ctx.Done()
		_ = cl.Close()
	}()

	// The read side drives termination: when the node closes the session (the
	// inner sshd exits) the stream reads EOF and we return, without joining the
	// stdin copy goroutine — OpenSSH does not close its stdin until this
	// ProxyCommand exits, so joining it would deadlock. A local stdin EOF is not
	// a session end (the half-close rides the inner SSH protocol, not the
	// transport), so the goroutine simply stops copying.
	go func() { _, _ = io.Copy(cl.Conn(), r.cfg.Stdin) }()
	_, cerr := io.Copy(r.cfg.Stdout, cl.Conn())
	_ = cl.Close()
	return cerr
}

// probeOnNetworkChange watches for a userspace network change or a wake from
// sleep (internal/netmon) and asks the live resume transport to prove liveness
// at once, so a Wi-Fi↔5G roam or a laptop wake redials within the probe window
// instead of waiting out the full resume DeadTimeout. A probe on a healthy
// transport costs one round trip and changes nothing.
func (r *runner) probeOnNetworkChange(ctx context.Context, cl *resume.Client) {
	w := netmon.New(netmon.Config{})
	w.Start(ctx)
	defer w.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.Changes():
			cl.ProbeNow()
		}
	}
}

// linkPollInterval is how often watchLink samples the resume transport's state.
// It is the UI's notification cadence, not a protocol timer: the resume engine
// owns the ping/dead/grace timing, and this only turns a state change into a
// callback within half a second.
const linkPollInterval = 500 * time.Millisecond

// watchLink reports the resume transport's link state through Config.OnLink.
// The first report is always up — it runs after Ready(), so a caller never sees
// a spurious "down" while the session is still being established — and after
// that only transitions are delivered, so a caller can drive a level-triggered
// indicator (the GUI's "reconnecting" notice) without debouncing.
func (r *runner) watchLink(ctx context.Context, cl *resume.Client) {
	onLink := r.cfg.OnLink
	if onLink == nil {
		return
	}
	up := true
	onLink(up)
	t := time.NewTicker(linkPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			next := cl.Connected()
			if next != up {
				up = next
				onLink(up)
			}
		}
	}
}

// redial acquires a fresh transport for a resume reconnect: a new punch (so the
// node issues a new one-time token and current candidates) and a fresh race on
// the same UDP socket, so the caller's NAT mapping is reused.
func (r *runner) redial(ctx context.Context) (net.Conn, error) {
	r.dbg("resume: transport dropped; reconnecting")
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	r.token = newToken()
	r.resetRace()
	p, err := r.learn(ctx)
	if err != nil {
		// A failed re-punch (a transient relay outage, or the caller having been
		// revoked) must not strand an established session retrying the relay:
		// fall back to the candidates already learned, so the reattach can still
		// be attempted — and a revoked session learns INVALID_SESSION from the
		// node instead of hanging until the grace window.
		if len(r.lastPeer.cands) == 0 {
			return nil, err
		}
		r.dbg("resume: punch failed (%v); retrying known candidates", err)
		p = r.lastPeer
	} else {
		r.lastPeer = p
	}
	if p.hostPub != nil {
		r.tlsx = r.directTLS(p.hostPub, r.token, r.directFlags())
	}
	// A peer-cache hit may have reestablished the direct link from the node's
	// PunchPing before the relay's PunchResp; use it and skip the race.
	if w := r.takeEarlyWinner(); w != nil {
		r.dbg("resume: reattached over %s (early punch)", w.kind)
		r.setPathTier(tierForKind(w.kind))
		r.kickUpgrade()
		return newTransportConn(w.rw), nil
	}
	w, err := r.race(ctx, p)
	if err != nil {
		return nil, err
	}
	r.dbg("resume: reattached over %s", w.kind)
	// Record the path the reconnect landed on and wake the upgrade loop at
	// once: a fall back to the relay (or peer-relay) re-arms the probe without
	// waiting out the loop's current backoff, and landing on direct idles it.
	r.setPathTier(tierForKind(w.kind))
	r.kickUpgrade()
	return newTransportConn(w.rw), nil
}

// resetRace clears the per-race state so race can run again for a reconnect: the
// previous attempt set is finished and its winner handed off, and the one-shot
// counter is reset in place (its done channel already closed) for the new race.
func (r *runner) resetRace() {
	r.mu.Lock()
	r.attempts = nil
	r.mu.Unlock()
	r.chosen.Store(nil)
	r.earlyW = nil
	r.count.reset()
}

// takeEarlyWinner returns and clears any winner learnPeer established from the
// local peer cache, recording it as the chosen path.
func (r *runner) takeEarlyWinner() *winner {
	w := r.earlyW
	r.earlyW = nil
	if w != nil {
		r.chosen.Store(w)
	}
	return w
}

// ── ssh arguments ───────────────────────────────────────────────────────────

// spawnSync starts `tunn _sync` in its own session (detached), so it survives
// the caller closing this ProxyCommand and never blocks or writes to the
// caller's stdout/stderr — this process is OpenSSH's byte pipe. It reuses the
// warm relay ControlMaster to refresh the client, the ssh config block and the
// room skill. Best effort: any failure is silent. TUNN_SYNC=false disables it.
func (r *runner) spawnSync() {
	if !env.Bool("TUNN_SYNC", true) {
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
	cmd := exec.Command(exe, "_sync", "--relay", r.cfg.Relay, "--cache", r.cfg.CacheDir, "--state", r.cfg.StateDir)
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

// runtimeDir is the per-user runtime directory for ephemeral sockets and locks
// (the ControlMaster socket and the signal proxy's Unix socket). It follows the
// XDG runtime convention: $XDG_RUNTIME_DIR/tunn.sh when that variable is
// non-empty and absolute (Linux systemd: /run/user/<uid>/tunn.sh), otherwise
// /tmp/tunn-<uid> (or <os.TempDir()>/tunn on Windows). It is not created here;
// ensureRuntimeDir does that, 0700.
func runtimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, "tunn.sh")
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(os.TempDir(), "tunn")
	}
	base := os.TempDir()
	if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
		base = "/tmp"
	}
	return filepath.Join(base, "tunn-"+strconv.Itoa(os.Getuid()))
}

// ensureRuntimeDir creates runtimeDir() 0700 and returns it. A per-user 0700
// directory keeps the ControlMaster socket and the signal socket private.
func ensureRuntimeDir() (string, error) {
	dir := runtimeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// controlSocketPath is the shared ControlMaster socket path pattern (ssh's
// %C), under runtimeDir(). `tunn _sync` reuses it so its background ssh reuses
// the dial agent's warm master instead of opening a new handshake.
func controlSocketPath() string {
	dir, err := ensureRuntimeDir()
	if err != nil {
		// Fall back to a best-effort join: ssh will report a real error if the
		// directory is unusable, and a dial must not fail on the control path.
		dir = runtimeDir()
	}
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

// pinTLSDirect builds the QUIC client TLS config for a DIRECT (LAN or WAN) dial.
// It pins the node's host key exactly like pinTLS and additionally carries the
// one-time punch token and the hello flags in the TLS 1.3 ServerName while
// offering the rung-3 ALPN (tunn-direct/3) ahead of rung 2: a node that supports
// rung 3 negotiates it and the connect is one RTT with no stream preface, while
// an older node or a peer-relay leg negotiates rung 2 and the preface runs as
// before. When the token is empty or too long to fit the ServerName label, it
// returns the plain rung-2 config (no SNI) so the caller falls back cleanly.
func pinTLSDirect(hostPub ed25519.PublicKey, token string, flags byte) *tls.Config {
	c := pinTLS(hostPub)
	sni := proto.EncodeDirectSNI(token, flags)
	if sni == "" {
		return c
	}
	c.ServerName = sni
	c.NextProtos = []string{proto.DirectALPN3, proto.DirectALPN}
	return c
}

// pinTLSDirectCached is pinTLSDirect with a client session-ticket cache attached
// so a repeat direct dial to the same node can resume in 0-RTT. A nil cache
// leaves the config exactly as pinTLSDirect built it (a plain 1-RTT dial). It
// takes the concrete *ticketCache (not the interface) so a disabled cache
// cannot arrive as a non-nil interface holding a nil pointer.
func pinTLSDirectCached(hostPub ed25519.PublicKey, token string, flags byte, cache *ticketCache) *tls.Config {
	c := pinTLSDirect(hostPub, token, flags)
	if cache != nil {
		c.ClientSessionCache = cache
	}
	return c
}

// directTLS builds the direct-dial TLS config for a node whose ed25519 host key
// is hostPub, attaching this run's host-key-bound session-ticket cache when
// 0-RTT is enabled (see ticketcache.go). It never attaches a cache to a
// peer-relay leg (pinTLS): only rung 3 (tunn-direct/3) can resume.
func (r *runner) directTLS(hostPub ed25519.PublicKey, token string, flags byte) *tls.Config {
	return pinTLSDirectCached(hostPub, token, flags, r.ticketCacheFor(hostPub))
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
	if isLocalCandidate(local, c) {
		return 0
	}
	if _, err := netip.ParseAddr(c.Host); err != nil {
		return 2
	}
	return 1
}

// isLocalCandidate reports whether c is reachable over the caller's own link:
// a loopback address (a same-host node, which netiface.List deliberately omits)
// or a host sharing a subnet with one of the caller's interfaces. Such a
// candidate is worth racing first, and — for `host` candidates — the LAN head
// start; a private address in a different subnet is not (it can still answer
// over a routed VLAN/VPN, just not via the local link).
func isLocalCandidate(local []netiface.Addr, c proto.Candidate) bool {
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return false
	}
	if ip.Unmap().IsLoopback() {
		return true
	}
	_, ok := netiface.SameSubnet(local, ip)
	return ok
}

// hasLocalLan reports whether any LAN (host) candidate is on the caller's own
// link (see isLocalCandidate).
func hasLocalLan(local []netiface.Addr, lan []proto.Candidate) bool {
	for _, c := range lan {
		if isLocalCandidate(local, c) {
			return true
		}
	}
	return false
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

// transportConn adapts a raced duplex path to net.Conn for the resume engine,
// which owns a transport as an opaque net.Conn. Deadlines are forwarded to the
// underlying path when it supports them (a QUIC stream and an ssh child's
// pipes do), so the resume handshake timeout is enforced on every transport.
type transportConn struct{ d duplex }

func newTransportConn(d duplex) *transportConn { return &transportConn{d: d} }

func (c *transportConn) Read(b []byte) (int, error)  { return c.d.Read(b) }
func (c *transportConn) Write(b []byte) (int, error) { return c.d.Write(b) }
func (c *transportConn) Close() error                { return c.d.Close() }
func (c *transportConn) CloseWrite() error           { return c.d.CloseWrite() }
func (c *transportConn) LocalAddr() net.Addr         { return resumeAddr{} }
func (c *transportConn) RemoteAddr() net.Addr        { return resumeAddr{} }

func (c *transportConn) SetDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetDeadline(time.Time) error }); ok {
		return ds.SetDeadline(t)
	}
	return nil
}

func (c *transportConn) SetReadDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetReadDeadline(time.Time) error }); ok {
		return ds.SetReadDeadline(t)
	}
	return nil
}

func (c *transportConn) SetWriteDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return ds.SetWriteDeadline(t)
	}
	return nil
}

// resumeAddr is a placeholder address for a transport whose endpoints are the
// resume engine's concern, not the caller's.
type resumeAddr struct{}

func (resumeAddr) Network() string { return "tunn" }
func (resumeAddr) String() string  { return "tunn" }

// quicPipe is a QUIC direct link: the stream carries the caller's end-to-end
// SSH bytes, the connection is closed with it. early is non-nil when the dial
// attempted 0-RTT resumption, in which case every operation goes through the
// link so a server-side rejection recovers transparently (see earlylink.go).
type quicPipe struct {
	st    *quic.Stream
	conn  *quic.Conn
	early *earlyLink
}

func (p *quicPipe) Read(b []byte) (int, error) {
	if p.early != nil {
		return p.early.read(b)
	}
	return p.st.Read(b)
}

func (p *quicPipe) Write(b []byte) (int, error) {
	if p.early != nil {
		return p.early.write(b)
	}
	return p.st.Write(b)
}

// SetDeadline forwards the resume handshake deadline to the QUIC stream.
func (p *quicPipe) SetDeadline(t time.Time) error {
	if p.early != nil {
		return p.early.setDeadline(t)
	}
	return p.st.SetDeadline(t)
}

// CloseWrite half-closes the stream (OpenSSH's channel CloseWrite); QUIC's
// Stream.Close ends the write direction.
func (p *quicPipe) CloseWrite() error {
	if p.early != nil {
		return p.early.closeWrite()
	}
	return p.st.Close()
}

// Close terminates both directions of the stream and the connection, so a
// blocked read against a stalled peer unblocks.
func (p *quicPipe) Close() error {
	if p.early != nil {
		return p.early.close()
	}
	p.st.CancelRead(0)
	err := p.st.Close()
	_ = p.conn.CloseWithError(0, "")
	return err
}

// relayPipe is the `ssh -W` fallback: the process's stdout is the read side and
// its stdin the write side. br is a buffered reader so the readiness peek's
// bytes are not lost (io.Copy emits them first). rd is the raw stdout, so the
// resume engine's handshake deadline can be set on the child's pipe; it is an
// explicit os.Pipe read end (not cmd.StdoutPipe) so the child's reaper never
// closes it, and Close closes it here.
type relayPipe struct {
	br   *bufio.Reader
	w    io.WriteCloser
	rd   io.ReadCloser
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
	if p.rd != nil {
		_ = p.rd.Close()
	}
	return err
}

// SetDeadline forwards the resume handshake deadline to the ssh child's pipes,
// so a relay that accepts the connection but never speaks does not stall the
// handshake until the OS gives up.
func (p *relayPipe) SetDeadline(t time.Time) error {
	_ = p.SetReadDeadline(t)
	return p.SetWriteDeadline(t)
}

func (p *relayPipe) SetReadDeadline(t time.Time) error {
	if d, ok := p.rd.(interface{ SetReadDeadline(time.Time) error }); ok {
		return d.SetReadDeadline(t)
	}
	return nil
}

func (p *relayPipe) SetWriteDeadline(t time.Time) error {
	if d, ok := p.w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return d.SetWriteDeadline(t)
	}
	return nil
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
