package portmap

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"
)

const (
	pcpVersion     = 2
	pcpOpcodeMap   = 1
	pcpResponseBit = 0x80
	pcpProtoUDP    = 17

	pcpResultSuccess      = 0
	pcpResultUnsuppVer    = 1
	pcpHeaderLen          = 24
	pcpMapRequestLen      = 60
	pcpMapResponseMinLen  = 60
	pcpUDPAttemptInterval = 250 * time.Millisecond
)

var (
	// errPCPVersionMismatch indicates the server rejected PCP v2 (typically a
	// NAT-PMP v0 server replying with version 0 / UNSUPP_VERSION).
	errPCPVersionMismatch   = errors.New("portmap: pcp version unsupported")
	errPCPInvalidResponse   = errors.New("portmap: invalid pcp response")
	errPCPNonPublicExternal = errors.New("portmap: pcp returned non-public external address")
)

func encodePCPMapRequest(localIP netip.Addr, internalPort, suggestedPort uint16, suggestedIP netip.Addr, lifetimeSec uint32, nonce [12]byte) []byte {
	buf := make([]byte, pcpMapRequestLen)
	buf[0] = pcpVersion
	buf[1] = pcpOpcodeMap
	// bytes 2..3 reserved (0)
	binary.BigEndian.PutUint32(buf[4:8], lifetimeSec)
	client16 := localIP.Unmap().As16()
	copy(buf[8:24], client16[:])

	copy(buf[24:36], nonce[:])
	buf[36] = pcpProtoUDP
	// bytes 37..39 reserved (0)
	binary.BigEndian.PutUint16(buf[40:42], internalPort)
	binary.BigEndian.PutUint16(buf[42:44], suggestedPort)
	var sug16 [16]byte
	if suggestedIP.IsValid() && suggestedIP.Unmap().Is4() {
		sug16 = suggestedIP.Unmap().As16()
	} else {
		sug16 = netip.IPv4Unspecified().As16()
	}
	copy(buf[44:60], sug16[:])
	return buf
}

func decodePCPMapResponse(resp []byte, wantNonce [12]byte, wantInternalPort uint16) (Mapping, error) {
	if len(resp) < 4 {
		return Mapping{}, errPCPInvalidResponse
	}
	ver := resp[0]
	// A NAT-PMP server receiving a PCP v2 request replies with version 0 and
	// result code 1 (UNSUPP_VERSION) in either byte 3 (PCP) or bytes 2..3 (NAT-PMP).
	if ver == 0 {
		return Mapping{}, errPCPVersionMismatch
	}
	if len(resp) < pcpHeaderLen {
		return Mapping{}, errPCPInvalidResponse
	}
	if resp[1]&pcpResponseBit == 0 {
		return Mapping{}, errPCPInvalidResponse
	}
	resultCode := resp[3]
	if resultCode == pcpResultUnsuppVer {
		return Mapping{}, errPCPVersionMismatch
	}
	if ver != pcpVersion {
		return Mapping{}, errPCPVersionMismatch
	}
	if resp[1]&0x7f != pcpOpcodeMap {
		return Mapping{}, errPCPInvalidResponse
	}
	if resultCode != pcpResultSuccess {
		return Mapping{}, fmt.Errorf("portmap: pcp error code %d", resultCode)
	}
	if len(resp) < pcpMapResponseMinLen {
		return Mapping{}, errPCPInvalidResponse
	}
	if !bytes.Equal(resp[24:36], wantNonce[:]) {
		return Mapping{}, errPCPInvalidResponse
	}
	if resp[36] != pcpProtoUDP {
		return Mapping{}, errPCPInvalidResponse
	}
	if binary.BigEndian.Uint16(resp[40:42]) != wantInternalPort {
		return Mapping{}, errPCPInvalidResponse
	}
	lifetimeSec := binary.BigEndian.Uint32(resp[4:8])
	if lifetimeSec == 0 {
		return Mapping{}, errors.New("portmap: pcp returned zero lifetime")
	}
	extPort := binary.BigEndian.Uint16(resp[42:44])
	if extPort == 0 {
		return Mapping{}, errPCPInvalidResponse
	}
	extIP := netip.AddrFrom16([16]byte(resp[44:60])).Unmap()
	if !isPublicIPv4(extIP) {
		return Mapping{}, errPCPNonPublicExternal
	}
	return Mapping{
		External: netip.AddrPortFrom(extIP, extPort),
		Internal: wantInternalPort,
		Lifetime: time.Duration(lifetimeSec) * time.Second,
		Protocol: ProtocolPCP,
	}, nil
}

func (c *Client) mapPCP(ctx context.Context, gw, localIP netip.Addr, nonce [12]byte, prevExt netip.AddrPort) (Mapping, error) {
	sugPort := c.cfg.Port
	var sugIP netip.Addr
	if prevExt.IsValid() && prevExt.Port() != 0 {
		sugPort = prevExt.Port()
		sugIP = prevExt.Addr()
	}
	lifetimeSec := uint32(max(1, int64(c.cfg.Lifetime/time.Second)))
	req := encodePCPMapRequest(localIP, c.cfg.Port, sugPort, sugIP, lifetimeSec, nonce)
	resp, err := udpExchange(ctx, c.pcpTarget(gw), req, pcpUDPAttemptInterval)
	if err != nil {
		return Mapping{}, err
	}
	m, err := decodePCPMapResponse(resp, nonce, c.cfg.Port)
	if errors.Is(err, errPCPNonPublicExternal) {
		// The gateway installed a live mapping with a non-public (e.g.
		// double-NAT / CGNAT) external IP; best-effort delete it so we don't
		// leave a dangling entry in the router table.
		dctx, cancel := context.WithTimeout(context.Background(), c.cfg.deleteTimeout)
		_ = c.deletePCP(dctx, gw, localIP, nonce)
		cancel()
		return Mapping{}, err
	}
	return m, err
}

func (c *Client) deletePCP(ctx context.Context, gw, localIP netip.Addr, nonce [12]byte) error {
	req := encodePCPMapRequest(localIP, c.cfg.Port, 0, netip.Addr{}, 0, nonce)
	_, err := udpExchange(ctx, c.pcpTarget(gw), req, pcpUDPAttemptInterval)
	return err
}

// udpExchange sends req to target over a fresh UDPv4 socket and waits for a
// reply from target's IP address, retrying once per retryInterval until ctx
// expires.
func udpExchange(ctx context.Context, target netip.AddrPort, req []byte, retryInterval time.Duration) ([]byte, error) {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetReadDeadline(time.Now())
	})
	defer stopCancel()

	dst := net.UDPAddrFromAddrPort(target)
	wantIP := target.Addr().Unmap()
	buf := make([]byte, 1500)

	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if _, err := conn.WriteToUDP(req, dst); err != nil {
			return nil, err
		}
		wait := retryInterval << attempt
		deadline := time.Now().Add(wait)
		if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(deadline) {
			deadline = ctxDL
		}
		_ = conn.SetReadDeadline(deadline)

		for {
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					break // retry
				}
				return nil, err
			}
			if raddr.AddrPort().Addr().Unmap() != wantIP || raddr.Port != int(target.Port()) {
				continue // ignore packets from unexpected hosts or ports
			}
			out := make([]byte, n)
			copy(out, buf[:n])
			return out, nil
		}
	}
	return nil, context.DeadlineExceeded
}
