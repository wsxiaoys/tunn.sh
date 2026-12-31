package exitroute

import (
	"net"
	"strings"
	"sync/atomic"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/proxyutil"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// defaultDirectSTUNHosts holds the default STUN hostnames (derived from
// stun.DefaultSecondaries plus known alternates) that always route direct so
// NAT discovery probes never hairpin through an exit node.
var defaultDirectSTUNHosts = buildDefaultDirectSTUNHosts()

func buildDefaultDirectSTUNHosts() map[string]struct{} {
	m := map[string]struct{}{
		"stun.miwifi.com": {}, // documented alternate in stun.DefaultSecondaries
	}
	for _, addr := range stun.DefaultSecondaries {
		h := addr
		if host, _, err := net.SplitHostPort(addr); err == nil {
			h = host
		}
		h = strings.ToLower(strings.TrimRight(strings.TrimSpace(h), "."))
		if h != "" {
			m[h] = struct{}{}
		}
	}
	return m
}

func hasLabelSuffix(h, suffix string) bool {
	return len(h) > len(suffix) && strings.HasSuffix(h, suffix) && h[len(h)-len(suffix)-1] != '.'
}

// Router decides whether a destination host should go direct, through the exit
// node, or to a room node. It is safe for concurrent use.
type Router struct {
	policy      atomic.Pointer[Policy]
	directHosts atomic.Pointer[map[string]struct{}]
	data        *RegionData                 // nil means lazy-load via loader
	loader      func() (*RegionData, error) // nil means loadEmbedded
}

// New creates a Router backed by the lazy-loaded embedded region dataset.
func New(p Policy) *Router {
	return NewWithData(p, nil)
}

// NewWithData creates a Router backed by a custom RegionData table.
// If data is nil, the embedded region dataset is lazy-loaded when needed.
func NewWithData(p Policy, data *RegionData) *Router {
	r := &Router{data: data}
	r.SetPolicy(p)
	return r
}

func newWithLoader(p Policy, loader func() (*RegionData, error)) *Router {
	r := &Router{loader: loader}
	r.SetPolicy(p)
	return r
}

// Policy returns the router's current policy.
func (r *Router) Policy() Policy {
	if r == nil {
		return Policy{Mode: ModeAll}
	}
	if p := r.policy.Load(); p != nil {
		return *p
	}
	return Policy{Mode: ModeAll}
}

// SetPolicy atomically updates the router's policy.
func (r *Router) SetPolicy(p Policy) {
	cp := p
	r.policy.Store(&cp)
}

// SetDirectHosts atomically configures additional exact hostnames (e.g. a
// self-hosted relay domain or custom STUN server) that always route ActionDirect
// regardless of Policy.
func (r *Router) SetDirectHosts(hosts []string) {
	if r == nil {
		return
	}
	if len(hosts) == 0 {
		r.directHosts.Store(nil)
		return
	}
	m := make(map[string]struct{}, len(hosts))
	for _, raw := range hosts {
		h := strings.TrimSpace(raw)
		if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
			h = h[1 : len(h)-1]
		}
		h = strings.ToLower(strings.TrimRight(h, "."))
		if h != "" {
			m[h] = struct{}{}
		}
	}
	if len(m) == 0 {
		r.directHosts.Store(nil)
		return
	}
	r.directHosts.Store(&m)
}

func (r *Router) regionData() *RegionData {
	if r.data != nil {
		return r.data
	}
	fn := r.loader
	if fn == nil {
		fn = loadEmbedded
	}
	d, err := fn()
	if err != nil {
		return nil
	}
	return d
}

// Match classifies host into ActionDirect, ActionExit, or ActionNode.
//
// host must not include a port number; callers should split host:port first.
// Surrounding brackets on bare IPv6 literals (e.g. "[::1]") are stripped.
func (r *Router) Match(host string) Action {
	h := strings.TrimSpace(host)
	if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
		h = h[1 : len(h)-1]
	}
	h = strings.TrimRight(h, ".")
	h = strings.ToLower(h)
	if h == "" {
		return ActionDirect
	}

	if hasLabelSuffix(h, naming.TargetSuffix) {
		return ActionNode
	}

	if _, ok := defaultDirectSTUNHosts[h]; ok {
		return ActionDirect
	}

	if h == "localhost" ||
		h == "ipv4only.arpa" ||
		hasLabelSuffix(h, ".localhost") ||
		hasLabelSuffix(h, ".local") ||
		hasLabelSuffix(h, ".lan") ||
		hasLabelSuffix(h, ".home.arpa") {
		return ActionDirect
	}

	if extra := r.directHosts.Load(); extra != nil {
		if _, ok := (*extra)[h]; ok {
			return ActionDirect
		}
	}

	if ip, ok := proxyutil.ParseAddrFast(h); ok {
		if !netiface.IsAllowedExitIP(ip) {
			return ActionDirect
		}
		ip = ip.Unmap()
		p := r.Policy()
		switch p.Mode {
		case ModeAll:
			return ActionExit
		case ModeBypass:
			if r.regionData().MatchIP(p.Code, ip) {
				return ActionDirect
			}
			return ActionExit
		case ModeOnly:
			if r.regionData().MatchIP(p.Code, ip) {
				return ActionExit
			}
			return ActionDirect
		default:
			return ActionExit
		}
	}

	p := r.Policy()
	switch p.Mode {
	case ModeAll:
		return ActionExit
	case ModeBypass:
		if r.regionData().MatchDomain(p.Code, h) {
			return ActionDirect
		}
		return ActionExit
	case ModeOnly:
		if r.regionData().MatchDomain(p.Code, h) {
			return ActionExit
		}
		return ActionDirect
	default:
		return ActionExit
	}
}
