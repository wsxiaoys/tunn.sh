package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

// maxRelays is how many in-room relays the server signals in parallel: the
// caller races them and keeps the first that works.
const maxRelays = 2

const (
	// relayBindLifetimeMs is the Geneve bind window (in milliseconds) for R
	// and B to complete their 3-way anti-amplification bind before an unbound
	// slot is reclaimed.
	relayBindLifetimeMs = 15000
	// relaySteadyStateLifetimeMs is the idle timeout (in milliseconds) for a
	// bound Geneve forwarding slot on R.
	relaySteadyStateLifetimeMs = 600000
)

// relayTimeout bounds one relay setup (signaling R and B, both ways). A silent
// relay or target must not pin a node stream. It is a variable so a test can
// shorten it.
var relayTimeout = 5 * time.Second

// relayMergeWindow is how long setupRelays keeps collecting offers after the
// first relay confirms, so another relay that is nearly ready is folded in
// without ever making the caller wait on a slow one. It is a variable so a
// test can shorten it.
var relayMergeWindow = 80 * time.Millisecond

// externalRelayTimeout bounds the upstream POST /v1/amp query for amp relays,
// covering a cold edge→svc connection plus one TCP retransmit. It is a
// variable so a test can shorten it.
var externalRelayTimeout = 2 * time.Second

// externalRelayMaxBody caps the response body read from an exec upstream's
// amp query.
const externalRelayMaxBody = 16 << 10

// maxAmpNegCacheTTL caps the negative-cache duration honoured from an amp
// upstream's cache_ttl_sec response field.
const maxAmpNegCacheTTL = 300 * time.Second

// maxAmpNegCacheEntries bounds the size of Server.ampNegCache so a flood of
// rooms cannot grow the negative-cache map without limit.
const maxAmpNegCacheEntries = 4096

// ampNow returns the current time for amp negative-cache expiry checks. It is
// a variable so tests can advance time without sleeping.
var ampNow = time.Now

type ampNegCacheKey struct {
	upstream string
	roomID   string
}

type ampCaller struct {
	PublicIP   string           `json:"public_ip"`
	Region     string           `json:"region"`
	Candidates []link.Candidate `json:"candidates"`
}

type ampCallee struct {
	Node       string           `json:"node"`
	PublicIP   string           `json:"public_ip"`
	Region     string           `json:"region"`
	Candidates []link.Candidate `json:"candidates"`
}

type ampRequest struct {
	User    string    `json:"user"`
	RoomID  string    `json:"room_id"`
	Exit    bool      `json:"exit"`
	Exclude []string  `json:"exclude,omitempty"`
	From    ampCaller `json:"from"`
	To      ampCallee `json:"to"`
}

type externalRelay struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

type ampResponse struct {
	Relays      []externalRelay `json:"relays"`
	CacheTTLSec int             `json:"cache_ttl_sec,omitempty"`
}

// clientIP is the observed TCP source IP of a connection, as a bare unmapped
// IP string ("" when unknown). It is the node's PublicIP at this edge and the
// caller's proximity anchor in a relay pick.
func clientIP(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	return ip.Unmap().String()
}

// newRelayToken is a one-time, unpredictable token for a peer relay (either a
// Geneve bind token for R or a tunn-direct/3 punch token admitted by B). It is
// short enough for both Geneve BindReq and DirectSNI (MaxDirectSNIToken).
func newRelayToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// newRelayVNI generates a random non-zero 24-bit Geneve VNI (1..GeneveMaxVNI).
func newRelayVNI() uint32 {
	var b [3]byte
	for i := 0; i < 8; i++ {
		if _, err := rand.Read(b[:]); err != nil {
			return 0
		}
		v := uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
		if v != 0 {
			return v
		}
	}
	return 1
}

