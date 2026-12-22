package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// UDPFaultMode names a userspace UDP fault-injection mode.
type UDPFaultMode string

const (
	UDPModeClean         UDPFaultMode = "clean"
	UDPModeExistingFlows UDPFaultMode = "existing_flows"
	UDPModeAll           UDPFaultMode = "all"
)

func parseUDPBlackholeMode(s string) (UDPFaultMode, error) {
	if s == "" {
		return UDPModeExistingFlows, nil
	}
	switch UDPFaultMode(s) {
	case UDPModeExistingFlows, UDPModeAll:
		return UDPFaultMode(s), nil
	default:
		return "", fmt.Errorf("unknown udp blackhole mode %q (want existing_flows|all)", s)
	}
}

// UDPFaultStatus is the JSON payload returned by GET /udp/status and mutating
// /udp/* control endpoints.
type UDPFaultStatus struct {
	Mode                 string  `json:"mode"`
	BlackholeRemainingMS int64   `json:"blackhole_remaining_ms"`
	DelayMS              int64   `json:"delay_ms"`
	JitterMS             int64   `json:"jitter_ms"`
	LossPct              float64 `json:"loss_pct"`
	ActiveFlows          int     `json:"active_flows"`
	BlackholedFlows      int     `json:"blackholed_flows"`
	TotalFlows           int64   `json:"total_flows"`
	PacketsC2S           int64   `json:"packets_c2s"`
	PacketsS2C           int64   `json:"packets_s2c"`
	DroppedC2S           int64   `json:"dropped_c2s"`
	DroppedS2C           int64   `json:"dropped_s2c"`
	Listen               string  `json:"listen,omitempty"`
	Upstream             string  `json:"upstream,omitempty"`
}

type udpFlow struct {
	clientAddr netip.AddrPort
	upstream   *net.UDPConn
	blackholed bool
}

// UDPFaultProxy is a userspace UDP proxy that sits in front of a node's direct
// QUIC listener to simulate silent NAT blackholes, mobile interface roams
// (existing flows blackholed while newly-rebound client ports pass cleanly),
// and complete UDP blackouts (forcing Direct -> Relay failover).
type UDPFaultProxy struct {
	pc    *net.UDPConn
	logFn func(netfaultEvent)

	mu             sync.Mutex
	closed         bool
	closedCh       chan struct{}
	upstreamAddr   *net.UDPAddr
	mode           UDPFaultMode
	blackholeUntil time.Time
	delayMS        int64
	jitterMS       int64
	lossPct        float64
	flows          map[netip.AddrPort]*udpFlow

	totalFlows      atomic.Int64
	packetsC2S      atomic.Int64
	packetsS2C      atomic.Int64
	droppedC2S      atomic.Int64
	droppedS2C      atomic.Int64
	delayedInFlight atomic.Int64

	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartUDPFaultProxy binds a local UDP listener on 127.0.0.1:0 and starts
// forwarding datagrams to upstream (when configured via upstream or later via
// SetUpstream). logFn may be nil.
func StartUDPFaultProxy(upstream string, logFn func(netfaultEvent)) (*UDPFaultProxy, error) {
	return StartUDPFaultProxyOn(net.IPv4(127, 0, 0, 1), upstream, logFn)
}

// StartUDPFaultProxyOn binds a UDP fault proxy on ip:0. Binding on a real
// non-loopback LAN IP lets a peer-relay node advertise a host candidate that
// passes the relay server's cleanCandidates filter.
func StartUDPFaultProxyOn(ip net.IP, upstream string, logFn func(netfaultEvent)) (*UDPFaultProxy, error) {
	if ip == nil {
		ip = net.IPv4(127, 0, 0, 1)
	}
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: 0})
	if err != nil {
		return nil, fmt.Errorf("udp netfault listen: %w", err)
	}
	u := &UDPFaultProxy{
		pc:       pc,
		logFn:    logFn,
		closedCh: make(chan struct{}),
		mode:     UDPModeClean,
		flows:    make(map[netip.AddrPort]*udpFlow),
	}
	if upstream != "" {
		if err := u.SetUpstream(upstream); err != nil {
			_ = pc.Close()
			return nil, err
		}
	}
	u.log(netfaultEvent{
		Event:    "udp_start",
		Listen:   pc.LocalAddr().String(),
		Upstream: upstream,
		Profile:  string(UDPModeClean),
	})
	u.wg.Add(1)
	go u.readClientLoop()
	return u, nil
}

