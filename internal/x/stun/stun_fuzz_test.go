package stun

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
)

func fuzzTxID(hi uint64, lo uint32) [12]byte {
	var id [12]byte
	binary.BigEndian.PutUint64(id[0:8], hi)
	binary.BigEndian.PutUint32(id[8:12], lo)
	return id
}

func fuzzAddrPort(useV6 bool, ipHi, ipLo uint64, port uint16) netip.AddrPort {
	if !useV6 {
		var a [4]byte
		binary.BigEndian.PutUint32(a[:], uint32(ipLo))
		return netip.AddrPortFrom(netip.AddrFrom4(a), port)
	}
	var a [16]byte
	binary.BigEndian.PutUint64(a[0:8], ipHi)
	binary.BigEndian.PutUint64(a[8:16], ipLo)
	return netip.AddrPortFrom(netip.AddrFrom16(a), port)
}

func fuzzUDPAddr(useV6 bool, ipHi, ipLo uint64, port uint16) (*net.UDPAddr, netip.AddrPort) {
	ap := fuzzAddrPort(useV6, ipHi, ipLo, port)
	var ip net.IP
	if !useV6 {
		a := ap.Addr().As4()
		ip = net.IP(a[:])
	} else {
		a := ap.Addr().As16()
		ip = net.IP(a[:])
	}
	return &net.UDPAddr{IP: ip, Port: int(port)}, netip.AddrPortFrom(ap.Addr().Unmap(), port)
}

func FuzzSTUNDecodeAndAnswer(f *testing.F) {
	id1 := fuzzTxID(0x0102030405060708, 0x090a0b0c)
	id2 := fuzzTxID(0xfedcba9876543210, 0x11223344)

	// Valid Binding Requests with IPv4, IPv6, and IPv4-mapped IPv6 peers.
	req1 := EncodeBindingRequest(id1)
	f.Add(req1, false, uint64(0), uint64(0xc6336407), uint16(54321))         // 198.51.100.7:54321
	f.Add(req1, true, uint64(0x20010db800000000), uint64(0x1), uint16(9999)) // [2001:db8::1]:9999
	f.Add(req1, true, uint64(0), uint64(0x0000ffffcb007109), uint16(41000))  // [::ffff:203.0.113.9]:41000

	// Binding Request carrying extra unknown padded/unpadded attributes.
	extraAttrs := appendAttribute(nil, 0x8022, []byte("tunn"))
	reqWithAttr := append(header(BindingRequest, len(extraAttrs), id2), extraAttrs...)
	f.Add(reqWithAttr, false, uint64(0), uint64(0xc000022c), uint16(12345))

	// Valid Binding Success Responses (IPv4 & IPv6 XOR-MAPPED-ADDRESS).
	f.Add(EncodeBindingResponse(id1, netip.MustParseAddrPort("203.0.113.9:41000")), false, uint64(0), uint64(0xc0000201), uint16(1000))
	f.Add(EncodeBindingResponse(id2, netip.MustParseAddrPort("[2001:db8::42]:65535")), true, uint64(0x20010db800000000), uint64(0x42), uint16(65535))

	// Legacy MAPPED-ADDRESS (IPv4 and IPv6) and combined MAPPED + XOR-MAPPED.
	mappedV4Val := []byte{0, familyIPv4, 0x30, 0x39, 192, 0, 2, 44}
	mappedV4Attr := appendAttribute(nil, attrMappedAddress, mappedV4Val)
	f.Add(append(header(BindingSuccess, len(mappedV4Attr), id1), mappedV4Attr...), false, uint64(0), uint64(0xc000022c), uint16(12345))

	mappedV6Val := make([]byte, 20)
	mappedV6Val[1] = familyIPv6
	binary.BigEndian.PutUint16(mappedV6Val[2:4], 8080)
	copy(mappedV6Val[4:20], netip.MustParseAddr("2001:db8::1").AsSlice())
	mappedV6Attr := appendAttribute(nil, attrMappedAddress, mappedV6Val)
	f.Add(append(header(BindingSuccess, len(mappedV6Attr), id2), mappedV6Attr...), true, uint64(0x20010db800000000), uint64(0x1), uint16(8080))

	bothAttrs := appendXORMappedAddress(mappedV4Attr, id1, netip.MustParseAddrPort("198.51.100.7:54321"))
	f.Add(append(header(BindingSuccess, len(bothAttrs), id1), bothAttrs...), false, uint64(0), uint64(0xc6336407), uint16(54321))

	// Malformed, truncated, TURN ChannelData, wrong cookie, bad family, and empty packets.
	f.Add([]byte{}, false, uint64(0), uint64(0xc0000201), uint16(0))
	f.Add(make([]byte, 19), false, uint64(0), uint64(0xc0000201), uint16(1))
	f.Add(append([]byte{0x40, 0x00}, make([]byte, 18)...), false, uint64(0), uint64(0xc0000201), uint16(2))
	f.Add(append(header(BindingSuccess, 5, id1), 0x00, 0x20, 0x00, 0x40, 0x00), false, uint64(0), uint64(0xc0000201), uint16(3))
	badFam := appendAttribute(nil, attrXORMappedAddress, []byte{0, 0x03, 0, 0, 0, 0, 0, 0})
	f.Add(append(header(BindingSuccess, len(badFam), id1), badFam...), false, uint64(0), uint64(0xc0000201), uint16(4))

	f.Fuzz(func(t *testing.T, b []byte, useV6 bool, ipHi, ipLo uint64, port uint16) {
		isPkt := IsPacket(b)
		msg, err := Decode(b)
		if err == nil && !isPkt {
			t.Fatalf("Decode succeeded when IsPacket returned false (len=%d)", len(b))
		}
		if err == nil && msg.HasMapped {
			if !msg.Mapped.IsValid() || (!msg.Mapped.Addr().Is4() && !msg.Mapped.Addr().Is6()) {
				t.Fatalf("Decode produced invalid Mapped address: %v", msg.Mapped)
			}
		}

		udpAddr, wantMapped := fuzzUDPAddr(useV6, ipHi, ipLo, port)
		resp := answer(b, udpAddr)
		wantReply := err == nil && msg.Type == BindingRequest
		if (resp != nil) != wantReply {
			t.Fatalf("answer(len=%d) returned non-nil=%v, want %v (decode err=%v type=0x%04x)",
				len(b), resp != nil, wantReply, err, msg.Type)
		}
		if resp == nil {
			return
		}
		if !IsPacket(resp) {
			t.Fatalf("answer returned bytes rejected by IsPacket")
		}
		rmsg, rerr := Decode(resp)
		if rerr != nil {
			t.Fatalf("Decode(answer) failed: %v", rerr)
		}
		if rmsg.Type != BindingSuccess {
			t.Fatalf("answer type = 0x%04x, want BindingSuccess (0x%04x)", rmsg.Type, BindingSuccess)
		}
		if rmsg.TransactionID != msg.TransactionID {
			t.Fatalf("answer txID = %x, want %x", rmsg.TransactionID, msg.TransactionID)
		}
		if !rmsg.HasMapped || rmsg.Mapped != wantMapped {
			t.Fatalf("answer mapped = %s (has=%v), want %s", rmsg.Mapped, rmsg.HasMapped, wantMapped)
		}
	})
}

