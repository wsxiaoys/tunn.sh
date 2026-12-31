// Package mesh tracks online nodes and keeps them consistent with the room
// store: it registers node tunnels, resolves `ssh -J` targets, blindly relays
// inner SSH connections, and pushes authorized-key changes to nodes.
//
// All access policy lives in Allowed; both enforcement points (Resolve on
// the outer hop, CallerKeys on the node's inner SSH server) derive from it.
package mesh

import (
	"container/list"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/metrics"
	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// Errors returned when resolving targets.
var (
	ErrDenied         = errors.New(link.ErrDenied)
	ErrRestricted     = fmt.Errorf("%w: node is restricted", ErrDenied)
	ErrBadTarget      = errors.New("unknown target: use ssh -J tunn.sh <name>, or ssh <name>.tunn; install the ssh config block once with `ssh tunn.sh install | sh`")
	ErrUnknownNode    = errors.New("unknown node")
	ErrOffline        = errors.New("node is offline")
	ErrNotNodeKey     = errors.New("this key is not authorized as a node")
	ErrNoLongerNode   = errors.New("this key is no longer a node")
	ErrRoomClosed     = errors.New("room closed")
	ErrMemberRevoke   = errors.New("key revoked")
	ErrNodeExpired    = errors.New("node registration expired")
	ErrUnsupported    = errors.New("unsupported")
	ErrTooManyStreams = errors.New("node has too many concurrent streams")
)

// unreadable logs a failed store read and returns store.ErrUnavailable, the
// error a caller is told: the detail (it names the Redis address) stays in
// the log.
func unreadable(err error) error {
	slog.Warn("mesh store read failed", "err", err)
	return store.ErrUnavailable
}

// Node is one online node.
type Node struct {
	Room     string
	Key      string // member key the tunnel authenticated with
	HostKey  string
	Platform string // "linux/amd64"
	Shell    string
	Client   *proto.ClientBuild // client build the node reported in its hello (nil if omitted)
	Kinds    []string           // stream kinds the node serves ("ssh", "web", "punch")
	// PublicIP is the node's observed TCP source IP at this edge, from the
	// node tunnel's RemoteAddr. It is what lets a peer-relay pick detect two
	// co-located nodes behind disjoint private subnets (a sandbox/VM and its
	// host) even when neither's srflx survives symmetric-NAT filtering. "" when
	// unknown (an old caller path, or a test).
	PublicIP string
	// cands are the node's direct-link candidates (ip:port), sanitized from
	// its hello and hot-updated when it sends a "candidates" control message.
	// Held behind a pointer so a resolve on another goroutine reads them
	// without a data race; nil until the first hello candidates are stored.
	cands atomic.Pointer[[]link.Candidate]
	// nat is the node's NAT classification (internal/x/stun taxonomy), from its
	// hello and refreshed on a "candidates" control message. Behind a pointer
	// for the same reason as cands; nil until the first hello.
	nat atomic.Pointer[string]
	// note is the node's normalized frontmatter description from its local
	// NOTES.md, from its hello and refreshed on a "note" control message.
	note    atomic.Pointer[string]
	Since   time.Time
	roomRev atomic.Uint64 // room revision that admitted this node (0 when unversioned)

	sess *yamux.Session
	ctrl *proto.Conn

	ctrlMu   sync.Mutex
	welcomed bool
	keysRev  uint64 // highest room rev pushed via TypeWelcome/TypeKeys (0 when unversioned)
	pending  []pendingCtrlMsg

	bytesIn     atomic.Int64 // caller → node
	bytesOut    atomic.Int64 // node → caller
	streams     atomic.Int64 // live relayed connections
	dataStreams atomic.Int64 // live data streams (StreamSSH / StreamSSHResume)

	limOnce  sync.Once
	lim      *rate.Limiter // shared per-node rate limiter for data streams
	limSlice int           // max bytes covered by one WaitN on lim
}

// NodeInfo is a read-only snapshot of a Node.
//
// EdgeID and Region identify the edge that holds the node's tunnel — where
// the node is homed in the edge network, not where the machine is. Both are
// "" on a local (single-edge) mesh, and Region is "" on an edge that was
// given none; a display omits an empty one.
type NodeInfo struct {
	Name, Key, HostKey, Platform, Shell string
	Kinds                               []string // stream kinds served
	// NAT is the node's NAT classification (internal/x/stun taxonomy), "" when it
	// reported none (an old node, or before its first gather).
	NAT string
	// Note is the node's normalized frontmatter description from its local
	// NOTES.md ("" when absent).
	Note string
	// Client is the client build the node reported in its hello, or nil when
	// it reported none (an old node). Its verdict against the build the fleet
	// serves is computed at RENDER time from Platform, never stored here: the
	// served sha256 is a fleet constant for a (release, platform).
	Client            *proto.ClientBuild
	Since             time.Time
	BytesIn, BytesOut int64
	Streams           int64
	EdgeID, Region    string
}

// info snapshots n.
func (n *Node) info(name string) NodeInfo {
	return NodeInfo{
		Name: name, Key: n.Key, HostKey: n.HostKey, Platform: n.Platform, Shell: n.Shell,
		Kinds: n.Kinds, NAT: n.NAT(), Note: n.Note(), Client: n.Client.Clone(), Since: n.Since,
		BytesIn: n.bytesIn.Load(), BytesOut: n.bytesOut.Load(), Streams: n.streams.Load(),
	}
}

// Note returns the node's last reported frontmatter description ("" when
// absent). Safe to call while the node hot-updates it.
func (n *Node) Note() string {
	if p := n.note.Load(); p != nil {
		return *p
	}
	return ""
}

// setNote records the node's normalized description.
func (n *Node) setNote(note string) { n.note.Store(&note) }

// NAT returns the node's last reported NAT classification ("" when it reported
// none). Safe to call while the node hot-updates it.
func (n *Node) NAT() string {
	if p := n.nat.Load(); p != nil {
		return *p
	}
	return ""
}

// setNAT records the node's NAT classification.
func (n *Node) setNAT(class string) { n.nat.Store(&class) }

// Candidates returns the node's current direct-link candidates (ip:port),
// sanitized. It is safe to call while the node hot-updates them (a live
// "candidates" control message).
func (n *Node) Candidates() []link.Candidate {
	if p := n.cands.Load(); p != nil {
		return *p
	}
	return nil
}

// setCandidates replaces the node's candidates with the sanitized set c.
func (n *Node) setCandidates(c []link.Candidate) { n.cands.Store(&c) }

type pendingCtrlMsg struct {
	msg proto.Msg
	rev uint64
}

// pushWelcome sends the initial TypeWelcome message and flushes any control
// messages queued while the node was registered before its welcome went out.
// rev is the room revision snapshot used to build m (0 when unversioned);
// queued TypeKeys messages from strictly older revisions are skipped.
func (n *Node) pushWelcome(m proto.Msg, rev uint64) error {
	n.ctrlMu.Lock()
	defer n.ctrlMu.Unlock()
	if rev > n.keysRev {
		n.keysRev = rev
	}
	if err := n.ctrl.Send(m); err != nil {
		return err
	}
	n.welcomed = true
	for _, p := range n.pending {
		if p.msg.Type == proto.TypeKeys && p.rev > 0 && p.rev < n.keysRev {
			continue
		}
		if p.msg.Type == proto.TypeKeys && p.rev > n.keysRev {
			n.keysRev = p.rev
		}
		_ = n.ctrl.Send(p.msg)
	}
	n.pending = nil
	return nil
}

// control sends a control message to the node, queuing it behind TypeWelcome
// if the welcome has not yet been written.
func (n *Node) control(m proto.Msg) {
	n.controlRev(m, 0)
}

// controlRev sends a control message tagged with room revision rev. For
// TypeKeys messages, strictly older revisions than already sent/queued are
// dropped so a delayed syncKeys cannot overwrite fresher authorized keys.
func (n *Node) controlRev(m proto.Msg, rev uint64) {
	n.ctrlMu.Lock()
	if m.Type == proto.TypeKeys && rev > 0 {
		if rev < n.keysRev {
			n.ctrlMu.Unlock()
			return
		}
		n.keysRev = rev
	}
	if !n.welcomed {
		n.pending = append(n.pending, pendingCtrlMsg{msg: m, rev: rev})
		n.ctrlMu.Unlock()
		return
	}
	n.ctrlMu.Unlock()
	_ = n.ctrl.Send(m)
}

func (n *Node) kick(reason string) {
	n.control(proto.Msg{Type: proto.TypeError, Error: reason})
	// Give the message a moment to flush before tearing down the session.
	time.AfterFunc(200*time.Millisecond, func() { _ = n.sess.Close() })
}

// Mesh is the in-memory registry of online nodes on top of a Store.
type Mesh struct {
	Store store.Store

	// ClientSum, when set, names the sha256 of the tunn client the server
	// serves for a platform. It is put in a node's welcome so the node can
	// replace itself when the server publishes a newer build. Nil (e.g. in
	// tests and non-server uses) simply omits Build from the welcome.
	ClientSum func(platform string) (string, bool)

	// ClientDownloadURL, when set, returns the HTTPS download URL for the
	// tunn client for a platform (e.g. a GitHub Release asset). Included in
	// a node's welcome alongside Build so the node self-updates over HTTPS.
	ClientDownloadURL func(platform string) string

	// Push, when set, dispatches sealed TypeAlert and TypeAlertDismiss frames
	// to registered paired apps. Nil disables push fan-out (e.g. when APNs/FCM
	// env is unset).
	Push *push.Sender

	// NodeRate caps each node's relayed data streams (StreamSSH and
	// StreamSSHResume), all sharing one token bucket on the node (both
	// directions together), in bytes per second once NodeBurst bytes are
	// spent; 0 = no limit. Signaling and diagnostic streams are never shaped.
	NodeRate, NodeBurst int

	// Metrics, when set, records relay byte counters, active relay streams, and
	// rate-limiter throttle events. Nil disables metrics with zero overhead.
	Metrics *metrics.Metrics

	nodes  nodeDirectory // online node tunnels
	events eventBus      // change fanout (for UIs)
	// peers dials the edges holding the nodes this edge does not; nil without
	// an inter-edge address, and then such a node is
	// offline here.
	peers *interedge.Pool
	// splicedOut counts the live caller streams this edge relays to nodes
	// other edges hold: Stream.Relay of a spliced Stream. They count on the
	// holding edge's Node, not on any node here.
	splicedOut atomic.Int64
	// held counts the node tunnels registered here and not yet unregistered:
	// a node leaves it only once its lease is removed.
	held atomic.Int64
	// edgeID and region identify this edge on the nodes it holds (NodeInfo);
	// "" on a local mesh.
	edgeID, region string

	// roomChangedMu guards appending to roomChanged; notifyRoomChanged reads
	// the atomic slice snapshot lock-free so callbacks can run without holding
	// any lock.
	roomChangedMu  sync.Mutex
	roomChanged    atomic.Pointer[[]func(roomID string)]
	exposeRevokeMu sync.Mutex
	exposeRevoke   atomic.Pointer[[]func(hostLabel, ownerToken, by string)]
	// liveObserver is the hook SetLiveObserver registers; nil until then.
	liveObserver atomic.Pointer[LiveObserver]
	// signalHandler is the hook SetSignalHandler registers; nil until then.
	signalHandler atomic.Pointer[SignalHandler]

	// reconcile dispatches a peer's room.changed (reconcileRoom +
	// notifyRoomChanged) off the event subscription's read goroutine; nil on
	// a local (single-edge) mesh, which has no cross-edge events to apply.
	reconcile *roomReconciler

	mu      sync.Mutex
	ssh     map[string]int           // member key → open SSH connections
	seen    map[string]*list.Element // member key → *seenEntry in seenLRU
	seenLRU *list.List               // most-recently-active at front
	maxSeen int                      // cap on len(seen); <= 0 uses defaultMaxSeen
}

// New returns a Mesh backed by st.
func New(st store.Store) *Mesh {
	return &Mesh{
		Store:   st,
		nodes:   newLocalDirectory(true),
		events:  &localBus{},
		ssh:     map[string]int{},
		seen:    map[string]*list.Element{},
		seenLRU: list.New(),
	}
}

// SignalHandler serves a client-initiated StreamSignal yamux stream for a
// non-restricted node authenticated with key and observed source publicIP.
type SignalHandler func(ctx context.Context, key, ip string, stream io.ReadWriteCloser)

// SetSignalHandler registers fn to handle client-initiated StreamSignal
// streams on non-restricted node tunnels. Passing nil disables it.
func (m *Mesh) SetSignalHandler(fn SignalHandler) {
	if m == nil {
		return
	}
	if fn == nil {
		m.signalHandler.Store(nil)
		return
	}
	m.signalHandler.Store(&fn)
}

func (m *Mesh) getSignalHandler() SignalHandler {
	if m == nil {
		return nil
	}
	if p := m.signalHandler.Load(); p != nil {
		return *p
	}
	return nil
}

type authoritativeLookuper interface {
	LookupAuthoritative(string) (store.LookupResult, bool, error)
}

// LookupAuthoritative reads key from the underlying authoritative store when
// available, bypassing any edge RAM cache (such as store.Cache on Redis).
func (m *Mesh) LookupAuthoritative(key string) (store.LookupResult, bool, error) {
	if auth, ok := m.Store.(authoritativeLookuper); ok {
		return auth.LookupAuthoritative(key)
	}
	return m.Store.Lookup(key)
}

func (m *Mesh) nodeRestricted(roomID, key string) bool {
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return true
	}
	nd, ok := room.NodeByKey(key)
	if !ok {
		return true
	}
	return nd.Restricted
}

