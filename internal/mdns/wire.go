package mdns

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

const (
	// ServiceType is the DNS-SD service type advertised and queried on the LAN.
	ServiceType = "_tunn._udp.local."

	// DefaultTTL is the DNS record TTL in seconds for live advertisements.
	DefaultTTL uint32 = 120

	dnsTypeA    uint16 = 1
	dnsTypePTR  uint16 = 12
	dnsTypeTXT  uint16 = 16
	dnsTypeAAAA uint16 = 28
	dnsTypeSRV  uint16 = 33

	dnsClassIN         uint16 = 1
	dnsClassCacheFlush uint16 = 0x8000

	dnsFlagQR uint16 = 1 << 15
	dnsFlagAA uint16 = 1 << 10

	dnsHeaderLen  = 12
	maxNameJumps  = 32
	maxWirePacket = 1472
)

// Peer is one node's mDNS advertisement: its hashed room token and peer tag,
// its ed25519 host public key (for QUIC certificate pinning), its local QUIC
// addresses and UDP port, and whether it supports the resume protocol.
// TTL == 0 represents an RFC 6762 goodbye announcement.
type Peer struct {
	RoomToken string
	PeerTag   string
	HostPub   ed25519.PublicKey
	Addrs     []netip.Addr
	Port      uint16
	Resume    bool
	TTL       uint32
}

// Valid reports whether p carries the minimum fields required to advertise or
// dial a peer (room token, peer tag, ed25519 public key, port, and at least
// one unicast IP address).
func (p Peer) Valid() bool {
	if p.RoomToken == "" || p.PeerTag == "" || len(p.HostPub) != ed25519.PublicKeySize || p.Port == 0 || len(p.Addrs) == 0 {
		return false
	}
	return true
}

// instanceName returns "<peerTag>._tunn._udp.local.".
func instanceName(peerTag string) string {
	return peerTag + "." + ServiceType
}

// targetHost returns "<peerTag>.local.".
func targetHost(peerTag string) string {
	return peerTag + ".local."
}

// EncodeQuery builds a standard mDNS PTR query packet for service (defaults to
// ServiceType when empty).
func EncodeQuery(service string) []byte {
	if service == "" {
		service = ServiceType
	}
	var b []byte
	var hdr [dnsHeaderLen]byte
	binary.BigEndian.PutUint16(hdr[4:6], 1) // QDCOUNT = 1
	b = append(b, hdr[:]...)
	b = appendName(b, service)
	b = binary.BigEndian.AppendUint16(b, dnsTypePTR)
	b = binary.BigEndian.AppendUint16(b, dnsClassIN)
	return b
}

// EncodeResponse builds an mDNS response packet advertising p. When p.TTL is 0
// it encodes a goodbye packet (TTL=0 on all records).
func EncodeResponse(p Peer) ([]byte, error) {
	if p.RoomToken == "" || p.PeerTag == "" {
		return nil, errors.New("mdns: missing room token or peer tag")
	}
	if len(p.HostPub) != ed25519.PublicKeySize {
		return nil, errors.New("mdns: invalid ed25519 host key length")
	}
	if p.Port == 0 {
		return nil, errors.New("mdns: zero port")
	}
	if len(p.Addrs) == 0 {
		return nil, errors.New("mdns: no addresses")
	}

	inst := instanceName(p.PeerTag)
	host := targetHost(p.PeerTag)
	ttl := p.TTL

	// Collect valid IPv4 and IPv6 addresses.
	var v4s, v6s []netip.Addr
	for _, a := range p.Addrs {
		a = a.Unmap()
		if !a.IsValid() || a.IsUnspecified() || a.IsMulticast() {
			continue
		}
		if a.Is4() {
			v4s = append(v4s, a)
		} else if a.Is6() {
			v6s = append(v6s, a)
		}
	}
	if len(v4s) == 0 && len(v6s) == 0 {
		return nil, errors.New("mdns: no usable addresses")
	}

	// Answer: PTR, SRV, TXT. Additional: A and AAAA records (capped to maxWirePacket).
	anCount := uint16(3)
	var arCount uint16

	var b []byte
	var hdr [dnsHeaderLen]byte
	binary.BigEndian.PutUint16(hdr[2:4], dnsFlagQR|dnsFlagAA)
	binary.BigEndian.PutUint16(hdr[6:8], anCount)
	b = append(b, hdr[:]...)

	// PTR: _tunn._udp.local. -> <peerTag>._tunn._udp.local.
	ptrData := appendName(nil, inst)
	b = appendRR(b, ServiceType, dnsTypePTR, dnsClassIN, ttl, ptrData)

	// SRV: <peerTag>._tunn._udp.local. -> 0 0 <port> <peerTag>.local.
	var srvData []byte
	srvData = binary.BigEndian.AppendUint16(srvData, 0) // priority
	srvData = binary.BigEndian.AppendUint16(srvData, 0) // weight
	srvData = binary.BigEndian.AppendUint16(srvData, p.Port)
	srvData = appendName(srvData, host)
	b = appendRR(b, inst, dnsTypeSRV, dnsClassIN|dnsClassCacheFlush, ttl, srvData)

	// TXT: v=1, rm=<roomToken>, pk=<base64url(pub)>, optional r=1.
	txtEntries := []string{
		"v=1",
		"rm=" + p.RoomToken,
		"pk=" + base64.RawURLEncoding.EncodeToString(p.HostPub),
	}
	if p.Resume {
		txtEntries = append(txtEntries, "r=1")
	}
	var txtData []byte
	for _, entry := range txtEntries {
		if len(entry) > 255 {
			return nil, fmt.Errorf("mdns: TXT entry too long (%d)", len(entry))
		}
		txtData = append(txtData, byte(len(entry)))
		txtData = append(txtData, entry...)
	}
	b = appendRR(b, inst, dnsTypeTXT, dnsClassIN|dnsClassCacheFlush, ttl, txtData)

	// A records (cap to maxWirePacket so hosts with many interfaces still advertise).
	for _, a := range v4s {
		arr := a.As4()
		prev := len(b)
		b = appendRR(b, host, dnsTypeA, dnsClassIN|dnsClassCacheFlush, ttl, arr[:])
		if len(b) > maxWirePacket {
			b = b[:prev]
			break
		}
		arCount++
	}
	// AAAA records.
	for _, a := range v6s {
		arr := a.As16()
		prev := len(b)
		b = appendRR(b, host, dnsTypeAAAA, dnsClassIN|dnsClassCacheFlush, ttl, arr[:])
		if len(b) > maxWirePacket {
			b = b[:prev]
			break
		}
		arCount++
	}

	if arCount == 0 {
		return nil, fmt.Errorf("mdns: packet exceeds %d bytes (%d)", maxWirePacket, len(b))
	}
	binary.BigEndian.PutUint16(b[10:12], arCount)
	return b, nil
}