// relayTarget authorizes caller against arg with the same Mesh.Resolve check
// punch uses (waking an offline upstream-backed node if configured) and returns
// the resolved target.
func (s *Server) relayTarget(ctx context.Context, caller, arg string) (*mesh.Target, error) {
	_, host, err := resolveTarget(arg)
	if err != nil {
		s.metrics.IncSignal("peer_relay_arm", signalErrorResult(err))
		return nil, err
	}
	t, err := s.wakeOffline(ctx, caller, host)
	if err != nil {
		s.metrics.IncSignal("peer_relay_arm", signalErrorResult(err))
		return nil, err
	}
	return t, nil
}

// relaySignal runs the in-room peer-relay signaling for a caller's target over
// the multiplexed `signal` stream: it authorizes the caller, picks up to
// maxRelays in-room relays and signals each relay R and the target B over
// StreamRelay in parallel, answering with one RelayResp naming the relays the
// caller may race (or a "no peer relay available" error after a single round
// trip). ip is the caller's observed source IP (the proximity anchor in a relay
// pick).
func (s *Server) relaySignal(ctx context.Context, caller, ip, arg string, req link.RelayReq) (link.RelayResp, error) {
	t, err := s.relayTarget(ctx, caller, arg)
	if err != nil {
		return link.RelayResp{}, err
	}
	_, host, _ := resolveTarget(arg)
	return s.relayOffers(ctx, caller, ip, host, t, req), nil
}

const (
	// maxRelayExclude caps how many unique relay names a caller may pass in
	// RelayReq.Exclude so an untrusted caller cannot inflate allocations or
	// upstream POST /v1/amp payloads.
	maxRelayExclude = 32
	// maxRelayExcludeNameLen caps the byte length of each RelayReq.Exclude entry.
	maxRelayExcludeNameLen = 128
)

