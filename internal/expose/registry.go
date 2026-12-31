package expose

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/store"
)

const (
	// DefaultLeaseTTL is how long a Redis expose lease outlives its last refresh.
	DefaultLeaseTTL = 30 * time.Second
	// DefaultLeaseRefresh is how often active local expose leases are renewed.
	DefaultLeaseRefresh = 10 * time.Second
	// DefaultSweepInterval bounds revocation lag if a route registers
	// concurrently with a room-change notification.
	DefaultSweepInterval = 5 * time.Second
)

// Lease is the cross-edge routing record stored in Redis at
// tunn:expose:<host-label>.
type Lease struct {
	EdgeID    string    `json:"edge_id,omitempty"`
	EdgeAddr  string    `json:"edge_addr"`
	RoomID    string    `json:"room_id"`
	MemberKey string    `json:"member_key"`
	CreatedAt time.Time `json:"created_at"`
	OwnerID   string    `json:"owner_id,omitempty"`
}

// AccessLogEntry describes one HTTP request served through an expose route,
// for streaming compact access log lines to the owning expose@ SSH session.
type AccessLogEntry struct {
	Time     time.Time
	Host     string
	Method   string
	Path     string
	Status   int
	Duration time.Duration
	Bytes    int64
}

// RouteConfig holds per-route proxy options applied from expose@ session flags.
// Values stored on a Route are swapped atomically so readers on the HTTP path
// never race with session activation.
type RouteConfig struct {
	PreserveHost  bool
	BasicAuthUser string
	BasicAuthPass string
	OnAccess      func(AccessLogEntry)
}

// HasBasicAuth reports whether HTTP Basic Auth is enabled on this route.
func (c RouteConfig) HasBasicAuth() bool {
	return c.BasicAuthUser != "" && c.BasicAuthPass != ""
}

// CloseReason describes why a Route's OnClose callback was invoked.
type CloseReason struct {
	// Revoked is true when the route was explicitly revoked via Registry.Revoke
	// (locally or via cross-edge expose.revoke).
	Revoked bool
	// RevokedBy identifies the room member who revoked the route (e.g.
	// `node "devbox"` or `device "laptop"`), when known.
	RevokedBy string
}

// RoomRoute is an active expose route snapshot returned by ListByRoom.
type RoomRoute struct {
	HostLabel string
	Name      string
	Lease     Lease
}

// Route represents one registered public expose route on this edge.
// HostLabel, RoomID, MemberKey, EdgeAddr, and CreatedAt are immutable after
// Register returns.
type Route struct {
	HostLabel string
	RoomID    string
	MemberKey string
	EdgeAddr  string
	CreatedAt time.Time

	// Handler serves HTTP/WebSocket/SSE traffic for this route when set.
	Handler http.Handler
	// Transport is the backing HTTP round-tripper for this route when set.
	Transport http.RoundTripper

	// OnClose tears down the backing SSH connection or route resources when
	// invoked by revocation, lease loss, or registry shutdown. Invoked at most
	// once.
	OnClose func(CloseReason)

	edgeID     string
	ownerToken string
	active     atomic.Bool
	cfg        atomic.Pointer[RouteConfig]
	closeOnce  sync.Once
	done       chan struct{}
	doneOnce   sync.Once
}

// Active reports whether the route is exposed to Lookup callers. Routes
// registered with RegisterParams.Pending stay inactive until Activate is
// called so session flags (such as --auth) take effect with zero unprotected
// window.
func (rt *Route) Active() bool {
	if rt == nil {
		return false
	}
	return rt.active.Load()
}

// Config returns a snapshot of the route's proxy configuration.
func (rt *Route) Config() RouteConfig {
	if rt == nil {
		return RouteConfig{}
	}
	if c := rt.cfg.Load(); c != nil {
		return *c
	}
	return RouteConfig{}
}

// LogAccess forwards entry to the route's configured OnAccess callback when
// set. Safe to call concurrently with Activate.
func (rt *Route) LogAccess(entry AccessLogEntry) {
	if fn := rt.Config().OnAccess; fn != nil {
		fn(entry)
	}
}

// Lease returns the routing lease snapshot for rt.
func (rt *Route) Lease() Lease {
	return Lease{
		EdgeID:    rt.edgeID,
		EdgeAddr:  rt.EdgeAddr,
		RoomID:    rt.RoomID,
		MemberKey: rt.MemberKey,
		CreatedAt: rt.CreatedAt,
		OwnerID:   rt.ownerToken,
	}
}

