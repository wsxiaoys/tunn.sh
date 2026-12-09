package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// NetProfile names a supported userspace fault-injection profile.
type NetProfile string

const (
	ProfileClean     NetProfile = "clean"
	ProfileSlow      NetProfile = "slow"
	ProfileBlackhole NetProfile = "blackhole"
	ProfileDrop      NetProfile = "drop"
)

func parseProfile(s string) (NetProfile, error) {
	switch NetProfile(s) {
	case ProfileClean, ProfileSlow, ProfileBlackhole, ProfileDrop:
		return NetProfile(s), nil
	default:
		return "", fmt.Errorf("unknown net profile %q (want clean|slow|blackhole|drop)", s)
	}
}

// netfaultEvent is one JSONL line written to netfault.jsonl.
type netfaultEvent struct {
	TS         string `json:"ts"`
	Event      string `json:"event"`
	ConnID     int64  `json:"conn_id,omitempty"`
	Listen     string `json:"listen,omitempty"`
	Upstream   string `json:"upstream,omitempty"`
	Remote     string `json:"remote,omitempty"`
	Profile    string `json:"profile,omitempty"`
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	BytesC2S   int64  `json:"bytes_c2s,omitempty"`
	BytesS2C   int64  `json:"bytes_s2c,omitempty"`
	Note       string `json:"note,omitempty"`
}

// NetFaultProxy is a userspace TCP proxy in front of the relay hop that
// injects latency/jitter, blackholes, or TCP drops without tc netem.
type NetFaultProxy struct {
	upstream string
	ln       net.Listener
	ctrlLn   net.Listener
	ctrlMux  *http.ServeMux
	ctrlSrv  *http.Server

	logMu   sync.Mutex
	logFile *os.File

	mu             sync.Mutex
	profile        NetProfile
	blackholeUntil time.Time
	rateBPS        int64
	wakeCh         chan struct{}
	conns          map[int64]*proxiedConn
	udp            *UDPFaultProxy

	nextConnID atomic.Int64
	totalConns atomic.Int64
	bytesC2S   atomic.Int64
	bytesS2C   atomic.Int64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type proxiedConn struct {
	id       int64
	client   net.Conn
	upstream net.Conn
	closeMu  sync.Once
	closedCh chan struct{}
	// Guarded by NetFaultProxy.mu:
	blackholed     bool
	blackholeUntil time.Time
}

func setLingerZero(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
}

func (pc *proxiedConn) closeBothWithRST(rst bool) {
	pc.closeMu.Do(func() {
		close(pc.closedCh)
		if rst {
			setLingerZero(pc.client)
			setLingerZero(pc.upstream)
		}
		_ = pc.client.Close()
		_ = pc.upstream.Close()
	})
}

func (pc *proxiedConn) closeBoth() {
	pc.closeBothWithRST(false)
}

// StartNetFaultProxy starts the TCP proxy and its HTTP control endpoint.
func StartNetFaultProxy(upstream string, initial NetProfile, logPath string) (*NetFaultProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("netfault listen: %w", err)
	}
	ctrlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("netfault ctrl listen: %w", err)
	}
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		_ = ln.Close()
		_ = ctrlLn.Close()
		return nil, fmt.Errorf("open netfault log: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &NetFaultProxy{
		upstream: upstream,
		ln:       ln,
		ctrlLn:   ctrlLn,
		logFile:  lf,
		profile:  initial,
		wakeCh:   make(chan struct{}),
		conns:    make(map[int64]*proxiedConn),
		ctx:      ctx,
		cancel:   cancel,
	}
	if initial == ProfileBlackhole {
		p.blackholeUntil = time.Now().Add(8 * time.Second)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/status", p.handleStatus)
	mux.HandleFunc("/profile", p.handleProfile)
	mux.HandleFunc("/impair", p.handleImpair)
	mux.HandleFunc("/drop", p.handleDrop)
	mux.HandleFunc("/tcp/blackhole", p.handleTCPBlackhole)
	mux.HandleFunc("/udp/status", p.handleUDPStatus)
	mux.HandleFunc("/udp/blackhole", p.handleUDPBlackhole)
	mux.HandleFunc("/udp/clean", p.handleUDPClean)
	mux.HandleFunc("/udp/impair", p.handleUDPImpair)
	mux.HandleFunc("/udp/rebind_upstream", p.handleUDPRebindUpstream)
	p.ctrlMux = mux
	p.ctrlSrv = &http.Server{Handler: mux}

	p.logEvent(netfaultEvent{
		Event:    "start",
		Listen:   ln.Addr().String(),
		Upstream: upstream,
		Profile:  string(initial),
	})

	p.wg.Add(2)
	go p.acceptLoop()
	go func() {
		defer p.wg.Done()
		_ = p.ctrlSrv.Serve(ctrlLn)
	}()

	return p, nil
}