func cleanExclude(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	capHint := min(len(in), maxRelayExclude)
	seen := make(map[string]struct{}, capHint)
	out := make([]string, 0, capHint)
	for _, name := range in {
		name = strings.TrimSpace(name)
		if name == "" || len(name) > maxRelayExcludeNameLen {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, name)
		if len(out) >= maxRelayExclude {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// relayOffers picks the in-room relays for a resolved target and arms them,
// merging any amp relays returned by exec upstreams advertising ExecCapAmp.
func (s *Server) relayOffers(ctx context.Context, caller, ip, hostB string, t *mesh.Target, req link.RelayReq) link.RelayResp {
	exclude := cleanExclude(req.Exclude)
	var (
		extCh       chan []externalRelay
		extCtx      context.Context
		extCancel   context.CancelFunc
		mergeWindow time.Duration
		sigTimeout  time.Duration
		start       time.Time
	)
	if len(s.execUpstreams) > 0 && s.execClient != nil {
		if nodeName, err := mesh.ParseTarget(hostB); err == nil {
			now := ampNow()
			if ampNames := s.ampUpstreamsToQuery(t.Room(), now); len(ampNames) > 0 {
				anchors := s.Mesh.RelayAnchors(t.Room(), t.NodeKey(), ip, req.Candidates)
				ampReq := ampRequest{
					User:    ExecCapAmp,
					RoomID:  t.Room(),
					Exit:    req.Exit,
					Exclude: exclude,
					From: ampCaller{
						PublicIP:   anchors.Caller.PublicIP,
						Region:     anchors.Caller.Region,
						Candidates: anchors.Caller.Candidates,
					},
					To: ampCallee{
						Node:       nodeName,
						PublicIP:   anchors.Callee.PublicIP,
						Region:     anchors.Callee.Region,
						Candidates: anchors.Callee.Candidates,
					},
				}
				extTimeout := externalRelayTimeout
				mergeWindow = relayMergeWindow
				sigTimeout = relayTimeout
				baseCtx := ctx
				if baseCtx == nil {
					baseCtx = context.Background()
				}
				extCtx, extCancel = context.WithTimeout(baseCtx, extTimeout)
				defer extCancel()
				start = time.Now()
				extCh = make(chan []externalRelay, 1)
				go func() {
					extCh <- s.queryAmpUpstreams(extCtx, ampNames, ampReq, extTimeout)
				}()
			}
		}
	}

	var offers []link.RelayOffer
	if !req.Exit {
		peers := s.Mesh.PickRelays(t.Room(), caller, t.NodeKey(), ip, req.Candidates, maxRelays, exclude...)
		offers = s.setupRelays(ctx, caller, hostB, t, peers, req.Candidates)
	}

	if extCh != nil {
		var extRelays []externalRelay
		if len(offers) > 0 {
			select {
			case extRelays = <-extCh:
			default:
				if rem := mergeWindow - time.Since(start); rem > 0 {
					timer := time.NewTimer(rem)
					select {
					case extRelays = <-extCh:
					case <-timer.C:
					case <-extCtx.Done():
					}
					timer.Stop()
				}
			}
		} else {
			extRelays = <-extCh
		}
		if len(extRelays) > 0 {
			offers = append(offers, s.setupExternalRelays(ctx, caller, hostB, t, extRelays, sigTimeout)...)
		}
	}

	if len(offers) == 0 {
		s.metrics.IncSignal("peer_relay_arm", "no_relay")
		return link.RelayResp{Error: "no peer relay available", Code: link.ErrCodeNoRelay}
	}
	s.metrics.IncSignal("peer_relay_arm", "ok")
	return link.RelayResp{OK: true, Relays: offers}
}

func (s *Server) ampUpstreamsToQuery(roomID string, now time.Time) []string {
	var names []string
	for name, upstream := range s.execUpstreams {
		if !upstream.hasCap(ExecCapAmp) {
			continue
		}
		if s.ampNegCached(name, roomID, now) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *Server) ampNegCached(upstreamName, roomID string, now time.Time) bool {
	s.ampNegCacheMu.Lock()
	defer s.ampNegCacheMu.Unlock()
	if len(s.ampNegCache) == 0 {
		return false
	}
	key := ampNegCacheKey{upstream: upstreamName, roomID: roomID}
	exp, ok := s.ampNegCache[key]
	if !ok {
		return false
	}
	if now.Before(exp) {
		return true
	}
	delete(s.ampNegCache, key)
	return false
}

func (s *Server) setAmpNegCache(upstreamName, roomID string, ttlSec int) {
	if ttlSec <= 0 {
		return
	}
	if maxSec := int(maxAmpNegCacheTTL / time.Second); ttlSec > maxSec {
		ttlSec = maxSec
	}
	now := ampNow()
	ttl := time.Duration(ttlSec) * time.Second
	exp := now.Add(ttl)
	key := ampNegCacheKey{upstream: upstreamName, roomID: roomID}
	s.ampNegCacheMu.Lock()
	defer s.ampNegCacheMu.Unlock()
	if s.ampNegCache == nil {
		s.ampNegCache = make(map[ampNegCacheKey]time.Time)
	}
	if _, exists := s.ampNegCache[key]; !exists && len(s.ampNegCache) >= maxAmpNegCacheEntries {
		for k, e := range s.ampNegCache {
			if !now.Before(e) {
				delete(s.ampNegCache, k)
			}
		}
		if len(s.ampNegCache) >= maxAmpNegCacheEntries {
			var (
				evictKey ampNegCacheKey
				evictExp time.Time
				first    = true
			)
			for k, e := range s.ampNegCache {
				if first || e.Before(evictExp) {
					evictKey = k
					evictExp = e
					first = false
				}
			}
			if !first {
				delete(s.ampNegCache, evictKey)
			}
		}
	}
	s.ampNegCache[key] = exp
}

func (s *Server) queryAmpUpstreams(ctx context.Context, names []string, payload ampRequest, timeout time.Duration) []externalRelay {
	results := make([][]externalRelay, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		upstream := s.execUpstreams[name]
		if upstream == nil {
			continue
		}
		wg.Add(1)
		go func(i int, name string, upstream *ExecUpstream) {
			defer wg.Done()
			results[i] = s.queryAmpRelaysTimeout(ctx, name, upstream, payload, timeout)
		}(i, name, upstream)
	}
	wg.Wait()

	var excluded map[string]bool
	for _, name := range payload.Exclude {
		if norm := strings.ToLower(strings.TrimSpace(name)); norm != "" {
			if excluded == nil {
				excluded = make(map[string]bool, len(payload.Exclude))
			}
			excluded[norm] = true
		}
	}

	merged := make([]externalRelay, 0, maxRelays)
	seen := make(map[string]bool, maxRelays)
	for _, list := range results {
		for _, r := range list {
			if len(excluded) > 0 && excluded[strings.ToLower(strings.TrimSpace(r.Name))] {
				continue
			}
			addrKey := net.JoinHostPort(strings.ToLower(r.Host), strconv.Itoa(r.Port))
			if seen[addrKey] {
				continue
			}
			seen[addrKey] = true
			merged = append(merged, r)
			if len(merged) >= maxRelays {
				return merged
			}
		}
	}
	return merged
}

func (s *Server) queryAmpRelaysTimeout(ctx context.Context, upstreamName string, upstream *ExecUpstream, payload ampRequest, timeout time.Duration) []externalRelay {
	if upstream == nil || !upstream.hasCap(ExecCapAmp) || s.execClient == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := s.buildExecRequest(reqCtx, upstream.URL, ampPath, payload, "")
	if err != nil {
		slog.Debug("amp relays request build failed", "upstream", upstreamName, "room", payload.RoomID, "node", payload.To.Node, "err", err)
		return nil
	}

	resp, err := s.execClient.Do(req)
	if err != nil {
		slog.Debug("amp relays request failed", "upstream", upstreamName, "room", payload.RoomID, "node", payload.To.Node, "err", err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, externalRelayMaxBody))
		slog.Debug("amp relays non-200 response", "upstream", upstreamName, "room", payload.RoomID, "node", payload.To.Node, "status", resp.StatusCode)
		return nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, externalRelayMaxBody+1))
	if err != nil {
		slog.Debug("amp relays body read failed", "upstream", upstreamName, "room", payload.RoomID, "node", payload.To.Node, "err", err)
		return nil
	}
	if len(body) > externalRelayMaxBody {
		slog.Debug("amp relays body exceeded limit", "upstream", upstreamName, "room", payload.RoomID, "node", payload.To.Node)
		return nil
	}

	var parsed ampResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		slog.Debug("amp relays malformed json", "upstream", upstreamName, "room", payload.RoomID, "node", payload.To.Node, "err", err)
		return nil
	}

	valid := make([]externalRelay, 0, len(parsed.Relays))
	for _, r := range parsed.Relays {
		if strings.TrimSpace(r.Name) == "" || !isValidExternalRelayHost(r.Host) || r.Port < 1 || r.Port > 65535 {
			continue
		}
		valid = append(valid, r)
	}
	if len(valid) == 0 {
		if len(payload.Exclude) == 0 {
			s.setAmpNegCache(upstreamName, payload.RoomID, parsed.CacheTTLSec)
		}
		return nil
	}
	return valid
}

func isValidExternalRelayHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == ""
}

