package node

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"

	"tunn.sh/internal/x/link/mdns"
	"tunn.sh/internal/x/netiface"
)

// mdnsState owns the node's room-scoped LAN admission token and mDNS LAN
// discovery service lifecycle.
type mdnsState struct {
	enabled    bool
	transports []mdns.Transport

	mu       sync.Mutex
	room     string        // current room ID for mDNS LAN discovery and off-relay admission
	nodeName string        // current node name for mDNS peer tag
	lanToken string        // mdns.LANAuthToken(room), empty when room is unknown
	svc      *mdns.Service // mDNS LAN advertiser/listener (nil when disabled)
}

func (m *mdnsState) setRoom(room, nodeName string) {
	room = strings.TrimSpace(room)
	nodeName = strings.TrimSpace(nodeName)
	m.mu.Lock()
	m.room = room
	m.nodeName = nodeName
	m.lanToken = mdns.LANAuthToken(room)
	m.mu.Unlock()
}

func (m *mdnsState) validLANToken(tok string, remote net.Addr) bool {
	if tok == "" {
		return false
	}
	m.mu.Lock()
	want := m.lanToken
	m.mu.Unlock()
	if want == "" || len(tok) != len(want) {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(tok), []byte(want)) != 1 {
		return false
	}
	return isLANRemoteAddr(remote)
}

func (m *mdnsState) setService(svc *mdns.Service) {
	m.mu.Lock()
	m.svc = svc
	m.mu.Unlock()
}

func (m *mdnsState) service() *mdns.Service {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.svc
}

func (m *mdnsState) snapshot() (svc *mdns.Service, room, nodeName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.svc, m.room, m.nodeName
}

func (m *mdnsState) close() {
	if svc := m.service(); svc != nil {
		_ = svc.Close()
	}
}

// setRoom updates the node's room and name for mDNS LAN discovery and
// room-scoped off-relay direct-link admission. Safe to call before or after
// serve() starts, and nil-safe.
func (d *directLink) setRoom(room, nodeName string) {
	if d == nil {
		return
	}
	d.mdns.setRoom(room, nodeName)
	d.refreshMDNS()
}

// validLANToken reports whether tok matches this node's current room-scoped
// off-relay LAN admission token and remote is a non-public (LAN/loopback)
// address. Never weakens the relay-minted punch token path and never admits a
// token outside the node's current room.
func (d *directLink) validLANToken(tok string, remote net.Addr) bool {
	if d == nil {
		return false
	}
	return d.mdns.validLANToken(tok, remote)
}

// isLANRemoteAddr reports whether remote is a non-public address (loopback,
// RFC1918, ULA, link-local, or overlay/CGNAT). A nil or unparseable address is
// rejected (fail-closed), and any globally routable public IP is rejected so a
// WAN peer cannot use a room-derived LAN token.
func isLANRemoteAddr(remote net.Addr) bool {
	if remote == nil {
		return false
	}
	var ip netip.Addr
	switch a := remote.(type) {
	case *net.UDPAddr:
		if a == nil {
			return false
		}
		var ok bool
		ip, ok = netip.AddrFromSlice(a.IP)
		if !ok {
			return false
		}
	case *net.TCPAddr:
		if a == nil {
			return false
		}
		var ok bool
		ip, ok = netip.AddrFromSlice(a.IP)
		if !ok {
			return false
		}
	default:
		host, _, err := net.SplitHostPort(remote.String())
		if err != nil {
			return false
		}
		ip, err = netip.ParseAddr(host)
		if err != nil {
			return false
		}
	}
	return !netiface.IsPublic(ip.Unmap())
}

// startMDNS starts the node's mDNS advertiser/listener when enabled. A bind
// failure is logged and non-fatal so the node keeps serving normally.
func (d *directLink) startMDNS(ctx context.Context) {
	if d == nil || !d.mdns.enabled {
		return
	}
	svc, err := mdns.New(mdns.Config{
		Advertise:  true,
		Transports: d.mdns.transports,
	})
	if err != nil {
		fmt.Fprintf(d.log, "tunn.sh: mdns: %v (LAN discovery disabled)\n", err)
		return
	}
	d.mdns.setService(svc)
	d.refreshMDNS()
	svc.Run(ctx)
}

// reloadMDNS reloads mDNS multicast transports across the host's current active
// LAN interfaces and refreshes the advertised Peer record. Called on netmon
// network changes so newly attached interfaces join the multicast group without
// restarting the node.
func (d *directLink) reloadMDNS() {
	if d == nil {
		return
	}
	if svc := d.mdns.service(); svc != nil {
		if err := svc.Reload(); err != nil {
			fmt.Fprintf(d.log, "tunn.sh: mdns reload: %v\n", err)
		}
	}
	d.refreshMDNS()
}

// refreshMDNS updates the mDNS service's advertised Peer record from the node's
// current room, node name, ed25519 host key, and local host candidates.
func (d *directLink) refreshMDNS() {
	if d == nil {
		return
	}
	svc, room, name := d.mdns.snapshot()
	if svc == nil {
		return
	}
	roomTok := mdns.RoomToken(room)
	peerTag := mdns.PeerTag(room, name)
	if roomTok == "" || peerTag == "" || d.port <= 0 || d.port > 65535 {
		svc.SetSelf(mdns.Peer{})
		return
	}
	pub, ok := d.srv.hostPriv.Public().(ed25519.PublicKey)
	if !ok {
		return
	}
	addrs := d.mdnsHostAddrs()
	if len(addrs) == 0 {
		return
	}
	svc.SetSelf(mdns.Peer{
		RoomToken: roomTok,
		PeerTag:   peerTag,
		HostPub:   pub,
		Addrs:     addrs,
		Port:      uint16(d.port),
		Resume:    d.srv.resume != nil,
		TTL:       mdns.DefaultTTL,
	})
}

// mdnsHostAddrs returns the local unicast IP addresses to advertise over mDNS.
// It uses the node's host candidates (honoring TUNN_DIRECT_ADVERTISE when set)
// and falls back to 127.0.0.1 only when no non-loopback host address exists
// (e.g. a loopback-only test container).
func (d *directLink) mdnsHostAddrs() []netip.Addr {
	var addrs []netip.Addr
	seen := map[netip.Addr]bool{}
	for _, c := range d.candidates() {
		if c.Type != "host" {
			continue
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() || seen[ip] {
			continue
		}
		seen[ip] = true
		addrs = append(addrs, ip)
	}
	if len(addrs) == 0 {
		addrs = append(addrs, netip.AddrFrom4([4]byte{127, 0, 0, 1}))
	}
	return addrs
}
