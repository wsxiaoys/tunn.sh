package node

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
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
	"time"

	"github.com/flynn/noise"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/pushbox"
	"tunn.sh/internal/resume"
	"tunn.sh/internal/webnoise"
)

// innerServer is the embedded SSH server terminating callers' end-to-end
// encrypted sessions. Only keys pushed by tunn.sh for this node may
// authenticate (devices, plus the other nodes if this one is reachable).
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

	// watch is the process-wide netmon change stream Run installs, so runOnce
	// can probe a live relay tunnel on a local network change (a sleep/wake or
	// a Wi-Fi switch) and reconnect at once. nil in a bare unit-test server,
	// where there is nothing to watch.
	watch <-chan netmon.Change

	// status is the runtime status writer backing $state/daemon.json, set in
	// Run once the daemon lock is held (nil in a bare unit-test server, so
	// handshake simply records nothing).
	status *statusWriter

	noise noise.DHKey // host key in X25519 form: Noise responder static (web terminals)

	mu    sync.RWMutex
	keys  map[string]bool   // ssh wire-format public keys
	fps   map[string]bool   // SHA256 fingerprints of authorized keys (for conn tracking)
	xkeys map[[32]byte]bool // the ed25519 ones in X25519 form (web terminals)
	webs  map[*webSession]bool

	// sshConns are the active inner SSH connections, keyed by the caller's key
	// fingerprint. The relay terminates *relayed* sessions on revocation, but a
	// direct (non-relay) session has no relay in its data path, so the node must
	// close it itself in setKeys — see §5d of the direct-connect PRD.
	sshConns map[*ssh.ServerConn]string

	// pendingBuild and pendingCfg are the deferred self-upgrade: the build the
	// server advertised as newer in a welcome that arrived while the node was
	// busy (a live SSH or web session, or a resumable one). upgradeIfIdle
	// installs it once the last session ends, so a skipped upgrade is retried at
	// the end of that session instead of waiting for the next relay reconnect.
	// pendingCfg is valid only while pendingBuild != "".
	pendingBuild string
	pendingCfg   Config
	// upgrading is set while a deferred upgrade goroutine owns pendingBuild, so
	// two session teardowns cannot start the same download twice.
	upgrading bool

	// resume and webResume are the ET-style session-resume managers: resume
	// carries inner SSH sessions (shared by the relayed StreamSSH leg and the
	// direct QUIC leg), webResume carries web terminals. Both are nil until
	// enableResume (Run calls it; a bare unit-test server may leave them nil,
	// which simply disables resume). They live for the process, not one relay
	// connection, so a session survives a relay reconnect.
	resume    *resume.Manager
	webResume *resume.Manager

	// push tracks offline push registrations, liveness heartbeats, and agent
	// transitions across the node's lifetime (surviving client disconnects so
	// backgrounded iOS devices still get alerted).
	push *pushManager

	// log narrates node-side events worth a line but with no other channel —
	// today, a refused web-terminal handshake (an unauthorized browser key, or
	// one the node has not yet learned after it was just authorized). nil is
	// silent, which is what the unit tests use.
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
	nk, err := webnoise.Keypair(hostKey)
	if err != nil {
		panic(err)
	}
	s := &innerServer{hostKey: signer, hostPriv: hostKey, noise: nk, shell: shell,
		keys: map[string]bool{}, fps: map[string]bool{}, xkeys: map[[32]byte]bool{},
		webs: map[*webSession]bool{}, sshConns: map[*ssh.ServerConn]string{}}
	s.push = newPushManager(s.logf)
	s.cfg = &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-tunn.sh-node",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.RLock()
			ok := s.keys[string(key.Marshal())]
			s.mu.RUnlock()
			if !ok {
				return nil, errors.New("key not authorized for this node")
			}
			ext := map[string]string{
				"fp": ssh.FingerprintSHA256(key),
			}
			if xpub, err := pushbox.X25519PublicFromSSHKey(key); err == nil {
				ext["x25519"] = hex.EncodeToString(xpub[:])
			}
			return &ssh.Permissions{Extensions: ext}, nil
		},
	}
	s.cfg.AddHostKey(signer)
	return s
}

// setKeys replaces the authorized caller keys. Web terminals and inner SSH
// connections of keys no longer authorized are closed at once: a revoked
// browser loses its shells, and a revoked direct (non-relay) SSH session is
// terminated by the node, since no relay sits in its data path.
func (s *innerServer) setKeys(lines []string) {
	keys := map[string]bool{}
	xkeys := map[[32]byte]bool{}
	fps := map[string]bool{}
	for _, l := range lines {
		pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(l))
		if err != nil {
			continue
		}
		keys[string(pk.Marshal())] = true
		fps[ssh.FingerprintSHA256(pk)] = true
		if x, err := webnoise.X25519FromSSH(pk); err == nil {
			xkeys[[32]byte(x)] = true
		}
	}
	s.mu.Lock()
	prevFps, prevXkeys := s.fps, s.xkeys
	s.keys, s.fps, s.xkeys = keys, fps, xkeys
	var gone []*webSession
	for w := range s.webs {
		if !xkeys[w.peer] {
			gone = append(gone, w)
		}
	}
	var revoked []*ssh.ServerConn
	for sc, fp := range s.sshConns {
		if !fps[fp] {
			revoked = append(revoked, sc)
		}
	}
	s.mu.Unlock()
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
	// A revoked key's resumed sessions (SSH and web) must die whether they are
	// active or detached, so they cannot reattach during the grace TTL.
	s.revokeResume(prevFps, fps, prevXkeys, xkeys)
	if s.push != nil {
		s.push.revokeMissing(fps)
	}
	for _, w := range gone {
		w.close()
	}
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
	s.mu.Unlock()
	s.upgradeIfIdle()
}