// ListenAddr returns the bound host:port string of the UDP proxy.
func (u *UDPFaultProxy) ListenAddr() string {
	return u.pc.LocalAddr().String()
}

// SetUpstream sets or updates the upstream UDP address (e.g. qa-node's
// direct_port on 127.0.0.1).
func (u *UDPFaultProxy) SetUpstream(addr string) error {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return fmt.Errorf("udp resolve upstream %q: %w", addr, err)
	}
	if ua.Port <= 0 {
		return fmt.Errorf("udp upstream %q has invalid port %d", addr, ua.Port)
	}
	u.mu.Lock()
	u.upstreamAddr = ua
	u.mu.Unlock()
	u.log(netfaultEvent{
		Event:    "udp_set_upstream",
		Listen:   u.ListenAddr(),
		Upstream: ua.String(),
	})
	return nil
}

// SetBlackhole activates either existing_flows (blackholing a snapshot of
// currently tracked client flows while passing newly-seen client ports) or all
// (dropping all datagrams in both directions). A duration <= 0 stays active
// until Clean() or another SetBlackhole() call.
func (u *UDPFaultProxy) SetBlackhole(mode UDPFaultMode, duration time.Duration) {
	u.mu.Lock()
	prev := u.mode
	u.mode = mode
	if duration > 0 {
		u.blackholeUntil = time.Now().Add(duration)
	} else {
		u.blackholeUntil = time.Time{}
	}
	blackholedCount := 0
	switch mode {
	case UDPModeExistingFlows:
		for _, f := range u.flows {
			f.blackholed = true
			blackholedCount++
		}
	case UDPModeAll:
		blackholedCount = len(u.flows)
	case UDPModeClean:
		u.blackholeUntil = time.Time{}
		for _, f := range u.flows {
			f.blackholed = false
		}
	}
	u.mu.Unlock()

	u.log(netfaultEvent{
		Event:      "udp_blackhole",
		From:       string(prev),
		To:         string(mode),
		DurationMS: duration.Milliseconds(),
		Note:       fmt.Sprintf("blackholed_flows=%d", blackholedCount),
	})
}

// SetImpairment configures one-way UDP latency/jitter and random packet loss
// percentage (0..100) applied to forwarded datagrams in both directions.
func (u *UDPFaultProxy) SetImpairment(delayMS, jitterMS int64, lossPct float64) {
	if delayMS < 0 {
		delayMS = 0
	}
	if jitterMS < 0 {
		jitterMS = 0
	}
	if lossPct < 0 {
		lossPct = 0
	}
	if lossPct > 100 {
		lossPct = 100
	}
	u.mu.Lock()
	u.delayMS = delayMS
	u.jitterMS = jitterMS
	u.lossPct = lossPct
	u.mu.Unlock()

	u.log(netfaultEvent{
		Event: "udp_impair",
		Note:  fmt.Sprintf("delay_ms=%d jitter_ms=%d loss_pct=%.2f", delayMS, jitterMS, lossPct),
	})
}

// RebindUpstream replaces every tracked flow's upstream UDP socket with a fresh
// ephemeral local port, simulating a NAT mapping port drift on the client side
// without closing the client's own socket. Returns the number of rebound flows.
func (u *UDPFaultProxy) RebindUpstream() (int, error) {
	u.mu.Lock()
	if u.closed || u.upstreamAddr == nil {
		u.mu.Unlock()
		return 0, nil
	}
	upstream := u.upstreamAddr
	snapshot := make([]*udpFlow, 0, len(u.flows))
	for _, f := range u.flows {
		snapshot = append(snapshot, f)
	}
	u.mu.Unlock()

	rebound := 0
	for _, oldFlow := range snapshot {
		newUp, err := net.DialUDP("udp", nil, upstream)
		if err != nil {
			return rebound, fmt.Errorf("udp rebind upstream: %w", err)
		}
		newFlow := &udpFlow{
			clientAddr: oldFlow.clientAddr,
			upstream:   newUp,
		}
		u.mu.Lock()
		if u.closed {
			u.mu.Unlock()
			_ = newUp.Close()
			return rebound, nil
		}
		if cur, ok := u.flows[oldFlow.clientAddr]; ok && cur == oldFlow {
			newFlow.blackholed = oldFlow.blackholed
			u.flows[oldFlow.clientAddr] = newFlow
			u.wg.Add(1)
			u.mu.Unlock()
			_ = oldFlow.upstream.Close()
			go u.readUpstreamLoop(newFlow)
			rebound++
			u.log(netfaultEvent{
				Event:    "udp_rebind_upstream",
				Remote:   oldFlow.clientAddr.String(),
				Upstream: upstream.String(),
				Note:     "local=" + newUp.LocalAddr().String(),
			})
		} else {
			u.mu.Unlock()
			_ = newUp.Close()
		}
	}
	return rebound, nil
}

