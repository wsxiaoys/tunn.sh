package link

import (
	"strings"
	"testing"
)

var (
	benchGeneveET    uint16
	benchGeneveVNI   uint32
	benchGeneveOK    bool
	benchGeneveBytes []byte
	benchGeneveStr   string
	benchGeneveNonce [GeneveNonceLen]byte
)

func BenchmarkParseGeneveHeader(b *testing.B) {
	quicPkt := make([]byte, 1200)
	WriteGeneveHeader(quicPkt, GeneveProtoQUIC, 0x010203)

	ctrlPkt := EncodeGeneveBindAck(0x010203)

	// Realistic non-Geneve QUIC short header packet on shared UDP socket.
	nonGenevePkt := make([]byte, 1200)
	nonGenevePkt[0] = 0x43
	nonGenevePkt[4] = 0x21
	nonGenevePkt[5] = 0x12
	nonGenevePkt[6] = 0xA4
	nonGenevePkt[7] = 0x42

	b.Run("QUIC", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			et, vni, ok := ParseGeneveHeader(quicPkt)
			benchGeneveET = et
			benchGeneveVNI = vni
			benchGeneveOK = ok
		}
	})

	b.Run("Control", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			et, vni, ok := ParseGeneveHeader(ctrlPkt)
			benchGeneveET = et
			benchGeneveVNI = vni
			benchGeneveOK = ok
		}
	})

	b.Run("InvalidNonGeneve", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			et, vni, ok := ParseGeneveHeader(nonGenevePkt)
			benchGeneveET = et
			benchGeneveVNI = vni
			benchGeneveOK = ok
		}
	})
}

func BenchmarkWriteGeneveHeader(b *testing.B) {
	var buf [GeneveHeaderLen]byte
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchGeneveOK = WriteGeneveHeader(buf[:], GeneveProtoQUIC, 0x010203)
	}
}

func BenchmarkGeneveControlEncodeDecode(b *testing.B) {
	const vni uint32 = 0x123456
	token108 := strings.Repeat("a", 108)
	var nonce [GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}

	b.Run("BindReq", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pkt := EncodeGeneveBindReq(vni, token108)
			tok, ok := DecodeGeneveBindReq(pkt[GeneveHeaderLen:])
			benchGeneveBytes = pkt
			benchGeneveStr = tok
			benchGeneveOK = ok
		}
	})

	b.Run("BindChallenge", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pkt := EncodeGeneveBindChallenge(vni, nonce)
			gotNonce, ok := DecodeGeneveBindChallenge(pkt[GeneveHeaderLen:])
			benchGeneveBytes = pkt
			benchGeneveNonce = gotNonce
			benchGeneveOK = ok
		}
	})

	b.Run("BindAnswer", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pkt := EncodeGeneveBindAnswer(vni, nonce, token108)
			gotNonce, tok, ok := DecodeGeneveBindAnswer(pkt[GeneveHeaderLen:])
			benchGeneveBytes = pkt
			benchGeneveNonce = gotNonce
			benchGeneveStr = tok
			benchGeneveOK = ok
		}
	})

	b.Run("BindAck", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pkt := EncodeGeneveBindAck(vni)
			benchGeneveBytes = pkt
			benchGeneveOK = IsGeneveBindAck(pkt[GeneveHeaderLen:])
		}
	})

	b.Run("Unbind", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pkt := EncodeGeneveUnbind(vni, token108)
			tok, ok := DecodeGeneveUnbind(pkt[GeneveHeaderLen:])
			benchGeneveBytes = pkt
			benchGeneveStr = tok
			benchGeneveOK = ok
		}
	})
}
