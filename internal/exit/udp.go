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

	// DefaultUDPMaxDatagramDirect is the conservative initial max QUIC datagram
	// payload size on direct and direct-wan paths before upward MTU probing.
	DefaultUDPMaxDatagramDirect = 1140

	// MaxUDPDatagramProbeSize is the upper bound for upward QUIC datagram MTU
	// probing on direct paths (enabling 1200B-1350B QUIC/HTTP3 UDP payloads to
	// traverse unfragmented in a single QUIC datagram on standard 1500B paths).
	MaxUDPDatagramProbeSize = 1420

	// defaultUDPProbeInitialBackoff is the initial cooldown after a downward
	// DatagramTooLargeError cap before retrying an upward MTU probe.
	defaultUDPProbeInitialBackoff = 2 * time.Second

	// defaultUDPProbeMaxBackoff caps exponential backoff between upward probes.
	defaultUDPProbeMaxBackoff = 30 * time.Second

	// DefaultUDPIdleTimeout is how long an idle UDP NAT session is kept on the node.
	DefaultUDPIdleTimeout = 60 * time.Second

	// DefaultUDPReassemblyTTL is how long an incomplete fragmented UDP packet is
	// retained in a per-session reassembly cache before eviction.
	DefaultUDPReassemblyTTL = 500 * time.Millisecond

	// MaxUDPReassemblyInFlight caps the number of incomplete PacketIDs buffered
	// per UDP session.
	MaxUDPReassemblyInFlight = 64

	// MaxUDPReassemblyBytes caps total buffered incomplete fragment payload bytes
	// per UDP session across all in-flight PacketIDs.
	MaxUDPReassemblyBytes = 512 * 1024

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

	// udpSendPoolBufSize bounds pooled outbound QUIC datagram assembly buffers
	// for iOS PacketTunnel memory limits (covers all standard MTU / probe sizes).
	udpSendPoolBufSize = 2048
)

// udpSendBufPool holds bounded 2 KiB QUIC datagram assembly buffers shared
// across concurrent datagramSender.Send calls. Production *quic.Conn.SendDatagram
// copies its input slice synchronously before queuing, so reusing a pooled buffer
// across SendDatagram calls is race-free and aliasing-safe.
var udpSendBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, udpSendPoolBufSize)
		return &b
	},
}

func putUDPSendBuf(bp *[]byte) {
	if bp != nil && cap(*bp) == udpSendPoolBufSize {
		udpSendBufPool.Put(bp)
	}
}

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
// payload size for the given dial PathKind (direct / direct-wan -> 1140).
func InitialMaxDatagramSize(_ string) int {
	return DefaultUDPMaxDatagramDirect
}

// TargetAddrFromHostPort builds a TargetAddr from a host string (IP literal or
// domain name) and port. Zoned IP literals are preserved as AtypDomain so the
// server's egress guard rejects them rather than silently stripping the zone.
func TargetAddrFromHostPort(host string, port uint16) (TargetAddr, error) {
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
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

func targetAddrFromAddrPort(ap netip.AddrPort) TargetAddr {
	ip := ap.Addr().Unmap()
	if ip.Is4() {
		return TargetAddr{ATYP: AtypIPv4, IP: ip, Port: ap.Port()}
	}
	return TargetAddr{ATYP: AtypIPv6, IP: ip, Port: ap.Port()}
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
	return targetAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(ua.Port))), nil
}

// appendTargetAddr appends [ATYP 1B][Addr var][Port 2B] directly onto dst.
func appendTargetAddr(dst []byte, t TargetAddr) ([]byte, error) {
	switch t.ATYP {
	case AtypIPv4:
		if !t.IP.IsValid() || !t.IP.Is4() {
			return nil, ErrInvalidUDPFrame
		}
		a4 := t.IP.As4()
		dst = append(dst, AtypIPv4)
		dst = append(dst, a4[:]...)
		dst = binary.BigEndian.AppendUint16(dst, t.Port)
		return dst, nil
	case AtypIPv6:
		if !t.IP.IsValid() || !t.IP.Is6() {
			return nil, ErrInvalidUDPFrame
		}
		a16 := t.IP.As16()
		dst = append(dst, AtypIPv6)
		dst = append(dst, a16[:]...)
		dst = binary.BigEndian.AppendUint16(dst, t.Port)
		return dst, nil
	case AtypDomain:
		if len(t.Domain) == 0 || len(t.Domain) > maxDomainLen {
			return nil, fmt.Errorf("exit: invalid domain length %d", len(t.Domain))
		}
		dst = append(dst, AtypDomain, byte(len(t.Domain)))
		dst = append(dst, t.Domain...)
		dst = binary.BigEndian.AppendUint16(dst, t.Port)
		return dst, nil
	default:
		return nil, ErrUnsupported
	}
}

