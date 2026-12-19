package tun

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// tunPacketOffset leaves leading headroom required by wireguard-go's utun/TUN
// backends (e.g. 4-byte PI header on Darwin/iOS, virtio-net header on Linux).
const tunPacketOffset = 16

// OpenTUNFromFD wraps an existing OS TUN file descriptor (e.g. from iOS
// NEPacketTunnelProvider or Android VpnService) as a wireguard-go tun.Device.
// Ownership of fd (> 0) transfers unconditionally to OpenTUNFromFD: if
// wrapping fails, the underlying file descriptor is closed before returning.
func OpenTUNFromFD(fd int, mtu int) (tun.Device, error) {
	if fd <= 0 {
		return nil, fmt.Errorf("tun: invalid file descriptor %d", fd)
	}
	if mtu <= 0 {
		mtu = DefaultMTU
	}
	f := os.NewFile(uintptr(fd), "tun")
	if f == nil {
		return nil, fmt.Errorf("tun: os.NewFile failed for fd %d", fd)
	}
	dev, err := tun.CreateTUNFromFile(f, mtu)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("tun: CreateTUNFromFile: %w", err)
	}
	return dev, nil
}

// tunLinkEndpoint is a lightweight gVisor stack.LinkEndpoint that bridges a
// wireguard-go tun.Device directly to gVisor's network stack using batch
// Read/Write without intermediate channel queues.
type tunLinkEndpoint struct {
	dev     tun.Device
	mtu     atomic.Uint32
	rxBytes *atomic.Uint64
	txBytes *atomic.Uint64

	mu            sync.RWMutex
	dispatcher    stack.NetworkDispatcher
	started       bool
	onCloseAction func()
	linkAddr      tcpip.LinkAddress

	writeMu sync.Mutex
	closed  atomic.Bool

	closeOnce sync.Once
	wg        sync.WaitGroup
}

func newTUNLinkEndpoint(dev tun.Device, mtu int, rxBytes, txBytes *atomic.Uint64) *tunLinkEndpoint {
	if mtu <= 0 {
		mtu = DefaultMTU
	}
	ep := &tunLinkEndpoint{
		dev:     dev,
		rxBytes: rxBytes,
		txBytes: txBytes,
	}
	ep.mtu.Store(uint32(mtu))
	return ep
}

func (e *tunLinkEndpoint) Attach(dispatcher stack.NetworkDispatcher) {
	e.mu.Lock()
	if dispatcher == nil {
		e.dispatcher = nil
		e.mu.Unlock()
		return
	}
	e.dispatcher = dispatcher
	shouldStart := !e.started && !e.closed.Load()
	if shouldStart {
		e.started = true
	}
	e.mu.Unlock()

	if shouldStart {
		e.wg.Add(1)
		go e.readLoop()
	}
}

func (e *tunLinkEndpoint) IsAttached() bool {
	e.mu.RLock()
	attached := e.dispatcher != nil
	e.mu.RUnlock()
	return attached
}

func (e *tunLinkEndpoint) readLoop() {
	defer e.wg.Done()

	batchSize := e.dev.BatchSize()
	if batchSize < 1 {
		batchSize = 1
	}
	mtu := int(e.mtu.Load())
	if mtu < DefaultMTU {
		mtu = DefaultMTU
	}
	bufLen := tunPacketOffset + mtu + 64
	if bufLen < 2048 {
		bufLen = 2048
	}

	bufs := make([][]byte, batchSize)
	for i := range bufs {
		bufs[i] = make([]byte, bufLen)
	}
	sizes := make([]int, batchSize)

	for {
		n, err := e.dev.Read(bufs, sizes, tunPacketOffset)
		for i := 0; i < n; i++ {
			sz := sizes[i]
			if sz <= 0 || tunPacketOffset+sz > len(bufs[i]) {
				continue
			}
			raw := bufs[i][tunPacketOffset : tunPacketOffset+sz]
			var proto tcpip.NetworkProtocolNumber
			switch header.IPVersion(raw) {
			case header.IPv4Version:
				proto = header.IPv4ProtocolNumber
			case header.IPv6Version:
				proto = header.IPv6ProtocolNumber
			default:
				continue
			}

			if e.rxBytes != nil {
				e.rxBytes.Add(uint64(sz))
			}

			e.mu.RLock()
			disp := e.dispatcher
			e.mu.RUnlock()
			if disp == nil {
				continue
			}

			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
				Payload: buffer.MakeWithData(raw),
			})
			disp.DeliverNetworkPacket(proto, pkt)
			pkt.DecRef()
		}
		if err != nil {
			if e.closed.Load() || errors.Is(err, os.ErrClosed) {
				return
			}
			return
		}
		if e.closed.Load() {
			return
		}
	}
}

