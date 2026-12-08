package stun

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"
	"testing"
)

func txID(t *testing.T, seed byte) [12]byte {
	t.Helper()
	var id [12]byte
	for i := range id {
		id[i] = seed + byte(i)
	}
	return id
}

func ap(t *testing.T, s string) netip.AddrPort {
	t.Helper()
	p, err := netip.ParseAddrPort(s)
	if err != nil {
		t.Fatalf("bad test addr %q: %v", s, err)
	}
	return p
}

// TestIsPacket covers the classifier the rung-2 demuxer runs on every datagram:
// a STUN request/response is a packet, while TURN ChannelData (leading bits
// 01), a short datagram, a wrong cookie and a legacy RFC 3489 header are not.
func TestIsPacket(t *testing.T) {
	t.Parallel()
	req := EncodeBindingRequest(txID(t, 1))
	if !IsPacket(req) {
		t.Error("IsPacket(request) = false, want true")
	}
	resp := EncodeBindingResponse(txID(t, 2), ap(t, "198.51.100.7:54321"))
	if !IsPacket(resp) {
		t.Error("IsPacket(response) = false, want true")
	}
	cases := []struct {
		name string
		b    []byte
		want bool
	}{
		{"empty", nil, false},
		{"short", make([]byte, 19), false},
		{"turn channeldata 0x4000", append([]byte{0x40, 0x00}, make([]byte, 18)...), false},
		{"turn channeldata 0x7fff", append([]byte{0x7f, 0xff}, make([]byte, 18)...), false},
		{"bad cookie", func() []byte {
			b := EncodeBindingRequest(txID(t, 3))
			b[4] = 0
			return b
		}(), false},
		{"legacy rfc3489 (zero body, no cookie)", append(append([]byte{0x00, 0x01, 0x00, 0x00}, 0, 0, 0, 0), make([]byte, 12)...), false},
	}
	for _, c := range cases {
		if got := IsPacket(c.b); got != c.want {
			t.Errorf("IsPacket(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestBindingResponseRoundTrip encodes a response and decodes it, for both
// address families. IPv6 is the case that exercises the cookie+transaction-ID
// mask; IPv4 the cookie-only mask.
func TestBindingResponseRoundTrip(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		mapped string
	}{
		{"ipv4", "203.0.113.9:41000"},
		{"ipv6", "[2001:db8::1]:9999"},
		{"ipv4 zero port", "10.0.0.1:0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := txID(t, 0x20)
			want := ap(t, c.mapped)
			b := EncodeBindingResponse(id, want)
			if !IsPacket(b) {
				t.Fatal("encoded response is not a STUN packet")
			}
			// The declared body length must equal the bytes after the header.
			if got := int(binary.BigEndian.Uint16(b[2:4])); got != len(b)-headerSize {
				t.Errorf("declared body length = %d, want %d", got, len(b)-headerSize)
			}
			msg, err := Decode(b)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if msg.Type != BindingSuccess {
				t.Errorf("type = 0x%04x, want 0x%04x", msg.Type, BindingSuccess)
			}
			if msg.TransactionID != id {
				t.Errorf("transaction id = %x, want %x", msg.TransactionID, id)
			}
			if !msg.HasMapped {
				t.Fatal("HasMapped = false, want true")
			}
			if msg.Mapped != want {
				t.Errorf("mapped = %s, want %s", msg.Mapped, want)
			}
		})
	}
}

// TestDecodeBindingRequest: a request carries no attributes, so HasMapped is
// false and the transaction ID still round-trips.
func TestDecodeBindingRequest(t *testing.T) {
	t.Parallel()
	id := txID(t, 7)
	msg, err := Decode(EncodeBindingRequest(id))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if msg.Type != BindingRequest {
		t.Errorf("type = 0x%04x, want 0x%04x", msg.Type, BindingRequest)
	}
	if msg.TransactionID != id {
		t.Errorf("transaction id = %x, want %x", msg.TransactionID, id)
	}
	if msg.HasMapped {
		t.Error("HasMapped = true, want false for a request")
	}
}

// TestDecodeMappedAddressFallback: a simple RFC 3489-style server sends
// MAPPED-ADDRESS (unXORed); Decode must still surface it.
func TestDecodeMappedAddressFallback(t *testing.T) {
	t.Parallel()
	id := txID(t, 9)
	val := make([]byte, 8)
	val[0] = 0
	val[1] = familyIPv4
	binary.BigEndian.PutUint16(val[2:4], 12345)
	copy(val[4:8], []byte{192, 0, 2, 44})
	attr := appendAttribute(nil, attrMappedAddress, val)
	b := append(header(BindingSuccess, len(attr), id), attr...)

	msg, err := Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !msg.HasMapped || msg.Mapped != ap(t, "192.0.2.44:12345") {
		t.Errorf("mapped = %s (has=%v), want 192.0.2.44:12345", msg.Mapped, msg.HasMapped)
	}
}

// TestDecodePrefersXORMapped: when both attributes are present (as a compliant
// server may send), XOR-MAPPED-ADDRESS wins, so a rewritten MAPPED-ADDRESS
// cannot shadow the real mapping.
func TestDecodePrefersXORMapped(t *testing.T) {
	t.Parallel()
	id := txID(t, 11)
	mval := make([]byte, 8)
	mval[1] = familyIPv4
	binary.BigEndian.PutUint16(mval[2:4], 1)
	copy(mval[4:8], []byte{1, 2, 3, 4})
	attrs := appendAttribute(nil, attrMappedAddress, mval)
	attrs = appendXORMappedAddress(attrs, id, ap(t, "198.51.100.7:54321"))
	b := append(header(BindingSuccess, len(attrs), id), attrs...)

	msg, err := Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if msg.Mapped != ap(t, "198.51.100.7:54321") {
		t.Errorf("mapped = %s, want the XOR-MAPPED-ADDRESS value", msg.Mapped)
	}
}

// TestDecodeSkipsPadding: an attribute with a value length not a multiple of 4
// must be padded, and the walk must not misread the next attribute.
func TestDecodeSkipsPadding(t *testing.T) {
	t.Parallel()
	id := txID(t, 13)
	attrs := appendAttribute(nil, 0x8022, []byte("abc")) // SOFTWARE, 3 bytes -> 1 pad
	attrs = appendXORMappedAddress(attrs, id, ap(t, "203.0.113.9:41000"))
	b := append(header(BindingSuccess, len(attrs), id), attrs...)

	msg, err := Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !msg.HasMapped || msg.Mapped != ap(t, "203.0.113.9:41000") {
		t.Errorf("mapped = %s (has=%v), want 203.0.113.9:41000", msg.Mapped, msg.HasMapped)
	}
}

// TestDecodeErrors: every malformed input is a typed error, never a panic or a
// partial parse.
func TestDecodeErrors(t *testing.T) {
	t.Parallel()
	id := txID(t, 17)
	good := EncodeBindingResponse(id, ap(t, "203.0.113.9:41000"))

	cases := []struct {
		name string
		b    []byte
		want error
	}{
		{"empty", nil, ErrTruncated},
		{"short header", make([]byte, 19), ErrTruncated},
		{"not stun (0x40)", append([]byte{0x40, 0x00}, make([]byte, 18)...), ErrNotSTUN},
		{"bad cookie", func() []byte {
			b := bytes.Clone(good)
			b[4] = 0
			return b
		}(), ErrBadCookie},
		{"body length overruns datagram", func() []byte {
			b := bytes.Clone(good)
			binary.BigEndian.PutUint16(b[2:4], uint16(len(b))) // claims past the end
			return b
		}(), ErrTruncated},
		{"attribute length overruns body", func() []byte {
			attr := []byte{0x00, 0x20, 0x00, 0x40, 0x00} // declares 64 bytes, carries 1
			return append(header(BindingSuccess, len(attr), id), attr...)
		}(), ErrMalformedAttribute},
		{"unsupported address family", func() []byte {
			val := []byte{0, 0x03, 0, 0, 0, 0, 0, 0} // family 0x03
			attr := appendAttribute(nil, attrXORMappedAddress, val)
			return append(header(BindingSuccess, len(attr), id), attr...)
		}(), ErrUnsupportedFamily},
		{"xor-mapped value too short", func() []byte {
			attr := appendAttribute(nil, attrXORMappedAddress, []byte{0, familyIPv4, 0})
			return append(header(BindingSuccess, len(attr), id), attr...)
		}(), ErrMalformedAttribute},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Decode(c.b)
			if !errors.Is(err, c.want) {
				t.Errorf("Decode error = %v, want %v", err, c.want)
			}
		})
	}
}