// Clean clears any active UDP blackhole mode and impairment settings, and
// un-blackholes all tracked flows.
func (u *UDPFaultProxy) Clean() {
	u.mu.Lock()
	prev := u.mode
	u.mode = UDPModeClean
	u.blackholeUntil = time.Time{}
	u.delayMS = 0
	u.jitterMS = 0
	u.lossPct = 0
	for _, f := range u.flows {
		f.blackholed = false
	}
	u.mu.Unlock()

	u.log(netfaultEvent{
		Event: "udp_clean",
		From:  string(prev),
		To:    string(UDPModeClean),
	})
}

// Status returns a point-in-time snapshot of the UDP fault proxy state and
// packet/flow counters.
func (u *UDPFaultProxy) Status() UDPFaultStatus {
	now := time.Now()
	u.mu.Lock()
	expired := u.expireLocked(now)
	mode := u.mode
	var remMS int64
	if mode != UDPModeClean && !u.blackholeUntil.IsZero() {
		if rem := u.blackholeUntil.Sub(now); rem > 0 {
			remMS = rem.Milliseconds()
		}
	}
	activeFlows := 0
	blackholedFlows := 0
	for _, f := range u.flows {
		if mode == UDPModeAll || (mode == UDPModeExistingFlows && f.blackholed) {
			blackholedFlows++
		} else {
			activeFlows++
		}
	}
	var upstream string
	if u.upstreamAddr != nil {
		upstream = u.upstreamAddr.String()
	}
	delayMS := u.delayMS
	jitterMS := u.jitterMS
	lossPct := u.lossPct
	u.mu.Unlock()

	if expired {
		u.log(netfaultEvent{
			Event: "udp_blackhole_expired",
			To:    string(UDPModeClean),
		})
	}

	return UDPFaultStatus{
		Mode:                 string(mode),
		BlackholeRemainingMS: remMS,
		DelayMS:              delayMS,
		JitterMS:             jitterMS,
		LossPct:              lossPct,
		ActiveFlows:          activeFlows,
		BlackholedFlows:      blackholedFlows,
		TotalFlows:           u.totalFlows.Load(),
		PacketsC2S:           u.packetsC2S.Load(),
		PacketsS2C:           u.packetsS2C.Load(),
		DroppedC2S:           u.droppedC2S.Load(),
		DroppedS2C:           u.droppedS2C.Load(),
		Listen:               u.ListenAddr(),
		Upstream:             upstream,
	}
}

// Close stops the proxy, closes all per-flow upstream sockets, and waits for
// forwarding goroutines to exit. Idempotent.
func (u *UDPFaultProxy) Close() error {
	u.closeOnce.Do(func() {
		u.mu.Lock()
		u.closed = true
		close(u.closedCh)
		flows := make([]*udpFlow, 0, len(u.flows))
		for _, f := range u.flows {
			flows = append(flows, f)
		}
		u.mu.Unlock()

		_ = u.pc.Close()
		for _, f := range flows {
			_ = f.upstream.Close()
		}
		u.wg.Wait()

		u.log(netfaultEvent{
			Event: "udp_stop",
			Note: fmt.Sprintf(
				"total_flows=%d packets_c2s=%d packets_s2c=%d dropped_c2s=%d dropped_s2c=%d",
				u.totalFlows.Load(),
				u.packetsC2S.Load(),
				u.packetsS2C.Load(),
				u.droppedC2S.Load(),
				u.droppedS2C.Load(),
			),
		})
	})
	return nil
}

