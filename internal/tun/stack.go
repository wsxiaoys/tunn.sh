package tun

import (
	"fmt"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const defaultNICID tcpip.NICID = 1

func (e *Engine) buildStack(ep stack.LinkEndpoint) (*stack.Stack, error) {
	s := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocolWithOptions(ipv4.Options{
				AllowExternalLoopbackTraffic: true,
			}),
			ipv6.NewProtocolWithOptions(ipv6.Options{
				AllowExternalLoopbackTraffic: true,
			}),
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocolCUBIC,
			udp.NewProtocol,
			icmp.NewProtocol4,
			icmp.NewProtocol6,
		},
	})

	// Balanced TCP send/receive buffer sizing with auto-tuning for mobile
	// memory ceilings (e.g. iOS Network Extension 50 MB limit): idle flows stay
	// small while active bulk transfers can grow up to the configured max.
	rcvBuf := e.cfg.TCPReceiveBufferSize
	rcvMax := e.cfg.TCPReceiveBufferMaxSize
	if rcvMax <= 0 {
		rcvMax = rcvBuf * 8
		if rcvMax < 2<<20 {
			rcvMax = 2 << 20
		}
	} else if rcvMax < rcvBuf {
		rcvMax = rcvBuf
	}
	rcvRange := tcpip.TCPReceiveBufferSizeRangeOption{
		Min:     4 << 10,
		Default: rcvBuf,
		Max:     rcvMax,
	}
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &rcvRange); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: set TCP receive buffer range: %s", err)
	}

	sndBuf := e.cfg.TCPSendBufferSize
	sndMax := e.cfg.TCPSendBufferMaxSize
	if sndMax <= 0 {
		sndMax = sndBuf * 8
		if sndMax < 2<<20 {
			sndMax = 2 << 20
		}
	} else if sndMax < sndBuf {
		sndMax = sndBuf
	}
	sndRange := tcpip.TCPSendBufferSizeRangeOption{
		Min:     4 << 10,
		Default: sndBuf,
		Max:     sndMax,
	}
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &sndRange); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: set TCP send buffer range: %s", err)
	}

	moderate := tcpip.TCPModerateReceiveBufferOption(true)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &moderate); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: enable TCP receive buffer moderation: %s", err)
	}

	sack := tcpip.TCPSACKEnabled(true)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &sack); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: enable TCP SACK: %s", err)
	}

	if err := s.CreateNIC(defaultNICID, ep); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: create NIC: %s", err)
	}
	if err := s.SetPromiscuousMode(defaultNICID, true); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: enable promiscuous mode: %s", err)
	}
	if err := s.SetSpoofing(defaultNICID, true); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: enable spoofing: %s", err)
	}

	s.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: defaultNICID},
		{Destination: header.IPv6EmptySubnet, NIC: defaultNICID},
	})

	tcpFwd := tcp.NewForwarder(s, rcvBuf, e.cfg.MaxInFlightTCP, e.handleTCP)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpFwd.HandlePacket)

	s.SetTransportProtocolHandler(udp.ProtocolNumber, e.handleUDPPacket)

	return s, nil
}