// encodeTargetAddr encodes [ATYP 1B][Addr var][Port 2B].
func encodeTargetAddr(t TargetAddr) ([]byte, error) {
	var arr [maxUDPHeaderLen]byte
	enc, err := appendTargetAddr(arr[:0], t)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(enc))
	copy(out, enc)
	return out, nil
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
	var addrArr [maxUDPHeaderLen]byte
	addrBytes, err := appendTargetAddr(addrArr[:0], target)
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
// bidirectional adaptive MTU sizing: probing upward up to MaxUDPDatagramProbeSize
// as QUIC DPLPMTUD raises path MTU, and shrinking safely with bounded backoff
// on *quic.DatagramTooLargeError.
type datagramSender struct {
	conn datagramConn
	now  func() time.Time

	mu           sync.Mutex
	maxSize      int
	probeCeiling int
	nextProbeAt  time.Time
	probeBackoff time.Duration
	unsupported  bool
}

func newDatagramSender(conn datagramConn, initialMaxSize int) *datagramSender {
	return newDatagramSenderWithClock(conn, initialMaxSize, nil)
}

func newDatagramSenderWithClock(conn datagramConn, initialMaxSize int, now func() time.Time) *datagramSender {
	if initialMaxSize <= 0 {
		initialMaxSize = DefaultUDPMaxDatagramDirect
	}
	if now == nil {
		now = time.Now
	}
	ceiling := MaxUDPDatagramProbeSize
	if initialMaxSize > ceiling {
		ceiling = initialMaxSize
	}
	return &datagramSender{
		conn:         conn,
		now:          now,
		maxSize:      initialMaxSize,
		probeCeiling: ceiling,
		probeBackoff: defaultUDPProbeInitialBackoff,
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
	s.probeCeiling = n
	s.nextProbeAt = time.Time{}
	s.probeBackoff = defaultUDPProbeInitialBackoff
	s.mu.Unlock()
}

func (s *datagramSender) SetPathKind(pathKind string) {
	n := InitialMaxDatagramSize(pathKind)
	ceiling := MaxUDPDatagramProbeSize
	if n > ceiling {
		ceiling = n
	}
	s.mu.Lock()
	s.maxSize = n
	s.probeCeiling = ceiling
	s.nextProbeAt = time.Time{}
	s.probeBackoff = defaultUDPProbeInitialBackoff
	s.unsupported = false
	s.mu.Unlock()
}

func (s *datagramSender) Unsupported() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsupported
}

func targetAddrEncodedLen(t TargetAddr) int {
	switch t.ATYP {
	case AtypIPv4:
		return 1 + 4 + 2
	case AtypIPv6:
		return 1 + 16 + 2
	case AtypDomain:
		return 1 + 1 + len(t.Domain) + 2
	default:
		return 0
	}
}

func asDatagramTooLarge(err error) (*quic.DatagramTooLargeError, bool) {
	var tooLarge *quic.DatagramTooLargeError
	if errors.As(err, &tooLarge) {
		return tooLarge, true
	}
	return nil, false
}

func udpFragmentPlan(headerLen, payloadLen, maxDatagramSize int) (maxChunk, fragTotal int, err error) {
	maxChunk = maxDatagramSize - headerLen
	if maxChunk <= 0 {
		return 0, 0, ErrDatagramTooLarge
	}
	if payloadLen <= maxChunk {
		return maxChunk, 1, nil
	}
	fragTotal = (payloadLen + maxChunk - 1) / maxChunk
	if fragTotal > MaxUDPFragments {
		return 0, 0, ErrDatagramTooLarge
	}
	return maxChunk, fragTotal, nil
}

