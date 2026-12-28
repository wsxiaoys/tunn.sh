package link

import (
	"bytes"
	"strings"
	"testing"
)

func TestGeneveHeaderRoundTrip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		et  uint16
		vni uint32
	}{
		{GeneveProtoQUIC, 1},
		{GeneveProtoControl, 1},
		{GeneveProtoQUIC, 0x010203},
		{GeneveProtoControl, GeneveMaxVNI},
	}
	for _, tc := range cases {
		var buf [GeneveHeaderLen + 4]byte
		if !WriteGeneveHeader(buf[:], tc.et, tc.vni) {
			t.Fatalf("WriteGeneveHeader(%x, %x) = false", tc.et, tc.vni)
		}
		if !IsGenevePacket(buf[:]) {
			t.Fatalf("IsGenevePacket(%x) = false", buf[:GeneveHeaderLen])
		}
		et, vni, ok := ParseGeneveHeader(buf[:])
		if !ok || et != tc.et || vni != tc.vni {
			t.Fatalf("ParseGeneveHeader = (%x, %x, %v); want (%x, %x, true)", et, vni, ok, tc.et, tc.vni)
		}
		// Leading two bits must be 00 so quic.Transport routes it to ReadNonQUICPacket.
		if buf[0]&0xc0 != 0 {
			t.Fatalf("b[0] = 0x%02x has QUIC bits set", buf[0])
		}
	}
}

func TestGeneveHeaderRejectsInvalid(t *testing.T) {
	t.Parallel()
	var buf [GeneveHeaderLen]byte
	if WriteGeneveHeader(buf[:7], GeneveProtoQUIC, 1) {
		t.Error("WriteGeneveHeader accepted short buffer")
	}
	if WriteGeneveHeader(buf[:], GeneveProtoQUIC, 0) {
		t.Error("WriteGeneveHeader accepted VNI=0")
	}
	if WriteGeneveHeader(buf[:], GeneveProtoQUIC, GeneveMaxVNI+1) {
		t.Error("WriteGeneveHeader accepted VNI > 24 bits")
	}
	if WriteGeneveHeader(buf[:], 0x0800, 1) {
		t.Error("WriteGeneveHeader accepted unknown EtherType")
	}

	invalid := [][]byte{
		nil,
		{0x00, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x01},             // short (7B)
		{0x01, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x01, 0x00},       // OptLen != 0
		{0x40, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x01, 0x00},       // Ver != 0
		{0x00, 0x80, 0x88, 0xB5, 0x00, 0x00, 0x01, 0x00},       // flags != 0
		{0x00, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x00, 0x00},       // VNI == 0
		{0x00, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x01, 0x01},       // reserved != 0
		{0x00, 0x00, 0x08, 0x00, 0x00, 0x00, 0x01, 0x00},       // unknown EtherType
		{0x00, 0x01, 0x00, 0x00, 0x21, 0x12, 0xA4, 0x42, 0x00}, // STUN Binding Request
		{0x01, 0x01, 0x00, 0x00, 0x21, 0x12, 0xA4, 0x42, 0x00}, // STUN Binding Response
		EncodePunchProbe(PunchKindPing, "tok123"),              // Punch probe
		EncodePunchProbe(PunchKindPong, "tok123"),              // Punch pong
		{0xc0, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00},       // QUIC long header
		{0x40, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x01, 0x00},       // QUIC short header
	}
	for i, pkt := range invalid {
		if IsGenevePacket(pkt) {
			t.Errorf("case %d: IsGenevePacket(%x) = true; want false", i, pkt)
		}
	}
}

