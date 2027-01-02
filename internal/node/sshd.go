package node

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/muxer"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/pkg/ext"
)

// directPrefaceTimeout bounds how long a StreamPunch or StreamRelay stream may
// take to send its request line before the node hangs up.
const directPrefaceTimeout = 5 * time.Second

// sshHandshakeTimeout bounds how long an inner SSH connection may take to
// complete its handshake (version exchange, key exchange, and auth) before the
// node closes it, so silent or wedged peers cannot hold connections or resume
// session slots indefinitely.
const sshHandshakeTimeout = 30 * time.Second

// controlPublisher coordinates the active relay control stream and coalesces
// candidate refreshes that occur while no control stream is installed (e.g.
// during the hello↔welcome RTT).
type controlPublisher struct {
	mu      sync.Mutex
	conn    *proto.Conn
	pending bool
}

// set installs c (or clears it when nil) and reports whether a deferred
// candidate publish must be flushed now.
func (p *controlPublisher) set(c *proto.Conn) (flush bool) {
	p.mu.Lock()
	p.conn = c
	flush = c != nil && p.pending
	if flush {
		p.pending = false
	}
	p.mu.Unlock()
	return flush
}

// takeForPublish returns the active control stream if one is installed;
// otherwise it records a pending publish so the next non-nil set flushes it.
func (p *controlPublisher) takeForPublish() *proto.Conn {
	p.mu.Lock()
	c := p.conn
	if c == nil {
		p.pending = true
		p.mu.Unlock()
		return nil
	}
	p.pending = false
	p.mu.Unlock()
	return c
}

// sshActivityConn wraps an inner SSH transport and records the last time it
// carried inbound bytes, so the server can tell a session that is actively in
// use from one that is merely held open.
type sshActivityConn struct {
	net.Conn
	mu      sync.Mutex
	last    time.Time
	resumed bool // a resumed session: the transport may detach while the entry lives
}

