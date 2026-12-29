package link

import (
	"bytes"
	"strings"
	"testing"
)

func FuzzGeneveParse(f *testing.F) {
	var nonce [GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	tok := "0123456789abcdef0123456789abcdef"

	var quicPkt [GeneveHeaderLen + 8]byte
	WriteGeneveHeader(quicPkt[:], GeneveProtoQUIC, 0x123456)
	quicPkt[GeneveHeaderLen] = 0xc0

	seeds := [][]byte{
		nil,
		{},
		{0x00, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x01}, // truncated 7B
		quicPkt[:],
		EncodeGeneveBindReq(1, tok),
		EncodeGeneveBindReq(GeneveMaxVNI, strings.Repeat("A", GeneveMaxTokenLen)),
		EncodeGeneveBindChallenge(0x2112A4, nonce),
		EncodeGeneveBindAnswer(0xabcdef, nonce, tok),
		EncodeGeneveBindAck(0x010203),
		EncodeGeneveUnbind(0x654321, tok),
		// Raw control payloads (without 8-byte Geneve header)
		{GeneveBindReq, 3, 'a', 'b', 'c'},
		{GeneveBindReq, 0},
		{GeneveBindReq, 255, 'x'},
		{GeneveBindAck},
		{GeneveBindAck, 0x00},
		{GeneveUnbind, 2, 'o', 'k'},
		// Non-Geneve protocol frames that share the UDP socket
		{0x00, 0x01, 0x00, 0x00, 0x21, 0x12, 0xA4, 0x42, 0x00}, // STUN
		EncodePunchProbe(PunchKindPing, "tok123"),
		{0xc0, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00}, // QUIC long
		{0x40, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x01, 0x00}, // QUIC short
		{0x00, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x00, 0x00}, // VNI=0
		{0x00, 0x00, 0x88, 0xB5, 0x00, 0x00, 0x01, 0x01}, // reserved != 0
	}
	for _, s := range seeds {
		f.Add(s)
	}

	checkControlPayload := func(t *testing.T, vni uint32, payload []byte, fullExpected []byte) {
		t.Helper()
		matches := 0
		if tok, ok := DecodeGeneveBindReq(payload); ok {
			matches++
			re := EncodeGeneveBindReq(vni, tok)
			if re == nil {
				t.Fatalf("EncodeGeneveBindReq failed for decoded token len=%d", len(tok))
			}
			if fullExpected != nil && !bytes.Equal(re, fullExpected) {
				t.Fatalf("BindReq round-trip mismatch")
			}
			if !bytes.Equal(re[GeneveHeaderLen:], payload) {
				t.Fatalf("BindReq payload round-trip mismatch")
			}
		}
		if n, ok := DecodeGeneveBindChallenge(payload); ok {
			matches++
			re := EncodeGeneveBindChallenge(vni, n)
			if re == nil || !bytes.Equal(re[GeneveHeaderLen:], payload) {
				t.Fatalf("BindChallenge round-trip mismatch")
			}
			if fullExpected != nil && !bytes.Equal(re, fullExpected) {
				t.Fatalf("BindChallenge full round-trip mismatch")
			}
		}
		if n, tok, ok := DecodeGeneveBindAnswer(payload); ok {
			matches++
			re := EncodeGeneveBindAnswer(vni, n, tok)
			if re == nil || !bytes.Equal(re[GeneveHeaderLen:], payload) {
				t.Fatalf("BindAnswer round-trip mismatch")
			}
			if fullExpected != nil && !bytes.Equal(re, fullExpected) {
				t.Fatalf("BindAnswer full round-trip mismatch")
			}
		}
		if IsGeneveBindAck(payload) {
			matches++
			re := EncodeGeneveBindAck(vni)
			if re == nil || !bytes.Equal(re[GeneveHeaderLen:], payload) {
				t.Fatalf("BindAck round-trip mismatch")
			}
			if fullExpected != nil && !bytes.Equal(re, fullExpected) {
				t.Fatalf("BindAck full round-trip mismatch")
			}
		}
		if tok, ok := DecodeGeneveUnbind(payload); ok {
			matches++
			re := EncodeGeneveUnbind(vni, tok)
			if re == nil || !bytes.Equal(re[GeneveHeaderLen:], payload) {
				t.Fatalf("Unbind round-trip mismatch")
			}
			if fullExpected != nil && !bytes.Equal(re, fullExpected) {
				t.Fatalf("Unbind full round-trip mismatch")
			}
		}
		if matches > 1 {
			t.Fatalf("payload %x matched %d Geneve control decoders", payload, matches)
		}
	}

	f.Fuzz(func(t *testing.T, b []byte) {
		et, vni, ok := ParseGeneveHeader(b)
		if IsGenevePacket(b) != ok {
			t.Fatalf("IsGenevePacket disagrees with ParseGeneveHeader")
		}
		if ok {
			if len(b) < GeneveHeaderLen {
				t.Fatalf("ParseGeneveHeader accepted short packet len=%d", len(b))
			}
			if vni == 0 || vni > GeneveMaxVNI {
				t.Fatalf("ParseGeneveHeader returned invalid VNI 0x%x", vni)
			}
			if et != GeneveProtoQUIC && et != GeneveProtoControl {
				t.Fatalf("ParseGeneveHeader returned unknown EtherType 0x%04x", et)
			}
			if b[0]&0xc0 != 0 {
				t.Fatalf("Geneve packet collided with QUIC fixed/header bits: b[0]=0x%02x", b[0])
			}
			if IsPunchProbe(b) {
				t.Fatalf("Geneve packet misclassified as PunchProbe")
			}
			if bytes.Equal(b[4:8], []byte{0x21, 0x12, 0xA4, 0x42}) {
				t.Fatalf("Geneve packet collided with STUN magic cookie")
			}
			var hdr [GeneveHeaderLen]byte
			if !WriteGeneveHeader(hdr[:], et, vni) {
				t.Fatalf("WriteGeneveHeader failed for parsed header (%x, %x)", et, vni)
			}
			if !bytes.Equal(hdr[:], b[:GeneveHeaderLen]) {
				t.Fatalf("header round-trip mismatch: got %x want %x", hdr[:], b[:GeneveHeaderLen])
			}
			var fullExpected []byte
			if et == GeneveProtoControl {
				fullExpected = b
			}
			checkControlPayload(t, vni, b[GeneveHeaderLen:], fullExpected)
		}
		// Also fuzz all control decoders directly on raw bytes.
		checkControlPayload(t, 1, b, nil)
	})
}

func FuzzGeneveRoundTrip(f *testing.F) {
	f.Add(uint32(0), []byte{}, "")
	f.Add(uint32(1), make([]byte, GeneveNonceLen), "tok")
	f.Add(GeneveMaxVNI, bytes.Repeat([]byte{0xab}, GeneveNonceLen), strings.Repeat("x", GeneveMaxTokenLen))
	f.Add(GeneveMaxVNI+1, make([]byte, GeneveNonceLen), "tok")
	f.Add(uint32(42), []byte{1, 2, 3}, strings.Repeat("y", GeneveMaxTokenLen+1))

	f.Fuzz(func(t *testing.T, vni uint32, nonceRaw []byte, token string) {
		var nonce [GeneveNonceLen]byte
		copy(nonce[:], nonceRaw)

		validVNI := vni >= 1 && vni <= GeneveMaxVNI
		validTok := len(token) >= 1 && len(token) <= GeneveMaxTokenLen

		var hdr [GeneveHeaderLen]byte
		for _, et := range []uint16{GeneveProtoQUIC, GeneveProtoControl} {
			wrote := WriteGeneveHeader(hdr[:], et, vni)
			if wrote != validVNI {
				t.Fatalf("WriteGeneveHeader(%x, %x) = %v, want %v", et, vni, wrote, validVNI)
			}
			if wrote {
				gotET, gotVNI, ok := ParseGeneveHeader(hdr[:])
				if !ok || gotET != et || gotVNI != vni {
					t.Fatalf("header round-trip failed: (%x, %x, %v)", gotET, gotVNI, ok)
				}
			}
		}

		req := EncodeGeneveBindReq(vni, token)
		if (req != nil) != (validVNI && validTok) {
			t.Fatalf("EncodeGeneveBindReq validity mismatch")
		}
		if req != nil {
			et, gotVNI, ok := ParseGeneveHeader(req)
			if !ok || et != GeneveProtoControl || gotVNI != vni {
				t.Fatalf("BindReq header mismatch")
			}
			gotTok, ok := DecodeGeneveBindReq(req[GeneveHeaderLen:])
			if !ok || gotTok != token {
				t.Fatalf("BindReq token mismatch")
			}
		}

		chal := EncodeGeneveBindChallenge(vni, nonce)
		if (chal != nil) != validVNI {
			t.Fatalf("EncodeGeneveBindChallenge validity mismatch")
		}
		if chal != nil {
			gotNonce, ok := DecodeGeneveBindChallenge(chal[GeneveHeaderLen:])
			if !ok || gotNonce != nonce {
				t.Fatalf("BindChallenge nonce mismatch")
			}
		}

		ans := EncodeGeneveBindAnswer(vni, nonce, token)
		if (ans != nil) != (validVNI && validTok) {
			t.Fatalf("EncodeGeneveBindAnswer validity mismatch")
		}
		if ans != nil {
			gotNonce, gotTok, ok := DecodeGeneveBindAnswer(ans[GeneveHeaderLen:])
			if !ok || gotNonce != nonce || gotTok != token {
				t.Fatalf("BindAnswer mismatch")
			}
		}

		ack := EncodeGeneveBindAck(vni)
		if (ack != nil) != validVNI {
			t.Fatalf("EncodeGeneveBindAck validity mismatch")
		}
		if ack != nil && !IsGeneveBindAck(ack[GeneveHeaderLen:]) {
			t.Fatalf("BindAck not recognized")
		}

		unbind := EncodeGeneveUnbind(vni, token)
		if (unbind != nil) != (validVNI && validTok) {
			t.Fatalf("EncodeGeneveUnbind validity mismatch")
		}
		if unbind != nil {
			gotTok, ok := DecodeGeneveUnbind(unbind[GeneveHeaderLen:])
			if !ok || gotTok != token {
				t.Fatalf("Unbind token mismatch")
			}
		}
	})
}