// handshakeTimeout bounds the initial control-stream accept and hello read on
// a new node tunnel so a silent or half-open yamux session cannot pin a Serve
// goroutine indefinitely. Overridable in tests.
var handshakeTimeout = 10 * time.Second

// refusalTimeout bounds how long an unauthorized/non-node key may hold a
// minimal refusal yamux session open to receive proto.TypeError(ErrNotNodeKey)
// before the edge closes it. Overridable in tests.
var refusalTimeout = 2 * time.Second

// refusalMaxHelloBytes bounds the control-stream hello read on the refusal
// path so an unauthenticated peer cannot buffer a large control line.
const refusalMaxHelloBytes = 64 << 10

// streamHeaderTimeout bounds how long a client-initiated yamux stream may take
// to send its one-line StreamHeader before the edge closes it.
var streamHeaderTimeout = 5 * time.Second

// maxNodeSignalStreams bounds concurrent client-initiated yamux streams
// accepted per node session so a hostile node cannot spawn unbounded
// goroutines.
const maxNodeSignalStreams = 4

// refusalYamuxConfig returns a minimal yamux configuration used exclusively to
// deliver proto.TypeError(ErrNotNodeKey) on stream 1 for unauthorized/revoked
// keys without allocating a 256-stream backlog or 4 MiB stream windows.
func refusalYamuxConfig(timeout time.Duration) *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.AcceptBacklog = 1
	cfg.EnableKeepAlive = false
	cfg.MaxStreamWindowSize = 256 * 1024 // yamux minimum (initialStreamWindow)
	if timeout > 0 {
		cfg.ConnectionWriteTimeout = timeout
	} else {
		cfg.ConnectionWriteTimeout = 2 * time.Second
	}
	return cfg
}

