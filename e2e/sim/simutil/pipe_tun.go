//go:build !windows

package simutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	wgtun "golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"tunn.sh/internal/tun"
)

// PipeTUN is an in-memory wireguard-go tun.Device bridged to a gVisor
// channel.Endpoint so tests can drive a real tun.Engine without OS utun
// privileges. When onInbound is non-nil, it is invoked on every packet read by
// tun.Engine.
type PipeTUN struct {
	rxCh      chan []byte
	txCh      chan []byte
	events    chan wgtun.Event
	mtu       int
	name      string
	onInbound func([]byte)
	closeOnce sync.Once
	closed    chan struct{}
}

// NewPipeTUN creates an in-memory PipeTUN with the given MTU, device name, and
// optional inbound packet hook.
func NewPipeTUN(mtu int, name string, onInbound func([]byte)) *PipeTUN {
	if name == "" {
		name = "pipe-tun"
	}
	return &PipeTUN{
		rxCh:      make(chan []byte, 256),
		txCh:      make(chan []byte, 256),
		events:    make(chan wgtun.Event, 1),
		mtu:       mtu,
		name:      name,
		onInbound: onInbound,
		closed:    make(chan struct{}),
	}
}

func (p *PipeTUN) File() *os.File { return nil }

func (p *PipeTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case <-p.closed:
		return 0, os.ErrClosed
	case pkt := <-p.rxCh:
		if p.onInbound != nil {
			p.onInbound(pkt)
		}
		n := copy(bufs[0][offset:], pkt)
		sizes[0] = n
		return 1, nil
	}
}

func (p *PipeTUN) Write(bufs [][]byte, offset int) (int, error) {
	written := 0
	for _, b := range bufs {
		if offset > len(b) {
			continue
		}
		cp := make([]byte, len(b)-offset)
		copy(cp, b[offset:])
		select {
		case <-p.closed:
			return written, os.ErrClosed
		case p.txCh <- cp:
			written++
		}
	}
	return written, nil
}

func (p *PipeTUN) MTU() (int, error)          { return p.mtu, nil }
func (p *PipeTUN) Name() (string, error)      { return p.name, nil }
func (p *PipeTUN) Events() <-chan wgtun.Event { return p.events }
func (p *PipeTUN) BatchSize() int             { return 1 }

func (p *PipeTUN) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)
		close(p.events)
	})
	return nil
}

// TUNClientStack wraps a client-side gVisor stack wired to a PipeTUN feeding
// tun.Engine.
type TUNClientStack struct {
	stack     *stack.Stack
	ep        *channel.Endpoint
	dev       *PipeTUN
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// NewTUNClientStack creates and starts a dual-stack gVisor client bridged to dev.
func NewTUNClientStack(t testing.TB, dev *PipeTUN, mtu int) *TUNClientStack {
	t.Helper()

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
		},
	})

	ep := channel.New(256, uint32(mtu), "")
	if err := s.CreateNIC(1, ep); err != nil {
		s.Close()
		t.Fatalf("client CreateNIC: %s", err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: netip.MustParsePrefix("10.0.0.2/24"),
	}, stack.AddressProperties{}); err != nil {
		s.Close()
		t.Fatalf("client AddProtocolAddress v4: %s", err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv6.ProtocolNumber,
		AddressWithPrefix: netip.MustParsePrefix("fd00::2/64"),
	}, stack.AddressProperties{}); err != nil {
		s.Close()
		t.Fatalf("client AddProtocolAddress v6: %s", err)
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: 1},
		{Destination: header.IPv6EmptySubnet, NIC: 1},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cs := &TUNClientStack{
		stack:  s,
		ep:     ep,
		dev:    dev,
		cancel: cancel,
	}

	// Client stack -> tun.Engine
	cs.wg.Add(1)
	go func() {
		defer cs.wg.Done()
		for {
			pkt := ep.ReadContext(ctx)
			if pkt == nil {
				return
			}
			raw := make([]byte, 0, pkt.Size())
			for _, slice := range pkt.AsSlices() {
				raw = append(raw, slice...)
			}
			pkt.DecRef()
			if len(raw) == 0 {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-dev.closed:
				return
			case dev.rxCh <- raw:
			}
		}
	}()

	// tun.Engine -> Client stack
	cs.wg.Add(1)
	go func() {
		defer cs.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-dev.closed:
				return
			case raw := <-dev.txCh:
				if len(raw) == 0 {
					continue
				}
				var proto tcpip.NetworkProtocolNumber
				switch header.IPVersion(raw) {
				case header.IPv4Version:
					proto = header.IPv4ProtocolNumber
				case header.IPv6Version:
					proto = header.IPv6ProtocolNumber
				default:
					continue
				}
				pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
					Payload: buffer.MakeWithData(raw),
				})
				ep.InjectInbound(proto, pkt)
				pkt.DecRef()
			}
		}
	}()

	return cs
}

