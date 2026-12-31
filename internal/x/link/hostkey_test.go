package link

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"testing"
)

func TestEd25519HostKeyRoundTrip(t *testing.T) {
	t.Parallel()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	line := FormatEd25519HostKey(pub)
	if !strings.HasPrefix(line, "ssh-ed25519 ") {
		t.Fatalf("FormatEd25519HostKey = %q, want ssh-ed25519 prefix", line)
	}

	for _, tc := range []struct {
		name string
		in   string
	}{
		{"canonical", line},
		{"whitespace_and_newline", "  \t" + line + "  \n"},
		{"trailing_comment", line + " node@host"},
		{"multi_word_comment", line + " user@host extra words"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseEd25519HostKey(tc.in)
			if err != nil {
				t.Fatalf("ParseEd25519HostKey(%q): %v", tc.in, err)
			}
			if !bytes.Equal(got, pub) {
				t.Fatalf("got %x, want %x", got, pub)
			}
			if len(got) != ed25519.PublicKeySize || cap(got) != ed25519.PublicKeySize {
				t.Fatalf("got len/cap = %d/%d, want %d/%d", len(got), cap(got), ed25519.PublicKeySize, ed25519.PublicKeySize)
			}
		})
	}
}

func TestFormatEd25519HostKeyInvalidLength(t *testing.T) {
	t.Parallel()
	for _, pub := range []ed25519.PublicKey{
		nil,
		{},
		make(ed25519.PublicKey, ed25519.PublicKeySize-1),
		make(ed25519.PublicKey, ed25519.PublicKeySize+1),
	} {
		if got := FormatEd25519HostKey(pub); got != "" {
			t.Errorf("FormatEd25519HostKey(len=%d) = %q, want empty", len(pub), got)
		}
	}
}

func TestParseEd25519HostKeyRejectsMalformed(t *testing.T) {
	t.Parallel()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	validLine := FormatEd25519HostKey(pub)
	validB64 := strings.Fields(validLine)[1]
	validWire, err := base64.StdEncoding.DecodeString(validB64)
	if err != nil {
		t.Fatal(err)
	}

	mutateWire := func(fn func([]byte) []byte) string {
		cp := append([]byte(nil), validWire...)
		return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(fn(cp))
	}

	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"whitespace_only", "   \t\n"},
		{"single_field", "ssh-ed25519"},
		{"leading_option", "no-pty " + validLine},
		{"wrong_key_type", "ssh-rsa " + validB64},
		{"invalid_base64", "ssh-ed25519 !!!not-base64!!!"},
		{"truncated_wire", mutateWire(func(b []byte) []byte { return b[:len(b)-1] })},
		{"trailing_wire_byte", mutateWire(func(b []byte) []byte { return append(b, 0) })},
		{"bad_type_len", mutateWire(func(b []byte) []byte {
			binary.BigEndian.PutUint32(b[0:4], 10)
			return b
		})},
		{"bad_type_str", mutateWire(func(b []byte) []byte {
			b[14] = '8'
			return b
		})},
		{"bad_pub_len", mutateWire(func(b []byte) []byte {
			binary.BigEndian.PutUint32(b[15:19], 31)
			return b
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ParseEd25519HostKey(tc.in); err == nil {
				t.Fatalf("ParseEd25519HostKey(%q) succeeded with %x, want error", tc.in, got)
			}
		})
	}
}