// Done returns a channel that is closed when the route is removed from the
// registry (via revocation, lease loss, takeover, registry shutdown, or
// Unregister/UnregisterRoute). Returns nil for a nil or unregistered literal
// Route.
func (rt *Route) Done() <-chan struct{} {
	if rt == nil {
		return nil
	}
	return rt.done
}

func (rt *Route) markDone() {
	if rt == nil {
		return
	}
	rt.doneOnce.Do(func() {
		if rt.done != nil {
			close(rt.done)
		}
	})
}

func (rt *Route) invokeClose(reason CloseReason) {
	rt.markDone()
	rt.closeOnce.Do(func() {
		if rt.OnClose != nil {
			rt.OnClose(reason)
		}
	})
}

// RegisterParams describes a new local expose route to register.
type RegisterParams struct {
	RoomID    string
	Name      string // required route name ("web", "api", ...); produces "<name>-<hmac8>"
	MemberKey string
	Handler   http.Handler
	Transport http.RoundTripper
	OnClose   func(CloseReason)
	// Pending reserves the hostname locally and in Redis without making it
	// visible to Lookup until Activate is called.
	Pending bool
	// Config sets the initial proxy options for the route.
	Config RouteConfig
}

// LookupResult is the outcome of looking up an expose host label.
// When found, either Local != nil (hosted here) or RemoteEdgeAddr != ""
// (hosted on another edge).
type LookupResult struct {
	Local          *Route
	RemoteEdgeAddr string
	Lease          Lease
}

// RoomChangeNotifier is satisfied by *mesh.Mesh so Registry can subscribe to
// existing room-change and revocation events without creating a second pub/sub
// channel.
type RoomChangeNotifier interface {
	OnRoomChanged(fn func(roomID string))
}

// ExposeRevokeBus is satisfied by *mesh.Mesh so Registry can publish and
// receive cross-edge expose.revoke events on tunn:events without creating a
// second pub/sub connection.
type ExposeRevokeBus interface {
	OnExposeRevoke(fn func(hostLabel, ownerToken, by string))
	PublishExposeRevoke(hostLabel, ownerToken, by string)
}

type pendingRegistration struct {
	roomID    string
	memberKey string
}

// Options configures a Registry.
type Options struct {
	// HostKey is the server-derived secret key used to compute HMAC-SHA256
	// expose host suffixes ("<name>-<hmac8>"). Required for Register and
	// BuildHostLabel.
	HostKey []byte
	// Store is the room store consulted by Recheck to verify member status.
	// Nil disables revocation rechecks.
	Store store.Store
	// Redis enables cross-edge lease coordination and remote Lookup.
	// Nil runs in local-only mode.
	Redis *redis.Client
	// EdgeID identifies this edge process (optional; used to ignore orphaned
	// self-leases in Redis).
	EdgeID string
	// EdgeAddr is this edge's inter-edge dial address advertised in leases
	// (empty when inter-edge routing is disabled).
	EdgeAddr string
	// LeaseTTL overrides DefaultLeaseTTL (30s) when > 0.
	LeaseTTL time.Duration
	// LeaseRefresh overrides DefaultLeaseRefresh (10s) when > 0.
	LeaseRefresh time.Duration
	// SweepInterval overrides DefaultSweepInterval (5s) when > 0.
	// Set to a negative value to disable periodic sweep (event-driven Recheck
	// still runs whenever invoked).
	SweepInterval time.Duration
}

// Registry tracks active local expose routes, maintains their cross-edge Redis
// leases, and tears down routes when owning room members are revoked or
// restricted.
type Registry struct {
	hostKey       []byte
	st            store.Store
	redis         *redis.Client
	edgeID        string
	edgeAddr      string
	leaseTTL      time.Duration
	leaseRefresh  time.Duration
	sweepInterval time.Duration

	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu         sync.Mutex
	closed     bool
	recheckGen uint64
	local      map[string]*Route              // normalized hostLabel -> active local route
	pending    map[string]pendingRegistration // hostLabels currently acquiring a Redis lease
	revokeBus  ExposeRevokeBus
}