func (cs *TUNClientStack) Close() {
	cs.closeOnce.Do(func() {
		cs.cancel()
		cs.ep.Close()
		cs.stack.Close()
		cs.stack.Wait()
		_ = cs.dev.Close()
		cs.wg.Wait()
	})
}

func (cs *TUNClientStack) DialTCP(ctx context.Context, ip netip.Addr, port uint16) (*gonet.TCPConn, error) {
	addr := tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(ip.AsSlice()),
		Port: port,
	}
	proto := ipv4.ProtocolNumber
	if ip.Is6() {
		proto = ipv6.ProtocolNumber
	}
	return gonet.DialContextTCP(ctx, cs.stack, addr, proto)
}

func (cs *TUNClientStack) DialUDP(ip netip.Addr, port uint16) (*gonet.UDPConn, error) {
	raddr := &tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(ip.AsSlice()),
		Port: port,
	}
	proto := ipv4.ProtocolNumber
	if ip.Is6() {
		proto = ipv6.ProtocolNumber
	}
	return gonet.DialUDP(cs.stack, nil, raddr, proto)
}

func (cs *TUNClientStack) QueryDNSRaw(ctx context.Context, domain string, qtype dnsmessage.Type) (dnsmessage.Message, error) {
	conn, err := cs.DialUDP(tun.DefaultDNSAddr, 53)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	defer conn.Close()
	dl := proxyDeadline(ctx, 5*time.Second)

	name := domain
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	dnsName, err := dnsmessage.NewName(name)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               0x5151,
		RecursionDesired: true,
	})
	if err := b.StartQuestions(); err != nil {
		return dnsmessage.Message{}, err
	}
	if err := b.Question(dnsmessage.Question{
		Name:  dnsName,
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		return dnsmessage.Message{}, err
	}
	raw, err := b.Finish()
	if err != nil {
		return dnsmessage.Message{}, err
	}

	const attemptTimeout = 500 * time.Millisecond
	buf := make([]byte, 4096)
	for {
		now := time.Now()
		if !now.Before(dl) {
			if ctx.Err() != nil {
				return dnsmessage.Message{}, ctx.Err()
			}
			return dnsmessage.Message{}, context.DeadlineExceeded
		}
		attemptDL := now.Add(attemptTimeout)
		if dl.Before(attemptDL) {
			attemptDL = dl
		}
		_ = conn.SetDeadline(attemptDL)
		if _, err := conn.Write(raw); err != nil {
			var netErr net.Error
			if ctx.Err() == nil && errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(dl) {
				continue
			}
			return dnsmessage.Message{}, err
		}
		n, err := conn.Read(buf)
		if err == nil {
			var msg dnsmessage.Message
			if err := msg.Unpack(buf[:n]); err != nil {
				return dnsmessage.Message{}, err
			}
			return msg, nil
		}
		var netErr net.Error
		if ctx.Err() == nil && errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(dl) {
			continue
		}
		return dnsmessage.Message{}, err
	}
}

func (cs *TUNClientStack) QueryDNSA(ctx context.Context, domain string) (netip.Addr, error) {
	msg, err := cs.QueryDNSRaw(ctx, domain, dnsmessage.TypeA)
	if err != nil {
		return netip.Addr{}, err
	}
	if len(msg.Answers) == 0 {
		return netip.Addr{}, fmt.Errorf("DNS A for %q: 0 answers (rcode=%v)", domain, msg.Header.RCode)
	}
	a, ok := msg.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		return netip.Addr{}, fmt.Errorf("DNS A for %q: unexpected %T", domain, msg.Answers[0].Body)
	}
	return netip.AddrFrom4(a.A), nil
}

func (cs *TUNClientStack) QueryDNSAWithRCode(ctx context.Context, domain string) (netip.Addr, dnsmessage.RCode, error) {
	msg, err := cs.QueryDNSRaw(ctx, domain, dnsmessage.TypeA)
	if err != nil {
		return netip.Addr{}, 0, err
	}
	if len(msg.Answers) == 0 {
		return netip.Addr{}, msg.Header.RCode, nil
	}
	a, ok := msg.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		return netip.Addr{}, msg.Header.RCode, fmt.Errorf("DNS A for %q: unexpected %T", domain, msg.Answers[0].Body)
	}
	return netip.AddrFrom4(a.A), msg.Header.RCode, nil
}

func (cs *TUNClientStack) QueryDNSAAAA(ctx context.Context, domain string) (netip.Addr, error) {
	msg, err := cs.QueryDNSRaw(ctx, domain, dnsmessage.TypeAAAA)
	if err != nil {
		return netip.Addr{}, err
	}
	if len(msg.Answers) == 0 {
		return netip.Addr{}, fmt.Errorf("DNS AAAA for %q: 0 answers (rcode=%v)", domain, msg.Header.RCode)
	}
	aaaa, ok := msg.Answers[0].Body.(*dnsmessage.AAAAResource)
	if !ok {
		return netip.Addr{}, fmt.Errorf("DNS AAAA for %q: unexpected %T", domain, msg.Answers[0].Body)
	}
	return netip.AddrFrom16(aaaa.AAAA), nil
}
