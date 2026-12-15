package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// defaultQuietWindow is how long an inner SSH session may go silent before it
// stops blocking a deferred self-upgrade.
const defaultQuietWindow = 2 * time.Minute

// defaultQuietCheck is how often an armed-but-deferred upgrade re-checks
// whether the node has gone quiet. A node that keeps a session open forever
// produces no teardown event, so without this a build armed while busy would
// never be re-examined once the session falls silent.
const defaultQuietCheck = 30 * time.Second

// sshActivityConn wraps an inner SSH transport and records the last time it
// carried inbound bytes, so the server can tell a session that is actively in
// use from one that is merely held open.
type sshActivityConn struct {
	net.Conn
	mu      sync.Mutex
	last    time.Time
	resumed bool // a resume.VirtualConn: the transport may detach while the entry lives
}

func newSSHActivityConn(c net.Conn) *sshActivityConn {
	_, resumed := c.(*resume.VirtualConn)
	return &sshActivityConn{Conn: c, last: time.Now(), resumed: resumed}
}

func (a *sshActivityConn) Read(p []byte) (int, error) {
	n, err := a.Conn.Read(p)
	if n > 0 {
		a.mu.Lock()
		a.last = time.Now()
		a.mu.Unlock()
	}
	return n, err
}

func (a *sshActivityConn) lastActive() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.last
}

// innerServer is the embedded SSH server terminating callers' end-to-end
// encrypted sessions. Only keys pushed by tunn.sh for this node may
// authenticate (devices and the other nodes in the room).
type innerServer struct {
	hostKey ssh.Signer
	// hostPriv is the raw ed25519 host key the signer wraps, kept so the
	// rung-2 QUIC server can mint a TLS 1.3 certificate from the SAME key: a
	// caller pins the QUIC cert's ed25519 public key against the host_key
	// returned over the relay (resolve / punch).
	hostPriv ed25519.PrivateKey
	shell    string // --shell: command for plain interactive logins

	// direct is the node's direct-listener aggregate (rung 1 TCP + rung 2
	// UDP/QUIC), set in Run. A StreamPunch header is handed to it.
	direct *directLink

	// agents periodically samples muxer agent state and publishes TypeAgents
	// snapshots over the active control stream. Set in Run; nil in bare unit
	// tests.
	agents *agentObserver

	// watch is the process-wide netmon change stream Run installs, so runOnce
	// can probe a live relay tunnel on a local network change (a sleep/wake or
	// a Wi-Fi switch) and reconnect at once. nil in a bare unit-test server,
	// where there is nothing to watch.
	watch <-chan netmon.Change

	// status is the runtime status writer backing $state/daemon.json, set in
	// Run once the daemon lock is held (nil in a bare unit-test server, so
	// handshake simply records nothing).
	status *statusWriter

	// everConnected records whether this server has completed at least one
	// relay handshake, so subsequent handshakes log "reconnected to" even when
	// Run passes a fresh per-attempt connected flag.
	everConnected atomic.Bool

	mu   sync.RWMutex
	keys map[string]bool // ssh wire-format public keys
	fps  map[string]bool // SHA256 fingerprints of authorized keys (for conn tracking)

	// sshConns are the active inner SSH connections, keyed by the caller's key
	// fingerprint. The relay terminates *relayed* sessions on revocation, but a
	// direct (non-relay) session has no relay in its data path, so the node must
	// close it itself in setKeys — see §5d of the direct-connect PRD.
	sshConns map[*ssh.ServerConn]string

	// connActive records the last inbound-byte time of each tracked inner SSH
	// connection (keyed like sshConns), so idle() can tell a session in active
	// use from one merely held open.
	connActive map[*ssh.ServerConn]*sshActivityConn

	// quietWindow is the activity quiet-window: a session is only busy while it
	// carried traffic within this window. Injectable for tests.
	quietWindow time.Duration

	// quietCheck is the interval at which an armed-but-deferred upgrade
	// re-checks whether the node has gone quiet. Injectable (<= 0 disables).
	quietCheck time.Duration

	// quietWatch is set while the quiet-watch goroutine runs, so an armed build
	// starts at most one.
	quietWatch bool

	// pendingBuild and pendingCfg are the deferred self-upgrade: the build the
	// server advertised as newer in a welcome that arrived while the node was
	// busy (a live SSH session, or a resumable one). upgradeIfIdle
	// installs it once the last session ends, so a skipped upgrade is retried at
	// the end of that session instead of waiting for the next relay reconnect.
	// pendingCfg is valid only while pendingBuild != "".
	pendingBuild string
	pendingCfg   Config
	// upgrading is set while a deferred upgrade goroutine owns pendingBuild, so
	// two session teardowns cannot start the same download twice.
	upgrading bool

	// resume is the ET-style session-resume manager for inner SSH sessions
	// (shared by the relayed StreamSSHResume leg and the direct QUIC leg). It is
	// nil until enableResume (Run calls it; a bare unit-test server may leave it
	// nil, which simply disables resume). It lives for the process, not one
	// relay connection, so a session survives a relay reconnect.
	resume *resume.Manager

	// ctx is the daemon lifecycle context, set in Run (nil in bare unit tests).
	ctx context.Context

	// log narrates node-side events worth a line but with no other channel. nil
	// is silent, which is what the unit tests use.
	log io.Writer

	cfg *ssh.ServerConfig
}

