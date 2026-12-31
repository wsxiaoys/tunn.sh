package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/expose"
	"tunn.sh/internal/interedge"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/metrics"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

// live is where a server keeps its rooms and its live mesh: the mesh (on
// the room store, with its node directory and event bus) and the pairing
// links.
type live struct {
	mesh      *mesh.Mesh
	pair      *pair.Registry
	expose    *expose.Registry
	interEdge *interedge.Listener // nil without Config.EdgeAddr
	peers     *interedge.Pool     // nil without Config.EdgeAddr
	edgeAddr  string              // Config.EdgeAddr, resolved
	desc      string              // the choice, for the startup log
	stopMesh  func()              // cancels Redis mesh loops and closes the Redis client; nil for local
}

func (lv *live) close() {
	if lv.expose != nil {
		lv.expose.Close()
	}
	if lv.interEdge != nil {
		_ = lv.interEdge.Close()
	}
	if lv.peers != nil {
		lv.peers.Close()
	}
	if lv.stopMesh != nil {
		lv.stopMesh()
	}
}

// openLive picks the store, mesh and pairing together by the one switch,
// RedisURL: all on the Redis at RedisURL, sharing one client,
// or all local (rooms on RoomsDir). So a partial config cannot arise; an
// unreachable Redis fails here.
//
// With RedisURL, EdgeAddr also starts the inter-edge listener and the peer
// pool; "auto" resolves to this host's own address
// first. EdgeAddr without RedisURL is refused, "auto" included:
// with no shared directory there is no peer, so the address could only
// fail silently.
func openLive(cfg Config, m *metrics.Metrics, exposeHostKey []byte) (live, error) {
	switch {
	case cfg.RedisURL != "" && cfg.RoomsDir != "":
		return live{}, errors.New("config: RoomsDir and RedisURL are both set; use one")
	case cfg.RedisURL == "" && cfg.EdgeAddr != "":
		return live{}, errors.New("config: --edge-addr is set but the store is local (no TUNN_REDIS_URL): with no shared directory there is no peer edge; unset it or set TUNN_REDIS_URL")
	case cfg.RedisURL != "":
		edgeAddr, err := interedge.ResolveAddr(cfg.EdgeAddr, net.InterfaceAddrs)
		if err != nil {
			return live{}, fmt.Errorf("config: --edge-addr: %w", err)
		}
		if edgeAddr != "" {
			if err := interedge.CheckAddr(edgeAddr); err != nil {
				return live{}, fmt.Errorf("config: --edge-addr: %w", err)
			}
		}
		c, err := store.ConnectRedis(cfg.RedisURL)
		if err != nil {
			return live{}, err
		}
		if m != nil {
			c.AddHook(m.RedisHook())
		}
		// One edge id for the store's room.changed events, the mesh and the
		// inter-edge hello, so the mesh ignores exactly its own edge's
		// messages.
		edgeID := edgeIdentity()
		lv := live{edgeAddr: edgeAddr}
		st := store.NewCache(store.NewRedis(c, edgeID))
		// The mesh's lease refresh, event subscription and peer pool live as
		// long as the process. The lease advertises edgeAddr verbatim.
		ctx, stop := context.WithCancel(context.Background())
		lv.mesh = mesh.NewRedis(ctx, st, c, edgeID, edgeAddr, cfg.EdgeRegion)
		lv.expose = expose.New(ctx, expose.Options{
			HostKey:  exposeHostKey,
			Store:    st,
			Redis:    c,
			EdgeID:   edgeID,
			EdgeAddr: edgeAddr,
		})
		exposeEnabled := expose.NormalizeDomain(cfg.ExposeDomain) != ""
		if edgeAddr != "" {
			// Streams from peer edges carry either node splices or forwarded
			// public expose HTTP/WS/SSE requests.
			msh := lv.mesh
			exp := lv.expose
			lv.interEdge, err = interedge.Listen(edgeAddr, edgeID, func(st *yamux.Stream, peer string) {
				serveInterEdgeStream(ctx, st, peer, msh, exp, exposeEnabled, m)
			})
			lv.peers = lv.mesh.Peers()
		}
		if err != nil {
			lv.expose.Close()
			stop()
			_ = c.Close()
			return live{}, fmt.Errorf("inter-edge: %w", err)
		}
		var stopOnce sync.Once
		lv.stopMesh = func() {
			stopOnce.Do(func() {
				stop()
				_ = c.Close()
			})
		}
		// A claimer waits on room-scoped room.changed notifications for the
		// claimed link's room: an approval adds a member, a room.changed from
		// whichever edge approved.
		lv.pair = pair.NewRedis(c, func(roomID string) (<-chan struct{}, func()) {
			w := lv.mesh.WatchRoom(roomID, mesh.WatchRoomChanged)
			return w.C(), w.Close
		})
		lv.desc = "redis (edge " + edgeID + ")"
		if cfg.EdgeRegion != "" {
			lv.desc = "redis (edge " + edgeID + ", region " + cfg.EdgeRegion + ")"
		}
		return lv, nil
	default:
		st, err := store.Open(cfg.RoomsDir)
		if err != nil {
			return live{}, err
		}
		return live{
			mesh:   mesh.New(st),
			pair:   pair.New(),
			expose: expose.New(context.Background(), expose.Options{HostKey: exposeHostKey, Store: st}),
			desc:   "local",
		}, nil
	}
}

func serveInterEdgeStream(
	ctx context.Context,
	st *yamux.Stream,
	peer string,
	msh *mesh.Mesh,
	exp *expose.Registry,
	exposeEnabled bool,
	m *metrics.Metrics,
) {
	_ = st.SetDeadline(time.Now().Add(interedge.OpenTimeout))
	open, err := interedge.ReadOpen(st)
	if err != nil {
		slog.Warn("inter-edge stream read failed", "peer", peer, "err", err)
		_ = st.Close()
		return
	}
	if open.Kind == interedge.KindExposeHTTP {
		if !exposeEnabled || exp == nil {
			_ = interedge.WriteResult(st, interedge.ResultOffline)
			_ = st.Close()
			return
		}
		edgehttp.ServeInterEdgeExpose(ctx, st, open.Target, exp, m, slog.Default())
		return
	}
	msh.ServeSpliceOpen(st, peer, open)
}

// edgeIdentity names this edge in tunn:edge:<id>. The id is the hostname
// plus a random suffix: unique per process even when two edges share a
// host, and it need not survive a restart, as an edge's leases are
// ephemeral. Its inter-edge address is not derived from the hostname; it is
// Config.EdgeAddr.
func edgeIdentity() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "edge"
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return host + "-" + hex.EncodeToString(b)
}

// validateDownloadBaseURL validates cfg.DownloadBaseURL when non-empty and
// returns it with any trailing slash removed.
func validateDownloadBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return "", fmt.Errorf("bad download base URL %q", raw)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("bad download base URL %q", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}
