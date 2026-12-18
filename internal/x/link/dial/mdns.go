package dial

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/mdns"
)

// defaultMDNSTimeout bounds how long learnPeer waits for mDNS LAN discovery
// after a fast relay failure (e.g. connection refused when offline).
const defaultMDNSTimeout = 1 * time.Second

// mdnsResult carries the outcome of an async mDNS discovery + LAN direct dial.
type mdnsResult struct {
	peer peer
	win  *winner
}

func (r *runner) mdnsTimeout() time.Duration {
	if r.cfg.MDNSTimeout > 0 {
		return r.cfg.MDNSTimeout
	}
	return defaultMDNSTimeout
}

// mdnsRoom returns the room ID to use for passive mDNS LAN discovery, or ""
// when mDNS is disabled (TUNN_MDNS=false) or no room is known. Precedence:
// Config.Room → TUNN_ROOM env → $StateDir/daemon.json ("room" field).
func (r *runner) mdnsRoom() string {
	if !env.Bool("TUNN_MDNS", true) {
		return ""
	}
	if room := strings.TrimSpace(r.cfg.Room); room != "" {
		return room
	}
	if room := strings.TrimSpace(os.Getenv("TUNN_ROOM")); room != "" {
		return room
	}
	// Avoid reading host-global state in isolated unit tests that inject a
	// socket without setting Room or mdnsTransports.
	if r.cfg.StateDir == "" || (r.cfg.newSocket != nil && len(r.cfg.mdnsTransports) == 0) {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(r.cfg.StateDir, "daemon.json"))
	if err != nil {
		return ""
	}
	var st struct {
		Room string `json:"room"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return ""
	}
	return strings.TrimSpace(st.Room)
}

// discoverMDNS passively listens on the LAN multicast group (Advertise: false)
// for a node matching (room, r.cfg.Target), returning a peer populated with
// its LAN host candidates, ed25519 host public key, resume capability, and the
// room-derived off-relay LANAuthToken.
func (r *runner) discoverMDNS(ctx context.Context, room string) (peer, bool) {
	roomTok := mdns.RoomToken(room)
	peerTag := mdns.PeerTag(room, r.cfg.Target)
	lanTok := mdns.LANAuthToken(room)
	if roomTok == "" || peerTag == "" || lanTok == "" {
		return peer{}, false
	}
	svc, err := mdns.New(mdns.Config{
		Advertise:       false,
		Transports:      r.cfg.mdnsTransports,
		InitialInterval: 150 * time.Millisecond,
	})
	if err != nil {
		r.dbg("mdns: %v", err)
		return peer{}, false
	}
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.Run(mctx)
	}()
	defer func() {
		cancel()
		_ = svc.Close()
		<-done
	}()

	found, ok := svc.Lookup(mctx, roomTok, peerTag)
	if !ok {
		return peer{}, false
	}
	cands := make([]proto.Candidate, 0, len(found.Addrs))
	for _, ip := range found.Addrs {
		cands = append(cands, proto.Candidate{
			Type: "host",
			Host: ip.Unmap().String(),
			Port: int(found.Port),
		})
	}
	if len(cands) == 0 {
		return peer{}, false
	}
	return peer{
		cands:   cands,
		hostPub: found.HostPub,
		resume:  found.Resume,
		token:   lanTok,
	}, true
}

// mdnsDirectRace dials a peer discovered via mDNS over the existing direct QUIC
// machinery (directTLS + dialWinner), returning the first winning LAN link or
// nil if no candidate answers.
func (r *runner) mdnsDirectRace(ctx context.Context, p peer) *winner {
	if len(p.cands) == 0 || p.hostPub == nil || p.token == "" {
		return nil
	}
	var flags byte
	if p.resume && env.Bool("TUNN_RESUME", true) {
		flags = proto.DirectFlagResume
	}
	tlsx := r.directTLS(p.hostPub, p.token, flags)
	cands := orderCandidates(p.cands)
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan *winner, len(cands))
	for _, c := range cands {
		go func(c proto.Candidate) {
			cctx, ccancel := context.WithTimeout(rctx, lanDialTimeout)
			defer ccancel()
			w, err := r.dialWinner(cctx, c, "direct", p.token, tlsx, nil, false)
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
			cancel()
			continue
		}
		_ = w.rw.Close()
	}
	return first
}

// startMDNSDiscovery launches passive mDNS discovery (and immediate LAN direct
// dial on a hit) in the background, independent of the relay. Returns nil when
// mDNS is disabled or no room is known.
func (r *runner) startMDNSDiscovery(ctx context.Context) <-chan mdnsResult {
	room := r.mdnsRoom()
	if room == "" {
		return nil
	}
	ch := make(chan mdnsResult, 1)
	go func() {
		p, ok := r.discoverMDNS(ctx, room)
		if !ok {
			ch <- mdnsResult{}
			return
		}
		r.dbg("mdns: discovered %s (%d candidate(s))", r.cfg.Target, len(p.cands))
		w := r.mdnsDirectRace(ctx, p)
		ch <- mdnsResult{peer: p, win: w}
	}()
	return ch
}

// drainMDNSResult closes any late winner produced by an mDNS discovery race
// that lost to the relay or another early path.
func drainMDNSResult(ch <-chan mdnsResult) {
	if ch == nil {
		return
	}
	if res := <-ch; res.win != nil {
		_ = res.win.rw.Close()
	}
}