// logf writes one node log line, or nothing when no log is wired.
func (s *innerServer) logf(format string, args ...any) {
	if s.log == nil {
		return
	}
	fmt.Fprintf(s.log, "tunn.sh: "+format+"\n", args...)
}

func newInnerServer(hostKey ed25519.PrivateKey, shell string) *innerServer {
	signer, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		panic(err) // a valid ed25519 key always makes a signer
	}
	s := &innerServer{hostKey: signer, hostPriv: hostKey, shell: shell,
		keys: map[string]bool{}, fps: map[string]bool{},
		sshConns:    map[*ssh.ServerConn]string{},
		connActive:  map[*ssh.ServerConn]*sshActivityConn{},
		quietWindow: defaultQuietWindow,
		quietCheck:  defaultQuietCheck}
	s.cfg = &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-tunn.sh-node",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.RLock()
			ok := s.keys[string(key.Marshal())]
			s.mu.RUnlock()
			if !ok {
				return nil, errors.New("key not authorized for this node")
			}
			return &ssh.Permissions{Extensions: map[string]string{
				"fp": ssh.FingerprintSHA256(key),
			}}, nil
		},
	}
	s.cfg.AddHostKey(signer)
	return s
}

// setKeys replaces the authorized caller keys. Inner SSH connections of keys
// no longer authorized are closed at once: a revoked direct (non-relay) SSH
// session is terminated by the node, since no relay sits in its data path.
func (s *innerServer) setKeys(lines []string) {
	keys := map[string]bool{}
	fps := map[string]bool{}
	edKeys := map[string]ed25519.PublicKey{}
	for _, l := range lines {
		pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(l))
		if err != nil {
			continue
		}
		fp := ssh.FingerprintSHA256(pk)
		keys[string(pk.Marshal())] = true
		fps[fp] = true
		if pk.Type() == ssh.KeyAlgoED25519 {
			if cpk, ok := pk.(ssh.CryptoPublicKey); ok {
				if edPub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey); ok && len(edPub) == ed25519.PublicKeySize {
					edKeys[fp] = edPub
				}
			}
		}
	}
	s.mu.Lock()
	prevFps := s.fps
	s.keys, s.fps = keys, fps
	var revoked []*ssh.ServerConn
	for sc, fp := range s.sshConns {
		if !fps[fp] {
			revoked = append(revoked, sc)
		}
	}
	s.mu.Unlock()
	s.agents.setRecipients(edKeys)
	// Removing a previously authorized caller key invalidates every direct
	// (rung-3) TLS session ticket minted while it was authorized: rotating the
	// node's ticket key makes the next ticket-only dial fail to resume and be
	// refused at once (see handleQUIC3), so a revoked key's warm 0-RTT LAN
	// path stops working immediately rather than at ticket expiry.
	if removedKey(prevFps, fps) {
		if d := s.direct; d != nil {
			d.rotateTicketKey()
		}
	}
	// A revoked key's resumed sessions must die whether they are active or
	// detached, so they cannot reattach during the grace TTL.
	s.revokeResume(prevFps, fps)
	for _, sc := range revoked {
		_ = sc.Close()
	}
}