type limitedReadWriteCloser struct {
	io.Reader
	io.Writer
	io.Closer
}

// serveRefusal delivers a fatal proto.TypeError on yamux stream 1 using a
// minimal single-stream yamux configuration so legitimately revoked nodes stop
// reconnecting while capping per-session memory for unauthenticated peers.
func (m *Mesh) serveRefusal(conn io.ReadWriteCloser, reason error) error {
	rt := refusalTimeout
	sess, err := yamux.Server(conn, refusalYamuxConfig(rt))
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer sess.Close()

	var deadline time.Time
	if rt > 0 {
		deadline = time.Now().Add(rt)
		timer := time.AfterFunc(rt, func() { _ = sess.Close() })
		defer timer.Stop()
	}

	st, err := sess.AcceptStream()
	if err != nil {
		return fmt.Errorf("accept control stream: %w", err)
	}
	// Reject any additional streams immediately with RST/GOAWAY rather than
	// queuing them while reading the initial hello.
	_ = sess.GoAway()

	if !deadline.IsZero() {
		_ = st.SetReadDeadline(deadline)
	}
	ctrl := proto.NewConn(limitedReadWriteCloser{
		Reader: io.LimitReader(st, refusalMaxHelloBytes),
		Writer: st,
		Closer: st,
	})
	hello, err := ctrl.Recv()
	if err != nil || hello.Type != proto.TypeHello {
		return fmt.Errorf("expected hello: %v", err)
	}
	if !deadline.IsZero() {
		_ = st.SetWriteDeadline(deadline)
	}
	_ = ctrl.Send(proto.Msg{Type: proto.TypeError, Error: reason.Error()})
	_ = st.Close()

	// Give the error frame a brief moment to flush before tearing down yamux,
	// returning early once the peer closes its side.
	flush := 100 * time.Millisecond
	if rt > 0 && rt < flush {
		flush = rt
	}
	flushTimer := time.NewTimer(flush)
	defer flushTimer.Stop()
	select {
	case <-sess.CloseChan():
	case <-flushTimer.C:
	}
	return reason
}

