package simutil

import (
	"fmt"
	"net/netip"
	"sync"
	"time"

	"tunn.sh/internal/x/testing/natlab"
)

// ClientPoolOptions configures initial network properties of client endpoints
// allocated by a ClientPool.
type ClientPoolOptions struct {
	DefaultLatency     time.Duration
	NAT                natlab.NATKind
	EnableIPv6         bool
	V6StatefulFirewall bool
	// AddEndpoint optionally overrides wan.Add when creating a new client endpoint
	// (e.g. for split-tunnel STUN routing).
	AddEndpoint func(name string, kind natlab.NATKind) *natlab.Endpoint
}

// ClientPool manages client-side natlab.Endpoint allocation, symmetric and
// asymmetric per-peer impairments, NAT transitions, IPv6/NAT64 toggles,
// socket rebinds, and OS socket reclamation across active and future sockets.
type ClientPool struct {
	wan         *natlab.WAN
	addEndpoint func(name string, kind natlab.NATKind) *natlab.Endpoint

	mu              sync.Mutex
	nextID          int
	defaultLatency  time.Duration
	natKind         natlab.NATKind
	v6Enabled       bool
	v6StatefulFW    bool
	v4Blackhole     bool
	v6Blackhole     bool
	nat64Prefix     netip.Prefix
	nat64Kind       natlab.NATKind
	eps             []*natlab.Endpoint
	clientPeerImp   map[netip.AddrPort]natlab.Impairment
	peerToClientImp map[*natlab.Endpoint]natlab.Impairment
}

// NewClientPool creates a ClientPool attached to wan.
func NewClientPool(wan *natlab.WAN, opts ClientPoolOptions) *ClientPool {
	return &ClientPool{
		wan:             wan,
		addEndpoint:     opts.AddEndpoint,
		defaultLatency:  opts.DefaultLatency,
		natKind:         opts.NAT,
		v6Enabled:       opts.EnableIPv6,
		v6StatefulFW:    opts.V6StatefulFirewall,
		clientPeerImp:   make(map[netip.AddrPort]natlab.Impairment),
		peerToClientImp: make(map[*natlab.Endpoint]natlab.Impairment),
	}
}

// NewEndpoint allocates a new client natlab.Endpoint inheriting all active
// NAT, IPv6, blackhole, NAT64, and per-peer impairment settings.
func (p *ClientPool) NewEndpoint(namePrefix string) *natlab.Endpoint {
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	name := fmt.Sprintf("%s-%d", namePrefix, id)
	var ep *natlab.Endpoint
	if p.addEndpoint != nil {
		ep = p.addEndpoint(name, p.natKind)
	} else {
		ep = p.wan.Add(name, p.natKind)
	}
	ep.SetImpairment(natlab.Impairment{Latency: p.defaultLatency})
	if p.v6Enabled {
		ep.EnableIPv6(p.v6StatefulFW)
	}
	if p.v4Blackhole {
		ep.BlackholeIPv4(true)
	}
	if p.v6Blackhole {
		ep.BlackholeIPv6(true)
	}
	if p.nat64Prefix.IsValid() {
		ep.EnableNAT64(p.nat64Prefix, p.nat64Kind)
	}
	for peer, imp := range p.clientPeerImp {
		ep.SetPeerImpairment(peer, imp)
	}
	clientAddr := ep.PublicAddr()
	clientV6 := ep.V6Addr()
	for peerEP, imp := range p.peerToClientImp {
		peerEP.SetPeerImpairment(clientAddr, imp)
		if clientV6.IsValid() {
			peerEP.SetPeerImpairment(clientV6, imp)
		}
	}
	p.eps = append(p.eps, ep)
	p.mu.Unlock()
	return ep
}

// SetPairImpairment symmetrically configures impairment between all active and
// future client sockets and peerEP.
func (p *ClientPool) SetPairImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
	p.SetAsymmetricImpairment(peerEP, imp, imp)
}

