package portmap

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"time"
)

const (
	natpmpVersion        = 0
	natpmpOpExternalAddr = 0
	natpmpOpMapUDP       = 1
	natpmpRespBit        = 0x80

	natpmpExtRespLen    = 12
	natpmpMapReqLen     = 12
	natpmpMapRespLen    = 16
	natpmpRetryInterval = 200 * time.Millisecond
)

func encodeNATPMPExternalAddrRequest() []byte {
	return []byte{natpmpVersion, natpmpOpExternalAddr}
}

func decodeNATPMPExternalAddrResponse(resp []byte) (netip.Addr, error) {
	if len(resp) < natpmpExtRespLen {
		return netip.Addr{}, errors.New("portmap: truncated nat-pmp external addr response")
	}
	if resp[0] != natpmpVersion || resp[1] != natpmpRespBit|natpmpOpExternalAddr {
		return netip.Addr{}, errors.New("portmap: invalid nat-pmp external addr header")
	}
	code := binary.BigEndian.Uint16(resp[2:4])
	if code != 0 {
		return netip.Addr{}, fmt.Errorf("portmap: nat-pmp external addr error %d", code)
	}
	ip := netip.AddrFrom4([4]byte(resp[8:12]))
	if !isPublicIPv4(ip) {
		return netip.Addr{}, errors.New("portmap: nat-pmp returned non-public external address")
	}
	return ip, nil
}

func encodeNATPMPMapUDPRequest(internalPort, suggestedPort uint16, lifetimeSec uint32) []byte {
	buf := make([]byte, natpmpMapReqLen)
	buf[0] = natpmpVersion
	buf[1] = natpmpOpMapUDP
	// bytes 2..3 reserved (0)
	binary.BigEndian.PutUint16(buf[4:6], internalPort)
	binary.BigEndian.PutUint16(buf[6:8], suggestedPort)
	binary.BigEndian.PutUint32(buf[8:12], lifetimeSec)
	return buf
}

func decodeNATPMPMapUDPResponse(resp []byte, wantInternalPort uint16) (extPort uint16, lifetime time.Duration, err error) {
	if len(resp) < natpmpMapRespLen {
		return 0, 0, errors.New("portmap: truncated nat-pmp map response")
	}
	if resp[0] != natpmpVersion || resp[1] != natpmpRespBit|natpmpOpMapUDP {
		return 0, 0, errors.New("portmap: invalid nat-pmp map header")
	}
	code := binary.BigEndian.Uint16(resp[2:4])
	if code != 0 {
		return 0, 0, fmt.Errorf("portmap: nat-pmp map error %d", code)
	}
	if binary.BigEndian.Uint16(resp[8:10]) != wantInternalPort {
		return 0, 0, errors.New("portmap: nat-pmp internal port mismatch")
	}
	extPort = binary.BigEndian.Uint16(resp[10:12])
	if extPort == 0 {
		return 0, 0, errors.New("portmap: nat-pmp returned port 0")
	}
	lifetimeSec := binary.BigEndian.Uint32(resp[12:16])
	if lifetimeSec == 0 {
		return 0, 0, errors.New("portmap: nat-pmp returned zero lifetime")
	}
	return extPort, time.Duration(lifetimeSec) * time.Second, nil
}

func (c *Client) mapNATPMP(ctx context.Context, gw netip.Addr, prevExt netip.AddrPort) (Mapping, error) {
	target := c.pcpTarget(gw)

	// Step 1: discover external IPv4 address first so we don't install a
	// mapping on a double-NAT / CGNAT gateway with a non-public WAN IP.
	extResp, err := udpExchange(ctx, target, encodeNATPMPExternalAddrRequest(), natpmpRetryInterval)
	if err != nil {
		return Mapping{}, err
	}
	extIP, err := decodeNATPMPExternalAddrResponse(extResp)
	if err != nil {
		return Mapping{}, err
	}

	// Step 2: request UDP port mapping.
	sugPort := c.cfg.Port
	if prevExt.IsValid() && prevExt.Port() != 0 {
		sugPort = prevExt.Port()
	}
	lifetimeSec := uint32(max(1, int64(c.cfg.Lifetime/time.Second)))
	mapReq := encodeNATPMPMapUDPRequest(c.cfg.Port, sugPort, lifetimeSec)
	mapResp, err := udpExchange(ctx, target, mapReq, natpmpRetryInterval)
	if err != nil {
		return Mapping{}, err
	}
	extPort, lifetime, err := decodeNATPMPMapUDPResponse(mapResp, c.cfg.Port)
	if err != nil {
		return Mapping{}, err
	}
	return Mapping{
		External: netip.AddrPortFrom(extIP, extPort),
		Internal: c.cfg.Port,
		Lifetime: lifetime,
		Protocol: ProtocolNATPMP,
	}, nil
}

func (c *Client) deleteNATPMP(ctx context.Context, gw netip.Addr) error {
	req := encodeNATPMPMapUDPRequest(c.cfg.Port, 0, 0)
	_, err := udpExchange(ctx, c.pcpTarget(gw), req, natpmpRetryInterval)
	return err
}