// Serve runs a node tunnel on conn (the node's `tunn.sh` subsystem channel)
// for the caller's key. publicIP is the node's observed TCP source IP at this
// edge ("" when unknown); it is recorded on the node and its lease so a
// peer-relay pick can detect co-located nodes. It returns when the tunnel ends.
func (m *Mesh) Serve(conn io.ReadWriteCloser, key, publicIP string) error {
	res, ok, err := m.Store.Lookup(key)
	if err != nil {
		// No answer about the key: end the tunnel without yamux or an error
		// message, which the node would take as a refusal and stay down; it
		// retries.
		_ = conn.Close()
		return err
	}
	return m.ServeWithLookup(conn, key, publicIP, res, ok)
}

// ServeWithLookup runs a node tunnel using a pre-fetched Store.Lookup result
// for key so callers that already checked store availability at the SSH door
// avoid a duplicate lookup.
func (m *Mesh) ServeWithLookup(conn io.ReadWriteCloser, key, publicIP string, res store.LookupResult, ok bool) error {
	if !ok || !res.IsNode() {
		return m.serveRefusal(conn, ErrNotNodeKey)
	}

	sess, err := yamux.Server(conn, yamuxcfg.Config())
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer sess.Close()

	ht := handshakeTimeout
	var hsTimer *time.Timer
	if ht > 0 {
		hsTimer = time.AfterFunc(ht, func() { _ = sess.Close() })
		defer hsTimer.Stop()
	}

	st, err := sess.AcceptStream()
	if err != nil {
		return fmt.Errorf("accept control stream: %w", err)
	}
	if ht > 0 {
		_ = st.SetReadDeadline(time.Now().Add(ht))
	}
	ctrl := proto.NewConn(st)
	hello, err := ctrl.Recv()
	if hsTimer != nil {
		hsTimer.Stop()
	}
	if err != nil || hello.Type != proto.TypeHello {
		return fmt.Errorf("expected hello: %v", err)
	}
	if ht > 0 {
		_ = st.SetReadDeadline(time.Time{})
	}
	fail := func(e error) error {
		_ = ctrl.Send(proto.Msg{Type: proto.TypeError, Error: e.Error()})
		time.Sleep(100 * time.Millisecond)
		return e
	}
	room, nd := res.Room, *res.Node
	if hk := strings.TrimSpace(hello.HostKey); hk != "" && hk != nd.HostKey {
		if _, err := m.Store.SetNodeHostKey(room.ID, key, hk); err == nil {
			nd.HostKey = hk
		}
	}

	platform := cleanPlatform(hello.Platform)
	client := cleanClientBuild(hello.Client)
	// build is the welcome's Build only: the sha256 this edge serves for the
	// platform, which the node compares against its own binary to self-upgrade.
	// The lease records the node's OWN report (client) and no served copy — the
	// verdict against the served build is computed where info is rendered.
	build := ""
	if m.ClientSum != nil {
		build, _ = m.ClientSum(platform)
	}
	downloadURL := ""
	if build != "" && m.ClientDownloadURL != nil {
		downloadURL = m.ClientDownloadURL(platform)
	}
	n := &Node{
		Room: room.ID, Key: key,
		HostKey: hello.HostKey, Platform: platform, Shell: hello.Shell,
		Client:   client,
		Kinds:    cleanStreams(hello.Streams),
		PublicIP: cleanPublicIP(publicIP),
		Since:    time.Now(),
		sess:     sess, ctrl: ctrl,
	}
	n.roomRev.Store(room.Rev)
	n.setCandidates(cleanCandidates(hello.Candidates))
	n.setNAT(cleanNAT(hello.NAT))
	n.setNote(proto.NormalizeNote(hello.Note))
	rotateChallenge, err := newRotateChallenge()
	if err != nil {
		return fmt.Errorf("generate rotate challenge: %w", err)
	}
	// Register before sending TypeWelcome so a node that has received its
	// welcome is already reachable on this edge.
	m.register(n)
	defer m.unregister(n)

	// Authoritatively re-check membership after registration to close the
	// Lookup -> register TOCTOU window: any revocation, restriction change,
	// or node/room deletion committed before register (and thus unseen by
	// syncKeys/kick) is observed here, while changes committed after register
	// see n in m.nodes and queue behind TypeWelcome.
	postRes, postOK, postErr := m.LookupAuthoritative(key)
	if postErr != nil {
		return postErr
	}
	if !postOK {
		if _, exists, rerr := m.Store.Room(room.ID); rerr == nil && !exists {
			return fail(ErrRoomClosed)
		}
		return fail(ErrMemberRevoke)
	}
	if !postRes.IsNode() {
		return fail(ErrNoLongerNode)
	}
	if postRes.Room.ID != room.ID {
		return errors.New("node room changed during registration")
	}
	room, nd = postRes.Room, *postRes.Node
	n.roomRev.Store(room.Rev)

	if nd.ExpiresAt != nil {
		now := time.Now()
		if nd.Expired(now) {
			return fail(ErrNodeExpired)
		}
		roomID := room.ID
		expiryTimer := time.AfterFunc(nd.ExpiresAt.Sub(now), func() {
			n.kick(ErrNodeExpired.Error())
			go func() {
				_, _ = m.PruneExpiredNodes(roomID)
			}()
		})
		defer expiryTimer.Stop()
	}

	_, isDevice := room.DeviceByKey(nd.Key)
	selfRestricted := nd.Restricted
	selfIsDevice := isDevice
	if err := n.pushWelcome(proto.Msg{
		Type: proto.TypeWelcome, Version: proto.Version,
		Room: room.ID, Name: nd.Name, NodeKey: n.Key,
		Build:           build,
		DownloadURL:     downloadURL,
		SignalStream:    !nd.Restricted && m.getSignalHandler() != nil,
		RotateChallenge: rotateChallenge,
		AuthorizedKeys:  CallerKeys(room, nd),
		LiveCounts:      m.hasLiveSubscriberInRoom(room),
		SelfRestricted:  &selfRestricted,
		SelfIsDevice:    &selfIsDevice,
	}, room.Rev); err != nil {
		return err
	}

	// Accept client-initiated streams (e.g. StreamSignal for non-restricted
	// nodes). Concurrency is bounded by maxNodeSignalStreams before spawning a
	// goroutine so a hostile node opening many streams cannot exhaust resources.
	sht := streamHeaderTimeout
	streamCtx, cancelStreams := context.WithCancel(context.Background())
	defer cancelStreams()
	var streamWG sync.WaitGroup
	sigSem := make(chan struct{}, maxNodeSignalStreams)
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			select {
			case sigSem <- struct{}{}:
			default:
				_ = st.Close()
				continue
			}
			streamWG.Add(1)
			go func(st *yamux.Stream) {
				defer streamWG.Done()
				defer func() { <-sigSem }()
				defer st.Close()
				if sht > 0 {
					_ = st.SetReadDeadline(time.Now().Add(sht))
				}
				hdr, err := proto.ReadStreamHeader(st)
				if err != nil {
					return
				}
				if sht > 0 {
					_ = st.SetReadDeadline(time.Time{})
				}
				if hdr.Kind != proto.StreamSignal {
					return
				}
				h := m.getSignalHandler()
				if h == nil || m.nodeRestricted(n.Room, n.Key) {
					return
				}
				h(streamCtx, n.Key, n.PublicIP, st)
			}(st)
		}
	}()

	// The control stream stays open: a node that goes away closes it, and a
	// node's live "candidates" refresh updates its candidates — and, on
	// Redis, its lease — without reconnecting. Join it before unregistering so
	// no in-flight setAgents/updateLease races with remove(n).
	ctrlDone := make(chan struct{})
	go func() {
		defer close(ctrlDone)
		rotateAttempts := 0
		for {
			msg, err := ctrl.Recv()
			if err != nil {
				_ = sess.Close()
				return
			}
			switch msg.Type {
			case proto.TypeCandidates:
				n.setCandidates(cleanCandidates(msg.Candidates))
				n.setNAT(cleanNAT(msg.NAT))
				m.nodes.updateLease(n)
			case proto.TypeNote:
				note := proto.NormalizeNote(msg.Note)
				if note != n.Note() {
					n.setNote(note)
					if m.nodes.updateLease(n) {
						m.nodes.setLastNote(n.Key, note)
						m.nodeChanged(n.Room, n.Key)
					}
				}
			case proto.TypeAgents:
				if agentsBlobWithinCap(msg.Blob) && (msg.Counts == nil || msg.Counts.Valid()) {
					if m.nodes.setAgents(n, msg.Seq, msg.Blob, msg.Counts) {
						m.agentsChanged(n.Room)
						if obs := m.live(); obs != nil {
							obs.Schedule(n.Room)
						}
					}
				}
			case proto.TypeAlert:
				m.handleAlert(n, msg.Alert)
			case proto.TypeAlertDismiss:
				m.handleAlertDismiss(n, msg.Dismiss)
			case proto.TypeRotateKey:
				m.handleRotateKey(n, &rotateChallenge, &rotateAttempts, msg)
			}
		}
	}()
	<-sess.CloseChan()
	cancelStreams()
	<-ctrlDone
	<-acceptDone
	streamWG.Wait()
	return nil
}

