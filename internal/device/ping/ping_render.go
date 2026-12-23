package ping

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"tunn.sh/internal/diag"
)

// Session measurement and result shaping for `tunn ping`: the echo/--bw
// measurement loop, the per-route outcome accessors, the verdict, and the
// JSON and human output.
// ── session lifecycle ─────────────────────────────────────────────────────────

// measure runs the echo probes (and, with --bw, the throughput phases) on an
// established session, sets the route's outcome, and closes it. A route that
// never connected is returned as its connect-phase skip/failure unchanged.
func (p *pinger) measure(ctx context.Context, a routeAttempt) RouteResult {
	if a.live == nil {
		return a.res
	}
	live := a.live
	defer func() { _ = live.close() }()
	if err := ctx.Err(); err != nil {
		return a.res.fail(failureText(err))
	}
	stop := context.AfterFunc(ctx, func() { _ = live.close() })
	defer stop()

	budget := time.Duration(p.cfg.Count+2) * perProbeTimeout
	if p.cfg.Bw {
		budget += 2*bwPhase + 5*time.Second
	}
	if live.deadline != nil {
		_ = live.deadline(time.Now().Add(budget))
	} else {
		// No settable deadline on this session (the relay's ssh child):
		// bound it here so a stalled child cannot hang past the budget, up to
		// the server's own diagTimeout.
		t := time.AfterFunc(budget, func() { _ = live.close() })
		defer t.Stop()
	}

	stats, err := pingLoop(live.c, p.cfg.Count)
	if err != nil {
		// Prefer the transport's own reason (the relay's stderr) over a bare
		// EOF: it names an old node or a relay refusal.
		if live.reason != nil {
			if reason := live.reason(); reason != "" {
				return a.res.fail(reason)
			}
		}
		return a.res.fail(failureText(err))
	}
	r := a.res.ok(a.detail, stats)
	if p.cfg.Bw {
		r.UpMbs, r.DownMbs = bwBoth(live.c, bwPhase)
	}
	_ = live.c.Bye()
	return r
}

// liveDiag is one open diagnostic session on a route.
type liveDiag struct {
	c        *diag.Conn
	cand     string                // the winning candidate address, when direct
	amp      bool                  // true when won via an amp peer relay
	close    func() error          // tear the session (and its transport) down
	deadline func(time.Time) error // bound the session, when supported
	reason   func() string         // transport diagnostic once ended, when known
}

// pingLoop runs count echo probes and summarizes the round trips. A failure on
// the very first probe is the route's failure (nothing answered); a later
// failure is a lost sample.
func pingLoop(c *diag.Conn, count int) (diag.Stats, error) {
	var rtts []time.Duration
	lost := 0
	for i := 0; i < count; i++ {
		rtt, err := c.Ping(pingPayload)
		if err != nil {
			if i == 0 {
				return diag.Stats{}, err
			}
			lost++
			continue
		}
		rtts = append(rtts, rtt)
	}
	return diag.Summarize(rtts, lost), nil
}

// bwBoth measures upload then download throughput (MB/s) on an open session.
func bwBoth(c *diag.Conn, dur time.Duration) (float64, float64) {
	var up, down float64
	if res, err := c.BwUp(dur); err == nil {
		up = res.Rate() / 1e6
	}
	if res, err := c.BwDown(dur); err == nil {
		down = res.Rate() / 1e6
	}
	return up, down
}

// failureText turns a session error into a route detail: an unsupported peer is
// named plainly, everything else is its own message.
func failureText(err error) string {
	if errors.Is(err, errUnsupported) {
		return "unsupported (old node)"
	}
	return err.Error()
}

func (r RouteResult) skip(reason string) RouteResult {
	r.Status = StatusSkipped
	r.Detail = reason
	return r
}

func (r RouteResult) fail(reason string) RouteResult {
	r.Status = StatusFailed
	r.Detail = reason
	r.Error = reason
	return r
}

func (r RouteResult) ok(detail string, s diag.Stats) RouteResult {
	r.Status = StatusOK
	r.Detail = detail
	r.Count, r.Lost = s.Count, s.Lost
	r.MinMs = ms(s.Min)
	r.AvgMs = ms(s.Avg)
	r.P95Ms = ms(s.P95)
	return r
}

func (r RouteResult) displayRoute() string {
	if r.Route == RoutePeer && r.Amp {
		return "amp"
	}
	return r.Route
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }

