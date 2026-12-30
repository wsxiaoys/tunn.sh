package tun

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// tunPacketOffset leaves leading headroom required by wireguard-go's utun/TUN
// backends (e.g. 4-byte PI header on Darwin/iOS, virtio-net header on Linux).
const tunPacketOffset = 16

const defaultWriteBufCap = tunPacketOffset + 4096 + 64

// maxRetainedWriteScratchCap bounds the slice capacity retained on
// tunLinkEndpoint between WritePackets calls so a traffic burst never pins
// iOS PacketTunnel RSS.
const maxRetainedWriteScratchCap = 64

var writeBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, defaultWriteBufCap)
		return &b
	},
}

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
	return openTUNFromFD(fd, mtu)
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

	writeMu     sync.Mutex
	writeBufs   [][]byte
	writePooled []*[]byte
	closed      atomic.Bool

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

func (e *tunLinkEndpoint) resetWriteScratchLocked() {
	for _, bp := range e.writePooled {
		if bp != nil {
			writeBufPool.Put(bp)
		}
	}
	clear(e.writeBufs)
	clear(e.writePooled)
	if cap(e.writeBufs) > maxRetainedWriteScratchCap {
		e.writeBufs = nil
	} else {
		e.writeBufs = e.writeBufs[:0]
	}
	if cap(e.writePooled) > maxRetainedWriteScratchCap {
		e.writePooled = nil
	} else {
		e.writePooled = e.writePooled[:0]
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

	e.writeMu.Lock()
	if e.closed.Load() {
		e.writeMu.Unlock()
		return 0, &tcpip.ErrClosedForSend{}
	}

	e.writeBufs = e.writeBufs[:0]
	e.writePooled = e.writePooled[:0]

	for _, pkt := range pkts.AsSlice() {
		sz := pkt.Size()
		if sz == 0 {
			continue
		}
		need := tunPacketOffset + sz
		var buf []byte
		if need <= defaultWriteBufCap {
			bp := writeBufPool.Get().(*[]byte)
			buf = (*bp)[:need]
			e.writePooled = append(e.writePooled, bp)
		} else {
			buf = make([]byte, need)
		}
		off := tunPacketOffset
		vl, skip := pkt.AsViewList()
		rem := sz
		for v := vl.Front(); v != nil && rem > 0; v = v.Next() {
			s := v.AsSlice()
			if skip >= len(s) {
				skip -= len(s)
				continue
			}
			if skip > 0 {
				s = s[skip:]
				skip = 0
			}
			if len(s) > rem {
				s = s[:rem]
			}
			off += copy(buf[off:], s)
			rem -= len(s)
		}
		if off > tunPacketOffset {
			e.writeBufs = append(e.writeBufs, buf[:off])
		}
	}
	if len(e.writeBufs) == 0 {
		e.resetWriteScratchLocked()
		e.writeMu.Unlock()
		return count, nil
	}

	written, err := e.writeWithENOBUFSRetry(e.writeBufs)
	var writtenBytes uint64
	if e.txBytes != nil && written > 0 {
		for i := 0; i < written && i < len(e.writeBufs); i++ {
			if n := len(e.writeBufs[i]) - tunPacketOffset; n > 0 {
				writtenBytes += uint64(n)
			}
		}
	}
	e.resetWriteScratchLocked()
	e.writeMu.Unlock()
	if e.txBytes != nil && writtenBytes > 0 {
		e.txBytes.Add(writtenBytes)
	}
	if err != nil {
		return written, &tcpip.ErrClosedForSend{}
	}
	return count, nil
}

// writeWithENOBUFSRetry writes bufs to e.dev while tolerating transient
// Darwin/iOS utun ENOBUFS backpressure without signaling ErrClosedForSend to
// gVisor's NIC. Caller must hold e.writeMu.
func (e *tunLinkEndpoint) writeWithENOBUFSRetry(bufs [][]byte) (int, error) {
	rem := bufs
	totalWritten := 0
	backoffs := [...]time.Duration{0, 50 * time.Microsecond, 150 * time.Microsecond, 500 * time.Microsecond}
	for attempt := 0; ; attempt++ {
		n, err := e.dev.Write(rem, tunPacketOffset)
		totalWritten += n
		if err == nil {
			return totalWritten, nil
		}
		if !errors.Is(err, syscall.ENOBUFS) {
			return totalWritten, err
		}
		if n > 0 && n < len(rem) {
			rem = rem[n:]
		}
		if attempt >= len(backoffs) || e.closed.Load() {
			// Transient queue pressure: drop remaining packets silently rather
			// than reporting ErrClosedForSend to gVisor.
			return totalWritten, nil
		}
		if d := backoffs[attempt]; d == 0 {
			runtime.Gosched()
		} else {
			time.Sleep(d)
		}
	}
}

func (e *tunLinkEndpoint) isStarted() bool {
	e.mu.RLock()
	started := e.started
	e.mu.RUnlock()
	return started
}

func (e *tunLinkEndpoint) Close() {
	e.closeEndpoint(true)
}

func (e *tunLinkEndpoint) closeEndpoint(closeDev bool) {
	var onClose func()
	e.closeOnce.Do(func() {
		e.closed.Store(true)
		if closeDev {
			_ = e.dev.Close()
		}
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
	return stack.CapabilityRXChecksumOffload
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