// removedKey reports whether fps is missing a key that prevFps held: a caller
// key was revoked by this setKeys.
func removedKey(prevFps, fps map[string]bool) bool {
	for fp := range prevFps {
		if !fps[fp] {
			return true
		}
	}
	return false
}

// trackConn registers an active inner SSH connection with the server (keyed by
// the caller's key fingerprint) and reports whether the key is still authorized.
// Re-checking under s.mu closes the TOCTOU window if setKeys revoked the key
// between PublicKeyCallback and trackConn.
func (s *innerServer) trackConn(sc *ssh.ServerConn) bool {
	fp := ""
	if sc.Permissions != nil {
		fp = sc.Permissions.Extensions["fp"]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.fps[fp] {
		return false
	}
	s.sshConns[sc] = fp
	return true
}

// untrackConn deregisters a finished inner SSH connection and, if it was the
// last session, installs a deferred upgrade armed while the node was busy.
func (s *innerServer) untrackConn(sc *ssh.ServerConn) {
	s.mu.Lock()
	delete(s.sshConns, sc)
	delete(s.connActive, sc)
	s.mu.Unlock()
	s.upgradeIfIdle()
}

// idle reports whether the node is quiet: no inner SSH connection is actively
// in use and no resumable session is. A session is busy only while it has a
// live transport and has carried traffic within quietWindow; a session with no
// transport (a detached resumable session) or one that has been silent for the
// whole window is not busy. Self-upgrade re-execs only when idle, so a session
// is never replaced mid-keystroke.
func (s *innerServer) idle() bool {
	n, _ := s.busySessions()
	return n == 0
}

// busySessions reports how many sessions currently block a deferred
// self-upgrade, plus the most recent time any of them carried traffic (zero
// when none).
func (s *innerServer) busySessions() (int, time.Time) {
	now := time.Now()
	q := s.activeQuietWindow()
	n := 0
	var last time.Time
	s.mu.RLock()
	for _, ac := range s.connActive {
		if ac.resumed {
			continue // a resumed conn is counted through the resume manager
		}
		if t := ac.lastActive(); now.Sub(t) < q {
			n++
			if t.After(last) {
				last = t
			}
		}
	}
	s.mu.RUnlock()
	if s.resume != nil {
		if c, t := s.resume.BusySessions(q); c > 0 {
			n += c
			if t.After(last) {
				last = t
			}
		}
	}
	return n, last
}

// activeQuietWindow returns the effective quiet window, defaulting when unset.
func (s *innerServer) activeQuietWindow() time.Duration {
	if s.quietWindow > 0 {
		return s.quietWindow
	}
	return defaultQuietWindow
}

// mostRecentActivity returns the most recent inbound-byte time across every
// tracked inner connection, or the zero time when none.
func (s *innerServer) mostRecentActivity() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var last time.Time
	for _, ac := range s.connActive {
		if t := ac.lastActive(); t.After(last) {
			last = t
		}
	}
	return last
}

// quietFor renders how long the node has been quiet (since the most recent
// activity), for the upgrade log.
func (s *innerServer) quietFor() string {
	last := s.mostRecentActivity()
	if last.IsZero() {
		return "0s"
	}
	d := time.Since(last)
	if d < 0 {
		d = 0
	}
	return roundDur(d)
}