func (e *tunLinkEndpoint) WritePackets(pkts stack.PacketBufferList) (int, tcpip.Error) {
	if e.closed.Load() {
		return 0, &tcpip.ErrClosedForSend{}
	}
	count := pkts.Len()
	if count == 0 {
		return 0, nil
	}

	bufs := make([][]byte, 0, count)
	var totalBytes uint64
	for _, pkt := range pkts.AsSlice() {
		view := pkt.ToView()
		sz := view.Size()
		if sz == 0 {
			view.Release()
			continue
		}
		buf := make([]byte, tunPacketOffset+sz)
		n, _ := view.Read(buf[tunPacketOffset:])
		view.Release()
		if n > 0 {
			bufs = append(bufs, buf[:tunPacketOffset+n])
			totalBytes += uint64(n)
		}
	}
	if len(bufs) == 0 {
		return count, nil
	}

	e.writeMu.Lock()
	if e.closed.Load() {
		e.writeMu.Unlock()
		return 0, &tcpip.ErrClosedForSend{}
	}
	written, err := e.dev.Write(bufs, tunPacketOffset)
	e.writeMu.Unlock()
	if err != nil {
		return written, &tcpip.ErrClosedForSend{}
	}
	if e.txBytes != nil {
		e.txBytes.Add(totalBytes)
	}
	return count, nil
}

func (e *tunLinkEndpoint) Close() {
	var onClose func()
	e.closeOnce.Do(func() {
		e.closed.Store(true)
		_ = e.dev.Close()
		e.mu.RLock()
		onClose = e.onCloseAction
		e.mu.RUnlock()
	})
	if onClose != nil {
		onClose()
	}
}

func (e *tunLinkEndpoint) Wait() {
	e.wg.Wait()
}

func (e *tunLinkEndpoint) MTU() uint32 {
	return e.mtu.Load()
}

func (e *tunLinkEndpoint) SetMTU(mtu uint32) {
	e.mtu.Store(mtu)
}

func (e *tunLinkEndpoint) MaxHeaderLength() uint16 {
	return 0
}

func (e *tunLinkEndpoint) LinkAddress() tcpip.LinkAddress {
	e.mu.RLock()
	addr := e.linkAddr
	e.mu.RUnlock()
	return addr
}

func (e *tunLinkEndpoint) SetLinkAddress(addr tcpip.LinkAddress) {
	e.mu.Lock()
	e.linkAddr = addr
	e.mu.Unlock()
}

func (e *tunLinkEndpoint) Capabilities() stack.LinkEndpointCapabilities {
	return stack.CapabilityNone
}

func (e *tunLinkEndpoint) ARPHardwareType() header.ARPHardwareType {
	return header.ARPHardwareNone
}

func (e *tunLinkEndpoint) AddHeader(*stack.PacketBuffer) {}

func (e *tunLinkEndpoint) ParseHeader(*stack.PacketBuffer) bool {
	return true
}

func (e *tunLinkEndpoint) SetOnCloseAction(action func()) {
	e.mu.Lock()
	e.onCloseAction = action
	e.mu.Unlock()
}