func (p *NetFaultProxy) ListenAddr() string         { return p.ln.Addr().String() }
func (p *NetFaultProxy) ControlURL() string         { return "http://" + p.ctrlLn.Addr().String() }
func (p *NetFaultProxy) ControlMux() *http.ServeMux { return p.ctrlMux }

// AttachUDP exposes a UDPFaultProxy's control endpoints (/udp/*) on this
// proxy's HTTP control server.
func (p *NetFaultProxy) AttachUDP(u *UDPFaultProxy) {
	p.mu.Lock()
	p.udp = u
	p.mu.Unlock()
}

func (p *NetFaultProxy) udpProxy() *UDPFaultProxy {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.udp
}

func (p *NetFaultProxy) Close() error {
	p.cancel()
	_ = p.ln.Close()
	_ = p.ctrlSrv.Close()
	p.dropAllConns("shutdown")
	p.wg.Wait()
	p.logEvent(netfaultEvent{
		Event:    "stop",
		BytesC2S: p.bytesC2S.Load(),
		BytesS2C: p.bytesS2C.Load(),
	})
	p.logMu.Lock()
	err := p.logFile.Close()
	p.logMu.Unlock()
	return err
}

func (p *NetFaultProxy) logEvent(ev netfaultEvent) {
	ev.TS = time.Now().UTC().Format(time.RFC3339Nano)
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	p.logMu.Lock()
	defer p.logMu.Unlock()
	_, _ = p.logFile.Write(append(b, '\n'))
}

func (p *NetFaultProxy) currentProfile() (NetProfile, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.profile == ProfileBlackhole && !p.blackholeUntil.IsZero() && time.Now().After(p.blackholeUntil) {
		p.profile = ProfileClean
		p.blackholeUntil = time.Time{}
	}
	return p.profile, p.blackholeUntil
}

// signalWakeLocked wakes all pipeDir goroutines currently waiting on a
// blackhole timer. Callers must hold p.mu.
func (p *NetFaultProxy) signalWakeLocked() {
	close(p.wakeCh)
	p.wakeCh = make(chan struct{})
}

func (p *NetFaultProxy) connFaultState(pc *proxiedConn) (prof NetProfile, bhUntil time.Time, connBH bool, connUntil time.Time, rateBPS int64, wake <-chan struct{}) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.profile == ProfileBlackhole && !p.blackholeUntil.IsZero() && now.After(p.blackholeUntil) {
		p.profile = ProfileClean
		p.blackholeUntil = time.Time{}
	}
	if pc.blackholed && !pc.blackholeUntil.IsZero() && !now.Before(pc.blackholeUntil) {
		pc.blackholed = false
		pc.blackholeUntil = time.Time{}
	}
	return p.profile, p.blackholeUntil, pc.blackholed, pc.blackholeUntil, p.rateBPS, p.wakeCh
}

// SetRateBPS sets a per-direction TCP byte-rate cap in bytes per second
// (<= 0 disables throttling). Cleared automatically on SetProfile(clean|slow).
func (p *NetFaultProxy) SetRateBPS(rateBPS int64) {
	if rateBPS < 0 {
		rateBPS = 0
	}
	p.mu.Lock()
	p.rateBPS = rateBPS
	p.signalWakeLocked()
	p.mu.Unlock()

	p.logEvent(netfaultEvent{
		Event: "tcp_impair",
		Note:  fmt.Sprintf("rate_bps=%d", rateBPS),
	})
}

// BlackholeExistingConns marks all currently active TCP connections as
// blackholed for duration (or indefinitely if duration <= 0) without closing
// their sockets, while allowing newly-accepted TCP connections to flow
// normally.
func (p *NetFaultProxy) BlackholeExistingConns(duration time.Duration) int {
	var until time.Time
	if duration > 0 {
		until = time.Now().Add(duration)
	}
	p.mu.Lock()
	count := 0
	for _, pc := range p.conns {
		pc.blackholed = true
		pc.blackholeUntil = until
		count++
	}
	p.mu.Unlock()

	p.logEvent(netfaultEvent{
		Event:      "tcp_blackhole",
		DurationMS: duration.Milliseconds(),
		Note:       fmt.Sprintf("blackholed_conns=%d", count),
	})
	return count
}