// quietIn renders how long until a busy session falls quiet, for the deferred log.
func (s *innerServer) quietIn(last time.Time) string {
	d := s.activeQuietWindow() - time.Since(last)
	if d < 0 {
		d = 0
	}
	return roundDur(d)
}

// roundDur renders a duration at a readable precision.
func roundDur(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// startQuietWatch re-checks an armed-but-deferred upgrade every quietCheck
// until the build clears, the daemon ctx cancels, or the process re-execs. A
// node that keeps a session open forever produces no teardown event, so this is
// what lets an armed build fire once the session finally falls silent.
func (s *innerServer) startQuietWatch() {
	ctx := s.upgradeCtx()
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	interval := s.quietCheck
	if s.quietWatch || interval <= 0 {
		s.mu.Unlock()
		return
	}
	s.quietWatch = true
	s.mu.Unlock()
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				s.mu.Lock()
				s.quietWatch = false
				s.mu.Unlock()
				return
			case <-t.C:
				s.mu.Lock()
				if ctx.Err() != nil || s.pendingBuild == "" {
					s.quietWatch = false
					s.mu.Unlock()
					return
				}
				s.mu.Unlock()
				s.upgradeIfIdle()
			}
		}
	}()
}

// upgradeIfIdle installs a deferred upgrade once the node has gone idle. It is
// called after every session teardown (untrackConn, a revoked key's close), so
// a build the server advertised while the node was busy is installed
// the moment the last session ends, instead of waiting for the next relay
// reconnect (which may be weeks away).
//
// It never runs while s.mu is held: idle() takes s.mu itself, and the download
// must not block a handshake or a session teardown. The upgrade runs in its own
// goroutine and re-checks idle() after the download, before re-execing, so a
// session that opened during the download is not replaced mid-flight — the
// build stays armed and that session's own end retries it.
func (s *innerServer) upgradeIfIdle() {
	s.mu.Lock()
	build, cfg := s.pendingBuild, s.pendingCfg
	if build == "" || s.upgrading {
		s.mu.Unlock()
		return
	}
	s.upgrading = true
	s.mu.Unlock()

	if !s.idle() {
		// still busy: leave the build armed; the quiet-watch ticker or the
		// next teardown retries it.
		s.mu.Lock()
		s.upgrading = false
		s.mu.Unlock()
		return
	}
	s.logf("the server serves a newer client (%s…); upgrading (quiet for %s)", sumPrefix(build), s.quietFor())
	go s.runUpgrade(cfg, build)
}

// upgradeCtx returns the daemon lifecycle context, or context.Background() in
// bare unit tests where s.ctx is nil.
func (s *innerServer) upgradeCtx() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// runUpgrade downloads and installs build, then re-execs — unless a session
// opened while the download was in flight, in which case the re-exec is skipped
// and the build stays armed for the next teardown. A download that fails clears
// the pending build and logs why: it is retried on the next connect or the next
// advertised build, never in a spin loop.
func (s *innerServer) runUpgrade(cfg Config, build string) {
	err := upgrade(s.upgradeCtx(), cfg, build, func() bool { return !s.idle() })

	s.mu.Lock()
	defer s.mu.Unlock()
	s.upgrading = false
	if errors.Is(err, errUpgradeAborted) {
		return // the build stays armed: the new session's end retries the exec
	}
	if err != nil {
		s.logf("upgrade: %v; will retry on the next connect", err)
	}
	s.pendingBuild, s.pendingCfg = "", Config{}
}

// bindSSHResumeOwner tags a resumed inner SSH session with its caller's key
// fingerprint, so a later setKeys that drops that key can close the logical
// session even after its transport detaches (CloseByOwner). A non-resume conn
// (a bare `ssh`/ProxyJump stream, or resume disabled) has no VirtualConn and
// is skipped — such sessions are still terminated via sshConns if they are
// active, and never need reattach revocation.
func (s *innerServer) bindSSHResumeOwner(c net.Conn, sc *ssh.ServerConn) {
	vc, ok := c.(*resume.VirtualConn)
	if !ok || s.resume == nil {
		return
	}
	fp := ""
	if sc.Permissions != nil {
		fp = sc.Permissions.Extensions["fp"]
	}
	if fp != "" {
		s.resume.AttachOwner(vc.SID(), sshResumeOwner(fp))
	}
}