func newSSHActivityConn(c net.Conn) *sshActivityConn {
	return &sshActivityConn{Conn: c, last: time.Now(), resumed: listener.IsResumedConn(c)}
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

// inboundTrack holds live metadata for one active inbound SSH or Exit session.
type inboundTrack struct {
	id        string
	service   string // "ssh" | "exit"
	fp        string
	route     string
	startedAt time.Time
	updatedAt time.Time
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

	// direct is the node's direct-link listener (UDP/QUIC, STUN, mDNS, and
	// session-resume manager), set in Run. StreamPunch/StreamRelay/StreamSSHResume
	// streams are delegated to it.
	direct *listener.Listener

	// ctrl coordinates the active relay control stream for live candidate
	// refreshes triggered by direct's OnUpdate callback.
	ctrl controlPublisher

	// agents periodically samples muxer agent state and publishes TypeAgents
	// snapshots over the active control stream. Set in Run; nil in bare unit
	// tests.
	agents  *agentObserver
	extHost *ext.Host
	uplink  *UplinkHub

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

	// lastConnectedFallback records whether the most recent successful relay
	// handshake rode the :443 WebSocket fallback (including when Happy Eyeballs
	// auto mode chose :443), so Run preserves the working transport across
	// non-roam reconnects.
	lastConnectedFallback atomic.Bool

	mu       sync.RWMutex
	keys     map[string]bool               // ssh wire-format public keys
	fps      map[string]bool               // SHA256 fingerprints of authorized keys (for conn tracking)
	peerInfo map[string]proto.PeerIdentity // caller identity parsed from authorized_keys comments, keyed by fp
	room     string                        // node room ID (from config/env or relay TypeWelcome)

	// sshConns are the active inner SSH connections, keyed by the caller's key
	// fingerprint. The relay terminates *relayed* sessions on revocation, but a
	// direct (non-relay) session has no relay in its data path, so the node must
	// close it itself in setKeys — see §5d of the direct-connect PRD.
	sshConns map[*ssh.ServerConn]string

	// sshInbound and exitInbound track active inbound SSH and Exit sessions
	// in memory for GET /v1/status reporting.
	sshInbound  map[*ssh.ServerConn]*inboundTrack
	exitInbound map[*quic.Conn]*inboundTrack
	inboundSeq  atomic.Uint64

	// stateDir and cacheDir record the node's configured runtime directories
	// for direct-streamlocal path validation and standalone GET /v1/status.
	stateDir string
	cacheDir string

	// ptyMu guards ptySessions, the live set of interactive PTY shell sessions
	// used for O(1) tab dimension overlay and DELETE /v1/muxer/tabs/{id} close
	// guarding/retargeting. Leaf lock: never acquire session locks while held.
	ptyMu       sync.RWMutex
	ptySessions map[*session]struct{}

	// selfLive exposes this innerServer to the scoped direct-streamlocal HTTP
	// control mux (including in standalone `tunn connect -f` and unit tests).
	selfLive       *LiveState
	muxerProvider  func(ctx context.Context, q muxer.Query) *muxer.Provider
	controlMuxOnce sync.Once
	controlMux     *http.ServeMux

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

	// handshakeTimeout overrides sshHandshakeTimeout when > 0 (test seam).
	handshakeTimeout time.Duration

	// sftpDisconnectGrace overrides defaultSFTPDisconnectGrace when > 0 (test seam).
	sftpDisconnectGrace time.Duration

	// sftpHome overrides userHomeDir() for SFTP sessions when non-empty (test seam).
	sftpHome string

	// activeSFTP counts currently serving SFTP subsystem channels.
	activeSFTP atomic.Int64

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
	// upgrading is set while an upgrade attempt owns pendingBuild, so
	// concurrent welcomes or session teardowns cannot start two downloads.
	upgrading bool

	// upgradeRetryBackoffs overrides defaultUpgradeRetryBackoffs when non-nil
	// (test seam).
	upgradeRetryBackoffs []time.Duration

	// upgradeRetryAttempts counts consecutive failed download/exec attempts for
	// the currently armed pendingBuild. Reset on a new upgradeOnWelcome or once
	// pendingBuild clears.
	upgradeRetryAttempts int

	// upgradeRetryStop cancels the currently scheduled retry timer goroutine,
	// if any. Protected by s.mu.
	upgradeRetryStop context.CancelFunc

	// upgradeRetryGen is bumped whenever a retry timer is scheduled or
	// cancelled so a superseded timer goroutine exits without acting.
	upgradeRetryGen uint64

	// upgradeRetryPending is true while a failed upgrade is waiting out its
	// backoff delay, preventing quietWatch or session teardowns from bypassing
	// the backoff schedule.
	upgradeRetryPending bool

	// exitRegistry tracks live DirectALPNExit QUIC connections by caller SSH
	// key fingerprint so setKeys revocation immediately closes them.
	exitRegistry *exit.Registry

	// busyCheck optionally reports external host activity (e.g. unified daemon
	// Device Exit/proxy traffic) that should defer self-upgrade.
	busyCheck func() bool

	// ctx is the daemon lifecycle context, set in Run (nil in bare unit tests).
	ctx context.Context

	// now returns the current wall-clock time; nil defaults to time.Now.
	// Overridden only by tests that assert timestamp ordering/advancement.
	now func() time.Time

	// log narrates node-side events worth a line but with no other channel. nil
	// is silent, which is what the unit tests use. logMu serializes writes so
	// concurrent goroutines (welcome/deferred upgrades, candidate refreshes)
	// never race on an unsynchronized writer.
	logMu sync.Mutex
	log   io.Writer

	cfg *ssh.ServerConfig
}

func (s *innerServer) nowUTC() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// logf writes one node log line, or nothing when no log is wired.
func (s *innerServer) logf(format string, args ...any) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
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
		peerInfo:     map[string]proto.PeerIdentity{},
		sshConns:     map[*ssh.ServerConn]string{},
		sshInbound:   map[*ssh.ServerConn]*inboundTrack{},
		exitInbound:  map[*quic.Conn]*inboundTrack{},
		connActive:   map[*ssh.ServerConn]*sshActivityConn{},
		ptySessions:  map[*session]struct{}{},
		exitRegistry: exit.NewRegistry(),
		quietWindow:  defaultQuietWindow,
		quietCheck:   defaultQuietCheck}
	s.selfLive = &LiveState{srv: s}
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

// setRoom records the node's current room ID for identity headers injected on
// forwarded HTTP requests.
func (s *innerServer) setRoom(room string) {
	room = strings.TrimSpace(room)
	s.mu.Lock()
	s.room = room
	s.mu.Unlock()
}