func FuzzSTUNEncodeDecodeRoundTrip(f *testing.F) {
	f.Add(uint64(0), uint32(0), false, uint64(0), uint64(0xc6336407), uint16(54321))
	f.Add(uint64(0x0102030405060708), uint32(0x090a0b0c), false, uint64(0), uint64(0x0a000001), uint16(0))
	f.Add(uint64(0xffffffffffffffff), uint32(0xffffffff), true, uint64(0x20010db800000000), uint64(0x1), uint16(9999))
	f.Add(uint64(0x4041424344454647), uint32(0x48494a4b), true, uint64(0xfd00123456789abc), uint64(0x42), uint16(65535))
	// IPv4-mapped IPv6 address must unmap cleanly during EncodeBindingResponse.
	f.Add(uint64(0x1122334455667788), uint32(0x99aabbcc), true, uint64(0), uint64(0x0000ffffcb007109), uint16(41000))

	f.Fuzz(func(t *testing.T, txHi uint64, txLo uint32, useV6 bool, ipHi, ipLo uint64, port uint16) {
		txID := fuzzTxID(txHi, txLo)

		req := EncodeBindingRequest(txID)
		if !IsPacket(req) {
			t.Fatalf("EncodeBindingRequest rejected by IsPacket")
		}
		reqMsg, err := Decode(req)
		if err != nil {
			t.Fatalf("Decode(EncodeBindingRequest): %v", err)
		}
		if reqMsg.Type != BindingRequest || reqMsg.TransactionID != txID || reqMsg.HasMapped {
			t.Fatalf("EncodeBindingRequest round-trip mismatch: %+v", reqMsg)
		}

		ap := fuzzAddrPort(useV6, ipHi, ipLo, port)
		wantMapped := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())

		resp := EncodeBindingResponse(txID, ap)
		if !IsPacket(resp) {
			t.Fatalf("EncodeBindingResponse rejected by IsPacket")
		}
		if decl := int(binary.BigEndian.Uint16(resp[2:4])); decl != len(resp)-headerSize {
			t.Fatalf("EncodeBindingResponse body len = %d, want %d", decl, len(resp)-headerSize)
		}
		respMsg, err := Decode(resp)
		if err != nil {
			t.Fatalf("Decode(EncodeBindingResponse): %v", err)
		}
		if respMsg.Type != BindingSuccess {
			t.Fatalf("resp type = 0x%04x, want 0x%04x", respMsg.Type, BindingSuccess)
		}
		if respMsg.TransactionID != txID {
			t.Fatalf("resp txID = %x, want %x", respMsg.TransactionID, txID)
		}
		if !respMsg.HasMapped || respMsg.Mapped != wantMapped {
			t.Fatalf("resp mapped = %s (has=%v), want %s", respMsg.Mapped, respMsg.HasMapped, wantMapped)
		}
	})
}
