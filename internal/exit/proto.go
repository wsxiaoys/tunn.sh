// Package exit implements the QUIC network exit protocol (tunn-exit/1):
// Stream 0 SSH-key authentication, revocation registry, public-only egress
// guard, and Stream 1..N outbound TCP forwarding.
//
// This package stays dependency-clean (no os/exec, no internal/node, no
// internal/x/link/dial, no server/mesh/Charm imports) so cmd/tunn, internal/node,
// and cmd/libtunn can all import it cleanly.
package exit

import (
	"crypto/ed25519"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"tunn.sh/internal/x/link"
)

const (
	// ProtoVersion is the wire version for Stream 0 hello and Stream 1..N requests.
	ProtoVersion byte = 1

	// HelloFlagNone is the default flags byte on Stream 0 client hello.
	HelloFlagNone byte = 0

	// HelloFlagAuthRetry indicates that when a Stream 0 proof batch fails with
	// StatusErrAuth, the server keeps Stream 0 open (within PrefaceTimeout and
	// the total MaxAuthProofs budget) so the client can send follow-up proof
	// batches without eagerly signing every key upfront or re-dialing QUIC.
	HelloFlagAuthRetry byte = 1 << 0

	// AuthEKMLabel is the TLS 1.3 ExportKeyingMaterial label used to derive the
	// connection-bound Stream 0 authentication challenge.
	AuthEKMLabel = "tunn-exit/1-auth"

	// AuthChallengeLen is the length in bytes of the TLS 1.3 EKM auth challenge.
	AuthChallengeLen = 32

	// MaxAuthProofs caps the number of SSH key proofs a caller may present on Stream 0.
	MaxAuthProofs = 16

	// MaxTCPStreams caps concurrent outbound TCP streams per exit QUIC connection.
	MaxTCPStreams = 512

	// maxProofFieldLen bounds a single wire-encoded SSH public key or signature.
	maxProofFieldLen = 16 * 1024

	// maxDomainLen matches SOCKS5 ATYP=0x03 (1-byte length prefix).
	maxDomainLen = 255
)

// Status codes returned by the node on Stream 0 (hello/auth) and Stream 1..N (TCP).
const (
	StatusOK                byte = 0x00
	StatusErrAuth           byte = 0x02
	StatusErrAddrNotAllowed byte = 0x03
	StatusErrDialFailed     byte = 0x04
	StatusErrTooManyStreams byte = 0x05
	StatusErrUnsupported    byte = 0x06
)

// Stream 1..N command bytes.
const (
	CmdTCP byte = 0x01
)

// Address type bytes matching SOCKS5.
const (
	AtypIPv4   byte = 0x01
	AtypDomain byte = 0x03
	AtypIPv6   byte = 0x04
)

// Post-auth control frame opcodes on Stream 0.
const (
	// CtrlCloseUDP is reserved for UDP datagram session teardown (card 2):
	// CtrlCloseUDP (0x01) + SessionID (2B).
	CtrlCloseUDP byte = 0x01

	// CtrlNotice carries a 1-byte server notice code (NoticeRevoked / NoticeShuttingDown).
	CtrlNotice byte = 0x02
)

// CtrlNotice code bytes.
const (
	NoticeRevoked      byte = 0x01
	NoticeShuttingDown byte = 0x02
)

// Sentinel errors corresponding to protocol status codes.
var (
	ErrAuth           = errors.New("exit: authentication failed")
	ErrAddrNotAllowed = errors.New("exit: destination address not allowed")
	ErrDialFailed     = errors.New("exit: outbound dial failed")
	ErrTooManyStreams = errors.New("exit: too many concurrent streams")
	ErrUnsupported    = errors.New("exit: unsupported protocol version or command")
)

// StatusError maps a non-OK protocol status byte to its sentinel error.
func StatusError(status byte) error {
	switch status {
	case StatusOK:
		return nil
	case StatusErrAuth:
		return ErrAuth
	case StatusErrAddrNotAllowed:
		return ErrAddrNotAllowed
	case StatusErrDialFailed:
		return ErrDialFailed
	case StatusErrTooManyStreams:
		return ErrTooManyStreams
	case StatusErrUnsupported:
		return ErrUnsupported
	default:
		return fmt.Errorf("exit: unknown status 0x%02x", status)
	}
}