// Send fragments and transmits one UDP packet. When a packet exceeds the
// current maxSize and upward probing is permitted (cooldown elapsed), it
// attempts up to min(singleFrameLen, probeCeiling) to exploit DPLPMTUD growth
// without splitting 1200B-1350B UDP packets. On *quic.DatagramTooLargeError:
//   - If err.MaxDatagramPayloadSize <= maxUDPHeaderLen (including 0), marks
//     datagrams unsupported on this path and returns ErrDatagramsUnsupported
//     immediately without retrying.
//   - Otherwise adapts maxSize to err.MaxDatagramPayloadSize, backs off future
//     upward probes, re-fragments once, and retries at most once (no loop).
func (s *datagramSender) Send(sessionID uint16, nextPacketID func() uint16, target TargetAddr, payload []byte) error {
	var addrArr [maxUDPHeaderLen]byte
	addrBytes, err := appendTargetAddr(addrArr[:0], target)
	if err != nil {
		return err
	}
	headerLen := udpFramePrefixLen + len(addrBytes)
	singleFrameLen := headerLen + len(payload)

	s.mu.Lock()
	if s.unsupported {
		s.mu.Unlock()
		return ErrDatagramsUnsupported
	}
	curMax := s.maxSize
	probing := false
	if singleFrameLen > curMax && curMax < s.probeCeiling {
		now := s.now()
		if s.nextProbeAt.IsZero() || !now.Before(s.nextProbeAt) {
			probing = true
			probeTarget := singleFrameLen
			if probeTarget > s.probeCeiling {
				probeTarget = s.probeCeiling
			}
			curMax = probeTarget
		}
	}
	s.mu.Unlock()

	maxChunk, fragTotal, err := udpFragmentPlan(headerLen, len(payload), curMax)
	if err != nil {
		return err
	}

	frameCap := headerLen + len(payload)
	if len(payload) > maxChunk {
		frameCap = headerLen + maxChunk
	}
	var buf []byte
	if frameCap <= udpSendPoolBufSize {
		bp := udpSendBufPool.Get().(*[]byte)
		defer putUDPSendBuf(bp)
		buf = *bp
	} else {
		buf = make([]byte, frameCap)
	}

	pktID := nextPacketID()

	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			maxChunk, fragTotal, err = udpFragmentPlan(headerLen, len(payload), curMax)
			if err != nil {
				return err
			}
			frameCap = headerLen + len(payload)
			if len(payload) > maxChunk {
				frameCap = headerLen + maxChunk
			}
			if frameCap > cap(buf) {
				buf = make([]byte, frameCap)
			}
		}

		var (
			tooLarge  *quic.DatagramTooLargeError
			failedIdx int
		)
		for i := 0; i < fragTotal; i++ {
			start := i * maxChunk
			end := start + maxChunk
			if end > len(payload) {
				end = len(payload)
			}
			chunk := payload[start:end]
			frameLen := headerLen + len(chunk)
			frame := buf[:frameLen]
			binary.BigEndian.PutUint16(frame[0:2], sessionID)
			binary.BigEndian.PutUint16(frame[2:4], pktID)
			frame[4] = uint8(fragTotal)
			frame[5] = uint8(i)
			copy(frame[udpFramePrefixLen:], addrBytes)
			copy(frame[headerLen:], chunk)

			if err := s.conn.SendDatagram(frame); err != nil {
				if tl, ok := asDatagramTooLarge(err); ok {
					tooLarge = tl
					failedIdx = i
					break
				}
				return err
			}
		}
		if tooLarge == nil {
			if probing {
				s.mu.Lock()
				if curMax > s.maxSize && curMax <= s.probeCeiling {
					s.maxSize = curMax
				}
				s.probeBackoff = defaultUDPProbeInitialBackoff
				s.nextProbeAt = time.Time{}
				s.mu.Unlock()
			}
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
			// Reported max did not shrink below attempted size; do not loop.
			return fmt.Errorf("%w: %w", ErrDatagramTooLarge, tooLarge)
		}

		now := s.now()
		s.mu.Lock()
		capped := newMax
		if capped > s.probeCeiling {
			capped = s.probeCeiling
		}
		if probing {
			// Probe revealed the path's actual current ceiling: accept partial
			// upward growth (if capped > old maxSize) as well as shrinkage.
			s.maxSize = capped
		} else if capped < s.maxSize {
			s.maxSize = capped
		}
		curMax = s.maxSize
		probing = false
		backoff := s.probeBackoff
		if backoff <= 0 {
			backoff = defaultUDPProbeInitialBackoff
		}
		s.nextProbeAt = now.Add(backoff)
		nextBackoff := backoff * 2
		if nextBackoff > defaultUDPProbeMaxBackoff {
			nextBackoff = defaultUDPProbeMaxBackoff
		}
		s.probeBackoff = nextBackoff
		s.mu.Unlock()

		if attempt == 1 {
			return fmt.Errorf("%w: %w", ErrDatagramTooLarge, tooLarge)
		}
		// If an earlier fragment was already transmitted before MTU shrank,
		// use a fresh PacketID so the receiver never mixes mismatched FragTotal.
		if failedIdx > 0 {
			pktID = nextPacketID()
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
	frags      [MaxUDPFragments][]byte
}