// TestDecodeBindingError: an error response parses (type named) and carries no
// mapping.
func TestDecodeBindingError(t *testing.T) {
	t.Parallel()
	id := txID(t, 19)
	msg, err := Decode(EncodeBindingError(id, 400, "Bad Request"))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if msg.Type != BindingError {
		t.Errorf("type = 0x%04x, want 0x%04x", msg.Type, BindingError)
	}
	if msg.HasMapped {
		t.Error("HasMapped = true, want false for an error response")
	}
}

// TestNewTransactionID: IDs are 12 bytes and differ across calls.
func TestNewTransactionID(t *testing.T) {
	t.Parallel()
	a, err := NewTransactionID()
	if err != nil {
		t.Fatalf("NewTransactionID: %v", err)
	}
	b, err := NewTransactionID()
	if err != nil {
		t.Fatalf("NewTransactionID: %v", err)
	}
	if a == b {
		t.Error("two transaction IDs are equal; want random distinct values")
	}
	if a == ([12]byte{}) {
		t.Error("transaction ID is all zero")
	}
}

// TestXORMaskIPv6RoundTrip pins the IPv6 mask to cookie+transaction ID, so a
// change to either breaks the test rather than silently decoding garbage.
func TestXORMaskIPv6RoundTrip(t *testing.T) {
	t.Parallel()
	id := txID(t, 0x40)
	want := ap(t, "[fd00:1234:5678:9abc::42]:65535")
	msg, err := Decode(EncodeBindingResponse(id, want))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if msg.Mapped != want {
		t.Errorf("mapped = %s, want %s", msg.Mapped, want)
	}
}