// oldNodeRoutes is the comparison for a node whose client serves no diagnostic
// stream: every route is reported as unsupported, deterministically.
func oldNodeRoutes() []RouteResult {
	const reason = "unsupported (old node)"
	return []RouteResult{
		{Route: RouteLAN, Status: StatusSkipped, Detail: reason},
		{Route: RouteWAN, Status: StatusSkipped, Detail: reason},
		{Route: RoutePeer, Status: StatusSkipped, Detail: reason},
		{Route: RouteRelay, Status: StatusSkipped, Detail: reason},
	}
}

// verdict is the one-line conclusion: the fastest route that answered, compared
// against the Relay.
func verdict(routes []RouteResult) string {
	var fastest, relay *RouteResult
	for i := range routes {
		rt := &routes[i]
		if rt.Route == RouteRelay {
			relay = rt
		}
		if rt.Status != StatusOK {
			continue
		}
		if fastest == nil || rt.MinMs < fastest.MinMs {
			fastest = rt
		}
	}
	if fastest == nil {
		if relay != nil && relay.Status != StatusOK {
			return "no route: " + relay.Detail
		}
		return "no route: nothing answered"
	}
	if relay == nil || relay.Status != StatusOK {
		return fmt.Sprintf("fastest: %s (%s; relay %s)", fastest.displayRoute(), rttStr(fastest.MinMs), relayStatus(relay))
	}
	if fastest.Route == RouteRelay {
		return fmt.Sprintf("fastest: relay (%s)", rttStr(fastest.MinMs))
	}
	speedup := relay.MinMs / maxFloat(fastest.MinMs, 0.001)
	return fmt.Sprintf("fastest: %s (%s vs relay %s, %.1fx faster)", fastest.displayRoute(), rttStr(fastest.MinMs), rttStr(relay.MinMs), speedup)
}

func relayStatus(relay *RouteResult) string {
	if relay == nil {
		return "unavailable"
	}
	if relay.Detail != "" {
		return relay.Detail
	}
	return relay.Status
}

func rttStr(ms float64) string { return fmt.Sprintf("%.1fms", ms) }

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// ── output ───────────────────────────────────────────────────────────────────

// WriteJSON prints the result as one JSON object on w.
func (r PingResult) WriteJSON(w io.Writer) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

// WriteHuman prints an aligned route table and the verdict on w.
func (r PingResult) WriteHuman(w io.Writer) {
	head := "tunn ping " + r.Target
	var meta []string
	if r.CallerNAT != "" {
		meta = append(meta, "you "+r.CallerNAT)
	}
	if r.NodeNAT != "" {
		meta = append(meta, "node "+r.NodeNAT)
	}
	if len(meta) > 0 {
		head += " · " + strings.Join(meta, " · ")
	}
	fmt.Fprintln(w, head)

	routeW, statusW, detailW := len("route"), len("status"), 0
	bw := false
	for _, rt := range r.Routes {
		routeW = max(routeW, len(rt.displayRoute()))
		statusW = max(statusW, len(rt.Status))
		detailW = max(detailW, len(rt.Detail))
		if rt.UpMbs > 0 || rt.DownMbs > 0 {
			bw = true
		}
	}
	fmt.Fprintln(w)
	header := fmt.Sprintf("%-*s  %-*s  %-*s  %-17s", routeW, "route", statusW, "status", detailW, "detail", "rtt min/avg/p95 ms")
	if bw {
		header += "   up/down MB/s"
	}
	fmt.Fprintln(w, strings.TrimRight(header, " "))
	for _, rt := range r.Routes {
		rtt := "-"
		if rt.Status == StatusOK {
			rtt = fmt.Sprintf("%.1f / %.1f / %.1f", rt.MinMs, rt.AvgMs, rt.P95Ms)
		}
		line := fmt.Sprintf("%-*s  %-*s  %-*s  %-17s", routeW, rt.displayRoute(), statusW, rt.Status, detailW, rt.Detail, rtt)
		if bw {
			throughput := "-"
			if rt.Status == StatusOK && (rt.UpMbs > 0 || rt.DownMbs > 0) {
				throughput = fmt.Sprintf("%.1f / %.1f", rt.UpMbs, rt.DownMbs)
			}
			line += "   " + throughput
		}
		fmt.Fprintln(w, strings.TrimRight(line, " "))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, r.Verdict)
}
