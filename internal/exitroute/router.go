package exitroute

import (
	"net/netip"
	"strings"
	"sync/atomic"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/x/netiface"
)

var (
	// Extra IPv4 special-purpose prefixes routed direct (aligned with internal/exit).
	nonExitV4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),      // RFC 1122 "this network"
		netip.MustParsePrefix("192.0.0.0/24"),   // RFC 6890 IETF protocol assignments
		netip.MustParsePrefix("192.88.99.0/24"), // RFC 7526 deprecated 6to4 relay anycast
		netip.MustParsePrefix("240.0.0.0/4"),    // RFC 1112 reserved / future use
	}

	// Global unicast IPv6 allocation prefix required for non-4-in-6 IPv6 exit traffic.
	exitV6Global = netip.MustParsePrefix("2000::/3")

	// Special-purpose IPv6 prefixes inside 2000::/3 routed direct.
	nonExitV6Prefixes = []netip.Prefix{
		netip.MustParsePrefix("2002::/16"),    // RFC 3056 6to4
		netip.MustParsePrefix("2001::/32"),    // RFC 4380 Teredo
		netip.MustParsePrefix("2001:2::/48"),  // RFC 5180 benchmarking
		netip.MustParsePrefix("2001:10::/28"), // RFC 4843 ORCHID
		netip.MustParsePrefix("2001:20::/28"), // RFC 7343 ORCHIDv2
	}
)

// isAllowedExitIP mirrors internal/exit.IsAllowedExitIP so any destination an
// exit node would reject is routed direct before consulting region tables.
func isAllowedExitIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !netiface.IsPublic(ip) {
		return false
	}
	if ip.Is4() {
		for _, p := range nonExitV4Prefixes {
			if p.Contains(ip) {
				return false
			}
		}
		return true
	}
	if !exitV6Global.Contains(ip) {
		return false
	}
	for _, p := range nonExitV6Prefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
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

	if h == "tunn.sh" ||
		hasLabelSuffix(h, ".tunn.sh") ||
		h == "stun.cloudflare.com" ||
		h == "stun.chat.bilibili.com" ||
		h == "stun.miwifi.com" ||
		h == "localhost" ||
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

	if ip, err := netip.ParseAddr(h); err == nil {
		if !isAllowedExitIP(ip) {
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
