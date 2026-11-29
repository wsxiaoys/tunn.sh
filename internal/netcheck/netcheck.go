// Package netcheck is `tunn netcheck`: a standalone, offline-friendly local
// network check any desktop or node machine can run to see how it would reach
// tunn.sh directly. It reports the socket's NAT classification and mapped
// endpoint (dual-STUN), the machine's local host candidates, and the round-trip
// and landing region of the anycast-reached relay edge.
//
// It is stdlib-only plus the tiny internal/stun and internal/netiface packages,
// so the static `tunn` client stays small. Every step is best-effort and
// bounded: a blocked UDP path or no network at all still produces a report
// (with the failures named) and exits cleanly.
package netcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/stun"
)

// DefaultRelay is the relay `tunn netcheck` probes when none is given.
const DefaultRelay = "tunn.sh"

// defaultTimeout bounds the whole check, so `tunn netcheck` never hangs on a
// silent network.
const defaultTimeout = 10 * time.Second

// Config configures a check. Relay defaults to DefaultRelay; the STUN servers
// default to the same derivation the node and `tunn dial` use (the relay at
// :3478 for primary, stun.cloudflare.com for secondary), honoring TUNN_STUN and
// TUNN_STUN_SECONDARY.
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
// edge's front proxy reports one, its landing region.
type Relay struct {
	Host   string `json:"host"`
	RTTMs  int64  `json:"rtt_ms,omitempty"`
	Region string `json:"region,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Result is one complete check. NAT is always present ("" when the check could
// not classify, with the reason in Notes); the other fields are omitted when
// unknown so a --json consumer can tell "absent" from "empty".
type Result struct {
	NAT           string      `json:"nat"`
	STUNServer    string      `json:"stun_server,omitempty"`
	STUNSecondary string      `json:"stun_secondary,omitempty"`
	STUNRTTMs     int64       `json:"stun_rtt_ms,omitempty"`
	External      string      `json:"external,omitempty"` // mapped ip:port
	Local         []Candidate `json:"local,omitempty"`
	Relay         Relay       `json:"relay"`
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

	var r Result
	primary := resolveSTUN(cfg.StunPrimary, "TUNN_STUN", relayHost, false)
	secondary := resolveSTUN(cfg.StunSecondary, "TUNN_STUN_SECONDARY", relayHost, true)
	r.STUNServer = primary
	if secondary != "" && secondary != "off" {
		r.STUNSecondary = secondary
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
			classify(ctx, pc, primary, secondary, &r)
		}
	}

	r.Relay = probeRelay(ctx, relay, relayHost)
	return r
}

// classify runs the dual-STUN check and fills NAT, the mapped endpoint and the
// STUN round-trip.
func classify(ctx context.Context, pc net.PacketConn, primary, secondary string, r *Result) {
	paddr, err := net.ResolveUDPAddr("udp", primary)
	if err != nil {
		r.Notes = append(r.Notes, "stun primary: "+err.Error())
		return
	}
	var saddr *net.UDPAddr
	if !disabled(secondary) {
		saddr, _ = net.ResolveUDPAddr("udp", secondary)
	}
	res, err := stun.DetectNAT(ctx, pc, paddr, saddr)
	if err != nil {
		// Only a canceled/expired context reaches here (a blocked or silent
		// server is itself a class), so report and leave NAT empty.
		r.Notes = append(r.Notes, "stun: "+err.Error())
		return
	}
	r.NAT = res.Class
	r.STUNRTTMs = res.RTT.Milliseconds()
	if res.Mapped.IsValid() {
		r.External = res.Mapped.String()
		if ip := res.Mapped.Addr(); ip.IsPrivate() || ip.IsLoopback() {
			r.Notes = append(r.Notes, "mapped address is not globally routable: "+r.External)
		}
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
// edge's front proxy for its landing region. Every step is best-effort.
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
		return out
	}
	out.RTTMs = time.Since(start).Milliseconds()
	_ = conn.Close()

	out.Region = regionOf(ctx, host)
	return out
}

// regionOf asks the relay's front proxy for the landing region, over the same
// anycast path a caller takes. The edge names the region it served from in the
// fly-region header or, failing that, the suffix of fly-request-id (Fly's
// "<id>-<region>" form). "" when the relay does not answer HTTP.
func regionOf(ctx context.Context, host string) string {
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "https://"+host+"/healthz", nil)
	if err != nil {
		return ""
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return regionFromHeader(resp.Header)
}

// regionFromHeader extracts the landing region from a relay response: the
// fly-region header, else the region suffix of fly-request-id. Pure, so its
// parsing is unit-testable without a live edge.
func regionFromHeader(h http.Header) string {
	if v := strings.TrimSpace(h.Get("Fly-Region")); v != "" {
		return v
	}
	reqID := strings.TrimSpace(h.Get("Fly-Request-Id"))
	if i := strings.LastIndex(reqID, "-"); i >= 0 && i < len(reqID)-1 {
		return reqID[i+1:]
	}
	return ""
}

// resolveSTUN mirrors the node/dial derivation: an explicit value, else the
// environment, else the relay host at :3478 (primary) or a public secondary.
// A loopback or empty relay disables the derived primary ("off").
func resolveSTUN(explicit, env, relayHost string, secondary bool) string {
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv(env); v != "" {
		return v
	}
	if secondary {
		return "stun.cloudflare.com:3478"
	}
	if relayHost != "" && !isLoopbackHost(relayHost) {
		return net.JoinHostPort(relayHost, "3478")
	}
	return "off"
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

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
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