func (s *Server) setupExternalRelays(ctx context.Context, caller, hostB string, tB *mesh.Target, relays []externalRelay, timeout time.Duration) []link.RelayOffer {
	offers := make([]link.RelayOffer, 0, len(relays))
	for _, r := range relays {
		vni := newRelayVNI()
		punchTok := newRelayToken()
		if vni == 0 || punchTok == "" {
			continue
		}
		exp := time.Now().Add(relayTokenTTL)
		tokA, err := signRelayToken(s.execSigner, vni, tB.Room(), relayTokenRoleA, exp)
		if err != nil {
			continue
		}
		tokB, err := signRelayToken(s.execSigner, vni, tB.Room(), relayTokenRoleB, exp)
		if err != nil {
			continue
		}
		cands := []link.Candidate{{Type: "host", Host: r.Host, Port: r.Port}}

		go func(vni uint32, cands []link.Candidate, tokB, punchTok string) {
			stB, err := s.openRelay(ctx, caller, hostB, tB, link.RelayControl{
				Role:           "target",
				VNI:            vni,
				RelayCands:     cands,
				Token:          tokB,
				PunchToken:     punchTok,
				BindLifetimeMs: relayBindLifetimeMs,
			}, timeout)
			if err == nil {
				stB.Close()
			}
		}(vni, cands, tokB, punchTok)

		offers = append(offers, link.RelayOffer{
			Name:          r.Name,
			Candidates:    cands,
			VNI:           vni,
			Token:         tokA,
			TargetHostKey: tB.HostKey(),
			PunchToken:    punchTok,
			Amp:           true,
		})
	}
	return offers
}

