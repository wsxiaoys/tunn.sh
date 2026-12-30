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

// maxRelays is how many in-room relays (and how many external AMP relays) the
// server arms in parallel: the caller races them and keeps the first that works.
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

// externalRelayTimeout bounds the upstream POST /v1/amp query for amp relays,
// covering a cold edge->svc connection plus one TCP retransmit. It is a
// variable so a test can shorten it.
var externalRelayTimeout = 2 * time.Second

// externalRelayMaxBody caps the response body read from an exec upstream's
// amp query.
const externalRelayMaxBody = 16 << 10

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
	Relays []externalRelay `json:"relays"`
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

const (
	// maxRelayExclude caps how many unique relay names a caller may pass in
	// RelayReq.Exclude so an untrusted caller cannot inflate allocations or
	// upstream POST /v1/amp payloads.
	maxRelayExclude = 32
	// maxRelayExcludeNameLen caps the byte length of each RelayReq.Exclude entry.
	maxRelayExcludeNameLen = 128
)

func cleanExclude(in []string) ([]string, map[string]struct{}) {
	return mesh.NormalizeRelayExclude(in, maxRelayExclude, maxRelayExcludeNameLen)
}

// relaySignalStream authorizes caller against arg, runs all picked in-room
// peer-relay setups and all ExecCapAmp upstream POST /v1/amp queries
// concurrently, emits each ready offer immediately as a More:true frame, and
// finishes with a terminal More:false frame.
func (s *Server) relaySignalStream(ctx context.Context, caller, ip, arg string, req link.RelayReq, reqID uint64, emit func(proto.SignalResp) error) {
	if ctx == nil {
		ctx = context.Background()
	}
	t, err := s.relayTarget(ctx, caller, arg)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		_ = emit(proto.SignalResp{ID: reqID, Error: err.Error(), Code: signalErrorCode(err)})
		return
	}
	_, hostB, _ := resolveTarget(arg)

	excludeNames, excludeSet := cleanExclude(req.Exclude)
	sigTimeout := relayTimeout
	extTimeout := externalRelayTimeout

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	var (
		emitMu  sync.Mutex
		emitted int
	)
	emitOffers := func(offers []link.RelayOffer) {
		if len(offers) == 0 {
			return
		}
		b, err := json.Marshal(link.RelayResp{OK: true, Relays: offers})
		if err != nil {
			return
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		if streamCtx.Err() != nil {
			return
		}
		if err := emit(proto.SignalResp{ID: reqID, OK: true, More: true, Payload: b}); err != nil {
			streamCancel()
			return
		}
		emitted += len(offers)
	}

	var wg sync.WaitGroup

	// Pick and arm in-room peer relays (for both SSH and Exit traffic).
	peers := s.Mesh.PickRelays(t.Room(), caller, t.NodeKey(), ip, req.Candidates, maxRelays, excludeSet)
	for _, p := range peers {
		wg.Add(1)
		go func(p mesh.RelayPeer) {
			defer wg.Done()
			offer, ok := s.setupRelay(context.WithoutCancel(ctx), streamCtx, caller, hostB, t, p, req.Candidates, sigTimeout)
			if !ok || streamCtx.Err() != nil {
				return
			}
			emitOffers([]link.RelayOffer{offer})
		}(p)
	}

	// Query all configured ExecCapAmp upstreams concurrently without canceling
	// them when an in-room relay confirms first.
	if len(s.execUpstreams) > 0 && s.execClient != nil {
		if nodeName, err := mesh.ParseTarget(hostB); err == nil {
			if ampNames := s.ampUpstreamsToQuery(); len(ampNames) > 0 {
				anchors := s.Mesh.RelayAnchors(t.Room(), t.NodeKey(), ip, req.Candidates)
				if samePublicIP(anchors.Caller.PublicIP, anchors.Callee.PublicIP) {
					ampNames = nil
				}
				ampReq := ampRequest{
					User:    ExecCapAmp,
					RoomID:  t.Room(),
					Exit:    req.Exit,
					Exclude: excludeNames,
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
				var (
					ampMu    sync.Mutex
					ampSeen  = make(map[string]struct{}, maxRelays)
					ampCount int
				)
				for _, name := range ampNames {
					upstream := s.execUpstreams[name]
					if upstream == nil {
						continue
					}
					wg.Add(1)
					go func(name string, upstream *ExecUpstream) {
						defer wg.Done()
						list := s.queryAmpRelaysTimeout(streamCtx, name, upstream, ampReq, extTimeout)
						if len(list) == 0 || streamCtx.Err() != nil {
							return
						}
						var accepted []externalRelay
						ampMu.Lock()
						for _, r := range list {
							if ampCount >= maxRelays {
								break
							}
							if len(excludeSet) > 0 {
								if _, skip := excludeSet[strings.ToLower(strings.TrimSpace(r.Name))]; skip {
									continue
								}
							}
							addrKey := net.JoinHostPort(strings.ToLower(r.Host), strconv.Itoa(r.Port))
							if _, dup := ampSeen[addrKey]; dup {
								continue
							}
							ampSeen[addrKey] = struct{}{}
							ampCount++
							accepted = append(accepted, r)
						}
						ampMu.Unlock()
						if len(accepted) == 0 || streamCtx.Err() != nil {
							return
						}
						offers := s.setupExternalRelays(context.WithoutCancel(ctx), caller, hostB, t, accepted, sigTimeout)
						emitOffers(offers)
					}(name, upstream)
				}
			}
		}
	}

	wg.Wait()

	if streamCtx.Err() != nil {
		return
	}
	var term link.RelayResp
	if emitted == 0 {
		s.metrics.IncSignal("peer_relay_arm", "no_relay")
		term = link.RelayResp{Error: "no peer relay available", Code: link.ErrCodeNoRelay}
	} else {
		s.metrics.IncSignal("peer_relay_arm", "ok")
		term = link.RelayResp{OK: true}
	}
	b, err := json.Marshal(term)
	if err != nil {
		_ = emit(proto.SignalResp{ID: reqID, Error: err.Error()})
		return
	}
	_ = emit(proto.SignalResp{ID: reqID, OK: true, Payload: b})
}

func (s *Server) ampUpstreamsToQuery() []string {
	var names []string
	for name, upstream := range s.execUpstreams {
		if !upstream.hasCap(ExecCapAmp) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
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
		return nil
	}
	return valid
}

// samePublicIP reports whether a and b represent the same non-empty IP address
// (handling IPv4-mapped IPv6 forms identically to the AMP relay selector).
func samePublicIP(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	pa, errA := netip.ParseAddr(a)
	pb, errB := netip.ParseAddr(b)
	if errA == nil && errB == nil {
		return pa.Unmap() == pb.Unmap()
	}
	return false
}

func isValidExternalRelayHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == ""
}