// serveStream dispatches a server-opened stream on its header.
func (s *innerServer) serveStream(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	h, err := proto.ReadStreamHeader(c)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return
	}
	switch h.Kind {
	case proto.StreamSSH:
		// A bare `ssh` / ProxyJump / legacy `tunn dial` stream: serve the
		// inner sshd directly, with no preface sniff and no timer.
		s.serveConn(c)
	case proto.StreamSSHResume:
		// A resumed session: the caller wrote the resume magic first, so the
		// stream goes straight to the resume manager (no sniff, works at any
		// RTT).
		s.serveResume(c, s.resume)
	case proto.StreamPunch:
		s.servePunch(c)
	case proto.StreamRelay:
		s.serveRelay(c)
	case proto.StreamDiag:
		s.serveDiag(c)
	default:
		c.Close()
	}
}

// serveDiag handles one StreamDiag stream (the central-relay route to the
// node's diagnostic handler): the node runs the internal/diag protocol on the
// stream — echo pings and bounded bandwidth phases — with no inner SSH session.
// The same handler serves a direct QUIC leg (DirectFlagDiag) and a peer-relay
// leg, so diagnostics are uniform across every route. The session is bounded by
// diag.MaxSession and each bandwidth phase by diag.MaxPhase.
func (s *innerServer) serveDiag(c net.Conn) {
	defer c.Close()
	_ = diag.Serve(c)
}

// servePunch handles one StreamPunch stream: the node reads the caller's
// PunchReq (a one-time token plus the caller's candidates), records the token
// for a short TTL, answers with its host key and current candidates, and sprays
// UDP punch probes at the caller so a WAN path opens. The relay only proxied
// the stream's bytes, so the token and host key stay end to end. The stream is
// closed once the answer is written; the punch continues on the UDP socket.
func (s *innerServer) servePunch(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(directPrefaceTimeout))
	var req proto.PunchReq
	if err := proto.ReadPunchLine(c, &req); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	d := s.direct
	if d == nil || req.Token == "" || len(req.Token) > punchTokenMax {
		_ = proto.WritePunchLine(c, proto.PunchResp{OK: false, Error: "direct links unavailable"})
		return
	}
	d.tokens.add(req.Token)
	// Start the spray before answering: the first punch ping then races the
	// caller's PunchResp read instead of trailing it, and startSpray registers
	// the token's seen channel synchronously so a probe answered the moment it
	// arrives is never lost. A failed answer write stops the spray.
	var stop func()
	if cands := usableCandidates(req.Candidates); len(cands) > 0 {
		stop = d.startSpray(req.Token, cands)
	}
	if err := proto.WritePunchLine(c, proto.PunchResp{
		OK:         true,
		HostKey:    s.hostKeyString(),
		Candidates: d.candidates(),
		Resume:     s.resume != nil,
	}); err != nil {
		if stop != nil {
			stop()
		}
		return
	}
}

func (s *innerServer) hostKeyString() string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.hostKey.PublicKey())))
}

// serveRelay handles one StreamRelay stream: the server sends one RelayControl
// line and expects one RelayControlResp. Role "relay" arms R's pairing slot
// (token pair + both peers' candidates) and sprays punch probes; role "target"
// tells B to dial R. The relay's data plane never touches this stream — the
// peers' bytes flow over QUIC between them, spliced on R.
func (s *innerServer) serveRelay(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(directPrefaceTimeout))
	var ctrl proto.RelayControl
	if err := proto.ReadRelayLine(c, &ctrl); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	d := s.direct
	if d == nil {
		_ = proto.WriteRelayLine(c, proto.RelayControlResp{OK: false, Error: "direct links unavailable"})
		return
	}
	switch ctrl.Role {
	case "relay":
		s.armRelaySlot(c, d, ctrl)
	case "target":
		s.dialRelayTarget(c, d, ctrl)
	default:
		_ = proto.WriteRelayLine(c, proto.RelayControlResp{OK: false, Error: "unknown role"})
	}
}

