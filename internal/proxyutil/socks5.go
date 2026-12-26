package proxyutil

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
)

// RFC 1928 §5 SOCKS5 address types.
const (
	SOCKS5AtypIPv4   byte = 0x01
	SOCKS5AtypDomain byte = 0x03
	SOCKS5AtypIPv6   byte = 0x04
)

var (
	// ErrUnsupportedAddrType is returned when a SOCKS5 address carries an ATYP
	// outside IPv4 (0x01), Domain (0x03), and IPv6 (0x04).
	ErrUnsupportedAddrType = errors.New("socks5: unsupported address type")

	// ErrEmptyDomain is returned when a SOCKS5 ATYP=0x03 domain has zero length.
	ErrEmptyDomain = errors.New("socks5: empty domain name")
)

// ReadSOCKS5Addr reads a DST.ADDR of the given RFC 1928 §5 address type from r.
// Unsupported address types return an error wrapping ErrUnsupportedAddrType
// and zero-length domain names return ErrEmptyDomain; underlying I/O errors
// are returned unwrapped so callers can distinguish protocol validation errors
// from connection failures.
func ReadSOCKS5Addr(r io.Reader, atyp byte) (string, error) {
	switch atyp {
	case SOCKS5AtypIPv4:
		var raw [4]byte
		if _, err := io.ReadFull(r, raw[:]); err != nil {
			return "", err
		}
		return netip.AddrFrom4(raw).String(), nil
	case SOCKS5AtypDomain:
		var lb [1]byte
		if _, err := io.ReadFull(r, lb[:]); err != nil {
			return "", err
		}
		if lb[0] == 0 {
			return "", ErrEmptyDomain
		}
		dom := make([]byte, lb[0])
		if _, err := io.ReadFull(r, dom); err != nil {
			return "", err
		}
		return string(dom), nil
	case SOCKS5AtypIPv6:
		var raw [16]byte
		if _, err := io.ReadFull(r, raw[:]); err != nil {
			return "", err
		}
		return netip.AddrFrom16(raw).String(), nil
	default:
		return "", fmt.Errorf("%w: 0x%02x", ErrUnsupportedAddrType, atyp)
	}
}