// SetAsymmetricImpairment configures uplink (client -> peerEP) and downlink
// (peerEP -> client) impairments separately.
func (p *ClientPool) SetAsymmetricImpairment(peerEP *natlab.Endpoint, uplink, downlink natlab.Impairment) {
	peerAddr := peerEP.PublicAddr()
	peerV6 := peerEP.V6Addr()
	p.mu.Lock()
	p.clientPeerImp[peerAddr] = uplink
	if peerV6.IsValid() {
		p.clientPeerImp[peerV6] = uplink
	}
	p.peerToClientImp[peerEP] = downlink
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		cep.SetPeerImpairment(peerAddr, uplink)
		if peerV6.IsValid() {
			cep.SetPeerImpairment(peerV6, uplink)
		}
		peerEP.SetPeerImpairment(cep.PublicAddr(), downlink)
		if cv6 := cep.V6Addr(); cv6.IsValid() {
			peerEP.SetPeerImpairment(cv6, downlink)
		}
	}
}

// SetDownlinkImpairment configures downlink-only impairment (peerEP -> client).
func (p *ClientPool) SetDownlinkImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
	p.mu.Lock()
	p.peerToClientImp[peerEP] = imp
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		peerEP.SetPeerImpairment(cep.PublicAddr(), imp)
		if cv6 := cep.V6Addr(); cv6.IsValid() {
			peerEP.SetPeerImpairment(cv6, imp)
		}
	}
}

// SetUplinkImpairment configures uplink-only impairment (client -> peerEP).
func (p *ClientPool) SetUplinkImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
	peerAddr := peerEP.PublicAddr()
	peerV6 := peerEP.V6Addr()
	p.mu.Lock()
	p.clientPeerImp[peerAddr] = imp
	if peerV6.IsValid() {
		p.clientPeerImp[peerV6] = imp
	}
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		cep.SetPeerImpairment(peerAddr, imp)
		if peerV6.IsValid() {
			cep.SetPeerImpairment(peerV6, imp)
		}
	}
}

// DegradeExistingFlows applies imp symmetrically ONLY to currently existing
// client sockets talking to peerEP; future sockets keep baseline impairment.
func (p *ClientPool) DegradeExistingFlows(peerEP *natlab.Endpoint, imp natlab.Impairment) {
	peerAddr := peerEP.PublicAddr()
	p.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		cep.SetPeerImpairment(peerAddr, imp)
		peerEP.SetPeerImpairment(cep.PublicAddr(), imp)
	}
}

// RebindSockets roams all active client NAT endpoints to fresh IPv4 external
// addresses, preserving per-peer downlink impairments.
func (p *ClientPool) RebindSockets() {
	p.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(p.peerToClientImp))
	for k, v := range p.peerToClientImp {
		peerImps[k] = v
	}
	p.mu.Unlock()
	for _, cep := range eps {
		cep.Rebind()
		newAddr := cep.PublicAddr()
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newAddr, imp)
		}
	}
}

// SwitchNAT dynamically transitions all active and future client sockets to kind.
func (p *ClientPool) SwitchNAT(kind natlab.NATKind) {
	p.mu.Lock()
	p.natKind = kind
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(p.peerToClientImp))
	for k, v := range p.peerToClientImp {
		peerImps[k] = v
	}
	p.mu.Unlock()
	for _, cep := range eps {
		cep.SwitchNAT(kind)
		newAddr := cep.PublicAddr()
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newAddr, imp)
		}
	}
}

// SwitchPeerNAT dynamically transitions peerEP to kind and migrates client-side
// uplink per-peer impairments from peerEP's old public address to its new one.
func (p *ClientPool) SwitchPeerNAT(peerEP *natlab.Endpoint, kind natlab.NATKind) {
	oldAddr := peerEP.PublicAddr()
	peerEP.SwitchNAT(kind)
	newAddr := peerEP.PublicAddr()
	p.mu.Lock()
	uplink, hasUplink := p.clientPeerImp[oldAddr]
	if hasUplink {
		delete(p.clientPeerImp, oldAddr)
		p.clientPeerImp[newAddr] = uplink
	}
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	if hasUplink {
		for _, cep := range eps {
			cep.ClearPeerImpairment(oldAddr)
			cep.SetPeerImpairment(newAddr, uplink)
		}
	}
}

