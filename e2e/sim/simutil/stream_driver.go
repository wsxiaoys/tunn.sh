package simutil

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"sync"
	"time"
)

const (
	frameHeaderLen  = 4 + 8 + 4 // magic(4) + seq(8) + len(4)
	frameTrailerLen = 4         // crc32(4)
)

var defaultFrameMagic = [4]byte{'T', 'N', 'S', 'M'}

// EncodeFrame encodes one integrity-checked frame with magic, seq, length,
// payload, and IEEE CRC32 trailer.
func EncodeFrame(magic [4]byte, seq uint64, payload []byte) []byte {
	buf := make([]byte, frameHeaderLen+len(payload)+frameTrailerLen)
	copy(buf[0:4], magic[:])
	binary.BigEndian.PutUint64(buf[4:12], seq)
	binary.BigEndian.PutUint32(buf[12:16], uint32(len(payload)))
	copy(buf[16:16+len(payload)], payload)
	sum := crc32.ChecksumIEEE(buf[0 : 16+len(payload)])
	binary.BigEndian.PutUint32(buf[16+len(payload):], sum)
	return buf
}

// MakeDeterministicPayload generates a deterministic byte pattern for seq.
func MakeDeterministicPayload(seq uint64, size int) []byte {
	b := make([]byte, size)
	x := seq*6364136223846793005 + 1442695040888963407
	for i := range b {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		b[i] = byte(x)
	}
	return b
}

// StreamDriver drives bidirectional framed traffic over an echoed net.Conn and
// verifies every echoed frame in strict monotonic sequence with zero byte loss,
// duplication, reordering, or CRC32 corruption.
type StreamDriver struct {
	conn  net.Conn
	magic [4]byte

	mu           sync.Mutex
	nextSendSeq  uint64
	nextRecvSeq  uint64
	bytesEchoed  uint64
	lastAckAt    time.Time
	integrityErr error
	readErr      error
	ackNotify    chan struct{}

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	started  bool
	writeMu  sync.Mutex
}

// NewStreamDriver constructs a StreamDriver over conn. Pass a zero magic to use
// the default frame magic.
func NewStreamDriver(conn net.Conn, magic [4]byte) *StreamDriver {
	if magic == ([4]byte{}) {
		magic = defaultFrameMagic
	}
	return &StreamDriver{
		conn:      conn,
		magic:     magic,
		lastAckAt: time.Now(),
		ackNotify: make(chan struct{}, 64),
		stopCh:    make(chan struct{}),
	}
}

// StartReader starts the continuous reader goroutine verifying echoed frames.
func (d *StreamDriver) StartReader() {
	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return
	}
	d.started = true
	d.mu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		hdr := make([]byte, frameHeaderLen)
		for {
			if _, err := io.ReadFull(d.conn, hdr); err != nil {
				d.recordReadErr(err)
				return
			}
			if !bytes.Equal(hdr[0:4], d.magic[:]) {
				d.recordIntegrityErr(fmt.Errorf("frame magic mismatch: got %x want %x", hdr[0:4], d.magic[:]))
				return
			}
			seq := binary.BigEndian.Uint64(hdr[4:12])
			plen := binary.BigEndian.Uint32(hdr[12:16])
			if plen > 1<<20 {
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d implausible payload len=%d", seq, plen))
				return
			}
			body := make([]byte, int(plen)+frameTrailerLen)
			if _, err := io.ReadFull(d.conn, body); err != nil {
				d.recordReadErr(err)
				return
			}
			payload := body[:plen]
			gotCRC := binary.BigEndian.Uint32(body[plen:])
			h := crc32.NewIEEE()
			_, _ = h.Write(hdr)
			_, _ = h.Write(payload)
			if wantCRC := h.Sum32(); gotCRC != wantCRC {
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d crc32 mismatch: got %08x want %08x", seq, gotCRC, wantCRC))
				return
			}

			d.mu.Lock()
			wantSeq := d.nextRecvSeq
			if seq != wantSeq {
				d.mu.Unlock()
				d.recordIntegrityErr(fmt.Errorf("frame sequence mismatch: got seq=%d want seq=%d (loss/dup/reorder)", seq, wantSeq))
				return
			}
			wantPayload := MakeDeterministicPayload(seq, int(plen))
			if !bytes.Equal(payload, wantPayload) {
				d.mu.Unlock()
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d payload byte corruption", seq))
				return
			}
			d.nextRecvSeq++
			d.bytesEchoed += uint64(frameHeaderLen + int(plen) + frameTrailerLen)
			d.lastAckAt = time.Now()
			d.mu.Unlock()
			select {
			case d.ackNotify <- struct{}{}:
			default:
			}
		}
	}()
}