func (p *NetFaultProxy) SetProfile(next NetProfile, duration time.Duration) {
	p.mu.Lock()
	prev := p.profile
	p.profile = next
	if next == ProfileBlackhole {
		if duration <= 0 {
			duration = 8 * time.Second
		}
		p.blackholeUntil = time.Now().Add(duration)
	} else {
		p.blackholeUntil = time.Time{}
	}
	if next == ProfileClean || next == ProfileSlow {
		p.rateBPS = 0
		for _, pc := range p.conns {
			pc.blackholed = false
			pc.blackholeUntil = time.Time{}
		}
	}
	p.signalWakeLocked()
	p.mu.Unlock()

	p.logEvent(netfaultEvent{
		Event:      "profile_change",
		From:       string(prev),
		To:         string(next),
		DurationMS: duration.Milliseconds(),
	})

	if next == ProfileDrop {
		p.dropAllConns("profile_drop")
	}
}

func (p *NetFaultProxy) dropAllConns(reason string) int {
	return p.dropAllConnsWithRST(reason, false)
}

func (p *NetFaultProxy) dropAllConnsWithRST(reason string, rst bool) int {
	p.mu.Lock()
	list := make([]*proxiedConn, 0, len(p.conns))
	for _, pc := range p.conns {
		list = append(list, pc)
	}
	p.mu.Unlock()
	for _, pc := range list {
		p.logEvent(netfaultEvent{
			Event:  "drop_conn",
			ConnID: pc.id,
			Note:   reason,
		})
		pc.closeBothWithRST(rst)
	}
	return len(list)
}

func (p *NetFaultProxy) handleStatus(w http.ResponseWriter, r *http.Request) {
	prof, bhUntil := p.currentProfile()
	now := time.Now()
	p.mu.Lock()
	active := len(p.conns)
	rateBPS := p.rateBPS
	blackholed := 0
	for _, pc := range p.conns {
		if pc.blackholed && (pc.blackholeUntil.IsZero() || now.Before(pc.blackholeUntil)) {
			blackholed++
		}
	}
	p.mu.Unlock()
	var bhRemMS int64
	if prof == ProfileBlackhole && !bhUntil.IsZero() {
		if rem := time.Until(bhUntil); rem > 0 {
			bhRemMS = rem.Milliseconds()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"profile":                string(prof),
		"blackhole_remaining_ms": bhRemMS,
		"rate_bps":               rateBPS,
		"active_conns":           active,
		"blackholed_conns":       blackholed,
		"total_conns":            p.totalConns.Load(),
		"bytes_c2s":              p.bytesC2S.Load(),
		"bytes_s2c":              p.bytesS2C.Load(),
	})
}

func (p *NetFaultProxy) handleProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Profile    string `json:"profile"`
		DurationMS int64  `json:"duration_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	prof, err := parseProfile(req.Profile)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p.SetProfile(prof, time.Duration(req.DurationMS)*time.Millisecond)
	p.handleStatus(w, r)
}

func (p *NetFaultProxy) handleImpair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		RateBPS int64 `json:"rate_bps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.RateBPS < 0 {
		http.Error(w, "rate_bps must be >= 0", http.StatusBadRequest)
		return
	}
	p.SetRateBPS(req.RateBPS)
	p.handleStatus(w, r)
}