// BlackholeIPv4 enables or disables an IPv4-only blackhole on all active and
// future client sockets.
func (p *ClientPool) BlackholeIPv4(on bool) {
	p.mu.Lock()
	p.v4Blackhole = on
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		cep.BlackholeIPv4(on)
	}
}

// BlackholeIPv6 enables or disables an IPv6-only blackhole on all active and
// future client sockets.
func (p *ClientPool) BlackholeIPv6(on bool) {
	p.mu.Lock()
	p.v6Blackhole = on
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		cep.BlackholeIPv6(on)
	}
}

// SetIPv6 enables or disables IPv6 on all active and future client sockets.
func (p *ClientPool) SetIPv6(enabled bool) {
	p.mu.Lock()
	p.v6Enabled = enabled
	fw := p.v6StatefulFW
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(p.peerToClientImp))
	for k, v := range p.peerToClientImp {
		peerImps[k] = v
	}
	p.mu.Unlock()
	for _, cep := range eps {
		if enabled {
			if !cep.V6Addr().IsValid() {
				newV6 := cep.EnableIPv6(fw)
				for peerEP, imp := range peerImps {
					peerEP.SetPeerImpairment(newV6, imp)
				}
			}
		} else {
			cep.DisableIPv6()
		}
	}
}

// RebindIPv6 roams IPv6 addresses on all active client sockets (when enabled).
func (p *ClientPool) RebindIPv6() {
	p.mu.Lock()
	enabled := p.v6Enabled
	fw := p.v6StatefulFW
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(p.peerToClientImp))
	for k, v := range p.peerToClientImp {
		peerImps[k] = v
	}
	p.mu.Unlock()
	if !enabled {
		return
	}
	for _, cep := range eps {
		newV6 := cep.RebindIPv6(fw)
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newV6, imp)
		}
	}
}

// EnableNAT64 configures NAT64 on all active and future client sockets. If
// prefix is invalid, NAT64 is disabled instead.
func (p *ClientPool) EnableNAT64(prefix netip.Prefix, kind natlab.NATKind) {
	if !prefix.IsValid() {
		p.DisableNAT64()
		return
	}
	p.mu.Lock()
	p.nat64Prefix = prefix
	p.nat64Kind = kind
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		cep.EnableNAT64(prefix, kind)
	}
}

// DisableNAT64 disables NAT64 on all active and future client sockets.
func (p *ClientPool) DisableNAT64() {
	p.mu.Lock()
	p.nat64Prefix = netip.Prefix{}
	p.nat64Kind = 0
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		cep.DisableNAT64()
	}
}

// ReclaimSockets simulates OS UDP socket reclamation on sleep/wake by closing
// and forgetting all currently tracked client endpoints.
func (p *ClientPool) ReclaimSockets() {
	p.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.eps = nil
	p.mu.Unlock()
	for _, cep := range eps {
		_ = cep.Close()
	}
}

// CloseAll closes all currently tracked client endpoints.
func (p *ClientPool) CloseAll() {
	p.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), p.eps...)
	p.mu.Unlock()
	for _, cep := range eps {
		_ = cep.Close()
	}
}

// StatsTo aggregates WAN stats for datagrams sent from any client socket to dst.
func (p *ClientPool) StatsTo(dst netip.AddrPort) natlab.FlowStats {
	p.mu.Lock()
	clientIPs := make(map[netip.Addr]bool, len(p.eps)*2)
	for _, ep := range p.eps {
		clientIPs[ep.PublicAddr().Addr().Unmap()] = true
		if v6 := ep.V6Addr(); v6.IsValid() {
			clientIPs[v6.Addr().Unmap()] = true
		}
	}
	p.mu.Unlock()
	var sum natlab.FlowStats
	for k, v := range p.wan.Stats() {
		if k.Dst == dst && clientIPs[k.Src.Addr().Unmap()] {
			sum.DeliveredPackets += v.DeliveredPackets
			sum.DeliveredBytes += v.DeliveredBytes
			sum.DroppedPackets += v.DroppedPackets
			sum.DroppedBytes += v.DroppedBytes
		}
	}
	return sum
}