// New constructs a Registry and starts its background lease refresh and
// revocation sweep loops (when Redis / Store are configured). Call Close to
// stop background goroutines, tear down remaining routes, and delete their
// Redis leases.
func New(ctx context.Context, opts Options) *Registry {
	if ctx == nil {
		ctx = context.Background()
	}
	ttl := opts.LeaseTTL
	if ttl <= 0 {
		ttl = DefaultLeaseTTL
	}
	refresh := opts.LeaseRefresh
	if refresh <= 0 {
		refresh = DefaultLeaseRefresh
		if third := ttl / 3; third > 0 && refresh > third {
			refresh = third
		}
		if refresh < 100*time.Millisecond {
			refresh = min(ttl, 100*time.Millisecond)
		}
	}
	sweep := opts.SweepInterval
	if sweep == 0 {
		sweep = DefaultSweepInterval
	}

	var hostKey []byte
	if len(opts.HostKey) > 0 {
		hostKey = append([]byte(nil), opts.HostKey...)
	}
	runCtx, cancel := context.WithCancel(ctx)
	r := &Registry{
		hostKey:       hostKey,
		st:            opts.Store,
		redis:         opts.Redis,
		edgeID:        opts.EdgeID,
		edgeAddr:      opts.EdgeAddr,
		leaseTTL:      ttl,
		leaseRefresh:  refresh,
		sweepInterval: sweep,
		cancel:        cancel,
		local:         make(map[string]*Route),
		pending:       make(map[string]pendingRegistration),
	}
	if r.redis != nil {
		r.wg.Add(1)
		go r.runRefresh(runCtx)
	}
	if r.st != nil && r.sweepInterval > 0 {
		r.wg.Add(1)
		go r.runSweep(runCtx)
	}
	return r
}

// WatchRoomChanges hooks Recheck into n's room-change event stream.
func (r *Registry) WatchRoomChanges(n RoomChangeNotifier) {
	if r == nil || n == nil {
		return
	}
	n.OnRoomChanged(r.Recheck)
}

// WatchExposeRevokes hooks cross-edge expose.revoke publishing and eviction
// into bus (satisfied by *mesh.Mesh).
func (r *Registry) WatchExposeRevokes(bus ExposeRevokeBus) {
	if r == nil || bus == nil {
		return
	}
	r.mu.Lock()
	r.revokeBus = bus
	r.mu.Unlock()
	bus.OnExposeRevoke(r.HandleRemoteRevoke)
}

// HandleRemoteRevoke evicts a locally held route when another edge revokes it
// via expose.revoke. When ownerToken is non-empty, only a route with the
// matching owner token is evicted so a delayed event cannot drop a newer
// registration.
func (r *Registry) HandleRemoteRevoke(hostLabel, ownerToken, by string) {
	if r == nil {
		return
	}
	label, err := NormalizeHostLabel(hostLabel)
	if err != nil {
		return
	}
	r.mu.Lock()
	rt, ok := r.local[label]
	if ok && (ownerToken == "" || rt.ownerToken == ownerToken) {
		delete(r.local, label)
	} else {
		ok = false
	}
	r.mu.Unlock()
	if !ok {
		return
	}
	slog.Info("expose route evicted by cross-edge revoke", "host", label, "room", rt.RoomID, "by", by)
	rt.invokeClose(CloseReason{Revoked: true, RevokedBy: by})
}

// Register validates the room-scoped hostname, reserves it locally and in
// Redis (allowing atomic same-member reconnect takeover when Redis is
// configured), and stores the active local route.
func (r *Registry) Register(params RegisterParams) (*Route, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	return r.RegisterContext(ctx, params)
}

// BuildHostLabel computes the server-keyed expose host label ("<name>-<hmac8>")
// using the registry's configured HostKey.
func (r *Registry) BuildHostLabel(roomID, name string) (string, error) {
	if r == nil {
		return "", ErrMissingHostKey
	}
	return BuildHostLabel(r.hostKey, roomID, name)
}

