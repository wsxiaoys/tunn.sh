package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"tunn.sh/internal/proto"
)

// Local app probe (PLAN-M3 §3): read-only, best-effort, loopback only. Only
// first-party detectors; today that is Ovis.

const (
	ovisDefaultPort = 7317
	probeEvery      = 30 * time.Second
	reprobeMinGap   = 5 * time.Second
	maxDescriptor   = 64 << 10
	maxHealthBody   = 64 << 10
	maxApps         = 8
)

// prober finds local apps and remembers the last result.
type prober struct {
	ovisDir  string // Ovis bridge registry (~/.config/herdr-web-ui/bridges)
	ovisPort int    // default Ovis port, tried after the descriptors
	client   *http.Client

	mu      sync.Mutex
	apps    []proto.App
	last    time.Time // last probe (for the re-probe rate limit)
	onApps  func([]proto.App)
	running sync.Mutex // one probe at a time
}

// newProber probes Ovis's registry under $XDG_CONFIG_HOME (default
// ~/.config) and its default port; TUNN_OVIS_PORT overrides the default port
// (0 disables it; used by tests on machines that run a real Ovis).
func newProber() *prober {
	p := &prober{ovisPort: ovisDefaultPort}
	cfg := os.Getenv("XDG_CONFIG_HOME")
	if cfg == "" {
		if home, _ := os.UserHomeDir(); home != "" {
			cfg = filepath.Join(home, ".config")
		}
	}
	if cfg != "" {
		p.ovisDir = filepath.Join(cfg, "herdr-web-ui", "bridges")
	}
	if v, ok := os.LookupEnv("TUNN_OVIS_PORT"); ok {
		p.ovisPort, _ = strconv.Atoi(v)
	}
	p.client = &http.Client{
		Timeout: time.Second,
		Transport: &http.Transport{
			Proxy:             nil, // never route loopback probes through $HTTP_PROXY
			DisableKeepAlives: true,
			DialContext:       (&net.Dialer{Timeout: time.Second}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return p
}

// notify sets the callback for app list changes.
func (p *prober) notify(f func([]proto.App)) {
	p.mu.Lock()
	p.onApps = f
	p.mu.Unlock()
}

// Apps returns the last probe result.
func (p *prober) Apps() []proto.App {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.apps)
}

// allows reports whether port belongs to a probed app.
func (p *prober) allows(port int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.apps {
		if a.Port == port {
			return true
		}
	}
	return false
}

// Probe runs the detectors now, stores the result and reports a change.
func (p *prober) Probe(ctx context.Context) []proto.App {
	p.running.Lock()
	defer p.running.Unlock()
	apps := p.detectOvis(ctx)
	p.mu.Lock()
	changed := !slices.Equal(apps, p.apps)
	p.apps, p.last = apps, time.Now()
	notify := p.onApps
	p.mu.Unlock()
	if changed && notify != nil {
		notify(slices.Clone(apps))
	}
	return apps
}

// reprobe probes again unless the last probe is very recent; used when a
// forward asks for a port we do not know (Ovis may have restarted).
func (p *prober) reprobe() {
	p.mu.Lock()
	recent := time.Since(p.last) < reprobeMinGap
	p.mu.Unlock()
	if recent {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p.Probe(ctx)
}

// loop re-probes every probeEvery until ctx ends.
func (p *prober) loop(ctx context.Context) {
	t := time.NewTicker(probeEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			p.Probe(pctx)
			cancel()
		}
	}
}

// detectOvis returns at most one Ovis per port: descriptor ports first, then
// the default port, each confirmed over HTTP.
func (p *prober) detectOvis(ctx context.Context) []proto.App {
	var apps []proto.App
	for _, port := range p.ovisCandidates() {
		if ctx.Err() != nil || len(apps) >= maxApps {
			break
		}
		if v, ok := p.ovisHealth(ctx, port); ok {
			apps = append(apps, proto.App{ID: "ovis", Port: port, Version: v})
		}
	}
	return apps
}

// ovisDescriptor is the only part of a bridge descriptor we ever decode. The
// file also holds Ovis's bridge token; it has no field here on purpose, so it
// is never decoded, logged or sent.
type ovisDescriptor struct {
	Port int `json:"port"`
	PID  int `json:"pid"`
}

func (p *prober) ovisCandidates() []int {
	var ports []int
	add := func(port int) {
		if port > 0 && port < 65536 && !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	if p.ovisDir != "" {
		entries, _ := os.ReadDir(p.ovisDir)
		for _, e := range entries {
			name := e.Name()
			if !e.Type().IsRegular() || !strings.HasSuffix(name, ".json") {
				continue // skips symlinks, dirs, *.guard, *.tmp
			}
			d, ok := readDescriptor(filepath.Join(p.ovisDir, name))
			if ok && pidAlive(d.PID) {
				add(d.Port)
			}
		}
	}
	add(p.ovisPort)
	return ports
}

func readDescriptor(path string) (ovisDescriptor, bool) {
	var d ovisDescriptor
	f, err := os.Open(path)
	if err != nil {
		return d, false
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() > maxDescriptor {
		return d, false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxDescriptor))
	if err != nil || json.Unmarshal(b, &d) != nil {
		return d, false
	}
	return d, true
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// ovisHealth confirms an Ovis server on 127.0.0.1:port and returns its
// version. Ovis answers /api/health with {"ok":true,"auth":{…},"version":…}.
func (p *prober) ovisHealth(ctx context.Context, port int) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://127.0.0.1:"+strconv.Itoa(port)+"/api/health", nil)
	if err != nil {
		return "", false
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var h struct {
		OK      bool            `json:"ok"`
		Auth    json.RawMessage `json:"auth"`
		Version any             `json:"version"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxHealthBody)).Decode(&h) != nil || !h.OK ||
		len(h.Auth) == 0 || h.Auth[0] != '{' {
		return "", false
	}
	v, _ := h.Version.(string)
	return cleanVersion(v), true
}

// cleanVersion keeps a short, printable version string.
func cleanVersion(v string) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(".-+_", r)) {
			return r
		}
		return -1
	}, v)
	if len(v) > 32 {
		v = v[:32]
	}
	return v
}