const (
	maxRotateKeyAttempts = 8
	maxRotateKeySigBytes = 16 << 10
)

func newRotateChallenge() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// handleRotateKey verifies a node's proof-of-possession key rotation request
// against the per-connection challenge, commits Store.RotateNodeKey, refreshes
// peer caller keys, and sends TypeRotateKeyAck without tearing down the
// session prematurely.
func (m *Mesh) handleRotateKey(n *Node, challenge *string, attempts *int, msg proto.Msg) {
	sendErr := func(reason string) {
		n.control(proto.Msg{
			Type:  proto.TypeRotateKeyAck,
			OK:    false,
			Error: reason,
		})
	}
	if *challenge == "" {
		sendErr("rotate challenge invalid or already used")
		return
	}
	*attempts++
	if *attempts > maxRotateKeyAttempts {
		*challenge = ""
		sendErr("too many key rotation attempts")
		return
	}
	if msg.Challenge == "" || subtle.ConstantTimeCompare([]byte(msg.Challenge), []byte(*challenge)) != 1 {
		sendErr("rotate challenge mismatch")
		return
	}
	if msg.NewKey == "" || msg.Sig == "" || len(msg.Sig) > maxRotateKeySigBytes {
		sendErr("missing or invalid key rotation parameters")
		return
	}
	pub, _, _, _, err := gossh.ParseAuthorizedKey([]byte(strings.TrimSpace(msg.NewKey)))
	if err != nil {
		sendErr("invalid new public key")
		return
	}
	normNewKey := store.KeyString(pub)
	rawSig, err := base64.StdEncoding.DecodeString(msg.Sig)
	if err != nil {
		sendErr("invalid signature encoding")
		return
	}
	var sig gossh.Signature
	if err := gossh.Unmarshal(rawSig, &sig); err != nil || sig.Format == "" || len(sig.Blob) == 0 || len(sig.Rest) != 0 {
		sendErr("invalid signature format")
		return
	}
	transcript := proto.RotateKeyTranscript(n.Room, n.Key, normNewKey, *challenge)
	if err := pub.Verify(transcript, &sig); err != nil {
		sendErr("signature verification failed")
		return
	}

	nd, isDevice, err := m.rotateNodeKey(n.Room, n.Key, normNewKey, n.Note())
	if err != nil {
		sendErr(err.Error())
		return
	}
	// Consume the per-connection challenge so it cannot be replayed on this session.
	*challenge = ""
	n.control(proto.Msg{
		Type:       proto.TypeRotateKeyAck,
		OK:         true,
		IsDevice:   isDevice,
		Restricted: nd.Restricted,
		NodeName:   nd.Name,
	})
}