func (s *Server) setupExternalRelays(bCtx context.Context, caller, hostB string, tB *mesh.Target, relays []externalRelay, timeout time.Duration) []link.RelayOffer {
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
			stB, err := s.openRelay(bCtx, caller, hostB, tB, link.RelayControl{
				Role:           "target",
				VNI:            vni,
				RelayCands:     cands,
				Token:          tokB,
				PunchToken:     punchTok,
				BindLifetimeMs: relayBindLifetimeMs,
			}, timeout)
			if err != nil {
				slog.Debug("amp relay target arm failed", "host", hostB, "vni", vni, "err", err)
				return
			}
			stB.Close()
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

// setupRelay arms one relay R for a caller <-> target B pairing: it mints the
// two tokens and signals R (open the pairing slot) and B (dial R) concurrently.
// R's confirmation gates the offer — it is the relay the caller's own leg dials
// and pins — so the caller never waits on B's round trip; B's leg is under way
// in its own bounded goroutine by then (using bCtx so returning the offer does
// not cancel B's arming).
func (s *Server) setupRelay(bCtx, rCtx context.Context, caller, hostB string, tB *mesh.Target, p mesh.RelayPeer, aCands []link.Candidate, timeout time.Duration) (link.RelayOffer, bool) {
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

	// Signal B in parallel with R. The goroutine is bounded by timeout
	// (openRelay closes the stream on its timer) and closes its own stream, so
	// it never leaks whether or not R confirms; a B that fails or is torn down
	// leaves R's slot unused and the caller simply never uses that token.
	bArmCtx, bArmCancel := context.WithCancel(bCtx)
	go func() {
		defer bArmCancel()
		stB, err := s.openRelay(bArmCtx, caller, hostB, tB, link.RelayControl{
			Role:           "target",
			VNI:            vni,
			RelayCands:     tR.Candidates(),
			Token:          tokB,
			PunchToken:     punchTok,
			BindLifetimeMs: relayBindLifetimeMs,
		}, timeout)
		if err != nil {
			slog.Debug("peer relay target arm failed", "host", hostB, "vni", vni, "err", err)
			return
		}
		stB.Close()
	}()

	stR, err := s.openRelay(rCtx, caller, hostR, tR, link.RelayControl{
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
		// R is the forwarding authority, so without it the B leg is moot.
		bArmCancel()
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
	if ctrl.Role == "relay" && !t.Serves(proto.StreamRelay) {
		return nil, mesh.Unsupported(proto.StreamRelay)
	}
	var buf bytes.Buffer
	if err := proto.WriteRelayLine(&buf, ctrl); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	payload := buf.Bytes()
	deadline := time.Now().Add(timeout)
	openCtx, cancelOpen := context.WithDeadline(ctx, deadline)
	defer cancelOpen()
	st, err := s.Mesh.OpenWithPayload(openCtx, t, proto.StreamRelay, payload)
	if err != nil && errors.Is(err, mesh.ErrOffline) {
		stale := t.LeaseEpoch()
		werr := s.wakeIfOffline(openCtx, caller, host, err, stale, stale != "")
		if werr != nil {
			return nil, werr
		}
		t, err = s.Mesh.Resolve(caller, host)
		if err != nil {
			return nil, err
		}
		if ctrl.Role == "relay" && !t.Serves(proto.StreamRelay) {
			return nil, mesh.Unsupported(proto.StreamRelay)
		}
		st, err = s.Mesh.OpenWithPayload(openCtx, t, proto.StreamRelay, payload)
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
