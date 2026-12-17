package exit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

const (
	// MaxUDPSessions caps active UDP SessionIDs per exit QUIC connection on the node.
	MaxUDPSessions = 256

	// MaxUDPFragments caps the number of fragments per UDP packet.
	MaxUDPFragments = 8

	// DefaultUDPMaxDatagramDirect is the initial max QUIC datagram payload size
	// on direct and direct-wan paths (below the 1200B QUIC packet size).
	DefaultUDPMaxDatagramDirect = 1140

	// DefaultUDPMaxDatagramPeerRelay is the initial max QUIC datagram payload size
	// on Geneve peer-relay paths (accounts for the 8B Geneve header + QUIC overhead).
	DefaultUDPMaxDatagramPeerRelay = 1080

	// DefaultUDPIdleTimeout is how long an idle UDP NAT session is kept on the node.
	DefaultUDPIdleTimeout = 60 * time.Second

	// DefaultUDPReassemblyTTL is how long an incomplete fragmented UDP packet is
	// retained in a per-session reassembly cache before eviction.
	DefaultUDPReassemblyTTL = 1500 * time.Millisecond

	// MaxUDPReassemblyInFlight caps the number of incomplete PacketIDs buffered
	// per UDP session.
	MaxUDPReassemblyInFlight = 4

	// DefaultUDPDNSCacheTTL is how long resolved public IPs for UDP domain targets
	// are cached on the node.
	DefaultUDPDNSCacheTTL = 30 * time.Second

	// udpFramePrefixLen is [SessionID 2B][PacketID 2B][FragTotal 1B][FragID 1B].
	udpFramePrefixLen = 6

	// maxUDPHeaderLen is the worst-case UDP frame header length:
	// 6B prefix + 1B ATYP + 1B domainLen + 255B domain + 2B port = 265B.
	maxUDPHeaderLen = udpFramePrefixLen + 1 + 1 + maxDomainLen + 2

	// maxReassembledPacketBytes caps the reassembled payload size of one UDP packet.
	maxReassembledPacketBytes = 65535
)

var (
	// ErrDatagramTooLarge is returned when a UDP payload cannot fit within
	// MaxUDPFragments at the current max QUIC datagram payload size.
	ErrDatagramTooLarge = errors.New("exit: udp datagram too large")

	// ErrDatagramsUnsupported is returned when the QUIC path cannot carry UDP
	// exit datagrams (e.g. MaxDatagramPayloadSize <= maxUDPHeaderLen, including 0).
	ErrDatagramsUnsupported = errors.New("exit: quic datagrams unsupported on this path")

	// ErrInvalidUDPFrame is returned when a wire UDP datagram frame is malformed.
	ErrInvalidUDPFrame = errors.New("exit: invalid udp datagram frame")
)

// InitialMaxDatagramSize returns the conservative starting max QUIC datagram
// payload size for the given dial PathKind ("peer-relay" -> 1080, otherwise 1140).
func InitialMaxDatagramSize(pathKind string) int {
	if pathKind == "peer-relay" {
		return DefaultUDPMaxDatagramPeerRelay
	}
	return DefaultUDPMaxDatagramDirect
}

// TargetAddrFromHostPort builds a TargetAddr from a host string (IP literal or
// domain name) and port. Zoned IP literals are preserved as AtypDomain so the
// server's egress guard rejects them rather than silently stripping the zone.
func TargetAddrFromHostPort(host string, port uint16) (TargetAddr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			if len(host) > maxDomainLen {
				return TargetAddr{}, fmt.Errorf("exit: invalid domain length %d", len(host))
			}
			return TargetAddr{ATYP: AtypDomain, Domain: host, Port: port}, nil
		}
		if ip.Is4() {
			return TargetAddr{ATYP: AtypIPv4, IP: ip, Port: port}, nil
		}
		return TargetAddr{ATYP: AtypIPv6, IP: ip, Port: port}, nil
	}
	if len(host) == 0 || len(host) > maxDomainLen {
		return TargetAddr{}, fmt.Errorf("exit: invalid domain length %d", len(host))
	}
	return TargetAddr{ATYP: AtypDomain, Domain: host, Port: port}, nil
}