// callerIdentity resolves the live identity tuple (name, room, key) for an
// authenticated caller fingerprint under s.mu.RLock(). Name prefers Node then
// Device (matching inbound session display naming) and is empty when unset;
// room is empty when the node has no room state yet.
func (s *innerServer) callerIdentity(fp string) (name, room, key string) {
	key = fp
	s.mu.RLock()
	id := s.peerInfo[fp]
	room = s.room
	s.mu.RUnlock()
	if id.Node != "" {
		name = id.Node
	} else if id.Device != "" {
		name = id.Device
	}
	return name, room, key
}

// setKeys replaces the authorized caller keys. Inner SSH connections of keys
// no longer authorized are closed at once: a revoked direct (non-relay) SSH
// session is terminated by the node, since no relay sits in its data path.
func (s *innerServer) setKeys(lines []string) {
	s.setKeysAndLiveCounts(lines, nil)
}

func (s *innerServer) setKeysWithLiveCounts(lines []string, liveCounts bool) {
	s.setKeysAndLiveCounts(lines, &liveCounts)
}

func (s *innerServer) setKeysAndLiveCounts(lines []string, liveCounts *bool) {
	keys := map[string]bool{}
	fps := map[string]bool{}
	peerInfo := map[string]proto.PeerIdentity{}
	recipients := map[string]proto.RecipientKey{}
	for _, l := range lines {
		pk, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(l))
		if err != nil {
			continue
		}
		fp := ssh.FingerprintSHA256(pk)
		keys[string(pk.Marshal())] = true
		fps[fp] = true
		id := proto.ParseAuthorizedKeyComment(comment)
		prev := peerInfo[fp]
		if id.Node != "" {
			prev.Node = id.Node
		}
		if id.Device != "" {
			prev.Device = id.Device
		}
		peerInfo[fp] = prev
		if rk, ok := parseRecipientKey(pk); ok {
			recipients[fp] = rk
		}
	}
	s.mu.Lock()
	prevFps := s.fps
	s.keys, s.fps, s.peerInfo = keys, fps, peerInfo
	var revoked []*ssh.ServerConn
	for sc, fp := range s.sshConns {
		if !fps[fp] {
			revoked = append(revoked, sc)
		}
	}
	exitRevoked := false
	for qc, tr := range s.exitInbound {
		if !fps[tr.fp] {
			delete(s.exitInbound, qc)
			exitRevoked = true
		}
	}
	s.mu.Unlock()
	s.agents.setRecipients(recipients)
	if liveCounts != nil {
		s.uplink.UpdateKeys(recipients, *liveCounts)
	} else {
		s.uplink.SetRecipients(recipients)
	}
	// Removing a previously authorized caller key invalidates every direct
	// (rung-3) TLS session ticket minted while it was authorized: rotating the
	// listener's ticket key makes the next ticket-only dial fail to resume and
	// be refused at once, so a revoked key's warm 0-RTT LAN path stops working
	// immediately rather than at ticket expiry.
	if removedKey(prevFps, fps) {
		s.direct.RotateTicketKey()
	}
	// A revoked key's resumed sessions must die whether they are active or
	// detached, so they cannot reattach during the grace TTL.
	for fp := range prevFps {
		if !fps[fp] {
			s.direct.CloseResumeByOwner(sshResumeOwner(fp))
		}
	}
	// A revoked key's live QUIC exit sessions must also be terminated at once.
	for fp := range prevFps {
		if !fps[fp] {
			s.exitRegistry.CloseByOwner(fp)
		}
	}
	for _, sc := range revoked {
		_ = sc.Close()
	}
	if exitRevoked {
		s.upgradeIfIdle()
	}
}