// setupRelays arms each picked relay in parallel and returns the offers that
// succeeded. It does not wait for every relay: once the first offer is in, it
// keeps collecting for relayMergeWindow (to fold in another nearly-ready
// relay) and then returns, so a slow or timing-out relay never stalls a ready
// one for relayTimeout. A relay that is still working when setupRelays returns
// finishes in its own bounded goroutine, so it neither leaks nor blocks the
// caller. Offers are returned in the picker's best-first order regardless of
// arrival order.
func (s *Server) setupRelays(ctx context.Context, caller, hostB string, tB *mesh.Target, peers []mesh.RelayPeer, aCands []link.Candidate) []link.RelayOffer {
	n := len(peers)
	if n == 0 {
		return nil
	}
	type result struct {
		idx   int
		offer link.RelayOffer
		ok    bool
	}
	// A buffered channel sized to the peer count means a setup goroutine that
	// finishes after setupRelays has returned never blocks on its send.
	ch := make(chan result, n)
	for i, p := range peers {
		go func(i int, p mesh.RelayPeer) {
			offer, ok := s.setupRelay(ctx, caller, hostB, tB, p, aCands)
			ch <- result{idx: i, offer: offer, ok: ok}
		}(i, p)
	}

	var (
		got       = make([]bool, n)
		at        = make([]link.RelayOffer, n)
		count     int
		remaining = n
		window    <-chan time.Time
		timer     *time.Timer
	)
	for remaining > 0 {
		select {
		case r := <-ch:
			remaining--
			if r.ok && !got[r.idx] {
				got[r.idx] = true
				at[r.idx] = r.offer
				count++
			}
			// The first confirmation opens a short merge window; if every
			// relay has already answered, the loop simply ends.
			if count > 0 && remaining > 0 && timer == nil {
				timer = time.NewTimer(relayMergeWindow)
				window = timer.C
			}
		case <-window:
			remaining = 0
		case <-ctx.Done():
			remaining = 0
		}
	}
	if timer != nil {
		timer.Stop()
	}
	if ctx.Err() != nil {
		return nil
	}
	if count == 0 {
		return nil
	}
	offers := make([]link.RelayOffer, 0, count)
	for i := 0; i < n; i++ {
		if got[i] {
			offers = append(offers, at[i])
		}
	}
	return offers
}