// DecodePacket parses an mDNS wire packet, returning whether it is a query,
// any queried service names, and any complete tunn.sh Peer advertisements.
// Malformed packets return an error; unknown record types are skipped.
func DecodePacket(pkt []byte) (isQuery bool, queries []string, peers []Peer, err error) {
	if len(pkt) < dnsHeaderLen {
		return false, nil, nil, errors.New("mdns: short header")
	}
	flags := binary.BigEndian.Uint16(pkt[2:4])
	qdCount := int(binary.BigEndian.Uint16(pkt[4:6]))
	anCount := int(binary.BigEndian.Uint16(pkt[6:8]))
	nsCount := int(binary.BigEndian.Uint16(pkt[8:10]))
	arCount := int(binary.BigEndian.Uint16(pkt[10:12]))

	isQuery = (flags & dnsFlagQR) == 0
	off := dnsHeaderLen

	for i := 0; i < qdCount; i++ {
		name, next, err := decodeName(pkt, off)
		if err != nil {
			return isQuery, nil, nil, err
		}
		if next+4 > len(pkt) {
			return isQuery, nil, nil, errors.New("mdns: truncated question")
		}
		qtype := binary.BigEndian.Uint16(pkt[next : next+2])
		off = next + 4
		if isQuery && (qtype == dnsTypePTR || qtype == dnsTypeSRV || qtype == dnsTypeTXT || qtype == 255) {
			queries = append(queries, strings.ToLower(name))
		}
	}

	if isQuery {
		return true, queries, nil, nil
	}

	type srvRec struct {
		target string
		port   uint16
		ttl    uint32
	}
	type txtRec struct {
		roomToken string
		hostPub   ed25519.PublicKey
		resume    bool
		ttl       uint32
	}

	ptrs := map[string]uint32{}
	srvs := map[string]srvRec{}
	txts := map[string]txtRec{}
	addrs := map[string][]netip.Addr{}

	totalRR := anCount + nsCount + arCount
	for i := 0; i < totalRR; i++ {
		name, next, err := decodeName(pkt, off)
		if err != nil {
			return false, nil, nil, err
		}
		if next+10 > len(pkt) {
			return false, nil, nil, errors.New("mdns: truncated RR header")
		}
		rtype := binary.BigEndian.Uint16(pkt[next : next+2])
		ttl := binary.BigEndian.Uint32(pkt[next+4 : next+8])
		rdlen := int(binary.BigEndian.Uint16(pkt[next+8 : next+10]))
		rdataOff := next + 10
		if rdataOff+rdlen > len(pkt) {
			return false, nil, nil, errors.New("mdns: truncated RR data")
		}
		off = rdataOff + rdlen
		lname := strings.ToLower(name)

		switch rtype {
		case dnsTypePTR:
			if lname != ServiceType {
				continue
			}
			inst, _, err := decodeName(pkt, rdataOff)
			if err != nil {
				continue
			}
			ptrs[strings.ToLower(inst)] = ttl
		case dnsTypeSRV:
			if rdlen < 6 {
				continue
			}
			port := binary.BigEndian.Uint16(pkt[rdataOff+4 : rdataOff+6])
			target, _, err := decodeName(pkt, rdataOff+6)
			if err != nil {
				continue
			}
			srvs[lname] = srvRec{target: strings.ToLower(target), port: port, ttl: ttl}
		case dnsTypeTXT:
			tr, ok := parseTXT(pkt[rdataOff : rdataOff+rdlen])
			if !ok {
				continue
			}
			tr.ttl = ttl
			txts[lname] = tr
		case dnsTypeA:
			if rdlen == 4 {
				var a4 [4]byte
				copy(a4[:], pkt[rdataOff:rdataOff+4])
				addrs[lname] = append(addrs[lname], netip.AddrFrom4(a4))
			}
		case dnsTypeAAAA:
			if rdlen == 16 {
				var a16 [16]byte
				copy(a16[:], pkt[rdataOff:rdataOff+16])
				addrs[lname] = append(addrs[lname], netip.AddrFrom16(a16))
			}
		}
	}

	// Reassemble peers keyed by instance name.
	suffix := "." + ServiceType
	for inst, ptrTTL := range ptrs {
		if !strings.HasSuffix(inst, suffix) {
			continue
		}
		tag := strings.TrimSuffix(inst, suffix)
		if tag == "" || strings.Contains(tag, ".") {
			continue
		}
		srv, okSRV := srvs[inst]
		txt, okTXT := txts[inst]
		if !okSRV || !okTXT {
			continue
		}
		hostAddrs := addrs[srv.target]
		if len(hostAddrs) == 0 {
			continue
		}
		ttl := ptrTTL
		if srv.ttl < ttl {
			ttl = srv.ttl
		}
		if txt.ttl < ttl {
			ttl = txt.ttl
		}
		p := Peer{
			RoomToken: txt.roomToken,
			PeerTag:   tag,
			HostPub:   txt.hostPub,
			Addrs:     hostAddrs,
			Port:      srv.port,
			Resume:    txt.resume,
			TTL:       ttl,
		}
		if p.Valid() {
			peers = append(peers, p)
		}
	}

	return false, nil, peers, nil
}