// idle reports whether the node is serving no sessions: no live inner SSH
// connection, no web terminal, and no resumable session (active or detached).
// Self-upgrade re-execs only when idle, so a live or resumable session is never
// dropped mid-flight by replacing the process image under it.
func (s *innerServer) idle() bool {
	s.mu.RLock()
	busy := len(s.sshConns) > 0 || len(s.webs) > 0
	s.mu.RUnlock()
	if busy {
		return false
	}
	if s.resume != nil && s.resume.SessionCount() > 0 {
		return false
	}
	if s.webResume != nil && s.webResume.SessionCount() > 0 {
		return false
	}
	return true
}

// upgradeIfIdle installs a deferred upgrade once the node has gone idle. It is
// called after every session teardown (untrackConn, endWeb, a revoked key's
// close), so a build the server advertised while the node was busy is installed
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
		// A session is still live (or resumable): leave the build armed and let
		// its own teardown trigger the next attempt.
		s.mu.Lock()
		s.upgrading = false
		s.mu.Unlock()
		return
	}
	go s.runUpgrade(cfg, build)
}

// runUpgrade downloads and installs build, then re-execs — unless a session
// opened while the download was in flight, in which case the re-exec is skipped
// and the build stays armed for the next teardown. A download that fails clears
// the pending build and logs why: it is retried on the next connect or the next
// advertised build, never in a spin loop.
func (s *innerServer) runUpgrade(cfg Config, build string) {
	err := upgrade(cfg, build, func() bool { return !s.idle() })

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
	case proto.StreamWeb:
		// A resumed web terminal writes the resume magic first; an existing
		// browser without the preface (Noise message 1) also speaks first.
		// Both are routed by one bounded peek with the full handshake
		// deadline, so neither is misrouted on a high-latency link.
		s.serveMaybeResumeWeb(c)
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

// armRelaySlot installs R's pairing slot for a caller ↔ target pair and answers
// the server. It refuses a malformed token pair and a full slot table ("relay
// busy"). Once armed, it sprays punch probes at each peer so R's NAT opens
// toward both; the actual legs then arrive as QUIC dials (handleQUIC).
func (s *innerServer) armRelaySlot(c net.Conn, d *directLink, ctrl proto.RelayControl) {
	slot, ok := d.relays.install(ctrl.TokenA, ctrl.TokenB,
		usableCandidates(ctrl.PeerACands), usableCandidates(ctrl.PeerBCands))
	if !ok {
		_ = proto.WriteRelayLine(c, proto.RelayControlResp{OK: false, Error: "relay busy"})
		return
	}
	if err := proto.WriteRelayLine(c, proto.RelayControlResp{OK: true}); err != nil {
		d.relays.complete(slot) // never leave an orphan slot behind
		return
	}
	d.startSpray(ctrl.TokenA, slot.peerACands)
	d.startSpray(ctrl.TokenB, slot.peerBCands)
}

// dialRelayTarget answers the server and starts B's outbound dial to R. The
// answer is written first (the server only waits for the confirmation), then the
// dial race runs in its own goroutine for the life of the relayed session.
func (s *innerServer) dialRelayTarget(c net.Conn, d *directLink, ctrl proto.RelayControl) {
	if ctrl.Token == "" || ctrl.RelayHostKey == "" {
		_ = proto.WriteRelayLine(c, proto.RelayControlResp{OK: false, Error: "bad target request"})
		return
	}
	if _, err := parseEd25519HostKey(ctrl.RelayHostKey); err != nil {
		_ = proto.WriteRelayLine(c, proto.RelayControlResp{OK: false, Error: "bad relay host key"})
		return
	}
	if err := proto.WriteRelayLine(c, proto.RelayControlResp{OK: true}); err != nil {
		return
	}
	go d.dialRelay(ctrl)
}

// serveConn runs one inner SSH connection on a relayed stream or a direct
// socket, tracking it so a revoked caller key closes it (setKeys).
func (s *innerServer) serveConn(c net.Conn) {
	defer c.Close()
	sc, chans, reqs, err := ssh.NewServerConn(c, s.cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	if !s.trackConn(sc) {
		return
	}
	defer s.untrackConn(sc)
	cs := &connState{srv: s}
	if sc.Permissions != nil {
		cs.callerFP = sc.Permissions.Extensions["fp"]
		if raw, err := hex.DecodeString(sc.Permissions.Extensions["x25519"]); err == nil && len(raw) == 32 {
			copy(cs.callerX25519[:], raw)
		}
	}
	// Bind the resumed session (if this conn is one) to the caller's key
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
		cs.serveCtrl(ch)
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
// known_hosts (and browsers' pinned keys) stay valid across reconnects — and
// survive clearing the state dir, which holds only runtime state.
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