// setupRelay arms one relay R for a caller ↔ target B pairing: it mints the
// two tokens and signals R (open the pairing slot) and B (dial R) concurrently.
// R's confirmation gates the offer — it is the relay the caller's own leg dials
// and pins — so the caller never waits on B's round trip; B's leg is under way
// in its own bounded goroutine by then.
func (s *Server) setupRelay(ctx context.Context, caller, hostB string, tB *mesh.Target, p mesh.RelayPeer, aCands []link.Candidate) (link.RelayOffer, bool) {
	// The relay node is reached as the caller reaches any other node (the
	// same Allowed check): a node caller can only relay through a node it may
	// reach, a device through any.
	hostR := mesh.TargetHost(p.Name)
	tR, err := s.Mesh.Resolve(caller, hostR)
	if err != nil {
		return link.RelayOffer{}, false
	}
	vni := newRelayVNI()
	tokA, tokB, punchTok := newRelayToken(), newRelayToken(), newRelayToken()
	if vni == 0 || tokA == "" || tokB == "" || punchTok == "" {
		return link.RelayOffer{}, false
	}
	// Read the bound once, here in setupRelay's own goroutine: a test that
	// shortens relayTimeout joins this goroutine, so the read cannot race the
	// restore, and the B goroutine below carries the value instead of reading
	// the var itself.
	timeout := relayTimeout

	// Signal B in parallel with R. The goroutine is bounded by timeout
	// (openRelay closes the stream on its timer) and closes its own stream, so
	// it never leaks whether or not R confirms; a B that fails or is torn down
	// leaves R's slot unused and the caller simply never uses that token.
	go func() {
		stB, err := s.openRelay(ctx, caller, hostB, tB, link.RelayControl{
			Role:           "target",
			VNI:            vni,
			RelayCands:     tR.Candidates(),
			Token:          tokB,
			PunchToken:     punchTok,
			BindLifetimeMs: relayBindLifetimeMs,
		}, timeout)
		if err == nil {
			stB.Close()
		}
	}()

	stR, err := s.openRelay(ctx, caller, hostR, tR, link.RelayControl{
		Role:                  "relay",
		VNI:                   vni,
		TokenA:                tokA,
		TokenB:                tokB,
		PeerACands:            aCands,
		PeerBCands:            tB.Candidates(),
		BindLifetimeMs:        relayBindLifetimeMs,
		SteadyStateLifetimeMs: relaySteadyStateLifetimeMs,
	}, timeout)
	if err != nil {
		// R is the forwarding authority, so without it the B leg is moot; B's
		// goroutine terminates on its own bound and closes its stream.
		return link.RelayOffer{}, false
	}
	// The relay control stream carries only the arm/ack; the forwarding slot
	// lives on R's table, so the stream is closed here, not held for B.
	stR.Close()

	// Caller A binds with R using (vni, tokA) and then handshakes tunn-direct/3
	// end-to-end with B using (TargetHostKey, PunchToken).
	return link.RelayOffer{
		Name:          p.Name,
		Candidates:    tR.Candidates(),
		VNI:           vni,
		Token:         tokA,
		TargetHostKey: tB.HostKey(),
		PunchToken:    punchTok,
	}, true
}

// openRelay opens a StreamRelay to t with its one RelayControl line pipelined
// behind the open (Mesh.OpenWithPayload), so a cross-edge stream pays one
// inter-edge round trip, not two, and awaits the node's confirmation. If the
// open fails with mesh.ErrOffline (for example after an inter-edge splice hit
// a stale lease), it attempts one wake, re-resolves, and re-opens once within
// the same timeout bound. The wait is bounded by timeout: on the timer it
// closes the stream, which unblocks the read.
func (s *Server) openRelay(ctx context.Context, caller, host string, t *mesh.Target, ctrl link.RelayControl, timeout time.Duration) (*mesh.Stream, error) {
	var buf bytes.Buffer
	if err := proto.WriteRelayLine(&buf, ctrl); err != nil {
		return nil, err
	}
	payload := buf.Bytes()
	deadline := time.Now().Add(timeout)
	st, err := s.Mesh.OpenWithPayload(t, proto.StreamRelay, payload)
	if err != nil && errors.Is(err, mesh.ErrOffline) {
		if ctx == nil {
			ctx = context.Background()
		}
		stale := t.LeaseEpoch()
		wakeCtx, cancel := context.WithDeadline(ctx, deadline)
		werr := s.wakeIfOffline(wakeCtx, caller, host, err, stale, stale != "")
		cancel()
		if werr != nil {
			return nil, werr
		}
		t, err = s.Mesh.Resolve(caller, host)
		if err != nil {
			return nil, err
		}
		st, err = s.Mesh.OpenWithPayload(t, proto.StreamRelay, payload)
	}
	if err != nil {
		return nil, err
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		st.Close()
		return nil, context.DeadlineExceeded
	}
	stopCancel := context.AfterFunc(ctx, st.Close)
	defer stopCancel()
	timer := time.AfterFunc(rem, st.Close)
	defer timer.Stop()
	var resp link.RelayControlResp
	if err := proto.ReadRelayLine(st, &resp); err != nil {
		st.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if !resp.OK {
		st.Close()
		if resp.Error != "" {
			return nil, errors.New(resp.Error)
		}
		return nil, errors.New("relay refused the pairing")
	}
	return st, nil
}