// ErrorStatus maps an error to the corresponding protocol status byte.
func ErrorStatus(err error) byte {
	switch {
	case err == nil:
		return StatusOK
	case errors.Is(err, ErrAuth):
		return StatusErrAuth
	case errors.Is(err, ErrAddrNotAllowed):
		return StatusErrAddrNotAllowed
	case errors.Is(err, ErrTooManyStreams):
		return StatusErrTooManyStreams
	case errors.Is(err, ErrUnsupported):
		return StatusErrUnsupported
	default:
		return StatusErrDialFailed
	}
}

// ExportAuthChallenge derives the 32-byte connection-bound Stream 0 auth
// challenge from the QUIC connection's TLS 1.3 ExportKeyingMaterial.
func ExportAuthChallenge(state tls.ConnectionState) ([]byte, error) {
	chal, err := state.ExportKeyingMaterial(AuthEKMLabel, nil, AuthChallengeLen)
	if err != nil {
		return nil, fmt.Errorf("exit: export auth challenge: %w", err)
	}
	if len(chal) != AuthChallengeLen {
		return nil, fmt.Errorf("exit: unexpected auth challenge length %d", len(chal))
	}
	return chal, nil
}

// BuildAuthPayload builds the exact transcript signed by the caller on Stream 0:
//
//	"tunn-exit/1" || nodeHostPub || challenge
//
// where challenge is derived from TLS 1.3 ExportKeyingMaterial(AuthEKMLabel).
func BuildAuthPayload(nodeHostPub ed25519.PublicKey, challenge []byte) []byte {
	out := make([]byte, 0, len(link.DirectALPNExit)+len(nodeHostPub)+len(challenge))
	out = append(out, link.DirectALPNExit...)
	out = append(out, nodeHostPub...)
	out = append(out, challenge...)
	return out
}

// authProof is one wire-encoded SSH key proof on Stream 0.
// On the wire, a proof list is encoded as [count (1B)] (1..MaxAuthProofs)
// followed by count entries of [pubKeyLen (2B)][pubKey][sigLen (2B)][sig].
type authProof struct {
	PubKey []byte
	Sig    []byte
}

func writeAuthProofs(w io.Writer, proofs []authProof) error {
	if len(proofs) == 0 || len(proofs) > MaxAuthProofs {
		return fmt.Errorf("exit: invalid proof count %d", len(proofs))
	}
	var hdr [1]byte
	hdr[0] = byte(len(proofs))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	var lenBuf [2]byte
	for _, p := range proofs {
		if len(p.PubKey) == 0 || len(p.PubKey) > maxProofFieldLen {
			return fmt.Errorf("exit: invalid pubkey length %d", len(p.PubKey))
		}
		if len(p.Sig) == 0 || len(p.Sig) > maxProofFieldLen {
			return fmt.Errorf("exit: invalid sig length %d", len(p.Sig))
		}
		binary.BigEndian.PutUint16(lenBuf[:], uint16(len(p.PubKey)))
		if _, err := w.Write(lenBuf[:]); err != nil {
			return err
		}
		if _, err := w.Write(p.PubKey); err != nil {
			return err
		}
		binary.BigEndian.PutUint16(lenBuf[:], uint16(len(p.Sig)))
		if _, err := w.Write(lenBuf[:]); err != nil {
			return err
		}
		if _, err := w.Write(p.Sig); err != nil {
			return err
		}
	}
	return nil
}