// TargetAddrFromUDPAddr converts a *net.UDPAddr to a TargetAddr, unmapping
// 4-in-6 addresses so IPv4 replies use the compact 4-byte AtypIPv4 encoding.
func TargetAddrFromUDPAddr(ua *net.UDPAddr) (TargetAddr, error) {
	if ua == nil || ua.IP == nil || ua.Port < 0 || ua.Port > 65535 {
		return TargetAddr{}, ErrInvalidUDPFrame
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok {
		return TargetAddr{}, ErrInvalidUDPFrame
	}
	ip = ip.Unmap()
	if ip.Is4() {
		return TargetAddr{ATYP: AtypIPv4, IP: ip, Port: uint16(ua.Port)}, nil
	}
	return TargetAddr{ATYP: AtypIPv6, IP: ip, Port: uint16(ua.Port)}, nil
}

// encodeTargetAddr encodes [ATYP 1B][Addr var][Port 2B].
func encodeTargetAddr(t TargetAddr) ([]byte, error) {
	switch t.ATYP {
	case AtypIPv4:
		if !t.IP.IsValid() || !t.IP.Is4() {
			return nil, ErrInvalidUDPFrame
		}
		a4 := t.IP.As4()
		buf := make([]byte, 0, 1+4+2)
		buf = append(buf, AtypIPv4)
		buf = append(buf, a4[:]...)
		buf = binary.BigEndian.AppendUint16(buf, t.Port)
		return buf, nil
	case AtypIPv6:
		if !t.IP.IsValid() || !t.IP.Is6() {
			return nil, ErrInvalidUDPFrame
		}
		a16 := t.IP.As16()
		buf := make([]byte, 0, 1+16+2)
		buf = append(buf, AtypIPv6)
		buf = append(buf, a16[:]...)
		buf = binary.BigEndian.AppendUint16(buf, t.Port)
		return buf, nil
	case AtypDomain:
		if len(t.Domain) == 0 || len(t.Domain) > maxDomainLen {
			return nil, fmt.Errorf("exit: invalid domain length %d", len(t.Domain))
		}
		buf := make([]byte, 0, 1+1+len(t.Domain)+2)
		buf = append(buf, AtypDomain, byte(len(t.Domain)))
		buf = append(buf, t.Domain...)
		buf = binary.BigEndian.AppendUint16(buf, t.Port)
		return buf, nil
	default:
		return nil, ErrUnsupported
	}
}

// decodeTargetAddr decodes [ATYP 1B][Addr var][Port 2B] from b and returns the
// decoded TargetAddr and number of bytes consumed.
func decodeTargetAddr(b []byte) (TargetAddr, int, error) {
	if len(b) < 1 {
		return TargetAddr{}, 0, ErrInvalidUDPFrame
	}
	t := TargetAddr{ATYP: b[0]}
	off := 1
	switch b[0] {
	case AtypIPv4:
		if len(b) < off+4+2 {
			return TargetAddr{}, 0, ErrInvalidUDPFrame
		}
		var raw [4]byte
		copy(raw[:], b[off:off+4])
		t.IP = netip.AddrFrom4(raw)
		off += 4
	case AtypIPv6:
		if len(b) < off+16+2 {
			return TargetAddr{}, 0, ErrInvalidUDPFrame
		}
		var raw [16]byte
		copy(raw[:], b[off:off+16])
		t.IP = netip.AddrFrom16(raw)
		off += 16
	case AtypDomain:
		if len(b) < off+1 {
			return TargetAddr{}, 0, ErrInvalidUDPFrame
		}
		dlen := int(b[off])
		off++
		if dlen == 0 || len(b) < off+dlen+2 {
			return TargetAddr{}, 0, ErrInvalidUDPFrame
		}
		t.Domain = string(b[off : off+dlen])
		off += dlen
	default:
		return TargetAddr{}, 0, ErrUnsupported
	}
	t.Port = binary.BigEndian.Uint16(b[off : off+2])
	off += 2
	return t, off, nil
}

// UDPFrame is a single decoded QUIC Datagram frame for exit outbound/inbound UDP:
//
//	[SessionID 2B][PacketID 2B][FragTotal 1B][FragID 1B][ATYP 1B][Addr var][Port 2B][Payload var]
type UDPFrame struct {
	SessionID uint16
	PacketID  uint16
	FragTotal uint8
	FragID    uint8
	Target    TargetAddr
	Payload   []byte
}

// FragmentUDP encodes a UDP packet into 1..MaxUDPFragments QUIC datagram frames
// each bounded by maxDatagramSize bytes. Every fragment carries the full header
// ([SessionID][PacketID][FragTotal][FragID][ATYP][Addr][Port]) followed by its
// contiguous slice of payload.
func FragmentUDP(sessionID, packetID uint16, target TargetAddr, payload []byte, maxDatagramSize int) ([][]byte, error) {
	addrBytes, err := encodeTargetAddr(target)
	if err != nil {
		return nil, err
	}
	headerLen := udpFramePrefixLen + len(addrBytes)
	maxChunk := maxDatagramSize - headerLen
	if maxChunk <= 0 {
		return nil, ErrDatagramTooLarge
	}

	// Fast path: fits in a single datagram (including empty payload).
	if len(payload) <= maxChunk {
		frame := make([]byte, headerLen+len(payload))
		binary.BigEndian.PutUint16(frame[0:2], sessionID)
		binary.BigEndian.PutUint16(frame[2:4], packetID)
		frame[4] = 1 // FragTotal
		frame[5] = 0 // FragID
		copy(frame[6:], addrBytes)
		copy(frame[headerLen:], payload)
		return [][]byte{frame}, nil
	}

	fragTotal := (len(payload) + maxChunk - 1) / maxChunk
	if fragTotal > MaxUDPFragments {
		return nil, ErrDatagramTooLarge
	}

	frags := make([][]byte, fragTotal)
	for i := 0; i < fragTotal; i++ {
		start := i * maxChunk
		end := start + maxChunk
		if end > len(payload) {
			end = len(payload)
		}
		chunk := payload[start:end]
		frame := make([]byte, headerLen+len(chunk))
		binary.BigEndian.PutUint16(frame[0:2], sessionID)
		binary.BigEndian.PutUint16(frame[2:4], packetID)
		frame[4] = uint8(fragTotal)
		frame[5] = uint8(i)
		copy(frame[6:], addrBytes)
		copy(frame[headerLen:], chunk)
		frags[i] = frame
	}
	return frags, nil
}

// DecodeUDPFrame parses a symmetric UDP exit datagram frame.
func DecodeUDPFrame(b []byte) (UDPFrame, error) {
	if len(b) < udpFramePrefixLen+1+2 {
		return UDPFrame{}, ErrInvalidUDPFrame
	}
	f := UDPFrame{
		SessionID: binary.BigEndian.Uint16(b[0:2]),
		PacketID:  binary.BigEndian.Uint16(b[2:4]),
		FragTotal: b[4],
		FragID:    b[5],
	}
	if f.FragTotal < 1 || f.FragTotal > MaxUDPFragments || f.FragID >= f.FragTotal {
		return UDPFrame{}, ErrInvalidUDPFrame
	}
	target, consumed, err := decodeTargetAddr(b[udpFramePrefixLen:])
	if err != nil {
		return UDPFrame{}, err
	}
	f.Target = target
	f.Payload = b[udpFramePrefixLen+consumed:]
	return f, nil
}

// datagramConn is the minimal interface needed from *quic.Conn to send datagrams,
// enabling deterministic unit tests for DatagramTooLargeError adaptation.
type datagramConn interface {
	SendDatagram(payload []byte) error
}

// datagramSender fragments and sends UDP frames over a QUIC connection with
// Hysteria-2-style adaptive MTU reduction on *quic.DatagramTooLargeError.
type datagramSender struct {
	conn datagramConn

	mu          sync.Mutex
	maxSize     int
	unsupported bool
}

func newDatagramSender(conn datagramConn, initialMaxSize int) *datagramSender {
	if initialMaxSize <= 0 {
		initialMaxSize = DefaultUDPMaxDatagramDirect
	}
	return &datagramSender{
		conn:    conn,
		maxSize: initialMaxSize,
	}
}

func (s *datagramSender) MaxSize() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxSize
}