// parseRecipientKey extracts a typed E2EE DEK-wrapping recipient key from an
// authorized SSH public key (ssh-ed25519 or ecdsa-sha2-nistp256). Unsupported
// key types (e.g. RSA, P-384) return ok=false and are skipped for E2EE wraps.
func parseRecipientKey(pk ssh.PublicKey) (proto.RecipientKey, bool) {
	cpk, ok := pk.(ssh.CryptoPublicKey)
	if !ok {
		return proto.RecipientKey{}, false
	}
	switch pk.Type() {
	case ssh.KeyAlgoED25519:
		edPub, ok := cpk.CryptoPublicKey().(ed25519.PublicKey)
		if !ok || len(edPub) != ed25519.PublicKeySize {
			return proto.RecipientKey{}, false
		}
		return proto.Ed25519Recipient(edPub), true
	case ssh.KeyAlgoECDSA256:
		ecPub, ok := cpk.CryptoPublicKey().(*ecdsa.PublicKey)
		if !ok || ecPub == nil || ecPub.Curve != elliptic.P256() {
			return proto.RecipientKey{}, false
		}
		ecdhPub, err := ecPub.ECDH()
		if err != nil {
			return proto.RecipientKey{}, false
		}
		return proto.P256Recipient(ecdhPub), true
	default:
		return proto.RecipientKey{}, false
	}
}

// authExitConnWithRoute checks whether pubKeyWire / fp is currently authorized
// and, if so, registers conn in s.exitRegistry while still holding s.mu.
// Re-checking under s.mu eliminates the setKeys revocation TOCTOU window
// (mirroring trackConn for inner SSH connections).
func (s *innerServer) authExitConnWithRoute(pubKeyWire []byte, fp string, conn *quic.Conn, route string, onRevoke func()) bool {
	now := s.nowUTC()
	s.mu.Lock()
	if !s.keys[string(pubKeyWire)] || !s.fps[fp] {
		s.mu.Unlock()
		return false
	}
	s.exitRegistry.Register(fp, conn, onRevoke)
	if conn != nil {
		s.exitInbound[conn] = &inboundTrack{
			id:        fmt.Sprintf("exit-%d", s.inboundSeq.Add(1)),
			service:   "exit",
			fp:        fp,
			route:     route,
			startedAt: now,
			updatedAt: now,
		}
	}
	s.mu.Unlock()
	return true
}