// RegisterContext behaves like Register using ctx for Redis operations.
func (r *Registry) RegisterContext(ctx context.Context, params RegisterParams) (*Route, error) {
	label, err := r.BuildHostLabel(params.RoomID, params.Name)
	if err != nil {
		return nil, err
	}
	normName, _ := ValidateName(params.Name)
	if params.MemberKey == "" {
		return nil, ErrInvalidMember
	}

	token := newOwnerToken()
	rt := &Route{
		HostLabel:  label,
		RoomID:     strings.ToLower(params.RoomID),
		MemberKey:  params.MemberKey,
		EdgeAddr:   r.edgeAddr,
		CreatedAt:  time.Now().UTC(),
		Handler:    params.Handler,
		Transport:  params.Transport,
		OnClose:    params.OnClose,
		edgeID:     r.edgeID,
		ownerToken: token,
		done:       make(chan struct{}),
	}
	initCfg := params.Config
	rt.cfg.Store(&initCfg)
	rt.active.Store(!params.Pending)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	if p, busy := r.pending[label]; busy {
		ce := &ConflictError{HostLabel: label, Name: normName}
		if p.roomID == rt.RoomID {
			ce.MemberKey = p.memberKey
		}
		r.mu.Unlock()
		return nil, ce
	}
	if cur, exists := r.local[label]; exists {
		if cur.RoomID != rt.RoomID || cur.MemberKey != rt.MemberKey {
			ce := &ConflictError{HostLabel: label, Name: normName}
			if cur.RoomID == rt.RoomID {
				ce.MemberKey = cur.MemberKey
			}
			r.mu.Unlock()
			return nil, ce
		}
	}
	r.pending[label] = pendingRegistration{roomID: rt.RoomID, memberKey: rt.MemberKey}
	genBefore := r.recheckGen
	r.mu.Unlock()

	pendingCleared := false
	defer func() {
		if !pendingCleared {
			r.mu.Lock()
			delete(r.pending, label)
			r.mu.Unlock()
		}
	}()

	var redisTookOver bool
	if r.redis != nil {
		var err error
		redisTookOver, err = r.acquireLease(ctx, label, normName, rt.Lease())
		if err != nil {
			return nil, err
		}
	}

	r.mu.Lock()
	delete(r.pending, label)
	pendingCleared = true
	if r.closed {
		r.mu.Unlock()
		if r.redis != nil {
			dctx, dcancel := redisCtx()
			r.deleteLease(dctx, rt.RoomID, label, token)
			dcancel()
		}
		return nil, ErrClosed
	}
	replaced := r.local[label]
	r.local[label] = rt
	needRecheck := r.st != nil && r.recheckGen != genBefore
	r.mu.Unlock()

	if replaced != nil || redisTookOver {
		slog.Info("expose route taken over by reconnecting member", "host", label, "room", rt.RoomID)
	}
	if replaced != nil {
		replaced.invokeClose(CloseReason{})
	}
	if needRecheck {
		r.Recheck(rt.RoomID)
	}
	return rt, nil
}

// Unregister removes the active local route for hostLabel and deletes its
// Redis lease (if configured). It reports whether a local route was removed.
func (r *Registry) Unregister(hostLabel string) bool {
	label, err := NormalizeHostLabel(hostLabel)
	if err != nil {
		return false
	}
	r.mu.Lock()
	rt, ok := r.local[label]
	if ok {
		delete(r.local, label)
	}
	r.mu.Unlock()
	if !ok {
		return false
	}
	rt.markDone()
	if r.redis != nil {
		ctx, cancel := redisCtx()
		r.deleteLease(ctx, rt.RoomID, label, rt.ownerToken)
		cancel()
	}
	return true
}

// UnregisterRoute removes rt only if it is still the active registration for
// rt.HostLabel, and deletes its Redis lease. It reports whether rt was removed.
func (r *Registry) UnregisterRoute(rt *Route) bool {
	if rt == nil {
		return false
	}
	r.mu.Lock()
	cur, ok := r.local[rt.HostLabel]
	if ok && cur == rt {
		delete(r.local, rt.HostLabel)
	} else {
		ok = false
	}
	r.mu.Unlock()
	if !ok {
		return false
	}
	rt.markDone()
	if r.redis != nil {
		ctx, cancel := redisCtx()
		r.deleteLease(ctx, rt.RoomID, rt.HostLabel, rt.ownerToken)
		cancel()
	}
	return true
}

// Activate applies cfg (when non-nil) to rt and marks rt active so Lookup
// returns it. Returns false if the registry is closed or rt is no longer the
// registered local route for rt.HostLabel.
func (r *Registry) Activate(rt *Route, cfg *RouteConfig) bool {
	if r == nil || rt == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	cur, ok := r.local[rt.HostLabel]
	if !ok || cur != rt {
		return false
	}
	if cfg != nil {
		cp := *cfg
		rt.cfg.Store(&cp)
	}
	rt.active.Store(true)
	return true
}