// udpReassembler is a bounded per-session all-or-nothing fragment reassembler.
// It buffers at most maxInFlight (64) incomplete PacketIDs and maxBytes (512 KiB)
// total payload bytes with a 500ms TTL. Eviction uses monotonic arrival sequence
// numbers so uint16 PacketID wraparound is handled cleanly.
type udpReassembler struct {
	maxInFlight int
	maxBytes    int
	ttl         time.Duration
	now         func() time.Time

	nextSeq       uint64
	bufferedBytes int
	entries       map[uint16]*reassemblyEntry
}

func newUDPReassembler(now func() time.Time) *udpReassembler {
	if now == nil {
		now = time.Now
	}
	return &udpReassembler{
		maxInFlight: MaxUDPReassemblyInFlight,
		maxBytes:    MaxUDPReassemblyBytes,
		ttl:         DefaultUDPReassemblyTTL,
		now:         now,
		entries:     make(map[uint16]*reassemblyEntry, 8),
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
			r.deleteEntry(frame.PacketID)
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
		}
		r.entries[frame.PacketID] = entry
	}

	if entry.totalBytes+len(frame.Payload) > maxReassembledPacketBytes || len(frame.Payload) > r.maxBytes {
		r.deleteEntry(frame.PacketID)
		return TargetAddr{}, nil, false
	}

	for r.bufferedBytes+len(frame.Payload) > r.maxBytes && len(r.entries) > 0 {
		if !r.evictOldestExcept(frame.PacketID) {
			r.deleteEntry(frame.PacketID)
			return TargetAddr{}, nil, false
		}
	}

	cp := make([]byte, len(frame.Payload))
	copy(cp, frame.Payload)
	entry.frags[frame.FragID] = cp
	entry.totalBytes += len(cp)
	r.bufferedBytes += len(cp)
	entry.received++

	if entry.received < int(entry.fragTotal) {
		return TargetAddr{}, nil, false
	}

	r.deleteEntry(frame.PacketID)
	out := make([]byte, 0, entry.totalBytes)
	for i := 0; i < int(entry.fragTotal); i++ {
		out = append(out, entry.frags[i]...)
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

// BufferedBytes returns the total payload bytes currently buffered across all
// incomplete PacketIDs.
func (r *udpReassembler) BufferedBytes() int {
	return r.bufferedBytes
}

func (r *udpReassembler) deleteEntry(id uint16) {
	if e, ok := r.entries[id]; ok {
		r.bufferedBytes -= e.totalBytes
		delete(r.entries, id)
	}
}

func (r *udpReassembler) pruneExpired(now time.Time) {
	for id, e := range r.entries {
		if now.Sub(e.createdAt) >= r.ttl {
			r.deleteEntry(id)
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
		r.deleteEntry(oldestID)
	}
}

func (r *udpReassembler) evictOldestExcept(keepID uint16) bool {
	var (
		oldestID  uint16
		oldestSeq uint64
		found     bool
	)
	for id, e := range r.entries {
		if id == keepID {
			continue
		}
		if !found || e.seq < oldestSeq {
			oldestID = id
			oldestSeq = e.seq
			found = true
		}
	}
	if found {
		r.deleteEntry(oldestID)
	}
	return found
}
