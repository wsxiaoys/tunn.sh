// Package netcheck is `tunn netcheck`: a standalone, offline-friendly local
// network check any desktop or node machine can run to see how it would reach
// tunn.sh directly. It reports the socket's NAT classification and mapped
// endpoint (dual-STUN), the machine's local host candidates, and the round-trip
// and landing region of the anycast-reached relay edge.
//
// It is stdlib-only plus the tiny internal/x/stun, internal/x/netiface and
// internal/proto packages, so the static `tunn` client stays small. Every
// step is best-effort and bounded: a blocked UDP path or no network at all
// still produces a report (with the failures named) and exits cleanly.
package netcheck

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// DefaultRelay is the relay `tunn netcheck` probes when none is given.
const DefaultRelay = "tunn.sh"

// defaultTimeout bounds the whole check, so `tunn netcheck` never hangs on a
// silent network.
const defaultTimeout = 10 * time.Second

// portalTimeout is the independent hard timeout for the plaintext HTTP :80
// captive-portal probe. Mobile carriers sometimes blackhole TCP :80 silently
// while :443 connects immediately; bounding the :80 probe to <=3s ensures it
// never stalls waiting for TCP SYN retransmits or the 10s outer budget.
const portalTimeout = 3 * time.Second

// hairpinTimeout bounds the UDP NAT hairpinning self-probe. A hairpinning
// router reflects the datagram in a few milliseconds; silence past this window
// means hairpinning is unsupported.
const hairpinTimeout = 300 * time.Millisecond

// Config configures a check. Relay defaults to DefaultRelay; the STUN legs
// default to the same derivation the node and `tunn dial` use (the relay at
// :3478 for primary, stun.DefaultSecondaries for secondaries), honoring
// TUNN_STUN and TUNN_STUN_SECONDARY (comma-separated list or "off").
type Config struct {
	Relay         string
	StunPrimary   string
	StunSecondary string
	Timeout       time.Duration
}