// Lookup resolves hostLabel to either an active local route on this edge or a
// remote edge_addr read from Redis.
// LookupLocal returns the active local Route for hostLabel on this edge
// without consulting Redis. Used by inter-edge expose handlers so forwarded
// requests never loop to another edge.
func (r *Registry) LookupLocal(hostLabel string) (*Route, bool) {
	if r == nil {
		return nil, false
	}
	label, err := NormalizeHostLabel(hostLabel)
	if err != nil {
		return nil, false
	}
	r.mu.Lock()
	rt, ok := r.local[label]
	r.mu.Unlock()
	if !ok || !rt.active.Load() {
		return nil, false
	}
	return rt, true
}

func (r *Registry) Lookup(hostLabel string) (LookupResult, bool, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	return r.LookupContext(ctx, hostLabel)
}

// LookupContext behaves like Lookup using ctx for Redis operations.
func (r *Registry) LookupContext(ctx context.Context, hostLabel string) (LookupResult, bool, error) {
	label, err := NormalizeHostLabel(hostLabel)
	if err != nil {
		return LookupResult{}, false, nil
	}
	r.mu.Lock()
	if rt, ok := r.local[label]; ok {
		active := rt.active.Load()
		r.mu.Unlock()
		if !active {
			return LookupResult{}, false, nil
		}
		return LookupResult{Local: rt, Lease: rt.Lease()}, true, nil
	}
	r.mu.Unlock()

	if r.redis == nil {
		return LookupResult{}, false, nil
	}
	l, ok, err := r.readLease(ctx, label)
	if err != nil || !ok {
		return LookupResult{}, false, err
	}
	// Ignore leases with no inter-edge dial address or orphaned leases naming
	// this same edge (not present locally, so dialing it would loop).
	if l.EdgeAddr == "" {
		return LookupResult{}, false, nil
	}
	if r.edgeID != "" && l.EdgeID != "" && l.EdgeID == r.edgeID {
		return LookupResult{}, false, nil
	}
	if r.edgeAddr != "" && l.EdgeAddr == r.edgeAddr {
		return LookupResult{}, false, nil
	}
	return LookupResult{RemoteEdgeAddr: l.EdgeAddr, Lease: l}, true, nil
}

// Count returns the number of active local expose routes.
func (r *Registry) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.local)
}

// ListByRoom returns all active expose routes belonging to roomID, sorted by
// route name. With Redis configured it queries tunn:room:<room-id>:exposes and
// batch-reads the corresponding leases, pruning expired/stale members. In
// local-only mode it scans active local routes for roomID.
func (r *Registry) ListByRoom(ctx context.Context, roomID string) ([]RoomRoute, error) {
	if r == nil {
		return nil, nil
	}
	normRoom := strings.ToLower(strings.TrimSpace(roomID))
	if normRoom == "" {
		return nil, nil
	}
	if r.redis != nil {
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = redisCtx()
			defer cancel()
		}
		return r.listByRoomRedis(ctx, normRoom)
	}
	r.mu.Lock()
	out := make([]RoomRoute, 0)
	for _, rt := range r.local {
		if !strings.EqualFold(rt.RoomID, normRoom) || !rt.Active() {
			continue
		}
		name, ok := ExtractName(rt.HostLabel)
		if !ok {
			continue
		}
		out = append(out, RoomRoute{
			HostLabel: rt.HostLabel,
			Name:      name,
			Lease:     rt.Lease(),
		})
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].HostLabel < out[j].HostLabel
	})
	return out, nil
}