func (d *StreamDriver) recordIntegrityErr(err error) {
	d.mu.Lock()
	if d.integrityErr == nil {
		d.integrityErr = err
	}
	d.mu.Unlock()
	select {
	case d.ackNotify <- struct{}{}:
	default:
	}
}

func (d *StreamDriver) recordReadErr(err error) {
	d.mu.Lock()
	if d.readErr == nil {
		d.readErr = err
	}
	d.mu.Unlock()
}

func (d *StreamDriver) ReadErr() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.readErr
}

func (d *StreamDriver) IntegrityErr() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.integrityErr
}

func (d *StreamDriver) Stats() (sent, acked, bytesEchoed uint64, lastAck time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nextSendSeq, d.nextRecvSeq, d.bytesEchoed, d.lastAckAt
}

// SendFrame writes one integrity-checked frame and returns its sequence number.
func (d *StreamDriver) SendFrame(payloadSize int) (uint64, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	d.mu.Lock()
	seq := d.nextSendSeq
	d.nextSendSeq++
	d.mu.Unlock()
	frame := EncodeFrame(d.magic, seq, MakeDeterministicPayload(seq, payloadSize))
	_, err := d.conn.Write(frame)
	return seq, err
}

// SendBurst ensures the reader is running, sends count frames, and waits until
// all count frames have been echoed and verified.
func (d *StreamDriver) SendBurst(count, payloadSize int, timeout time.Duration) error {
	d.StartReader()
	_, startAcked, _, _ := d.Stats()
	for i := 0; i < count; i++ {
		if _, err := d.SendFrame(payloadSize); err != nil {
			return fmt.Errorf("send frame %d: %w", i, err)
		}
	}
	return d.WaitAcked(startAcked+uint64(count), timeout)
}

// WaitAcked waits until at least targetCount frames have been echoed and
// verified with zero integrity errors.
func (d *StreamDriver) WaitAcked(targetCount uint64, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		d.mu.Lock()
		err := d.integrityErr
		acked := d.nextRecvSeq
		d.mu.Unlock()
		if err != nil {
			return err
		}
		if acked >= targetCount {
			return nil
		}
		select {
		case <-d.ackNotify:
		case <-deadline.C:
			d.mu.Lock()
			sent := d.nextSendSeq
			acked = d.nextRecvSeq
			err = d.integrityErr
			d.mu.Unlock()
			if err != nil {
				return err
			}
			return fmt.Errorf("timed out after %s waiting for acked>=%d (sent=%d acked=%d)", timeout, targetCount, sent, acked)
		}
	}
}

// StartContinuousWriter continuously writes integrity-checked frames every
// interval until the returned stop func is called or Write returns an error.
func (d *StreamDriver) StartContinuousWriter(interval time.Duration, payloadSize int) func() {
	d.StartReader()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-d.stopCh:
				return
			case <-ticker.C:
				if _, err := d.SendFrame(payloadSize); err != nil {
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}

func (d *StreamDriver) Close() {
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
}

func (d *StreamDriver) WaitReader() {
	d.wg.Wait()
}