// handleAlert fans out a sealed TypeAlert from n to every registered device
// of n's room that has a wrapped DEK in env.Keys. Each recipient gets a
// copy of env trimmed to its own key only, enqueued unconditionally (presence
// is not consulted) onto the non-blocking push sender.
func (m *Mesh) handleAlert(n *Node, env *proto.AlertEnvelope) {
	if m.Push == nil || !proto.AlertEnvelopeWithinCap(env) {
		return
	}
	reg, ok := m.Store.(store.PushRegistry)
	if !ok {
		return
	}
	room, ok, err := m.Store.Room(n.Room)
	if err != nil || !ok {
		return
	}
	targetNode, ok := room.NodeByKey(n.Key)
	if !ok {
		return
	}
	fps := make([]string, 0, len(room.Devices))
	for _, dev := range room.Devices {
		fp := dev.Fingerprint()
		if fp == "" || env.Keys[fp] == "" {
			continue
		}
		fps = append(fps, fp)
	}
	if len(fps) == 0 {
		return
	}
	eps := loadPushEndpoints(reg, fps)
	for _, fp := range fps {
		ep, found := eps[fp]
		if !found || ep.Token == "" {
			continue
		}
		trimmed := &proto.AlertEnvelope{
			ID:   env.ID,
			CT:   env.CT,
			Sig:  env.Sig,
			Keys: map[string]string{fp: env.Keys[fp]},
		}
		m.Push.Enqueue(push.Endpoint{
			FP:       ep.FP,
			Platform: ep.Platform,
			Env:      ep.Env,
			Token:    ep.Token,
			Room:     n.Room,
			Node:     targetNode.Name,
		}, trimmed)
	}
}