// armRelaySlot installs R's Geneve VNI forwarding slot for a caller ↔ target
// pair and answers the server. It refuses a malformed VNI/token pair and a full
// slot table ("relay busy"). Once armed, it sprays punch probes at each peer so
// R's NAT opens toward both; peers then complete the 3-way Geneve bind and R
// forwards their QUIC datagrams in place.
func (s *innerServer) armRelaySlot(c net.Conn, d *directLink, ctrl proto.RelayControl) {
	bindTTL := time.Duration(ctrl.BindLifetimeMs) * time.Millisecond
	steadyTTL := time.Duration(ctrl.SteadyStateLifetimeMs) * time.Millisecond
	slot, ok := d.relays.install(ctrl.VNI, ctrl.TokenA, ctrl.TokenB,
		usableCandidates(ctrl.PeerACands), usableCandidates(ctrl.PeerBCands),
		bindTTL, steadyTTL)
	if !ok {
		_ = proto.WriteRelayLine(c, proto.RelayControlResp{OK: false, Error: "relay busy"})
		return
	}
	if err := proto.WriteRelayLine(c, proto.RelayControlResp{OK: true}); err != nil {
		d.relays.remove(slot.vni) // never leave an orphan slot behind
		return
	}
	d.startSpray(ctrl.TokenA, slot.peerACands)
	d.startSpray(ctrl.TokenB, slot.peerBCands)
}

// dialRelayTarget admits A's one-time punch token on B, answers the server,
// and starts B's 3-way Geneve bind with R. Once bound, R forwards A's
// end-to-end tunn-direct/3 QUIC handshake straight to B's virtual Geneve
// listener (d.relayLn).
func (s *innerServer) dialRelayTarget(c net.Conn, d *directLink, ctrl proto.RelayControl) {
	if ctrl.VNI == 0 || ctrl.VNI > proto.GeneveMaxVNI || ctrl.Token == "" || ctrl.PunchToken == "" {
		_ = proto.WriteRelayLine(c, proto.RelayControlResp{OK: false, Error: "bad target request"})
		return
	}
	d.tokens.add(ctrl.PunchToken)
	if err := proto.WriteRelayLine(c, proto.RelayControlResp{OK: true}); err != nil {
		return
	}
	go d.bindRelay(ctrl)
}

// serveConn runs one inner SSH connection on a relayed stream or a direct
// socket, tracking it so a revoked caller key closes it (setKeys).
func (s *innerServer) serveConn(c net.Conn) {
	defer c.Close()
	ac := newSSHActivityConn(c)
	sc, chans, reqs, err := ssh.NewServerConn(ac, s.cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	if !s.trackConn(sc) {
		return
	}
	s.mu.Lock()
	s.connActive[sc] = ac
	s.mu.Unlock()
	defer s.untrackConn(sc)
	cs := &connState{} // Bind the resumed session (if this conn is one) to the caller's key
	// fingerprint, so setKeys can revoke it — active or detached — when the
	// key is removed. A bare (non-resume) conn has no VirtualConn to bind.
	s.bindSSHResumeOwner(c, sc)
	go handleGlobalRequests(reqs)
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go newSession(s, sc, ch, cs).serve(creqs)
		case "direct-tcpip":
			go s.forward(nc, cs)
		default:
			_ = nc.Reject(ssh.Prohibited, "tunn: unsupported channel type")
		}
	}
}

