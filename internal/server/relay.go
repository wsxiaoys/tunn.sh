package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"charm.land/ssh"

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

// relayTimeout bounds one relay setup (caller request read and signaling R and
// B, both ways). A silent caller, relay, or target must not pin a session or
// node stream. It is a variable so a test can shorten it.
var relayTimeout = 5 * time.Second

var errRelayTimeout = errors.New("timed out reading the relay request")

// relayMergeWindow is how long setupRelays keeps collecting offers after the
// first relay confirms, so another relay that is nearly ready is folded in
// without ever making the caller wait on a slow one. It is a variable so a
// test can shorten it.
var relayMergeWindow = 80 * time.Millisecond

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

// cmdRelay is `ssh tunn.sh relay <target>`: the in-room peer-relay signaling
// of a `tunn dial` caller's rung 3. It authorizes the caller against targetKey
// with the same Mesh.Resolve check `punch` uses, reads the caller's RelayReq
// (its candidates), picks up to maxRelays in-room relays, and signals each
// relay R and the target B over StreamRelay in parallel. The caller gets one
// RelayResp naming the relays it may race; a room with no eligible relay gets
// "no peer relay available" after a single round trip, so the caller falls
// straight back to the central relay.
//
// Every stream is bounded by relayTimeout and the node streams are closed on
// the way out, so a silent node never pins one.
func (s *Server) cmdRelay(sess ssh.Session, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: relay <name>")
		return 2
	}
	caller := sessionKey(sess)
	// Authorize the caller before reading its request, so a denied or unknown
	// target fails without waiting on input (matching cmdPunch).
	t, err := s.relayTarget(sess.Context(), caller, args[0])
	if err != nil {
		writeRelayErr(sess, err)
		return 1
	}
	var req link.RelayReq
	if err := readRelayReq(sess, relayTimeout, &req); err != nil {
		if errors.Is(err, errRelayTimeout) {
			s.metrics.IncSignal("peer_relay_arm", "timeout")
		} else {
			s.metrics.IncSignal("peer_relay_arm", "error")
		}
		fmt.Fprintf(sess.Stderr(), "tunn.sh: relay: %v\n", err)
		return 1
	}
	return s.writeRelayResp(sess, s.relayOffers(caller, clientIP(sess.RemoteAddr()), t, req))
}

// readRelayReq reads the caller's one-line RelayReq bounded by timeout, so a
// caller that never writes does not pin the command. On the timer it closes
// the session, which unblocks the read.
func readRelayReq(sess ssh.Session, timeout time.Duration, req *link.RelayReq) error {
	timedOut := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		close(timedOut)
		_ = sess.Close()
	})
	defer timer.Stop()
	err := proto.ReadRelayLine(sess, req)
	select {
	case <-timedOut:
		return errRelayTimeout
	default:
	}
	return err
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

// relaySignal runs the in-room peer-relay signaling for a caller's target: it
// authorizes the caller, picks up to maxRelays in-room relays and signals each
// relay R and the target B over StreamRelay in parallel, answering with one
// RelayResp naming the relays the caller may race (or a "no peer relay
// available" error after a single round trip). It is shared by the single-shot
// `relay` command and the multiplexed `signal` command's relay op; ip is the
// caller's observed source IP (the proximity anchor in a relay pick).
func (s *Server) relaySignal(ctx context.Context, caller, ip, arg string, req link.RelayReq) (link.RelayResp, error) {
	t, err := s.relayTarget(ctx, caller, arg)
	if err != nil {
		return link.RelayResp{}, err
	}
	return s.relayOffers(caller, ip, t, req), nil
}

// relayOffers picks the in-room relays for a resolved target and arms them,
// building the caller's RelayResp.
func (s *Server) relayOffers(caller, ip string, t *mesh.Target, req link.RelayReq) link.RelayResp {
	peers := s.Mesh.PickRelays(t.Room(), caller, t.NodeKey(), ip, req.Candidates, maxRelays)
	offers := s.setupRelays(caller, t, peers, req.Candidates)
	if len(offers) == 0 {
		s.metrics.IncSignal("peer_relay_arm", "no_relay")
		return link.RelayResp{Error: "no peer relay available", Code: link.ErrCodeNoRelay}
	}
	s.metrics.IncSignal("peer_relay_arm", "ok")
	return link.RelayResp{OK: true, Relays: offers}
}

// setupRelays arms each picked relay in parallel and returns the offers that
// succeeded. It does not wait for every relay: once the first offer is in, it
// keeps collecting for relayMergeWindow (to fold in another nearly-ready
// relay) and then returns, so a slow or timing-out relay never stalls a ready
// one for relayTimeout. A relay that is still working when setupRelays returns
// finishes in its own bounded goroutine, so it neither leaks nor blocks the
// caller. Offers are returned in the picker's best-first order regardless of
// arrival order.
func (s *Server) setupRelays(caller string, tB *mesh.Target, peers []mesh.RelayPeer, aCands []link.Candidate) []link.RelayOffer {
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
			offer, ok := s.setupRelay(caller, tB, p, aCands)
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
		}
	}
	if timer != nil {
		timer.Stop()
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
func (s *Server) setupRelay(caller string, tB *mesh.Target, p mesh.RelayPeer, aCands []link.Candidate) (link.RelayOffer, bool) {
	// The relay node is reached as the caller reaches any other node (the
	// same Allowed check): a node caller can only relay through a node it may
	// reach, a device through any.
	tR, err := s.Mesh.Resolve(caller, mesh.TargetHost(p.Name))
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
		stB, err := s.openRelay(tB, link.RelayControl{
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

	stR, err := s.openRelay(tR, link.RelayControl{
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
// inter-edge round trip, not two, and awaits the node's confirmation. The wait
// is bounded by timeout: on the timer it closes the stream, which unblocks the
// read.
func (s *Server) openRelay(t *mesh.Target, ctrl link.RelayControl, timeout time.Duration) (*mesh.Stream, error) {
	var buf bytes.Buffer
	if err := proto.WriteRelayLine(&buf, ctrl); err != nil {
		return nil, err
	}
	st, err := s.Mesh.OpenWithPayload(t, proto.StreamRelay, buf.Bytes())
	if err != nil {
		return nil, err
	}
	timer := time.AfterFunc(timeout, st.Close)
	defer timer.Stop()
	var resp link.RelayControlResp
	if err := proto.ReadRelayLine(st, &resp); err != nil {
		st.Close()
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

// writeRelayResp writes the one-line RelayResp to the caller.
func (s *Server) writeRelayResp(sess ssh.Session, resp link.RelayResp) int {
	if err := proto.WriteRelayLine(sess, resp); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: relay: %v\n", err)
		return 1
	}
	return 0
}

// writeRelayErr reports a single-shot relay refusal both as a structured
// RelayResp line on stdout and as a human-readable line on stderr.
func writeRelayErr(sess ssh.Session, err error) {
	msg := formatServerErr(err)
	_ = proto.WriteRelayLine(sess, link.RelayResp{
		OK:    false,
		Error: msg,
		Code:  signalErrorCode(err),
	})
	fmt.Fprintln(sess.Stderr(), msg)
}