// expireLocked checks whether a timed blackhole has expired and resets mode to
// clean if so. Callers must hold u.mu.
func (u *UDPFaultProxy) expireLocked(now time.Time) bool {
	if u.mode != UDPModeClean && !u.blackholeUntil.IsZero() && !now.Before(u.blackholeUntil) {
		u.mode = UDPModeClean
		u.blackholeUntil = time.Time{}
		for _, f := range u.flows {
			f.blackholed = false
		}
		return true
	}
	return false
}

func (u *UDPFaultProxy) shouldDropFlow(f *udpFlow) (drop bool, expired bool) {
	u.mu.Lock()
	expired = u.expireLocked(time.Now())
	drop = u.mode == UDPModeAll || (u.mode == UDPModeExistingFlows && f.blackholed)
	u.mu.Unlock()
	return drop, expired
}

func (u *UDPFaultProxy) impairment() (delayMS, jitterMS int64, lossPct float64) {
	u.mu.Lock()
	delayMS, jitterMS, lossPct = u.delayMS, u.jitterMS, u.lossPct
	u.mu.Unlock()
	return delayMS, jitterMS, lossPct
}

func sampleUDPDelay(delayMS, jitterMS int64) time.Duration {
	if delayMS <= 0 && jitterMS <= 0 {
		return 0
	}
	ms := float64(delayMS)
	if jitterMS > 0 {
		ms += (rand.Float64()*2 - 1) * float64(jitterMS)
	}
	if ms < 0 {
		ms = 0
	}
	return time.Duration(ms * float64(time.Millisecond))
}

// DelayedInFlight returns the number of datagrams currently waiting on an
// impairment delay timer before forwarding.
func (u *UDPFaultProxy) DelayedInFlight() int64 {
	return u.delayedInFlight.Load()
}

func (u *UDPFaultProxy) scheduleDelayed(d time.Duration, fn func()) {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		return
	}
	u.wg.Add(1)
	u.delayedInFlight.Add(1)
	u.mu.Unlock()
	go func() {
		defer u.wg.Done()
		defer u.delayedInFlight.Add(-1)
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			fn()
		case <-u.closedCh:
		}
	}()
}

func (u *UDPFaultProxy) writeC2S(flow *udpFlow, payload []byte) {
	// Increment before writing so a caller that observes the forwarded
	// packet and immediately queries Status() always sees the update.
	u.packetsC2S.Add(1)
	if _, err := flow.upstream.Write(payload); err != nil {
		u.packetsC2S.Add(-1)
	}
}

func (u *UDPFaultProxy) writeS2C(flow *udpFlow, payload []byte) {
	// Increment before writing so a client that receives the datagram and
	// immediately queries Status() always sees the updated S2C count.
	u.packetsS2C.Add(1)
	if _, err := u.pc.WriteToUDPAddrPort(payload, flow.clientAddr); err != nil {
		u.packetsS2C.Add(-1)
	}
}

func (u *UDPFaultProxy) forwardC2S(flow *udpFlow, payload []byte) {
	delayMS, jitterMS, lossPct := u.impairment()
	if lossPct > 0 && rand.Float64()*100 < lossPct {
		u.droppedC2S.Add(1)
		return
	}
	d := sampleUDPDelay(delayMS, jitterMS)
	if d <= 0 {
		u.writeC2S(flow, payload)
		return
	}
	pkt := make([]byte, len(payload))
	copy(pkt, payload)
	u.scheduleDelayed(d, func() {
		u.writeC2S(flow, pkt)
	})
}

func (u *UDPFaultProxy) forwardS2C(flow *udpFlow, payload []byte) {
	delayMS, jitterMS, lossPct := u.impairment()
	if lossPct > 0 && rand.Float64()*100 < lossPct {
		u.droppedS2C.Add(1)
		return
	}
	d := sampleUDPDelay(delayMS, jitterMS)
	if d <= 0 {
		u.writeS2C(flow, payload)
		return
	}
	pkt := make([]byte, len(payload))
	copy(pkt, payload)
	u.scheduleDelayed(d, func() {
		u.writeS2C(flow, pkt)
	})
}

func (u *UDPFaultProxy) log(ev netfaultEvent) {
	if u.logFn != nil {
		u.logFn(ev)
	}
}