func (p *NetFaultProxy) handleDrop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		RST bool `json:"rst"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	reason := "http_drop"
	if req.RST {
		reason = "http_drop_rst"
	}
	dropped := p.dropAllConnsWithRST(reason, req.RST)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"dropped": dropped, "rst": req.RST})
}

func (p *NetFaultProxy) handleTCPBlackhole(w http.ResponseWriter, r *http.Request) {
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
	if req.Mode == "" {
		req.Mode = "existing_conns"
	}
	if req.Mode != "existing_conns" {
		http.Error(w, fmt.Sprintf("unknown tcp blackhole mode %q (want existing_conns)", req.Mode), http.StatusBadRequest)
		return
	}
	blackholed := p.BlackholeExistingConns(time.Duration(req.DurationMS) * time.Millisecond)
	prof, bhUntil := p.currentProfile()
	p.mu.Lock()
	active := len(p.conns)
	p.mu.Unlock()
	var bhRemMS int64
	if prof == ProfileBlackhole && !bhUntil.IsZero() {
		if rem := time.Until(bhUntil); rem > 0 {
			bhRemMS = rem.Milliseconds()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"mode":                   req.Mode,
		"blackholed_conns":       blackholed,
		"duration_ms":            req.DurationMS,
		"profile":                string(prof),
		"blackhole_remaining_ms": bhRemMS,
		"active_conns":           active,
		"total_conns":            p.totalConns.Load(),
		"bytes_c2s":              p.bytesC2S.Load(),
		"bytes_s2c":              p.bytesS2C.Load(),
	})
}

func (p *NetFaultProxy) handleUDPStatus(w http.ResponseWriter, r *http.Request) {
	u := p.udpProxy()
	if u == nil {
		http.Error(w, "udp fault proxy not attached", http.StatusServiceUnavailable)
		return
	}
	u.handleStatus(w, r)
}

func (p *NetFaultProxy) handleUDPBlackhole(w http.ResponseWriter, r *http.Request) {
	u := p.udpProxy()
	if u == nil {
		http.Error(w, "udp fault proxy not attached", http.StatusServiceUnavailable)
		return
	}
	u.handleBlackhole(w, r)
}

func (p *NetFaultProxy) handleUDPClean(w http.ResponseWriter, r *http.Request) {
	u := p.udpProxy()
	if u == nil {
		http.Error(w, "udp fault proxy not attached", http.StatusServiceUnavailable)
		return
	}
	u.handleClean(w, r)
}

func (p *NetFaultProxy) handleUDPImpair(w http.ResponseWriter, r *http.Request) {
	u := p.udpProxy()
	if u == nil {
		http.Error(w, "udp fault proxy not attached", http.StatusServiceUnavailable)
		return
	}
	u.handleImpair(w, r)
}

func (p *NetFaultProxy) handleUDPRebindUpstream(w http.ResponseWriter, r *http.Request) {
	u := p.udpProxy()
	if u == nil {
		http.Error(w, "udp fault proxy not attached", http.StatusServiceUnavailable)
		return
	}
	u.handleRebindUpstream(w, r)
}

func (p *NetFaultProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.wg.Add(1)
		go p.handleConn(c)
	}
}

func (p *NetFaultProxy) handleConn(client net.Conn) {
	defer p.wg.Done()
	id := p.nextConnID.Add(1)
	p.totalConns.Add(1)

	prof, _ := p.currentProfile()
	if prof == ProfileDrop {
		p.logEvent(netfaultEvent{
			Event:   "conn_reject",
			ConnID:  id,
			Remote:  client.RemoteAddr().String(),
			Profile: string(prof),
		})
		_ = client.Close()
		return
	}

	up, err := net.DialTimeout("tcp", p.upstream, 5*time.Second)
	if err != nil {
		p.logEvent(netfaultEvent{
			Event:  "upstream_dial_err",
			ConnID: id,
			Note:   err.Error(),
		})
		_ = client.Close()
		return
	}

	pc := &proxiedConn{id: id, client: client, upstream: up, closedCh: make(chan struct{})}
	p.mu.Lock()
	p.conns[id] = pc
	p.mu.Unlock()

	p.logEvent(netfaultEvent{
		Event:   "conn_open",
		ConnID:  id,
		Remote:  client.RemoteAddr().String(),
		Profile: string(prof),
	})

	var c2s, s2c atomic.Int64
	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	go func() {
		defer pipeWG.Done()
		n := p.pipeDir(pc, up, client, &p.bytesC2S)
		c2s.Store(n)
		pc.closeBoth()
	}()
	go func() {
		defer pipeWG.Done()
		n := p.pipeDir(pc, client, up, &p.bytesS2C)
		s2c.Store(n)
		pc.closeBoth()
	}()
	pipeWG.Wait()

	p.mu.Lock()
	delete(p.conns, id)
	p.mu.Unlock()

	p.logEvent(netfaultEvent{
		Event:    "conn_close",
		ConnID:   id,
		BytesC2S: c2s.Load(),
		BytesS2C: s2c.Load(),
	})
}

type delayedChunk struct {
	data      []byte
	deliverAt time.Time
}

// oneWayDelay returns the per-direction delay for the slow profile:
// RTT 250ms ± 80ms => one-way 125ms ± 40ms.
func oneWayDelay() time.Duration {
	const baseMS = 125.0
	const jitterMS = 40.0
	ms := baseMS + (rand.Float64()*2-1)*jitterMS
	if ms < 0 {
		ms = 0
	}
	return time.Duration(ms * float64(time.Millisecond))
}

// pipeDir copies bytes from src to dst, enforcing the active fault profile
// while preserving strict TCP byte ordering via a per-direction FIFO queue.
func (p *NetFaultProxy) pipeDir(pc *proxiedConn, dst, src net.Conn, total *atomic.Int64) int64 {
	var written int64
	ch := make(chan delayedChunk, 256)
	done := make(chan struct{})

	go func() {
		defer close(done)
		var paceNext time.Time
		for item := range ch {
			remaining := item.data
			firstChunk := true
			for len(remaining) > 0 {
				var rateBPS int64
				var wake <-chan struct{}
				for {
					var prof NetProfile
					var bhUntil time.Time
					var connBH bool
					var connUntil time.Time
					prof, bhUntil, connBH, connUntil, rateBPS, wake = p.connFaultState(pc)
					if prof == ProfileDrop {
						return
					}
					if prof == ProfileBlackhole && !bhUntil.IsZero() {
						wait := time.Until(bhUntil)
						if wait > 0 {
							timer := time.NewTimer(wait)
							select {
							case <-timer.C:
							case <-wake:
								timer.Stop()
							case <-pc.closedCh:
								timer.Stop()
								return
							case <-p.ctx.Done():
								timer.Stop()
								return
							}
							continue
						}
					}
					if connBH {
						if connUntil.IsZero() {
							select {
							case <-wake:
							case <-pc.closedCh:
								return
							case <-p.ctx.Done():
								return
							}
							continue
						}
						wait := time.Until(connUntil)
						if wait > 0 {
							timer := time.NewTimer(wait)
							select {
							case <-timer.C:
							case <-wake:
								timer.Stop()
							case <-pc.closedCh:
								timer.Stop()
								return
							case <-p.ctx.Done():
								timer.Stop()
								return
							}
							continue
						}
					}
					break
				}
				if firstChunk {
					firstChunk = false
					if wait := time.Until(item.deliverAt); wait > 0 {
						timer := time.NewTimer(wait)
						select {
						case <-timer.C:
						case <-pc.closedCh:
							timer.Stop()
							return
						case <-p.ctx.Done():
							timer.Stop()
							return
						}
					}
				}
				if rateBPS <= 0 {
					paceNext = time.Time{}
					n, err := dst.Write(remaining)
					if n > 0 {
						written += int64(n)
						total.Add(int64(n))
					}
					if err != nil {
						return
					}
					break
				}

				chunkSize := int(rateBPS / 16)
				if chunkSize < 256 {
					chunkSize = 256
				}
				if chunkSize > 2048 {
					chunkSize = 2048
				}
				if chunkSize > len(remaining) {
					chunkSize = len(remaining)
				}

				now := time.Now()
				if paceNext.Before(now) {
					paceNext = now
				}
				if wait := paceNext.Sub(now); wait > 0 {
					timer := time.NewTimer(wait)
					select {
					case <-timer.C:
					case <-wake:
						timer.Stop()
						// Re-evaluate state (rate_bps may have been cleared or changed).
						continue
					case <-pc.closedCh:
						timer.Stop()
						return
					case <-p.ctx.Done():
						timer.Stop()
						return
					}
				}

				n, err := dst.Write(remaining[:chunkSize])
				if n > 0 {
					written += int64(n)
					total.Add(int64(n))
					remaining = remaining[n:]
					dur := time.Duration(float64(n) / float64(rateBPS) * float64(time.Second))
					if now := time.Now(); paceNext.Before(now) {
						paceNext = now.Add(dur)
					} else {
						paceNext = paceNext.Add(dur)
					}
				}
				if err != nil {
					return
				}
			}
		}
	}()

	buf := make([]byte, 16*1024)
	var lastDeliver time.Time
	for {
		n, err := src.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			prof, _ := p.currentProfile()
			var deliverAt time.Time
			if prof == ProfileSlow {
				deliverAt = time.Now().Add(oneWayDelay())
				if deliverAt.Before(lastDeliver) {
					deliverAt = lastDeliver
				}
				lastDeliver = deliverAt
			}
			select {
			case ch <- delayedChunk{data: chunk, deliverAt: deliverAt}:
			case <-done:
				return written
			case <-p.ctx.Done():
				close(ch)
				<-done
				return written
			}
		}
		if err != nil {
			if err != io.EOF {
				// Expected on peer close or drop.
			}
			break
		}
	}
	close(ch)
	<-done
	return written
}