// Candidate is one local host candidate (an ip:port a peer on the same LAN
// could dial), using the ICE type name "host".
type Candidate struct {
	Type string `json:"type"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// Relay is the anycast-reached relay edge: its TCP round-trip and, when the
// edge reports one, its landing region.
type Relay struct {
	Host   string `json:"host"`
	RTTMs  int64  `json:"rtt_ms,omitempty"`
	Region string `json:"region,omitempty"`
	Error  string `json:"error,omitempty"`
	// Fallback443 reports whether the relay's :443 /healthz answered over
	// HTTPS, i.e. whether the WebSocket fallback works when TCP :22 is
	// blocked. Set only when the :22 probe failed.
	Fallback443 bool `json:"fallback_443,omitempty"`
}

// Result is one complete check. NAT is always present ("" when the check could
// not classify, with the reason in Notes); the other fields are omitted when
// unknown so a --json consumer can tell "absent" from "empty".
type Result struct {
	NAT        string `json:"nat"`
	STUNServer string `json:"stun_server,omitempty"`
	// STUNSecondary reports the comma-joined list of resolved secondary STUN
	// legs (matching the TUNN_STUN_SECONDARY list form), omitted when disabled.
	STUNSecondary string      `json:"stun_secondary,omitempty"`
	STUNRTTMs     int64       `json:"stun_rtt_ms,omitempty"`
	External      string      `json:"external,omitempty"`     // mapped IPv4 ip:port
	ExternalAlt   string      `json:"external_alt,omitempty"` // alternate mapped IPv4 ip:port (split-exit)
	ExternalV6    string      `json:"external_v6,omitempty"`  // mapped IPv6 [ip]:port
	Hairpin       *bool       `json:"hairpin,omitempty"`      // whether NAT hairpins UDP to own srflx
	Local         []Candidate `json:"local,omitempty"`
	Relay         Relay       `json:"relay"`
	CaptivePortal bool        `json:"captive_portal,omitempty"` // HTTP :80 /generate_204 intercepted
	PortalURL     string      `json:"portal_url,omitempty"`     // redirect Location when CaptivePortal is true
	Notes         []string    `json:"notes,omitempty"`
}

// Run performs the check. It never returns an error: an unclassifiable network
// is a result with Notes, not a failure.
func Run(ctx context.Context, cfg Config) Result {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	relay := cfg.Relay
	if relay == "" {
		relay = DefaultRelay
	}
	relayHost, _ := splitRelay(relay)

	// The relay probe, captive-portal probe and STUN classification are
	// independent, so run the HTTP probes concurrently with the (slower)
	// dual-STUN check. Each result arrives over a channel, giving a
	// happens-before edge on the main goroutine — no shared Result fields.
	relayCh := make(chan Relay, 1)
	go func() { relayCh <- probeRelay(ctx, relay, relayHost) }()

	type portalRes struct {
		detected bool
		url      string
	}
	portalCh := make(chan portalRes, 1)
	go func() {
		det, u := probePortal(ctx, relayHost)
		portalCh <- portalRes{detected: det, url: u}
	}()

	var r Result
	stunPrimary := cfg.StunPrimary
	if stunPrimary == "" {
		stunPrimary = os.Getenv(stun.EnvPrimary)
	}
	stunSecondary := cfg.StunSecondary
	if stunSecondary == "" {
		stunSecondary = os.Getenv(stun.EnvSecondary)
	}
	primary, secondaries := stun.ResolveLegs(stun.LegsConfig{
		Primary:   stunPrimary,
		Secondary: stunSecondary,
		RelayHost: relayHost,
	})
	r.STUNServer = primary
	if len(secondaries) > 0 {
		r.STUNSecondary = strings.Join(secondaries, ",")
	}

	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		r.Notes = append(r.Notes, "udp socket: "+err.Error())
	} else {
		defer pc.Close()
		r.Local = localCandidates(pc)
		if disabled(primary) {
			r.NAT = stun.NATDisabled
		} else {
			classify(ctx, pc, primary, secondaries, &r)
		}
	}

	r.Relay = <-relayCh
	pr := <-portalCh
	r.CaptivePortal = pr.detected
	r.PortalURL = pr.url
	return r
}

// hasPublicIPv6 reports whether the host has a routed global unicast IPv6 address.
// Package var so unit tests can exercise dual-stack IPv6 STUN on IPv4-only hosts.
var hasPublicIPv6 = func() bool { return netiface.HasRoutedPublicIPv6(netiface.List()) }

// stunV6Grace bounds how long IPv6 STUN may lag behind a completed IPv4 STUN
// check so an IPv6 UDP blackhole cannot stall `tunn netcheck`.
const stunV6Grace = 150 * time.Millisecond

// classify runs the multi-leg STUN check (IPv4 + optional IPv6 when the host
// has a local global IPv6 address) and fills NAT, the mapped endpoints, the
// STUN round-trip, and per-leg diagnostic notes.
func classify(ctx context.Context, pc net.PacketConn, primary string, secondaries []string, r *Result) {
	v4Legs, v6s, err := stun.ResolveDual(ctx, primary, secondaries, hasPublicIPv6())
	if err != nil {
		r.Notes = append(r.Notes, "stun primary: "+err.Error())
		return
	}
	res, err := stun.DetectNATDual(ctx, pc, v4Legs, v6s, stunV6Grace)
	if err != nil {
		// Only a canceled/expired context reaches here (a blocked or silent
		// server is itself a class), so report and leave NAT empty.
		r.Notes = append(r.Notes, "stun: "+err.Error())
		return
	}
	r.NAT = res.V4.Class
	v4RTT := res.V4.RTT
	if v4RTT == 0 {
		if idx := res.V4.EffectiveLeg(); idx >= 0 && idx < len(res.V4.Legs) {
			v4RTT = res.V4.Legs[idx].RTT
		}
	}
	r.STUNRTTMs = v4RTT.Milliseconds()
	if v4RTT == 0 && res.V6RTT > 0 {
		r.STUNRTTMs = res.V6RTT.Milliseconds()
	}
	if mapped := res.V4.EffectiveMapped(); mapped.IsValid() {
		r.External = mapped.String()
		if ip := mapped.Addr(); ip.IsPrivate() || ip.IsLoopback() {
			r.Notes = append(r.Notes, "mapped address is not globally routable: "+r.External)
		}
		r.Hairpin = probeHairpin(ctx, pc, mapped)
	}
	if res.V4.Class == stun.NATSplitExit && res.V4.Mapped.IsValid() && res.V4.Mapped2.IsValid() && res.V4.Mapped2 != res.V4.Mapped {
		r.ExternalAlt = res.V4.Mapped2.String()
	}
	if res.V6.IsValid() {
		r.ExternalV6 = res.V6.String()
	}
	answered := 0
	for _, leg := range res.V4.Legs {
		switch {
		case leg.Err == nil && leg.Mapped.IsValid():
			answered++
			r.Notes = append(r.Notes, fmt.Sprintf("stun leg %s → mapped %s", leg.Server, leg.Mapped))
		case errors.Is(leg.Err, stun.ErrResolve):
			r.Notes = append(r.Notes, fmt.Sprintf("stun leg %s → resolve failed", leg.Server))
		default:
			r.Notes = append(r.Notes, fmt.Sprintf("stun leg %s → no answer", leg.Server))
		}
	}
	if res.V4.Class == stun.NATUnknown && answered >= 2 {
		r.Notes = append(r.Notes, fmt.Sprintf("stun: no majority across %d answering legs", answered))
	}
}

// localCandidates enumerates the machine's usable host addresses at the check
// socket's port — the same set a node would advertise as host candidates.
func localCandidates(pc net.PacketConn) []Candidate {
	port := 0
	if ua, ok := pc.LocalAddr().(*net.UDPAddr); ok {
		port = ua.Port
	}
	addrs := netiface.List()
	out := make([]Candidate, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, Candidate{Type: "host", Host: a.IP.String(), Port: port})
	}
	return out
}

// probeRelay measures the TCP round-trip to the relay's SSH port and asks the
// edge for its landing region. Every step is best-effort.
func probeRelay(ctx context.Context, relay, host string) Relay {
	out := Relay{Host: relay}
	addr := relay
	if _, _, err := net.SplitHostPort(relay); err != nil {
		addr = net.JoinHostPort(host, "22")
	}
	d := net.Dialer{Timeout: 4 * time.Second}
	start := time.Now()
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		out.Error = err.Error()
		// TCP :22 is blocked or the edge is down. Still probe /healthz over
		// :443 — the WebSocket fallback path `tunn dial` takes — so a user
		// behind a corporate/hotel firewall learns whether :443 works.
		out.Region, out.Fallback443 = healthz(ctx, host)
		return out
	}
	out.RTTMs = time.Since(start).Milliseconds()
	_ = conn.Close()

	out.Region, _ = healthz(ctx, host)
	return out
}

// healthzBase builds the fallback probe's base URL from the relay host. It is
// a package var so unit tests can point the :443 probe at a local server
// instead of the real relay. Production always uses https://<host>.
var healthzBase = func(host string) string { return "https://" + host }

// healthz asks the relay's edge which region it served from, over the same
// anycast path a caller takes: GET /healthz and read proto.RegionHeader,
// which the edge sets from --edge-region. It also reports whether the edge
// answered HTTP at all (a valid response, whatever its status) — the evidence
// the :443 fallback is reachable. region is "" when the relay does not answer
// HTTP or has no region.
func healthz(ctx context.Context, host string) (region string, reachable bool) {
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, healthzBase(host)+"/healthz", nil)
	if err != nil {
		return "", false
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return regionFromHeader(resp.Header), true
}

// portalBase builds the captive-portal probe's base URL from the relay host.
// It is a package var so unit tests can point the :80 probe at a local server
// instead of the real relay. Production always uses plaintext http://<host>:80.
var portalBase = func(host string) string { return "http://" + net.JoinHostPort(host, "80") }

// probePortal checks for a captive portal by issuing a plaintext HTTP :80
// GET /generate_204 with redirects disabled and a random per-request nonce in
// proto.PortalChallengeHeader. A clean 204 echoing the exact nonce in
// proto.PortalResponseHeader means no portal; any redirect (3xx), non-204
// status, or 204 with a missing/mismatched response header reads as a captive
// portal. Transport errors (e.g. a carrier blackholing TCP :80) time out within
// portalTimeout (3s) and do not falsely report a portal.
func probePortal(ctx context.Context, host string) (detected bool, portalURL string) {
	reqCtx, cancel := context.WithTimeout(ctx, portalTimeout)
	defer cancel()
	nonce := randomNonce()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, portalBase(host)+"/generate_204", nil)
	if err != nil {
		return false, ""
	}
	req.Header.Set(proto.PortalChallengeHeader, nonce)
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
		tr.Proxy = nil
	} else {
		tr = &http.Transport{Proxy: nil}
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		Timeout:   portalTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent && resp.Header.Get(proto.PortalResponseHeader) == nonce {
		return false, ""
	}
	return true, strings.TrimSpace(resp.Header.Get("Location"))
}

// probeHairpin tests whether the local NAT supports hairpinning by sending a
// small random nonce from pc itself to our own STUN-mapped IPv4 address and
// waiting briefly for it to loop back to pc. Sending from pc avoids false
// negatives on restricted-cone NATs whose filter only accepts packets for
// flows opened by pc. Returns nil when the test cannot be performed (e.g.
// invalid mapping, write error, or canceled context), &true when the nonce
// loops back, and &false on a clean timeout.
func probeHairpin(ctx context.Context, pc net.PacketConn, mapped netip.AddrPort) *bool {
	if !mapped.IsValid() || !mapped.Addr().Is4() {
		return nil
	}

	payload := link.EncodePunchProbe(link.PunchKindPing, randomNonce())
	if _, err := pc.WriteTo(payload, net.UDPAddrFromAddrPort(mapped)); err != nil {
		return nil
	}

	deadline := time.Now().Add(hairpinTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	defer func() { _ = pc.SetReadDeadline(time.Time{}) }()
	if err := pc.SetReadDeadline(deadline); err != nil {
		return nil
	}

	buf := make([]byte, 256)
	for {
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if ctx.Err() != nil {
					return nil
				}
				v := false
				return &v
			}
			return nil
		}
		if bytes.Equal(buf[:n], payload) {
			v := true
			return &v
		}
	}
}

func randomNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// regionFromHeader extracts the landing region from a relay /healthz
// response: the edge's own header, the only source. Pure, so its parsing is
// unit-testable without a live edge.
func regionFromHeader(h http.Header) string {
	return strings.TrimSpace(h.Get(proto.RegionHeader))
}

// disabled reports whether a STUN server name turns STUN off.
func disabled(s string) bool { return s == "" || s == "off" }

// splitRelay splits a "host[:port]" relay into host and port without a lookup.
func splitRelay(relay string) (host, port string) {
	host, port = relay, ""
	if h, p, err := net.SplitHostPort(relay); err == nil {
		return h, p
	}
	return strings.TrimSuffix(strings.TrimPrefix(relay, "["), "]"), ""
}

// WriteJSON prints the result as one JSON object on w.
func (r Result) WriteJSON(w io.Writer) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

// WriteHuman prints the result as an aligned text report on w, for the plain
// `tunn netcheck` case.
func (r Result) WriteHuman(w io.Writer) {
	fmt.Fprintf(w, "nat          %s\n", orNone(r.NAT))
	if r.STUNServer != "" {
		line := r.STUNServer
		if r.STUNRTTMs > 0 {
			line += fmt.Sprintf(" · rtt %dms", r.STUNRTTMs)
		}
		if r.STUNSecondary != "" {
			line += " (2nd " + r.STUNSecondary + ")"
		}
		fmt.Fprintf(w, "stun         %s\n", line)
	}
	if r.External != "" {
		fmt.Fprintf(w, "external     %s\n", r.External)
	}
	if r.ExternalAlt != "" {
		fmt.Fprintf(w, "external alt %s\n", r.ExternalAlt)
	}
	if r.ExternalV6 != "" {
		fmt.Fprintf(w, "external v6  %s\n", r.ExternalV6)
	}
	if r.Hairpin != nil {
		if *r.Hairpin {
			fmt.Fprintf(w, "hairpin      yes\n")
		} else {
			fmt.Fprintf(w, "hairpin      no\n")
		}
	}
	if len(r.Local) == 0 {
		fmt.Fprintf(w, "local        %s\n", "none")
	} else {
		for i, c := range r.Local {
			label := "local        "
			if i > 0 {
				label = "             "
			}
			fmt.Fprintf(w, "%s%s\n", label, net.JoinHostPort(c.Host, fmt.Sprint(c.Port)))
		}
	}
	relay := r.Relay.Host
	switch {
	case r.Relay.Error != "" && r.Relay.Fallback443:
		relay += " · :22 blocked, :443 ok"
		if r.Relay.Region != "" {
			relay += " · region " + r.Relay.Region
		}
	case r.Relay.Error != "":
		relay += " · unreachable (" + r.Relay.Error + ")"
	default:
		if r.Relay.RTTMs > 0 {
			relay += fmt.Sprintf(" · rtt %dms", r.Relay.RTTMs)
		}
		if r.Relay.Region != "" {
			relay += " · region " + r.Relay.Region
		}
	}
	fmt.Fprintf(w, "relay        %s\n", relay)
	if r.CaptivePortal {
		if r.PortalURL != "" {
			fmt.Fprintf(w, "portal       captive portal detected — sign in at %s\n", r.PortalURL)
		} else {
			fmt.Fprintf(w, "portal       captive portal detected — open a browser to sign in\n")
		}
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "note         %s\n", n)
	}
}

func orNone(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