// handleAlertDismiss fans out a host-signed TypeAlertDismiss from n to every
// registered device of n's room that is authorized to reach n.
func (m *Mesh) handleAlertDismiss(n *Node, d *proto.AlertDismiss) {
	if m.Push == nil || !proto.AlertDismissWithinCap(d) {
		return
	}
	reg, ok := m.Store.(store.PushRegistry)
	if !ok {
		return
	}
	room, ok, err := m.Store.Room(n.Room)
	if err != nil || !ok {
		return
	}
	targetNode, ok := room.NodeByKey(n.Key)
	if !ok {
		return
	}
	fps := make([]string, 0, len(room.Devices))
	for i := range room.Devices {
		dev := &room.Devices[i]
		if !Allowed(dev, nil, targetNode) {
			continue
		}
		fp := dev.Fingerprint()
		if fp == "" {
			continue
		}
		fps = append(fps, fp)
	}
	if len(fps) == 0 {
		return
	}
	eps := loadPushEndpoints(reg, fps)
	for _, fp := range fps {
		ep, found := eps[fp]
		if !found || ep.Token == "" {
			continue
		}
		m.Push.EnqueueDismiss(push.Endpoint{
			FP:       ep.FP,
			Platform: ep.Platform,
			Env:      ep.Env,
			Token:    ep.Token,
			Room:     n.Room,
			Node:     targetNode.Name,
		}, d)
	}
}

func cleanPlatform(p string) string { return printable(p, 32) }

// cleanClientBuild sanitizes the node's reported ClientBuild from its hello,
// returning nil when absent or when all fields are empty after cleaning.
func cleanClientBuild(in *proto.ClientBuild) *proto.ClientBuild {
	if in == nil {
		return nil
	}
	out := &proto.ClientBuild{
		Version: printable(in.Version, 64),
		Commit:  printable(in.Commit, 64),
		SHA256:  printable(in.SHA256, 64),
	}
	if out.Version == "" && out.Commit == "" && out.SHA256 == "" {
		return nil
	}
	return out
}

// cleanStreams keeps the stream kinds this server knows.
func cleanStreams(in []string) []string {
	var out []string
	for _, k := range in {
		if (k == proto.StreamSSH || k == proto.StreamSSHResume || k == proto.StreamPunch || k == proto.StreamRelay || k == proto.StreamDiag) && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// Serves reports whether the node accepts streams of kind.
func (n NodeInfo) Serves(kind string) bool { return slices.Contains(n.Kinds, kind) }

// Serves reports whether the node accepts streams of kind.
func (n *Node) Serves(kind string) bool { return slices.Contains(n.Kinds, kind) }

// maxCandidates bounds the candidates kept from a node's hello or a live
// refresh, so a buggy or hostile node cannot bloat the lease or a resolve
// response.
const maxCandidates = 16

// cleanCandidates keeps the usable candidates from a node's hello or a live
// "candidates" refresh: type "host" or "srflx", a literal unzoned IP, a real
// port, and an address a peer could actually dial. It drops loopback,
// link-local, unspecified, multicast, CGNAT (100.64/10), RFC 2544 benchmarking
// (198.18/15), and zoned addresses, and caps the count. A "srflx"
// (server-reflexive) candidate must moreover be globally routable (see
// netiface.IsPublic), so a private (RFC 1918) or ULA address is dropped — only
// a "host" candidate may be a LAN address. IPv4 and IPv6 are both kept (IPv4 in
// IPv6 form is unmapped), and duplicates collapse.
func cleanCandidates(in []link.Candidate) []link.Candidate {
	var out []link.Candidate
	seen := map[link.Candidate]bool{}
	for _, c := range in {
		if len(out) >= maxCandidates {
			break
		}
		if c.Type != "host" && c.Type != "srflx" {
			continue
		}
		if c.Port < 1 || c.Port > 65535 {
			continue
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil || ip.Zone() != "" {
			continue
		}
		ip = ip.Unmap()
		if !netiface.Usable(ip) {
			continue
		}
		if c.Type == "srflx" && !netiface.IsPublic(ip) {
			continue // a server-reflexive address must be globally routable
		}
		cand := link.Candidate{Type: c.Type, Host: ip.String(), Port: c.Port}
		if seen[cand] {
			continue
		}
		seen[cand] = true
		out = append(out, cand)
	}
	return out
}

// cleanPublicIP normalizes a node's observed TCP source IP to a bare,
// unmapped IP string, or "" when it is empty or unparseable. It keeps the
// value the server records on a node and its lease, so a peer-relay pick
// compares like with like.
func cleanPublicIP(s string) string {
	if s == "" {
		return ""
	}
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return ""
	}
	return ip.Unmap().String()
}

// cleanNAT keeps a NAT classification the server recognizes ("cone",
// "symmetric", "udp-blocked", "stun-timeout", "disabled", "unknown"),
// normalizing anything else — an old node's empty string, or a hostile value —
// to "" so it is omitted from the lease and info rather than echoed back.
func cleanNAT(s string) string {
	if stun.ValidNAT(s) {
		return s
	}
	return ""
}

// printable keeps ASCII letters, digits and . - + _ / (no control chars or
// terminal escapes reach the TUI), at most n bytes.
func printable(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".-+_/", r)) {
			return r
		}
		return -1
	}, s)
	if len(s) > n {
		s = s[:n]
	}
	return s
}