func (s *datagramSender) SetMaxSize(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	s.maxSize = n
	s.mu.Unlock()
}

func (s *datagramSender) SetPathKind(pathKind string) {
	n := InitialMaxDatagramSize(pathKind)
	s.mu.Lock()
	s.maxSize = n
	s.unsupported = false
	s.mu.Unlock()
}

func (s *datagramSender) Unsupported() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsupported
}

// Send fragments and transmits one UDP packet. On *quic.DatagramTooLargeError:
//   - If err.MaxDatagramPayloadSize <= maxUDPHeaderLen (including 0), marks
//     datagrams unsupported on this path and returns ErrDatagramsUnsupported
//     immediately without retrying.
//   - Otherwise shrinks maxSize to err.MaxDatagramPayloadSize, re-fragments
//     once, and retries at most once (no unbounded loop).
func (s *datagramSender) Send(sessionID uint16, nextPacketID func() uint16, target TargetAddr, payload []byte) error {
	s.mu.Lock()
	if s.unsupported {
		s.mu.Unlock()
		return ErrDatagramsUnsupported
	}
	curMax := s.maxSize
	s.mu.Unlock()

	pktID := nextPacketID()
	frags, err := FragmentUDP(sessionID, pktID, target, payload, curMax)
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 2; attempt++ {
		var (
			tooLarge  *quic.DatagramTooLargeError
			failedIdx int
		)
		for i, frag := range frags {
			if err := s.conn.SendDatagram(frag); err != nil {
				if errors.As(err, &tooLarge) {
					failedIdx = i
					break
				}
				return err
			}
		}
		if tooLarge == nil {
			return nil
		}
		if tooLarge.MaxDatagramPayloadSize <= maxUDPHeaderLen {
			s.mu.Lock()
			s.unsupported = true
			s.mu.Unlock()
			return ErrDatagramsUnsupported
		}
		newMax := int(tooLarge.MaxDatagramPayloadSize)
		if newMax >= curMax {
			// Reported max did not shrink; do not loop.
			return tooLarge
		}
		s.mu.Lock()
		if newMax < s.maxSize {
			s.maxSize = newMax
		}
		curMax = s.maxSize
		s.mu.Unlock()

		if attempt == 1 {
			return tooLarge
		}
		// If an earlier fragment was already transmitted before MTU shrank,
		// use a fresh PacketID so the receiver never mixes mismatched FragTotal.
		if failedIdx > 0 {
			pktID = nextPacketID()
		}
		frags, err = FragmentUDP(sessionID, pktID, target, payload, curMax)
		if err != nil {
			return err
		}
	}
	return nil
}