// handleGlobalRequests answers the connection's global requests. OpenSSH
// success-replies to "keepalive@openssh.com"; strict clients that probe it
// (x/crypto/ssh SendRequest, VS Code Remote-SSH, paramiko) treat a failure
// reply as "unsupported", where ssh.DiscardRequests answered false to
// everything. This node serves no -R forwarding, so every other request is
// refused as before.
func handleGlobalRequests(reqs <-chan *ssh.Request) {
	for req := range reqs {
		if !req.WantReply {
			continue
		}
		_ = req.Reply(req.Type == "keepalive@openssh.com", nil)
	}
}

// directTCPIP is the RFC 4254 §7.2 channel payload.
type directTCPIP struct {
	Host     string
	Port     uint32
	OrigHost string
	OrigPort uint32
}

// forward serves `ssh -L`: only to loopback on the node. The node dials the
// port itself, so the target sees a local connection. It also serves the
// connection's control channel: direct-tcpip to tunn.ctrl:0 is intercepted
// before the loopback check and runs the JSON-lines protocol (ctrl.go).
func (s *innerServer) forward(nc ssh.NewChannel, cs *connState) {
	var d directTCPIP
	if err := ssh.Unmarshal(nc.ExtraData(), &d); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "tunn: bad direct-tcpip request")
		return
	}
	if d.Host == "tunn.ctrl" && d.Port == 0 {
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		serveCtrl(ch, cs)
		return
	}
	if !isLoopback(d.Host) {
		_ = nc.Reject(ssh.Prohibited, "tunn: forwarding is limited to loopback (127.0.0.1 / ::1 / localhost) on the node")
		return
	}
	port := int(d.Port)
	c, err := dialLoopback(d.Host, port)
	if err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "tunn: "+err.Error())
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		c.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(c, ch)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(ch, c)
	_ = ch.CloseWrite()
	<-done
	_ = ch.Close()
	_ = c.Close()
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// loopbackDialTimeout bounds ONE dial attempt. "localhost" may dial twice
// (v4 then v6), keeping the worst case at 2x this; a refused port fails
// immediately, so the common case pays nothing.
const loopbackDialTimeout = 2500 * time.Millisecond

// dialLoopback connects to the loopback target of an `ssh -L` request. Modern
// dev servers frequently bind only ::1 (Node 18+ prefers IPv6), so an explicit
// IP literal is dialed as-is and "localhost" probes IPv4 then IPv6 rather than
// hardcoding 127.0.0.1. isLoopback has already vetted the host.
func dialLoopback(host string, port int) (net.Conn, error) {
	p := strconv.Itoa(port)
	if host == "localhost" {
		c, err4 := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", p), loopbackDialTimeout)
		if err4 == nil {
			return c, nil
		}
		c, err6 := net.DialTimeout("tcp", net.JoinHostPort("::1", p), loopbackDialTimeout)
		if err6 == nil {
			return c, nil
		}
		return nil, fmt.Errorf("localhost:%d: 127.0.0.1: %v; [::1]: %v", port, err4, err6)
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil || !ip.IsLoopback() {
		// Unreachable: forward rejects a non-loopback host first.
		return nil, fmt.Errorf("not a loopback address: %q", host)
	}
	return net.DialTimeout("tcp", net.JoinHostPort(ip.String(), p), loopbackDialTimeout)
}

// loadOrCreateHostKey keeps a persistent ed25519 host key in the node's data
// dir ($data, e.g. ~/.local/share/tunn.sh/host_ed25519) so callers'
// known_hosts stay valid across reconnects — and survive clearing the state
// dir, which holds only runtime state.
func loadOrCreateHostKey(dir string) (ed25519.PrivateKey, error) {
	path := filepath.Join(dir, "host_ed25519")
	if b, err := os.ReadFile(path); err == nil {
		k, err := ssh.ParseRawPrivateKey(b)
		if err != nil {
			return nil, err
		}
		switch k := k.(type) {
		case *ed25519.PrivateKey:
			return *k, nil
		case ed25519.PrivateKey:
			return k, nil
		}
		return nil, fmt.Errorf("%s: not an ed25519 key", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "tunn host key")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	return priv, nil
}
