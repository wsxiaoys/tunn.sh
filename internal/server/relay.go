package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
)

// maxRelays is how many in-room relays the server signals in parallel: the
// caller races them and keeps the first that works.
const maxRelays = 2

// relayTimeout bounds one relay setup (signaling R and B, both ways). A relay
// or a target that never answers must not pin a node stream. It is a variable
// so a test can shorten it.
var relayTimeout = 5 * time.Second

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

// newRelayToken is a one-time, unpredictable pairing token for a peer relay,
// exchanged over the relay-authenticated signaling path and required on R's
// splice legs. It is short enough for the direct-link preface (MaxDirectToken).
func newRelayToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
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
	if _, _, err := resolveTarget(args[0]); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	caller := sessionKey(sess)
	// Authorize the caller before reading its request, so a denied or unknown
	// target fails without waiting on input (matching cmdPunch).
	t, err := s.relayTarget(caller, args[0])
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	var req proto.RelayReq
	if err := proto.ReadRelayLine(sess, &req); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: relay: %v\n", err)
		return 1
	}
	return s.writeRelayResp(sess, s.relayOffers(caller, clientIP(sess.RemoteAddr()), t, req))
}

// relayTarget authorizes caller against arg with the same Mesh.Resolve check
// punch uses and returns the resolved target.
func (s *Server) relayTarget(caller, arg string) (*mesh.Target, error) {
	_, host, err := resolveTarget(arg)
	if err != nil {
		return nil, err
	}
	return s.Mesh.Resolve(caller, host)
}

// relaySignal runs the in-room peer-relay signaling for a caller's target: it
// authorizes the caller, picks up to maxRelays in-room relays and signals each
// relay R and the target B over StreamRelay in parallel, answering with one
// RelayResp naming the relays the caller may race (or a "no peer relay
// available" error after a single round trip). It is shared by the single-shot
// `relay` command and the multiplexed `signal` command's relay op; ip is the
// caller's observed source IP (the proximity anchor in a relay pick).
func (s *Server) relaySignal(caller, ip, arg string, req proto.RelayReq) (proto.RelayResp, error) {
	t, err := s.relayTarget(caller, arg)
	if err != nil {
		return proto.RelayResp{}, err
	}
	return s.relayOffers(caller, ip, t, req), nil
}

// relayOffers picks the in-room relays for a resolved target and arms them,
// building the caller's RelayResp.
func (s *Server) relayOffers(caller, ip string, t *mesh.Target, req proto.RelayReq) proto.RelayResp {
	peers := s.Mesh.PickRelays(t.Room(), caller, t.NodeKey(), ip, req.Candidates, maxRelays)
	offers := s.setupRelays(caller, t, peers, req.Candidates)
	if len(offers) == 0 {
		return proto.RelayResp{Error: "no peer relay available"}
	}
	return proto.RelayResp{OK: true, Relays: offers}
}

// setupRelays arms each picked relay in parallel and returns the offers that
// succeeded (both R and B confirmed). It blocks until every setup is done or
// its own relayTimeout fires.
func (s *Server) setupRelays(caller string, tB *mesh.Target, peers []mesh.RelayPeer, aCands []proto.Candidate) []proto.RelayOffer {
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		offers []proto.RelayOffer
	)
	for _, p := range peers {
		wg.Add(1)
		go func(p mesh.RelayPeer) {
			defer wg.Done()
			offer, ok := s.setupRelay(caller, tB, p, aCands)
			if !ok {
				return
			}
			mu.Lock()
			offers = append(offers, offer)
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return offers
}

// setupRelay arms one relay R for a caller ↔ target B pairing: it mints the
// two tokens, tells R to open the pairing slot, then tells B to dial R. It
// returns the offer for R when both confirmed.
func (s *Server) setupRelay(caller string, tB *mesh.Target, p mesh.RelayPeer, aCands []proto.Candidate) (proto.RelayOffer, bool) {
	// The relay node is reached as the caller reaches any other node (the
	// same Allowed check): a node caller can only relay through a node it may
	// reach, an admin through any.
	tR, err := s.Mesh.Resolve(caller, mesh.ShortPrefix+p.Name)
	if err != nil {
		return proto.RelayOffer{}, false
	}
	tokA, tokB := newRelayToken(), newRelayToken()
	if tokA == "" || tokB == "" {
		return proto.RelayOffer{}, false
	}

	stR, err := s.openRelay(tR, proto.RelayControl{Role: "relay", TokenA: tokA, TokenB: tokB,
		PeerACands: aCands, PeerBCands: tB.Candidates()})
	if err != nil {
		return proto.RelayOffer{}, false
	}
	defer stR.Close()

	stB, err := s.openRelay(tB, proto.RelayControl{Role: "target",
		RelayHostKey: tR.HostKey(), RelayCands: tR.Candidates(), Token: tokB})
	if err != nil {
		return proto.RelayOffer{}, false
	}
	defer stB.Close()

	// B dials R with tok_b; the caller dials R with tok_a and pins R's host key.
	return proto.RelayOffer{Name: p.Name, HostKey: tR.HostKey(), Candidates: tR.Candidates(), Token: tokA}, true
}

// openRelay opens a StreamRelay to t with its one RelayControl line pipelined
// behind the open (Mesh.OpenWithPayload), so a cross-edge stream pays one
// inter-edge round trip, not two, and awaits the node's confirmation. The wait
// is bounded by relayTimeout: on the timer it closes the stream, which unblocks
// the read.
func (s *Server) openRelay(t *mesh.Target, ctrl proto.RelayControl) (*mesh.Stream, error) {
	var buf bytes.Buffer
	if err := proto.WriteRelayLine(&buf, ctrl); err != nil {
		return nil, err
	}
	st, err := s.Mesh.OpenWithPayload(t, proto.StreamRelay, buf.Bytes())
	if err != nil {
		return nil, err
	}
	timer := time.AfterFunc(relayTimeout, st.Close)
	defer timer.Stop()
	var resp proto.RelayControlResp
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
func (s *Server) writeRelayResp(sess ssh.Session, resp proto.RelayResp) int {
	if err := proto.WriteRelayLine(sess, resp); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: relay: %v\n", err)
		return 1
	}
	return 0
}
