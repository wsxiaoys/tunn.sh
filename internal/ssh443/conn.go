package ssh443

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// RFC 6455 opcodes.
const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

// maxFramePayload bounds a single frame's declared length so a malicious or
// corrupt peer cannot make us allocate unbounded memory. WebSocket messages are
// reassembled stream-ward frame by frame, so a larger SSH write to the relay is
// split across messages by the relay, not declared as one giant frame.
const maxFramePayload = 1 << 27 // 128 MiB

// pingIdleInterval is how long a Conn may sit idle before sending a WebSocket
// Ping keepalive frame so stateful middleboxes / corporate proxies do not reap
// quiet SSH sessions. It is a var so tests can shorten it; <= 0 disables pings.
var pingIdleInterval = 45 * time.Second

// Conn is a net.Conn carrying the tunn.sh SSH byte stream over RFC 6455 binary
// frames. Client frames are masked (RFC 6455 §5.3); the relay's are not. Reads
// reassemble fragmented messages, answer Ping with Pong, and treat Close as EOF.
type Conn struct {
	net.Conn
	br *bufio.Reader

	writeMu sync.Mutex // serializes frame writes (a Pong reply vs a data frame)
	readMu  sync.Mutex // serializes Read (frame parse + control replies)
	closed  atomic.Bool
	once    sync.Once

	lastActivity atomic.Int64 // UnixNano of last frame read or written
	stopPing     chan struct{}
	stopPingOnce sync.Once
	pingDone     chan struct{}

	buf []byte // unread bytes of the current binary message
}

func newConn(c net.Conn, br *bufio.Reader) *Conn {
	conn := &Conn{
		Conn:     c,
		br:       br,
		stopPing: make(chan struct{}),
		pingDone: make(chan struct{}),
	}
	conn.lastActivity.Store(time.Now().UnixNano())
	if interval := pingIdleInterval; interval > 0 {
		go conn.keepaliveLoop(interval)
	} else {
		close(conn.pingDone)
	}
	return conn
}

func (c *Conn) stopKeepalive() {
	c.stopPingOnce.Do(func() {
		if c.stopPing != nil {
			close(c.stopPing)
		}
	})
}

func (c *Conn) keepaliveLoop(interval time.Duration) {
	defer close(c.pingDone)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-c.stopPing:
			return
		case <-timer.C:
			if c.closed.Load() {
				return
			}
			idle := time.Since(time.Unix(0, c.lastActivity.Load()))
			if idle < interval {
				timer.Reset(interval - idle)
				continue
			}
			if err := c.writeFrame(opPing, nil); err != nil {
				return
			}
			timer.Reset(interval)
		}
	}
}