// Revoke removes an active expose route named name in roomID (locally and in
// Redis), invokes the local route's OnClose callback with Revoked=true and
// RevokedBy=by, and publishes an expose.revoke event on tunn:events when the
// route is held by a remote edge. Reports whether a matching route existed.
func (r *Registry) Revoke(ctx context.Context, roomID, name, by string) (bool, error) {
	if r == nil {
		return false, ErrClosed
	}
	label, err := r.BuildHostLabel(roomID, name)
	if err != nil {
		return false, err
	}
	normRoom := strings.ToLower(roomID)

	var (
		redisDeleted bool
		redisOwner   string
	)
	if r.redis != nil {
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = redisCtx()
			defer cancel()
		}
		redisDeleted, redisOwner, err = r.revokeLease(ctx, normRoom, label)
		if err != nil {
			return false, err
		}
	}

	r.mu.Lock()
	var localRt *Route
	if cur, ok := r.local[label]; ok && cur.RoomID == normRoom {
		if !redisDeleted || redisOwner == "" || cur.ownerToken == redisOwner {
			delete(r.local, label)
			localRt = cur
		}
	}
	bus := r.revokeBus
	r.mu.Unlock()

	if localRt != nil {
		slog.Info("expose route revoked by member", "host", label, "room", normRoom, "by", by)
		localRt.invokeClose(CloseReason{Revoked: true, RevokedBy: by})
		return true, nil
	}
	if redisDeleted {
		slog.Info("expose route revoked cross-edge", "host", label, "room", normRoom, "by", by)
		if bus != nil {
			bus.PublishExposeRevoke(label, redisOwner, by)
		}
		return true, nil
	}
	return false, nil
}

// Recheck verifies every active local expose route in roomID (or all rooms
// when roomID == "") against the room store. Any route whose owning member key
// was removed from the room, became a restricted node (without device status),
// or whose room was closed is immediately unregistered, its Redis lease
// deleted, and its OnClose callback invoked. Store read errors keep routes
// alive (an outage is never treated as revocation).
func (r *Registry) Recheck(roomID string) {
	if r == nil || r.st == nil {
		return
	}
	normRoom := strings.ToLower(roomID)
	r.mu.Lock()
	r.recheckGen++
	byMember := make(map[string][]*Route)
	for _, rt := range r.local {
		if normRoom != "" && rt.RoomID != normRoom {
			continue
		}
		byMember[rt.MemberKey] = append(byMember[rt.MemberKey], rt)
	}
	r.mu.Unlock()

	if len(byMember) == 0 {
		return
	}

	var (
		revoked []*Route
		unread  error
		kept    int
	)
	for memberKey, routes := range byMember {
		res, ok, err := r.st.Lookup(memberKey)
		if err != nil {
			unread = err
			kept += len(routes)
			continue
		}
		for _, rt := range routes {
			if !MemberAllowed(res, ok, rt.RoomID) {
				revoked = append(revoked, rt)
			}
		}
	}
	if unread != nil {
		slog.Warn("expose recheck store lookup failed", "err", unread, "kept", kept)
	}
	if len(revoked) == 0 {
		return
	}

	var removed []*Route
	r.mu.Lock()
	for _, rt := range revoked {
		if cur, ok := r.local[rt.HostLabel]; ok && cur == rt {
			delete(r.local, rt.HostLabel)
			removed = append(removed, rt)
		}
	}
	r.mu.Unlock()

	if len(removed) == 0 {
		return
	}
	for _, rt := range removed {
		rt.markDone()
	}
	if r.redis != nil {
		ctx, cancel := redisCtx()
		r.deleteLeases(ctx, removed)
		cancel()
	}
	for _, rt := range removed {
		slog.Info("expose route revoked", "host", rt.HostLabel, "room", rt.RoomID)
		rt.invokeClose(CloseReason{})
	}
}

func (r *Registry) runSweep(ctx context.Context) {
	defer r.wg.Done()
	t := time.NewTicker(r.sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Recheck("")
		}
	}
}

// Close stops background lease refresh and sweep loops, unregisters all active
// local routes, deletes their Redis leases, and invokes each route's OnClose
// callback. Safe to call more than once (and safe if invoked re-entrantly from
// an OnClose callback).
func (r *Registry) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	routes := make([]*Route, 0, len(r.local))
	for k, rt := range r.local {
		routes = append(routes, rt)
		delete(r.local, k)
	}
	r.mu.Unlock()

	for _, rt := range routes {
		rt.markDone()
	}
	if r.cancel != nil {
		r.cancel()
	}
	r.wg.Wait()

	if r.redis != nil && len(routes) > 0 {
		ctx, cancel := redisCtx()
		r.deleteLeases(ctx, routes)
		cancel()
	}
	for _, rt := range routes {
		rt.invokeClose(CloseReason{})
	}
}

func newOwnerToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