func (m *Mesh) register(n *Node) {
	m.held.Add(1)
	if old := m.nodes.put(n); old != nil {
		old.kick("replaced by a newer connection with the same key")
	}
	m.nodeChanged(n.Room, n.Key)
}

func (m *Mesh) unregister(n *Node) {
	m.nodes.remove(n)
	m.held.Add(-1)
	m.nodeChanged(n.Room, n.Key)
	if obs := m.live(); obs != nil {
		obs.Schedule(n.Room)
	}
}

func (m *Mesh) node(roomID, key string) *Node { return m.nodes.get(roomID, key) }

// HoldsNode reports whether this edge currently holds an active tunnel for
// key in roomID.
func (m *Mesh) HoldsNode(roomID, key string) bool {
	return m.node(roomID, key) != nil
}

// NodeAttachable reports whether key in roomID can be dialled from this edge
// now: held here, or named by another edge's lease with an inter-edge
// address (the shared holder lookup, which uses the live presence view or
// Redis).
func (m *Mesh) NodeAttachable(roomID, key string) bool {
	if m.node(roomID, key) != nil {
		return true
	}
	if m.peers == nil {
		return false
	}
	l, ok := m.nodes.holderCached(key)
	return ok && l.Room == roomID
}

// NodeRegistration returns an opaque token identifying the latest known
// registration of key in roomID, and whether one exists. On Redis it considers
// the locally held node, the presence view, and the shared lease (taking the
// newest epoch); locally it returns a unique token per attach.
func (m *Mesh) NodeRegistration(roomID, key string) (reg string, ok bool) {
	return m.nodes.registration(roomID, key)
}

// LiveStreams is the live relayed work of this edge, by where the node is.
type LiveStreams struct {
	Local      int64 // streams on the nodes this edge holds: callers here, and splices other edges opened here
	SplicedOut int64 // caller streams this edge relays to nodes other edges hold
}

// Total is every live stream of the edge.
func (l LiveStreams) Total() int64 { return l.Local + l.SplicedOut }

// LiveStreams counts this edge's live streams: what a graceful drain waits
// for. A caller session (SSH or web) is one stream, counted on the edge
// that holds its node and, when spliced, also as spliced out on the edge
// the caller reached; so every edge with a live session in it counts it.
func (m *Mesh) LiveStreams() LiveStreams {
	var l LiveStreams
	for _, n := range m.nodes.all() {
		l.Local += n.streams.Load()
	}
	l.SplicedOut = m.splicedOut.Load()
	return l
}

// HeldNodes counts the node tunnels this edge holds. A closed tunnel is
// still counted until its unregistration, lease removal included, is done.
func (m *Mesh) HeldNodes() int { return int(m.held.Load()) }

// Online lists the online nodes of a room under their current names, sorted
// by name: the nodes this edge holds and, on Redis, those its presence view
// shows held by other edges (counters zero, they count where held).
// It is the display path (`info`, the browser snapshot, the TUI), so it reads
// the room with Room, from RAM; a key no longer a member is left out.
func (m *Mesh) Online(roomID string) []NodeInfo {
	room, _, _ := m.Store.Room(roomID) // unreadable: no member, so no node shows online
	var out []NodeInfo
	held := map[string]bool{}
	for _, n := range m.nodes.inRoom(roomID) {
		held[n.Key] = true
		nd, ok := room.NodeByKey(n.Key)
		if !ok {
			continue // revoked; being kicked
		}
		info := n.info(nd.Name)
		info.EdgeID, info.Region = m.edgeID, m.region
		out = append(out, info)
	}
	for _, n := range m.nodes.elsewhere(roomID) {
		nd, ok := room.NodeByKey(n.Key)
		if held[n.Key] || !ok {
			continue // held here after all, or revoked (its edge kicks it)
		}
		n.Name = nd.Name
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// agentsBlobWithinCap is the edge's only check on an incoming TypeAgents
// envelope: non-nil and marshaled JSON size <= proto.MaxAgentsBlobBytes.
func agentsBlobWithinCap(b *proto.AgentsBlob) bool {
	if b == nil {
		return false
	}
	raw, err := json.Marshal(b)
	return err == nil && len(raw) <= proto.MaxAgentsBlobBytes
}

// Agents batch-reads the latest sealed agent blobs for the given node keys:
// one Redis MGET round trip on a shared mesh, or an in-memory map read locally.
func (m *Mesh) Agents(keys []string) map[string]*proto.AgentsBlob {
	return m.nodes.agents(keys)
}

// LastNotes batch-reads the cached last-known descriptions for the given node
// keys (for sleeping or offline nodes): one Redis MGET round trip on a shared
// mesh, or an in-memory map read locally.
func (m *Mesh) LastNotes(keys []string) map[string]string {
	return m.nodes.lastNotes(keys)
}
