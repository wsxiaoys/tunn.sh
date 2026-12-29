package relayssh

import (
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link"
)

// directTCPIP is the direct-tcpip channel payload the relay's handleDirectTCPIP
// decodes (`ssh -W` sends the same struct), addressed at the node's name.
type directTCPIP struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

// openedChannel bundles an OpenChannel result and implements io.Closer so
// setup closes both the channel and its incoming request queue if the caller
// already timed out or cancelled before OpenChannel returned.
type openedChannel struct {
	ch   ssh.Channel
	reqs <-chan *ssh.Request
}

func (o openedChannel) Close() error {
	if o.reqs != nil {
		go ssh.DiscardRequests(o.reqs)
	}
	if o.ch != nil {
		return o.ch.Close()
	}
	return nil
}

type readChunk struct {
	data []byte
	err  error
}

type writeResult struct {
	n   int
	err error
}

const defaultChannelPipeCloseWriteTimeout = 250 * time.Millisecond

type writeReq struct {
	data       []byte
	closeWrite bool
	res        chan writeResult
}

// channelPipe adapts an ssh.Channel (which has a half-close) to duplex and
// enforces SetDeadline via a timer because ssh.Channel has no native deadlines.
//
// Read and Write are decoupled from p.ch via lazily-started background
// goroutines so that Close and SetDeadline unblock callers immediately even
// when the underlying TCP socket is blackholed (where x/crypto/ssh's
// ch.Close() only queues SSH_MSG_CHANNEL_CLOSE and does not wake a blocked
// ch.Read/ch.Write — and ch.Close() itself can block on the dead socket).
// SetDeadline(time.Time{}) disarms the timer so steady-state I/O after the
// resume handshake is unaffected.
type channelPipe struct {
	ch        ssh.Channel
	closeOnce sync.Once
	closedCh  chan struct{}
	onClose   func()

	// Optional clock test seams (default time.Now / time.AfterFunc).
	now               func() time.Time
	afterFunc         func(time.Duration, func()) func() bool
	closeWriteTimeout time.Duration

	dlMu       sync.Mutex
	dlStop     func() bool
	dlGen      uint64
	dlExceeded bool
	closed     bool

	readOnce sync.Once
	readCh   chan readChunk
	readMu   sync.Mutex
	readBuf  []byte
	readErr  error

	writeOnce sync.Once
	writeCh   chan writeReq
	writeDone chan struct{}
	writeErr  error
}

// NewChannelPipe wraps an ssh.Channel in a deadline-capable link.Duplex.
func NewChannelPipe(ch ssh.Channel, onClose func()) link.Duplex {
	return newChannelPipe(ch, onClose)
}

func newChannelPipe(ch ssh.Channel, onClose func()) *channelPipe {
	return &channelPipe{
		ch:        ch,
		closedCh:  make(chan struct{}),
		onClose:   onClose,
		readCh:    make(chan readChunk),
		writeCh:   make(chan writeReq),
		writeDone: make(chan struct{}),
	}
}

func (p *channelPipe) deadlineExceeded() bool {
	p.dlMu.Lock()
	v := p.dlExceeded
	p.dlMu.Unlock()
	return v
}

func (p *channelPipe) closeErr() error {
	if p.deadlineExceeded() {
		return os.ErrDeadlineExceeded
	}
	return net.ErrClosed
}

func (p *channelPipe) finishClose() {
	p.closeOnce.Do(func() {
		close(p.closedCh)
		go func() { _ = p.ch.Close() }()
		if p.onClose != nil {
			p.onClose()
		}
	})
}

func (p *channelPipe) clockNow() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *channelPipe) clockAfterFunc(d time.Duration, f func()) func() bool {
	if p.afterFunc != nil {
		return p.afterFunc(d, f)
	}
	return time.AfterFunc(d, f).Stop
}

func (p *channelPipe) SetDeadline(t time.Time) error {
	p.dlMu.Lock()
	if p.dlStop != nil {
		p.dlStop()
		p.dlStop = nil
	}
	p.dlGen++
	gen := p.dlGen
	if p.closed || t.IsZero() {
		p.dlMu.Unlock()
		return nil
	}
	d := t.Sub(p.clockNow())
	if d <= 0 {
		p.dlExceeded = true
		p.closed = true
		p.dlMu.Unlock()
		p.finishClose()
		return nil
	}
	p.dlStop = p.clockAfterFunc(d, func() {
		p.dlMu.Lock()
		if p.closed || p.dlGen != gen {
			p.dlMu.Unlock()
			return
		}
		p.dlExceeded = true
		p.closed = true
		p.dlStop = nil
		p.dlMu.Unlock()
		p.finishClose()
	})
	p.dlMu.Unlock()
	return nil
}

