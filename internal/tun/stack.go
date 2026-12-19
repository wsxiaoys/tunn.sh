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
			tcp.NewProtocol,
			udp.NewProtocol,
			icmp.NewProtocol4,
			icmp.NewProtocol6,
		},
	})

	// Conservative TCP send/receive buffer sizing for mobile memory ceilings
	// (e.g. iOS Network Extension 50 MB limit).
	rcvBuf := e.cfg.TCPReceiveBufferSize
	rcvRange := tcpip.TCPReceiveBufferSizeRangeOption{
		Min:     4 << 10,
		Default: rcvBuf,
		Max:     rcvBuf * 2,
	}
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &rcvRange); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: set TCP receive buffer range: %s", err)
	}

	sndBuf := e.cfg.TCPSendBufferSize
	sndRange := tcpip.TCPSendBufferSizeRangeOption{
		Min:     4 << 10,
		Default: sndBuf,
		Max:     sndBuf * 2,
	}
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &sndRange); err != nil {
		s.Close()
		return nil, fmt.Errorf("tun: set TCP send buffer range: %s", err)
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

	udpFwd := udp.NewForwarder(s, e.handleUDP)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpFwd.HandlePacket)

	return s, nil
}