func (s *innerServer) untrackExitConn(fp string, conn *quic.Conn) {
	s.exitRegistry.Unregister(fp, conn)
	s.mu.Lock()
	delete(s.exitInbound, conn)
	s.mu.Unlock()
	s.upgradeIfIdle()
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

// trackConnWithRoute registers an active inner SSH connection with the server
// (keyed by the caller's key fingerprint) and reports whether the key is still
// authorized. Re-checking under s.mu closes the TOCTOU window if setKeys
// revoked the key between PublicKeyCallback and trackConnWithRoute.
func (s *innerServer) trackConnWithRoute(sc *ssh.ServerConn, route string) bool {
	fp := ""
	if sc.Permissions != nil {
		fp = sc.Permissions.Extensions["fp"]
	}
	now := s.nowUTC()
	s.mu.Lock()
	if !s.fps[fp] {
		s.mu.Unlock()
		return false
	}
	s.sshConns[sc] = fp
	s.sshInbound[sc] = &inboundTrack{
		id:        fmt.Sprintf("ssh-%d", s.inboundSeq.Add(1)),
		service:   "ssh",
		fp:        fp,
		route:     route,
		startedAt: now,
		updatedAt: now,
	}
	s.mu.Unlock()
	return true
}

func (s *innerServer) updateSSHRoute(sc *ssh.ServerConn, route string) {
	if route == "" {
		return
	}
	s.mu.Lock()
	tr, ok := s.sshInbound[sc]
	if ok && tr.route != route {
		tr.route = route
		tr.updatedAt = s.nowUTC()
	}
	s.mu.Unlock()
}

// untrackConn deregisters a finished inner SSH connection and, if it was the
// last session, installs a deferred upgrade armed while the node was busy.
func (s *innerServer) untrackConn(sc *ssh.ServerConn) {
	s.mu.Lock()
	delete(s.sshConns, sc)
	delete(s.sshInbound, sc)
	delete(s.connActive, sc)
	s.mu.Unlock()
	s.upgradeIfIdle()
}

// inboundSessionsSnapshot builds a deterministic snapshot of all active
// inbound SSH and Exit sessions, sorted by StartedAt desc, Peer asc, ID asc.
func (s *innerServer) inboundSessionsSnapshot() []InboundSession {
	s.mu.RLock()
	total := len(s.sshInbound) + len(s.exitInbound)
	if total == 0 {
		s.mu.RUnlock()
		return nil
	}
	type item struct {
		rec       InboundSession
		startedAt time.Time
	}
	items := make([]item, 0, total)
	appendTrack := func(tr *inboundTrack) {
		id := s.peerInfo[tr.fp]
		device := ""
		if id.Node != "" && id.Device != "" {
			device = id.Device
		}
		items = append(items, item{
			rec: InboundSession{
				ID:        tr.id,
				Service:   tr.service,
				Peer:      id.DisplayName(tr.fp),
				PeerKind:  id.Kind(),
				Device:    device,
				FP:        tr.fp,
				Route:     tr.route,
				StartedAt: tr.startedAt.UTC().Format(time.RFC3339Nano),
				UpdatedAt: tr.updatedAt.UTC().Format(time.RFC3339Nano),
			},
			startedAt: tr.startedAt,
		})
	}
	for _, tr := range s.sshInbound {
		appendTrack(tr)
	}
	for _, tr := range s.exitInbound {
		appendTrack(tr)
	}
	s.mu.RUnlock()

	sort.Slice(items, func(i, j int) bool {
		if !items[i].startedAt.Equal(items[j].startedAt) {
			return items[i].startedAt.After(items[j].startedAt)
		}
		if items[i].rec.Peer != items[j].rec.Peer {
			return items[i].rec.Peer < items[j].rec.Peer
		}
		return items[i].rec.ID < items[j].rec.ID
	})
	out := make([]InboundSession, len(items))
	for i, it := range items {
		out[i] = it.rec
	}
	return out
}

// markConnected records a live relay connection in $state/daemon.json.
// Inbound sessions stay purely in memory and are served on GET /v1/status.
func (s *innerServer) markConnected(ls liveStatus) {
	if s.status == nil {
		return
	}
	s.status.connected(ls)
}

func (s *innerServer) registerPTYSession(sess *session) {
	if s == nil || sess == nil {
		return
	}
	s.ptyMu.Lock()
	if s.ptySessions == nil {
		s.ptySessions = map[*session]struct{}{}
	}
	s.ptySessions[sess] = struct{}{}
	s.ptyMu.Unlock()
}

func (s *innerServer) unregisterPTYSession(sess *session) {
	if s == nil || sess == nil {
		return
	}
	s.ptyMu.Lock()
	delete(s.ptySessions, sess)
	s.ptyMu.Unlock()
}

func (s *innerServer) snapshotPTYSessions() []*session {
	if s == nil {
		return nil
	}
	s.ptyMu.RLock()
	if len(s.ptySessions) == 0 {
		s.ptyMu.RUnlock()
		return nil
	}
	out := make([]*session, 0, len(s.ptySessions))
	for sess := range s.ptySessions {
		out = append(out, sess)
	}
	s.ptyMu.RUnlock()
	return out
}

// setControl records the active relay control stream (or clears it on
// disconnect) so a STUN-driven candidate change can be pushed without
// reconnecting. If a refresh happened while ctrl was nil (e.g. during the
// hello↔welcome RTT), it flushes immediately.
func (s *innerServer) setControl(c *proto.Conn) {
	if s.ctrl.set(c) {
		s.publishCandidates()
	}
}

// publishCandidates pushes the listener's current candidate set over the active
// control stream, if any. If called before the control stream is installed, it
// records a pending flush so setControl sends it once the handshake completes.
func (s *innerServer) publishCandidates() {
	if s.direct == nil {
		return
	}
	c := s.ctrl.takeForPublish()
	if c == nil {
		return
	}
	if err := c.Send(proto.Msg{
		Type:       proto.TypeCandidates,
		Candidates: s.direct.Candidates(),
		NAT:        s.direct.NATClass(),
	}); err != nil {
		s.logf("candidates refresh: %v", err)
	}
}

// exitHandler returns a listener.ExitHandler wiring exit.Server,
// authExitConnWithRoute, and exitRegistry.
func (s *innerServer) exitHandler(exitSrv *exit.Server) listener.ExitHandler {
	return listener.ExitHandlerFunc(func(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, pathKind string, onAuthSuccess func()) {
		hostPub, _ := s.hostPriv.Public().(ed25519.PublicKey)
		srv := exitSrv
		if srv == nil {
			srv = &exit.Server{}
		}
		route := listener.ClassifyRoute(pathKind, conn.RemoteAddr())
		srv.ServeConn(ctx, conn, stream0, exit.ServeOptions{
			PrefaceTimeout: directPrefaceTimeout,
			HostPub:        hostPub,
			AuthAndRegister: func(pubKeyWire []byte, fp string, c *quic.Conn, onRevoke func()) bool {
				return s.authExitConnWithRoute(pubKeyWire, fp, c, route, onRevoke)
			},
			Unregister:    s.untrackExitConn,
			OnAuthSuccess: onAuthSuccess,
			PathKind:      pathKind,
		})
	})
}

// sshResumeOwner is the SSH resume owner key for a caller fingerprint.
func sshResumeOwner(fp string) string { return "ssh:" + fp }

// bindSSHResumeOwner tags a resumed inner SSH session with its caller's key
// fingerprint, so a later setKeys that drops that key can close the logical
// session even after its transport detaches (CloseResumeByOwner). A non-resume
// conn is a no-op.
func (s *innerServer) bindSSHResumeOwner(c net.Conn, sc *ssh.ServerConn) {
	if s.direct == nil {
		return
	}
	fp := ""
	if sc.Permissions != nil {
		fp = sc.Permissions.Extensions["fp"]
	}
	if fp != "" {
		s.direct.AttachResumeOwner(c, sshResumeOwner(fp))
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
		s.serveConn(listener.WithRouteKind(c, "relay"))
	case proto.StreamSSHResume:
		// A resumed session: the caller wrote the resume magic first, so the
		// stream goes straight to the listener's resume manager (no sniff,
		// works at any RTT). When no listener is wired, fall back to bare sshd.
		rc := listener.WithRouteKind(c, "relay")
		if s.direct != nil {
			s.direct.ServeResume(rc)
		} else {
			s.serveConn(rc)
		}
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
	var req link.PunchReq
	if err := proto.ReadPunchLine(c, &req); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	resp := s.direct.HandlePunch(s.ctx, req)
	if resp.OK && resp.HostKey == "" {
		resp.HostKey = s.hostKeyString()
	}
	if err := proto.WritePunchLine(c, resp); err != nil {
		// The caller hung up: stop the spray for this token instead of letting
		// it keep probing for the rest of its duration.
		s.direct.StopSpray(req.Token)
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
	var ctrl link.RelayControl
	if err := proto.ReadRelayLine(c, &ctrl); err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	resp, cleanup := s.direct.HandleRelay(s.ctx, ctrl)
	if err := proto.WriteRelayLine(c, resp); err != nil {
		if cleanup != nil {
			cleanup()
		}
		return
	}
}

// serveConn runs one inner SSH connection on a relayed stream or a direct
// socket, tracking it so a revoked caller key closes it (setKeys).
func (s *innerServer) serveConn(c net.Conn) {
	defer c.Close()
	timeout := s.handshakeTimeout
	if timeout <= 0 {
		timeout = sshHandshakeTimeout
	}
	_ = c.SetDeadline(time.Now().Add(timeout))
	ac := newSSHActivityConn(c)
	sc, chans, reqs, err := ssh.NewServerConn(ac, s.cfg)
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	defer sc.Close()
	if !s.trackConnWithRoute(sc, listener.ConnRouteKind(c)) {
		return
	}
	s.mu.Lock()
	s.connActive[sc] = ac
	s.mu.Unlock()
	var chanWG sync.WaitGroup
	defer chanWG.Wait()
	defer s.untrackConn(sc)
	listener.OnConnRouteChange(c, func(newRoute string) {
		s.updateSSHRoute(sc, newRoute)
	})
	defer listener.OnConnRouteChange(c, nil)
	if r := listener.ConnRouteKind(c); r != "" {
		s.updateSSHRoute(sc, r)
	}
	fp := ""
	if sc.Permissions != nil {
		fp = sc.Permissions.Extensions["fp"]
	}
	cs := newConnState(fp)
	if obs := findTransportObserver(c); obs != nil {
		// Start pessimistic before registering: VirtualConn.OnTransport calls
		// back synchronously with true if a transport is already up, so we
		// cannot miss a detach between NewServerConn and registration.
		cs.setTransport(false)
		obs.OnTransport(cs.setTransport)
		defer obs.OnTransport(nil)
	}
	// Bind the resumed session (if this conn is one) to the caller's key
	// fingerprint, so setKeys can revoke it — active or detached — when the
	// key is removed. A bare (non-resume) conn has no VirtualConn to bind.
	s.bindSSHResumeOwner(c, sc)
	chanWG.Add(1)
	go func() {
		defer chanWG.Done()
		handleGlobalRequests(reqs)
	}()
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			chanWG.Add(1)
			go func() {
				defer chanWG.Done()
				newSession(s, sc, ch, cs).serve(creqs)
			}()
		case "direct-tcpip":
			go s.forward(nc, cs)
		case "direct-streamlocal@openssh.com":
			go s.forwardStreamLocal(nc, cs)
		default:
			_ = nc.Reject(ssh.Prohibited, "tunn: unsupported channel type")
		}
	}
}

type transportObserver interface {
	OnTransport(func(up bool))
}

func findTransportObserver(c net.Conn) transportObserver {
	for c != nil {
		if obs, ok := c.(transportObserver); ok {
			return obs
		}
		if u, ok := c.(interface{ Unwrap() net.Conn }); ok {
			c = u.Unwrap()
			continue
		}
		break
	}
	return nil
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

// connState holds per-SSH-connection identity and SFTP disconnect-watch state.
type connState struct {
	mu               sync.Mutex
	fp               string // authenticated caller key fingerprint (SHA256:...); immutable after creation
	transportTracked bool
	transportUp      bool
	sftps            map[*sftpDisconnectWatch]struct{}
}

func newConnState(fp string) *connState {
	return &connState{fp: fp, transportUp: true}
}

func (c *connState) setTransport(up bool) {
	c.mu.Lock()
	c.transportTracked = true
	c.transportUp = up
	for w := range c.sftps {
		w.onTransport(up)
	}
	c.mu.Unlock()
}

func (c *connState) registerSFTP(w *sftpDisconnectWatch) {
	c.mu.Lock()
	if c.sftps == nil {
		c.sftps = map[*sftpDisconnectWatch]struct{}{}
	}
	c.sftps[w] = struct{}{}
	if c.transportTracked && !c.transportUp {
		w.onTransport(false)
	}
	c.mu.Unlock()
}

func (c *connState) unregisterSFTP(w *sftpDisconnectWatch) {
	c.mu.Lock()
	delete(c.sftps, w)
	w.stop()
	c.mu.Unlock()
}

// directStreamLocal is the OpenSSH PROTOCOL §2.4 channel payload for
// direct-streamlocal@openssh.com.
type directStreamLocal struct {
	SocketPath   string
	Reserved     string
	ReservedPort uint32
}

func (s *innerServer) allowStreamLocalSocket(socketPath string) bool {
	if socketPath == "daemon.sock" {
		return true
	}
	if s.stateDir == "" || socketPath == "" {
		return false
	}
	return filepath.Clean(socketPath) == filepath.Clean(filepath.Join(s.stateDir, "daemon.sock"))
}

type sshCallerFPKey struct{}

func withSSHCallerFP(ctx context.Context, fp string) context.Context {
	return context.WithValue(ctx, sshCallerFPKey{}, fp)
}

func sshCallerFP(ctx context.Context) string {
	fp, _ := ctx.Value(sshCallerFPKey{}).(string)
	return fp
}

func stripXTunnConnectionTokens(h http.Header) {
	for _, hdr := range []string{"Connection", "Trailer"} {
		vals := h.Values(hdr)
		if len(vals) == 0 {
			continue
		}
		var kept []string
		for _, v := range vals {
			var parts []string
			for _, tok := range strings.Split(v, ",") {
				t := strings.TrimSpace(tok)
				if t == "" {
					continue
				}
				if len(t) >= len("x-tunn-") && strings.EqualFold(t[:len("x-tunn-")], "x-tunn-") {
					continue
				}
				parts = append(parts, t)
			}
			if len(parts) > 0 {
				kept = append(kept, strings.Join(parts, ", "))
			}
		}
		if len(kept) == 0 {
			h.Del(hdr)
		} else {
			h[http.CanonicalHeaderKey(hdr)] = kept
		}
	}
}

func (s *innerServer) controlHandler() http.Handler {
	s.controlMuxOnce.Do(func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/status", s.handleControlStatus)
		mux.HandleFunc("/ext/", s.handleControlExt)
		mux.HandleFunc("/v1/", func(w http.ResponseWriter, _ *http.Request) {
			writeControlJSONError(w, http.StatusForbidden, "forbidden: only allowed over local daemon.sock")
		})
		s.controlMux = mux
	})
	return s.controlMux
}

func (s *innerServer) handleControlExt(w http.ResponseWriter, r *http.Request) {
	if s.extHost == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"extension host unavailable","code":"ext_unavailable"}`)
		return
	}
	httprewrite.StripXTunn(r)
	stripXTunnConnectionTokens(r.Header)
	if fp := sshCallerFP(r.Context()); fp != "" {
		name, room, key := s.callerIdentity(fp)
		if key != "" {
			r.Header.Set("X-Tunn-Key", key)
		}
		if name != "" {
			r.Header.Set("X-Tunn-Name", name)
		}
		if room != "" {
			r.Header.Set("X-Tunn-Room", room)
		}
	}
	s.extHost.ServeExt(w, r)
}

func (s *innerServer) handleControlStatus(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodGet, "status API") {
		return
	}
	st, _ := s.selfLive.BuildStatus(Config{
		StateDir: s.stateDir,
		CacheDir: s.cacheDir,
	})
	writeControlJSON(w, http.StatusOK, &st)
}

func (s *innerServer) forwardStreamLocal(nc ssh.NewChannel, cs *connState) {
	var d directStreamLocal
	if err := ssh.Unmarshal(nc.ExtraData(), &d); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "tunn: bad direct-streamlocal request")
		return
	}
	if !s.allowStreamLocalSocket(d.SocketPath) {
		_ = nc.Reject(ssh.Prohibited, "tunn: direct-streamlocal is restricted to daemon.sock")
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	var fp string
	if cs != nil {
		fp = cs.fp
	}
	s.serveControlHTTP(ch, fp)
}

func (s *innerServer) serveControlHTTP(ch ssh.Channel, fp string) {
	cc := newChannelConn(ch, nil)
	defer func() {
		_ = cc.Close()
		<-cc.readDone
	}()

	srv := &http.Server{
		Handler:           WithUnixSocketContext(s.controlHandler()),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context {
			base := context.Background()
			if s.ctx != nil {
				base = s.ctx
			}
			return withSSHCallerFP(base, fp)
		},
	}

	ln := newSingleConnListener(cc, cc.closed)
	_ = srv.Serve(ln)
}

// forward serves `ssh -L`: only to loopback on the node. The node dials the
// port itself, so the target sees a local connection.
func (s *innerServer) forward(nc ssh.NewChannel, cs *connState) {
	var d directTCPIP
	if err := ssh.Unmarshal(nc.ExtraData(), &d); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "tunn: bad direct-tcpip request")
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
	var fp string
	if cs != nil {
		fp = cs.fp
	}
	s.forwardConn(ch, c, d.Host, port, fp)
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
	return dialLoopbackContext(context.Background(), host, port)
}

func dialLoopbackContext(ctx context.Context, host string, port int) (net.Conn, error) {
	p := strconv.Itoa(port)
	d := net.Dialer{Timeout: loopbackDialTimeout}
	if host == "localhost" {
		c, err4 := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", p))
		if err4 == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c, err6 := d.DialContext(ctx, "tcp", net.JoinHostPort("::1", p))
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
	return d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), p))
}

// HostKeyPath returns the path to the node's persistent ed25519 host key
// (<dataDir>/host_ed25519), or "" when dataDir is empty.
func HostKeyPath(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	return filepath.Join(dataDir, "host_ed25519")
}

// EnsureHostKey loads or generates the node's persistent ed25519 host key at
// <dataDir>/host_ed25519 (mode 0600 OpenSSH private key PEM) and returns its
// path, private key, and SSH public key.
func EnsureHostKey(dataDir string) (path string, priv ed25519.PrivateKey, pub ssh.PublicKey, err error) {
	path = HostKeyPath(dataDir)
	if path == "" {
		return "", nil, nil, errors.New("host key: empty data dir")
	}
	priv, err = loadOrCreateHostKey(dataDir)
	if err != nil {
		return "", nil, nil, err
	}
	pub, err = ssh.NewPublicKey(priv.Public())
	if err != nil {
		return "", nil, nil, err
	}
	return path, priv, pub, nil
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
	if err := atomicfile.Write(path, "host_ed25519.*.tmp", pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	return priv, nil
}