// Read returns the next bytes of the SSH byte stream, reading (and reassembling)
// WebSocket messages as needed. A Close frame or a closed transport reports EOF.
func (c *Conn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for len(c.buf) == 0 {
		if c.closed.Load() {
			return 0, io.EOF
		}
		if err := c.nextMessage(); err != nil {
			return 0, err
		}
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

// Write sends p as one masked binary frame.
func (c *Conn) Write(p []byte) (int, error) {
	if err := c.writeFrame(opBinary, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// closeWriteDeadline bounds the best-effort WebSocket Close frame sent during
// teardown so Close() never stalls behind a full or half-open TCP send buffer.
const closeWriteDeadline = 50 * time.Millisecond

// Close sends a close frame (best effort) and closes the transport. It is safe
// to call more than once and races with a blocked Read or Write (which return).
func (c *Conn) Close() error {
	c.closeWith([]byte{0x03, 0xE8}) // 1000 normal
	return nil
}

func (c *Conn) closeWith(code []byte) {
	c.once.Do(func() {
		c.closed.Store(true)
		c.stopKeepalive()
		if c.writeMu.TryLock() {
			_ = c.Conn.SetWriteDeadline(time.Now().Add(closeWriteDeadline))
			_ = c.writeFrameRawLocked(opClose, code)
			c.writeMu.Unlock()
		}
		_ = c.Conn.Close()
	})
}

// nextMessage parses frames until one complete binary message is available in
// c.buf. Control frames are handled inline (Ping -> Pong, Close -> EOF).
func (c *Conn) nextMessage() error {
	var msg []byte
	fragmenting := false
	for {
		f, err := c.readFrameHeader()
		if err != nil {
			return c.readErr(err)
		}
		c.lastActivity.Store(time.Now().UnixNano())
		if f.opcode >= 0x8 { // control frame
			if !f.fin || f.length > 125 {
				return errors.New("ssh443: malformed control frame")
			}
		}
		switch f.opcode {
		case opPing:
			payload, err := c.readPayload(f)
			if err != nil {
				return c.readErr(err)
			}
			if err := c.writeFrame(opPong, payload); err != nil {
				return err
			}
		case opPong:
			if _, err := c.readPayload(f); err != nil {
				return c.readErr(err)
			}
		case opClose:
			payload, _ := c.readPayload(f)
			c.handleClose(payload)
			return io.EOF
		case opBinary, opText:
			if fragmenting {
				return errors.New("ssh443: new data frame during fragmentation")
			}
			payload, err := c.readPayload(f)
			if err != nil {
				return c.readErr(err)
			}
			if f.fin {
				if len(payload) == 0 {
					continue // empty message; keep waiting for bytes
				}
				c.buf = payload
				return nil
			}
			msg = append(msg, payload...)
			fragmenting = true
		case opContinuation:
			if !fragmenting {
				return errors.New("ssh443: continuation without a start frame")
			}
			if int64(len(msg))+f.length > maxFramePayload {
				return fmt.Errorf("ssh443: fragmented message length %d out of range", int64(len(msg))+f.length)
			}
			payload, err := c.readPayload(f)
			if err != nil {
				return c.readErr(err)
			}
			if len(msg)+len(payload) > maxFramePayload {
				return fmt.Errorf("ssh443: fragmented message length %d out of range", len(msg)+len(payload))
			}
			msg = append(msg, payload...)
			if f.fin {
				fragmenting = false
				if len(msg) == 0 {
					continue
				}
				c.buf = msg
				return nil
			}
		default:
			return fmt.Errorf("ssh443: unexpected opcode %#x", f.opcode)
		}
	}
}

// frame is one parsed frame header.
type frame struct {
	fin    bool
	opcode byte
	masked bool
	length int64
}

// readErr maps a transport error after Close to EOF, so an SSH session torn
// down locally sees a clean end rather than "use of closed network connection".
func (c *Conn) readErr(err error) error {
	if err != nil && c.closed.Load() {
		return io.EOF
	}
	return err
}

func (c *Conn) readFrameHeader() (frame, error) {
	var f frame
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return f, err
	}
	f.fin = h[0]&0x80 != 0
	if h[0]&0x70 != 0 {
		return f, errors.New("ssh443: reserved bits set")
	}
	f.opcode = h[0] & 0x0f
	f.masked = h[1]&0x80 != 0
	n := int64(h[1] & 0x7f)
	switch n {
	case 126:
		var e [2]byte
		if _, err := io.ReadFull(c.br, e[:]); err != nil {
			return f, err
		}
		n = int64(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		if _, err := io.ReadFull(c.br, e[:]); err != nil {
			return f, err
		}
		n = int64(binary.BigEndian.Uint64(e[:]))
	}
	if n < 0 || n > maxFramePayload {
		return f, fmt.Errorf("ssh443: frame length %d out of range", n)
	}
	f.length = n
	return f, nil
}

// initialPayloadAlloc bounds the initial buffer allocated per frame before
// payload bytes arrive so a truncated or hostile frame header declaring up to
// maxFramePayload (128 MiB) does not cause an up-front multi-MB allocation.
const initialPayloadAlloc = 64 << 10 // 64 KiB

func (c *Conn) readPayload(f frame) ([]byte, error) {
	var mask [4]byte
	if f.masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return nil, err
		}
	}
	if f.length == 0 {
		return nil, nil
	}
	// Peek 1 byte before allocating so a truncated header immediately followed
	// by EOF fails closed with zero payload allocation.
	if _, err := c.br.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	p := make([]byte, 0, min(f.length, initialPayloadAlloc))
	for int64(len(p)) < f.length {
		if len(p) == cap(p) {
			nextCap := min(int64(cap(p))*2, f.length)
			grown := make([]byte, len(p), nextCap)
			copy(grown, p)
			p = grown
		}
		want := min(int64(cap(p)), f.length)
		n, err := c.br.Read(p[len(p):want])
		p = p[:len(p)+n]
		if err != nil {
			if int64(len(p)) == f.length {
				break
			}
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
	}
	if f.masked {
		for i := range p {
			p[i] ^= mask[i%4]
		}
	}
	c.lastActivity.Store(time.Now().UnixNano())
	return p, nil
}

// handleClose answers the peer's close frame and tears the transport down.
func (c *Conn) handleClose(payload []byte) {
	echo := []byte{0x03, 0xE8} // 1000 normal closure
	if len(payload) >= 2 {
		echo = payload[:2]
	}
	c.closeWith(echo)
}

func (c *Conn) writeFrame(op byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFrameLocked(op, payload)
}

// writeFrameLocked writes one masked frame; the caller holds writeMu.
func (c *Conn) writeFrameLocked(op byte, payload []byte) error {
	if c.closed.Load() {
		return net.ErrClosed
	}
	return c.writeFrameRawLocked(op, payload)
}

// writeFrameRawLocked encodes and writes one masked frame without checking
// c.closed (used by writeFrameLocked and the best-effort Close frame). The
// caller holds writeMu.
func (c *Conn) writeFrameRawLocked(op byte, payload []byte) error {
	n := len(payload)
	var hdr [14]byte
	hdr[0] = 0x80 | op
	i := 2
	switch {
	case n < 126:
		hdr[1] = 0x80 | byte(n)
	case n < 1<<16:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		i = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		i = 10
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(hdr[i:i+4], mask[:])
	i += 4

	out := make([]byte, i+n)
	copy(out, hdr[:i])
	for j := 0; j < n; j++ {
		out[i+j] = payload[j] ^ mask[j%4]
	}
	_, err := c.Conn.Write(out)
	if err == nil {
		c.lastActivity.Store(time.Now().UnixNano())
	}
	return err
}

// SetDeadline and friends are inherited from the embedded net.Conn (TLS or TCP),
// whose deadlines apply to the buffered reads and writes above.
var _ net.Conn = (*Conn)(nil)