func TestGeneveOrthogonalityWithPunchAndSTUN(t *testing.T) {
	t.Parallel()
	// A Geneve packet must never be classified as a punch probe or STUN message.
	var nonce [GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	pkts := [][]byte{
		EncodeGeneveBindReq(0x2112A4, "0123456789abcdef0123456789abcdef"),
		EncodeGeneveBindChallenge(0x2112A4, nonce),
		EncodeGeneveBindAnswer(0x2112A4, nonce, "0123456789abcdef0123456789abcdef"),
		EncodeGeneveUnbind(0x2112A4, "0123456789abcdef0123456789abcdef"),
		EncodeGeneveBindAck(0x2112A4),
	}
	for i, pkt := range pkts {
		if !IsGenevePacket(pkt) {
			t.Fatalf("pkt %d not recognized as Geneve", i)
		}
		if IsPunchProbe(pkt) {
			t.Errorf("pkt %d misclassified as PunchProbe", i)
		}
		// STUN magic cookie is 0x2112A442 at bytes 4..7; Geneve byte 7 is always 0x00.
		if len(pkt) >= 8 && bytes.Equal(pkt[4:8], []byte{0x21, 0x12, 0xA4, 0x42}) {
			t.Errorf("pkt %d collided with STUN magic cookie", i)
		}
	}
}

func TestGeneveControlCodecs(t *testing.T) {
	t.Parallel()
	const vni = uint32(0xabcdef)
	const tok = "0123456789abcdef0123456789abcdef"

	// BindReq
	req := EncodeGeneveBindReq(vni, tok)
	if req == nil {
		t.Fatal("EncodeGeneveBindReq returned nil")
	}
	et, gotVNI, ok := ParseGeneveHeader(req)
	if !ok || et != GeneveProtoControl || gotVNI != vni {
		t.Fatalf("BindReq header = (%x, %x, %v)", et, gotVNI, ok)
	}
	gotTok, ok := DecodeGeneveBindReq(req[GeneveHeaderLen:])
	if !ok || gotTok != tok {
		t.Fatalf("DecodeGeneveBindReq = (%q, %v); want (%q, true)", gotTok, ok, tok)
	}
	if EncodeGeneveBindReq(0, tok) != nil || EncodeGeneveBindReq(vni, "") != nil ||
		EncodeGeneveBindReq(vni, strings.Repeat("a", GeneveMaxTokenLen+1)) != nil {
		t.Error("EncodeGeneveBindReq accepted invalid input")
	}
	if _, ok := DecodeGeneveBindReq([]byte{GeneveBindReq, 4, 'a', 'b'}); ok {
		t.Error("DecodeGeneveBindReq accepted truncated token")
	}

	// BindChallenge
	var nonce [GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(0xA0 + i)
	}
	chal := EncodeGeneveBindChallenge(vni, nonce)
	if len(chal) >= len(req) {
		t.Errorf("anti-amplification violated: len(BindChallenge)=%d >= len(BindReq)=%d", len(chal), len(req))
	}
	gotNonce, ok := DecodeGeneveBindChallenge(chal[GeneveHeaderLen:])
	if !ok || gotNonce != nonce {
		t.Fatalf("DecodeGeneveBindChallenge = (%x, %v); want (%x, true)", gotNonce, ok, nonce)
	}
	if _, ok := DecodeGeneveBindChallenge(chal[GeneveHeaderLen : len(chal)-1]); ok {
		t.Error("DecodeGeneveBindChallenge accepted truncated nonce")
	}

	// BindAnswer
	ans := EncodeGeneveBindAnswer(vni, nonce, tok)
	gotAns, gotAnsTok, ok := DecodeGeneveBindAnswer(ans[GeneveHeaderLen:])
	if !ok || gotAns != nonce || gotAnsTok != tok {
		t.Fatalf("DecodeGeneveBindAnswer = (%x, %q, %v); want (%x, %q, true)", gotAns, gotAnsTok, ok, nonce, tok)
	}
	if _, _, ok := DecodeGeneveBindAnswer(chal[GeneveHeaderLen:]); ok {
		t.Error("DecodeGeneveBindAnswer accepted BindChallenge kind")
	}
	if EncodeGeneveBindAnswer(vni, nonce, "") != nil {
		t.Error("EncodeGeneveBindAnswer accepted empty token")
	}

	// Unbind
	unbind := EncodeGeneveUnbind(vni, tok)
	if unbind == nil {
		t.Fatal("EncodeGeneveUnbind returned nil")
	}
	gotUnbindTok, ok := DecodeGeneveUnbind(unbind[GeneveHeaderLen:])
	if !ok || gotUnbindTok != tok {
		t.Fatalf("DecodeGeneveUnbind = (%q, %v); want (%q, true)", gotUnbindTok, ok, tok)
	}
	if EncodeGeneveUnbind(0, tok) != nil || EncodeGeneveUnbind(vni, "") != nil {
		t.Error("EncodeGeneveUnbind accepted invalid input")
	}
	if _, ok := DecodeGeneveUnbind(req[GeneveHeaderLen:]); ok {
		t.Error("DecodeGeneveUnbind accepted BindReq kind")
	}

	// BindAck
	ack := EncodeGeneveBindAck(vni)
	if len(ack) != GeneveHeaderLen+1 {
		t.Fatalf("len(BindAck) = %d; want %d", len(ack), GeneveHeaderLen+1)
	}
	if len(ack) >= len(ans) {
		t.Errorf("anti-amplification violated: len(BindAck)=%d >= len(BindAnswer)=%d", len(ack), len(ans))
	}
	if !IsGeneveBindAck(ack[GeneveHeaderLen:]) {
		t.Error("IsGeneveBindAck = false; want true")
	}
	if IsGeneveBindAck([]byte{GeneveBindAck, 0x00}) || IsGeneveBindAck([]byte{GeneveBindReq}) {
		t.Error("IsGeneveBindAck accepted invalid payload")
	}
}

func TestGeneveBindReqLongTokens(t *testing.T) {
	t.Parallel()
	const vni = uint32(0x123456)

	for _, n := range []int{MaxDirectSNIToken, 108, GeneveMaxTokenLen} {
		tok := strings.Repeat("A", n)
		req := EncodeGeneveBindReq(vni, tok)
		if req == nil {
			t.Fatalf("EncodeGeneveBindReq(len=%d) returned nil", n)
		}
		if len(req) != GeneveHeaderLen+2+n {
			t.Fatalf("len(BindReq(len=%d)) = %d; want %d", n, len(req), GeneveHeaderLen+2+n)
		}
		got, ok := DecodeGeneveBindReq(req[GeneveHeaderLen:])
		if !ok || got != tok {
			t.Fatalf("DecodeGeneveBindReq(len=%d) = (len=%d, %v); want exact match", n, len(got), ok)
		}
	}

	if got := EncodeGeneveBindReq(vni, strings.Repeat("A", GeneveMaxTokenLen+1)); got != nil {
		t.Fatalf("EncodeGeneveBindReq(len=%d) = non-nil; want nil", GeneveMaxTokenLen+1)
	}
	// A 256-byte token cannot be represented in the 1-byte length field;
	// verify a payload claiming 255 bytes with 256 trailing bytes is rejected.
	overlong := append([]byte{GeneveBindReq, 255}, bytes.Repeat([]byte{'A'}, 256)...)
	if _, ok := DecodeGeneveBindReq(overlong); ok {
		t.Fatal("DecodeGeneveBindReq accepted 256-byte token payload")
	}
}