func (p *channelPipe) readLoop() {
	var buf [32 * 1024]byte
	for {
		n, err := p.ch.Read(buf[:])
		if n > 0 {
			data := append([]byte(nil), buf[:n]...)
			select {
			case p.readCh <- readChunk{data: data}:
			case <-p.closedCh:
				return
			}
		}
		if err != nil {
			select {
			case p.readCh <- readChunk{err: err}:
			case <-p.closedCh:
			}
			return
		}
	}
}

func (p *channelPipe) Read(b []byte) (int, error) {
	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	default:
	}

	p.readMu.Lock()
	defer p.readMu.Unlock()

	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	default:
	}

	if len(p.readBuf) > 0 {
		n := copy(b, p.readBuf)
		p.readBuf = p.readBuf[n:]
		return n, nil
	}
	if p.readErr != nil {
		return 0, p.readErr
	}

	p.readOnce.Do(func() { go p.readLoop() })

	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	case chunk := <-p.readCh:
		if len(chunk.data) > 0 {
			n := copy(b, chunk.data)
			if n < len(chunk.data) {
				p.readBuf = chunk.data[n:]
			}
			if chunk.err != nil {
				p.readErr = chunk.err
			}
			return n, nil
		}
		if chunk.err != nil {
			p.readErr = chunk.err
			select {
			case <-p.closedCh:
				return 0, p.closeErr()
			default:
			}
			return 0, chunk.err
		}
		return 0, nil
	}
}

func (p *channelPipe) writeLoop() {
	defer close(p.writeDone)
	for {
		select {
		case <-p.closedCh:
			return
		case req := <-p.writeCh:
			if req.closeWrite {
				err := p.ch.CloseWrite()
				req.res <- writeResult{err: err}
				continue
			}
			n, err := p.ch.Write(req.data)
			req.res <- writeResult{n: n, err: err}
			if err != nil {
				p.writeErr = err
				return
			}
		}
	}
}

func (p *channelPipe) writeClosedErr() error {
	select {
	case <-p.closedCh:
		return p.closeErr()
	default:
	}
	if p.writeErr != nil {
		return p.writeErr
	}
	return p.closeErr()
}

func (p *channelPipe) Write(b []byte) (int, error) {
	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	default:
	}

	p.writeOnce.Do(func() { go p.writeLoop() })

	data := append([]byte(nil), b...)
	res := make(chan writeResult, 1)
	req := writeReq{data: data, res: res}

	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	case <-p.writeDone:
		return 0, p.writeClosedErr()
	case p.writeCh <- req:
	}

	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	case r := <-res:
		if r.err != nil {
			select {
			case <-p.closedCh:
				return r.n, p.closeErr()
			default:
			}
		}
		return r.n, r.err
	case <-p.writeDone:
		select {
		case r := <-res:
			if r.err != nil {
				select {
				case <-p.closedCh:
					return r.n, p.closeErr()
				default:
				}
			}
			return r.n, r.err
		default:
			return 0, p.writeClosedErr()
		}
	}
}

func (p *channelPipe) effectiveCloseWriteTimeout() time.Duration {
	if p.closeWriteTimeout > 0 {
		return p.closeWriteTimeout
	}
	return defaultChannelPipeCloseWriteTimeout
}

func (p *channelPipe) CloseWrite() error {
	select {
	case <-p.closedCh:
		return p.closeErr()
	default:
	}

	p.writeOnce.Do(func() { go p.writeLoop() })

	timedOut := make(chan struct{})
	stopTimer := p.clockAfterFunc(p.effectiveCloseWriteTimeout(), func() {
		close(timedOut)
	})
	defer stopTimer()

	res := make(chan writeResult, 1)
	req := writeReq{closeWrite: true, res: res}

	select {
	case <-p.closedCh:
		return p.closeErr()
	case <-p.writeDone:
		return p.writeClosedErr()
	case <-timedOut:
		return os.ErrDeadlineExceeded
	case p.writeCh <- req:
	}

	select {
	case <-p.closedCh:
		return p.closeErr()
	case r := <-res:
		if r.err != nil {
			select {
			case <-p.closedCh:
				return p.closeErr()
			default:
			}
		}
		return r.err
	case <-p.writeDone:
		select {
		case r := <-res:
			if r.err != nil {
				select {
				case <-p.closedCh:
					return p.closeErr()
				default:
				}
			}
			return r.err
		default:
			return p.writeClosedErr()
		}
	case <-timedOut:
		return os.ErrDeadlineExceeded
	}
}

func (p *channelPipe) Close() error {
	p.dlMu.Lock()
	p.closed = true
	p.dlGen++
	if p.dlStop != nil {
		p.dlStop()
		p.dlStop = nil
	}
	p.dlMu.Unlock()
	p.finishClose()
	return nil
}