func readAuthProofs(r io.Reader) ([]authProof, error) {
	var hdr [1]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	count := int(hdr[0])
	if count == 0 || count > MaxAuthProofs {
		return nil, ErrAuth
	}
	proofs := make([]authProof, 0, count)
	var lenBuf [2]byte
	for i := 0; i < count; i++ {
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			return nil, err
		}
		pkLen := int(binary.BigEndian.Uint16(lenBuf[:]))
		if pkLen == 0 || pkLen > maxProofFieldLen {
			return nil, ErrAuth
		}
		pk := make([]byte, pkLen)
		if _, err := io.ReadFull(r, pk); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			return nil, err
		}
		sigLen := int(binary.BigEndian.Uint16(lenBuf[:]))
		if sigLen == 0 || sigLen > maxProofFieldLen {
			return nil, ErrAuth
		}
		sig := make([]byte, sigLen)
		if _, err := io.ReadFull(r, sig); err != nil {
			return nil, err
		}
		proofs = append(proofs, authProof{PubKey: pk, Sig: sig})
	}
	return proofs, nil
}

// TargetAddr is a decoded outbound target address from a Stream 1..N request.
type TargetAddr struct {
	ATYP   byte
	IP     netip.Addr // set for AtypIPv4 and AtypIPv6
	Domain string     // set for AtypDomain
	Port   uint16
}

// EncodeTCPRequest encodes [Ver=1][Cmd=TCP][ATYP][Addr][Port].
func EncodeTCPRequest(host string, port uint16) ([]byte, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			// Preserve zone as domain so the server rejects it via guard rather
			// than silently stripping it.
			return encodeDomainTCPRequest(host, port)
		}
		if ip.Is4() {
			a4 := ip.As4()
			buf := make([]byte, 0, 3+4+2)
			buf = append(buf, ProtoVersion, CmdTCP, AtypIPv4)
			buf = append(buf, a4[:]...)
			buf = binary.BigEndian.AppendUint16(buf, port)
			return buf, nil
		}
		a16 := ip.As16()
		buf := make([]byte, 0, 3+16+2)
		buf = append(buf, ProtoVersion, CmdTCP, AtypIPv6)
		buf = append(buf, a16[:]...)
		buf = binary.BigEndian.AppendUint16(buf, port)
		return buf, nil
	}
	return encodeDomainTCPRequest(host, port)
}

func encodeDomainTCPRequest(domain string, port uint16) ([]byte, error) {
	if len(domain) == 0 || len(domain) > maxDomainLen {
		return nil, fmt.Errorf("exit: invalid domain length %d", len(domain))
	}
	buf := make([]byte, 0, 4+len(domain)+2)
	buf = append(buf, ProtoVersion, CmdTCP, AtypDomain, byte(len(domain)))
	buf = append(buf, domain...)
	buf = binary.BigEndian.AppendUint16(buf, port)
	return buf, nil
}

// ReadTCPRequest reads [Ver=1][Cmd=TCP][ATYP][Addr][Port] from r.
func ReadTCPRequest(r io.Reader) (TargetAddr, error) {
	var hdr [3]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return TargetAddr{}, err
	}
	if hdr[0] != ProtoVersion || hdr[1] != CmdTCP {
		return TargetAddr{}, ErrUnsupported
	}
	t := TargetAddr{ATYP: hdr[2]}
	switch hdr[2] {
	case AtypIPv4:
		var raw [4]byte
		if _, err := io.ReadFull(r, raw[:]); err != nil {
			return TargetAddr{}, err
		}
		t.IP = netip.AddrFrom4(raw)
	case AtypIPv6:
		var raw [16]byte
		if _, err := io.ReadFull(r, raw[:]); err != nil {
			return TargetAddr{}, err
		}
		t.IP = netip.AddrFrom16(raw)
	case AtypDomain:
		var lb [1]byte
		if _, err := io.ReadFull(r, lb[:]); err != nil {
			return TargetAddr{}, err
		}
		if lb[0] == 0 {
			return TargetAddr{}, ErrAddrNotAllowed
		}
		dom := make([]byte, lb[0])
		if _, err := io.ReadFull(r, dom); err != nil {
			return TargetAddr{}, err
		}
		t.Domain = string(dom)
	default:
		return TargetAddr{}, ErrUnsupported
	}
	var pb [2]byte
	if _, err := io.ReadFull(r, pb[:]); err != nil {
		return TargetAddr{}, err
	}
	t.Port = binary.BigEndian.Uint16(pb[:])
	return t, nil
}
