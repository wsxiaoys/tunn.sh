package link

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
)

const (
	ed25519HostKeyType    = "ssh-ed25519"
	ed25519HostKeyWireLen = 4 + len(ed25519HostKeyType) + 4 + ed25519.PublicKeySize
)

// ParseEd25519HostKey parses an OpenSSH authorized_keys line
// (`ssh-ed25519 <base64> [comment]`) and returns its copied 32-byte Ed25519
// public key. Rejects leading key options, non-ed25519 key types, and
// malformed or extra wire bytes.
func ParseEd25519HostKey(line string) (ed25519.PublicKey, error) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return nil, errors.New("malformed host key")
	}
	if fields[0] != ed25519HostKeyType {
		return nil, errors.New("host key is not ed25519")
	}
	wire, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return nil, err
	}
	// OpenSSH wire blob: uint32(11) || "ssh-ed25519" || uint32(32) || pub(32).
	if len(wire) != ed25519HostKeyWireLen {
		return nil, errors.New("malformed ed25519 host key")
	}
	if binary.BigEndian.Uint32(wire[0:4]) != uint32(len(ed25519HostKeyType)) ||
		string(wire[4:15]) != ed25519HostKeyType ||
		binary.BigEndian.Uint32(wire[15:19]) != ed25519.PublicKeySize {
		return nil, errors.New("malformed ed25519 host key")
	}
	pub := make(ed25519.PublicKey, ed25519.PublicKeySize)
	copy(pub, wire[19:51])
	return pub, nil
}

// FormatEd25519HostKey encodes a 32-byte Ed25519 public key into canonical
// OpenSSH authorized_keys format ("ssh-ed25519 <base64>"), the exact inverse
// of ParseEd25519HostKey. Returns "" if pub is not a valid 32-byte Ed25519 key.
func FormatEd25519HostKey(pub ed25519.PublicKey) string {
	if len(pub) != ed25519.PublicKeySize {
		return ""
	}
	var wire [ed25519HostKeyWireLen]byte
	binary.BigEndian.PutUint32(wire[0:4], uint32(len(ed25519HostKeyType)))
	copy(wire[4:15], ed25519HostKeyType)
	binary.BigEndian.PutUint32(wire[15:19], ed25519.PublicKeySize)
	copy(wire[19:51], pub)
	return ed25519HostKeyType + " " + base64.StdEncoding.EncodeToString(wire[:])
}