func parseTXT(b []byte) (struct {
	roomToken string
	hostPub   ed25519.PublicKey
	resume    bool
	ttl       uint32
}, bool) {
	var out struct {
		roomToken string
		hostPub   ed25519.PublicKey
		resume    bool
		ttl       uint32
	}
	versionOK := false
	for i := 0; i < len(b); {
		n := int(b[i])
		i++
		if i+n > len(b) {
			return out, false
		}
		kv := string(b[i : i+n])
		i += n
		k, v, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			continue
		}
		switch k {
		case "v":
			if v == "1" {
				versionOK = true
			}
		case "rm":
			out.roomToken = v
		case "pk":
			raw, err := base64.RawURLEncoding.DecodeString(v)
			if err == nil && len(raw) == ed25519.PublicKeySize {
				out.hostPub = ed25519.PublicKey(raw)
			}
		case "r":
			out.resume = v == "1"
		}
	}
	if !versionOK || out.roomToken == "" || len(out.hostPub) != ed25519.PublicKeySize {
		return out, false
	}
	return out, true
}

func appendRR(dst []byte, name string, rtype, rclass uint16, ttl uint32, rdata []byte) []byte {
	dst = appendName(dst, name)
	dst = binary.BigEndian.AppendUint16(dst, rtype)
	dst = binary.BigEndian.AppendUint16(dst, rclass)
	dst = binary.BigEndian.AppendUint32(dst, ttl)
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(rdata)))
	return append(dst, rdata...)
}

func appendName(dst []byte, name string) []byte {
	name = strings.TrimSuffix(name, ".")
	if name == "" {
		return append(dst, 0)
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 {
			continue
		}
		dst = append(dst, byte(len(label)))
		dst = append(dst, label...)
	}
	return append(dst, 0)
}

func decodeName(pkt []byte, off int) (string, int, error) {
	var labels []string
	cur := off
	nextOff := -1
	jumped := false
	for jumps := 0; jumps < maxNameJumps; jumps++ {
		if cur >= len(pkt) {
			return "", 0, errors.New("mdns: name out of bounds")
		}
		n := int(pkt[cur])
		if n == 0 {
			if !jumped {
				nextOff = cur + 1
			}
			if len(labels) == 0 {
				return ".", nextOff, nil
			}
			return strings.Join(labels, ".") + ".", nextOff, nil
		}
		if n&0xC0 == 0xC0 {
			if cur+1 >= len(pkt) {
				return "", 0, errors.New("mdns: truncated name pointer")
			}
			ptr := int(binary.BigEndian.Uint16(pkt[cur:cur+2]) & 0x3FFF)
			if ptr >= len(pkt) {
				return "", 0, errors.New("mdns: name pointer out of bounds")
			}
			if !jumped {
				nextOff = cur + 2
				jumped = true
			}
			cur = ptr
			continue
		}
		if n&0xC0 != 0 {
			return "", 0, errors.New("mdns: invalid label length bits")
		}
		cur++
		if cur+n > len(pkt) {
			return "", 0, errors.New("mdns: label out of bounds")
		}
		labels = append(labels, string(pkt[cur:cur+n]))
		cur += n
	}
	return "", 0, errors.New("mdns: name pointer loop")
}