func (u *UDPFaultProxy) readClientLoop() {
	defer u.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, clientAddr, err := u.pc.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		clientAddr = netip.AddrPortFrom(clientAddr.Addr().Unmap(), clientAddr.Port())

		u.mu.Lock()
		expired := u.expireLocked(time.Now())
		if u.closed {
			u.mu.Unlock()
			return
		}
		if u.mode == UDPModeAll {
			u.mu.Unlock()
			if expired {
				u.log(netfaultEvent{Event: "udp_blackhole_expired", To: string(UDPModeClean)})
			}
			u.droppedC2S.Add(1)
			continue
		}
		flow := u.flows[clientAddr]
		if flow != nil {
			drop := u.mode == UDPModeExistingFlows && flow.blackholed
			u.mu.Unlock()
			if expired {
				u.log(netfaultEvent{Event: "udp_blackhole_expired", To: string(UDPModeClean)})
			}
			if drop {
				u.droppedC2S.Add(1)
				continue
			}
		} else {
			upstream := u.upstreamAddr
			u.mu.Unlock()
			if expired {
				u.log(netfaultEvent{Event: "udp_blackhole_expired", To: string(UDPModeClean)})
			}
			if upstream == nil {
				u.droppedC2S.Add(1)
				continue
			}
			upConn, err := net.DialUDP("udp", nil, upstream)
			if err != nil {
				u.log(netfaultEvent{
					Event:    "udp_upstream_dial_err",
					Remote:   clientAddr.String(),
					Upstream: upstream.String(),
					Note:     err.Error(),
				})
				u.droppedC2S.Add(1)
				continue
			}
			newFlow := &udpFlow{
				clientAddr: clientAddr,
				upstream:   upConn,
			}
			u.mu.Lock()
			if u.closed {
				u.mu.Unlock()
				_ = upConn.Close()
				return
			}
			exp2 := u.expireLocked(time.Now())
			if u.mode == UDPModeAll {
				u.mu.Unlock()
				_ = upConn.Close()
				if exp2 {
					u.log(netfaultEvent{Event: "udp_blackhole_expired", To: string(UDPModeClean)})
				}
				u.droppedC2S.Add(1)
				continue
			}
			u.flows[clientAddr] = newFlow
			u.totalFlows.Add(1)
			u.wg.Add(1)
			u.mu.Unlock()
			if exp2 {
				u.log(netfaultEvent{Event: "udp_blackhole_expired", To: string(UDPModeClean)})
			}
			u.log(netfaultEvent{
				Event:    "udp_flow_open",
				Remote:   clientAddr.String(),
				Upstream: upstream.String(),
				Note:     "local=" + upConn.LocalAddr().String(),
			})
			go u.readUpstreamLoop(newFlow)
			flow = newFlow
		}

		u.forwardC2S(flow, buf[:n])
	}
}

func (u *UDPFaultProxy) readUpstreamLoop(flow *udpFlow) {
	defer u.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, err := flow.upstream.Read(buf)
		if err != nil {
			return
		}
		drop, expired := u.shouldDropFlow(flow)
		if expired {
			u.log(netfaultEvent{Event: "udp_blackhole_expired", To: string(UDPModeClean)})
		}
		if drop {
			u.droppedS2C.Add(1)
			continue
		}
		u.forwardS2C(flow, buf[:n])
	}
}

func (u *UDPFaultProxy) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(u.Status())
}

func (u *UDPFaultProxy) handleBlackhole(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Mode       string `json:"mode"`
		DurationMS int64  `json:"duration_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	mode, err := parseUDPBlackholeMode(req.Mode)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	u.SetBlackhole(mode, time.Duration(req.DurationMS)*time.Millisecond)
	u.handleStatus(w, r)
}

func (u *UDPFaultProxy) handleClean(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	u.Clean()
	u.handleStatus(w, r)
}

func (u *UDPFaultProxy) handleImpair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		DelayMS  int64   `json:"delay_ms"`
		JitterMS int64   `json:"jitter_ms"`
		LossPct  float64 `json:"loss_pct"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.DelayMS < 0 || req.JitterMS < 0 || req.LossPct < 0 || req.LossPct > 100 {
		http.Error(w, "invalid impairment parameters", http.StatusBadRequest)
		return
	}
	u.SetImpairment(req.DelayMS, req.JitterMS, req.LossPct)
	u.handleStatus(w, r)
}

func (u *UDPFaultProxy) handleRebindUpstream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	rebound, err := u.RebindUpstream()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"rebound": rebound,
		"status":  u.Status(),
	})
}