type reassemblyEntry struct {
	createdAt  time.Time
	seq        uint64
	fragTotal  uint8
	received   int
	totalBytes int
	target     TargetAddr
	frags      [][]byte
}

// udpReassembler is a bounded per-session all-or-nothing fragment reassembler.
// It buffers at most maxInFlight (4) incomplete PacketIDs with a 1.5s TTL.
// Eviction uses monotonic arrival sequence numbers so uint16 PacketID wraparound
// is handled cleanly.
type udpReassembler struct {
	maxInFlight int
	ttl         time.Duration
	now         func() time.Time

	nextSeq uint64
	entries map[uint16]*reassemblyEntry
}

func newUDPReassembler(now func() time.Time) *udpReassembler {
	if now == nil {
		now = time.Now
	}
	return &udpReassembler{
		maxInFlight: MaxUDPReassemblyInFlight,
		ttl:         DefaultUDPReassemblyTTL,
		now:         now,
		entries:     make(map[uint16]*reassemblyEntry, MaxUDPReassemblyInFlight),
	}
}

// Push accepts one decoded UDPFrame. For the fast path (FragTotal == 1 && FragID == 0),
// it bypasses reassembly completely and returns the frame's payload immediately.
// For fragmented packets, it returns (target, payload, true) only when all
// FragTotal fragments have arrived within TTL without eviction.
func (r *udpReassembler) Push(frame UDPFrame) (TargetAddr, []byte, bool) {
	if frame.FragTotal == 1 && frame.FragID == 0 {
		return frame.Target, frame.Payload, true
	}
	if frame.FragTotal < 2 || frame.FragTotal > MaxUDPFragments || frame.FragID >= frame.FragTotal {
		return TargetAddr{}, nil, false
	}

	now := r.now()
	r.pruneExpired(now)

	entry, ok := r.entries[frame.PacketID]
	if ok {
		if entry.fragTotal != frame.FragTotal {
			// Conflicting fragment metadata for same PacketID: drop packet.
			delete(r.entries, frame.PacketID)
			return TargetAddr{}, nil, false
		}
		if entry.frags[frame.FragID] != nil {
			// Duplicate fragment: ignore without corrupting in-flight packet.
			return TargetAddr{}, nil, false
		}
	} else {
		if len(r.entries) >= r.maxInFlight {
			r.evictOldest()
		}
		r.nextSeq++
		entry = &reassemblyEntry{
			createdAt: now,
			seq:       r.nextSeq,
			fragTotal: frame.FragTotal,
			target:    frame.Target,
			frags:     make([][]byte, frame.FragTotal),
		}
		r.entries[frame.PacketID] = entry
	}

	if entry.totalBytes+len(frame.Payload) > maxReassembledPacketBytes {
		delete(r.entries, frame.PacketID)
		return TargetAddr{}, nil, false
	}

	cp := make([]byte, len(frame.Payload))
	copy(cp, frame.Payload)
	entry.frags[frame.FragID] = cp
	entry.totalBytes += len(cp)
	entry.received++

	if entry.received < int(entry.fragTotal) {
		return TargetAddr{}, nil, false
	}

	delete(r.entries, frame.PacketID)
	out := make([]byte, 0, entry.totalBytes)
	for _, f := range entry.frags {
		out = append(out, f...)
	}
	return entry.target, out, true
}

// Prune removes expired incomplete entries.
func (r *udpReassembler) Prune() {
	r.pruneExpired(r.now())
}

// Len returns the number of currently buffered incomplete PacketIDs.
func (r *udpReassembler) Len() int {
	return len(r.entries)
}

func (r *udpReassembler) pruneExpired(now time.Time) {
	for id, e := range r.entries {
		if now.Sub(e.createdAt) >= r.ttl {
			delete(r.entries, id)
		}
	}
}

func (r *udpReassembler) evictOldest() {
	var (
		oldestID  uint16
		oldestSeq uint64
		found     bool
	)
	for id, e := range r.entries {
		if !found || e.seq < oldestSeq {
			oldestID = id
			oldestSeq = e.seq
			found = true
		}
	}
	if found {
		delete(r.entries, oldestID)
	}
}
