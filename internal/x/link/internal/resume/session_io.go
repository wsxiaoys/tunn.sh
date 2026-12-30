package resume

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

// readLoop consumes frames from one transport until it fails or the session
// ends, then detaches. br is shared with the handshake so buffered bytes are not
// lost. While the session is frozen for a live transport swap it parks at a
// frame boundary, holding the frame it has read unprocessed so the receive
// offset the swap reports is exactly the offset the read loop will resume from.
func (s *session) readLoop(tr net.Conn, br *bufio.Reader, gen uint64) {
	var dropErr error
	defer func() { s.detachWithReason(gen, dropErr) }()
	frameBuf := make([]byte, frameHeaderLen+maxDataChunk)
	for {
		typ, payload, err := readFrameInto(br, frameBuf)
		if err != nil {
			dropErr = fmt.Errorf("read: %w", err)
			// If a live transport swap is in flight (s.frozen), defer detach
			// and park durably until unfreeze or generation supersession so
			// session.serve does not return and block Client.Run on swapMu
			// while SwapTransportIf holds it across the REATTACH round trip.
			s.detachWithReason(gen, dropErr)
			s.waitWhileFrozen(gen)
			return
		}
		s.mu.Lock()
		// Park at a frame boundary while a live swap holds the receive offset
		// stable; park on incoming backpressure while a frameData payload would
		// push the incoming queue past its cap. Either way, if the generation
		// was superseded while parked the held frame is dropped (the peer
		// replays it on the new transport) and the loop returns.
		if !s.parkLocked(gen, typ == frameData) {
			s.mu.Unlock()
			return
		}
		s.lastRecv = s.clockNow()
		s.recvSeq++
		s.steadyRecvFrames++
		// A PONG replying to a PING sent before the pending data write only
		// proves the link was alive when that PING left; it must not cancel
		// the write-triggered liveness probe for the newer write.
		if typ != framePong || !s.awaitingPeer || len(s.pingSent) == 0 || !s.pingSent[0].Before(s.awaitingSince) {
			s.awaitingPeer = false
			s.awaitingSince = time.Time{}
		}
		s.broadcastRecvLocked()
		switch typ {
		case frameData:
			s.lastData = s.lastRecv
			wasEmpty := s.inc.len() == 0
			s.inc.push(payload)
			s.recvOffset += uint64(len(payload))
			woke := false
			if s.recvOffset-s.lastAckedRecv >= s.ackThresholdLocked() {
				before := s.wake
				s.queueAckLocked(s.recvOffset)
				woke = s.wake != before
			}
			if !woke && wasEmpty && len(payload) > 0 {
				s.broadcastLocked()
			}
			s.mu.Unlock()
		case frameAck:
			if len(payload) == ackPayloadLen {
				acked := binary.BigEndian.Uint64(payload)
				// Clamp to the highest offset actually handed to the transport
				// (sentOffset when idle, or wireOffset while writeAll is in
				// flight so a fast ACK for the current chunk is never dropped).
				limit := s.sentOffset
				if s.wireOffset > limit {
					limit = s.wireOffset
				}
				if acked > limit {
					acked = limit
				}
				if acked > s.peerAckedOffset {
					s.peerAckedOffset = acked
					s.trimLocked()
					s.broadcastLocked()
				}
			}
			s.mu.Unlock()
		case framePing:
			s.queueLocked(frame{typ: framePong})
			if s.recvOffset > s.lastAckedRecv {
				s.queueAckLocked(s.recvOffset)
			}
			s.mu.Unlock()
		case framePong:
			d, ok := s.notePongLocked()
			if s.recvOffset > s.lastAckedRecv {
				s.queueAckLocked(s.recvOffset)
			}
			s.mu.Unlock()
			if ok && s.cfg.OnRTT != nil {
				s.cfg.OnRTT(d)
			}
		case frameClose:
			s.mu.Unlock()
			s.terminate(io.EOF)
			return
		default:
			s.mu.Unlock()
		}
	}
}

// parkLocked blocks the read loop while it must hold at a frame boundary
// (frozen, for a live transport swap that reads a stable receive offset) or
// while the incoming queue is at its cap and the frame about to be accepted is
// frameData (receive backpressure). It returns false when the session ended or
// the generation was superseded while parked, in which case the caller must
// drop the frame it is holding and return. mu must be held and is held on
// return. On the backpressure path it refreshes lastRecv on each wake so a
// drain that unparks the loop is not mistaken for silence by the watchdog.
func (s *session) parkLocked(gen uint64, backpressure bool) bool {
	waiting := func() bool {
		if s.closed || s.gen != gen {
			return false
		}
		if s.frozen {
			return true
		}
		return backpressure && s.backpressuredLocked()
	}
	for waiting() {
		if backpressure && s.backpressuredLocked() {
			s.lastRecv = s.clockNow()
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-s.done:
		}
		s.mu.Lock()
	}
	return !s.closed && s.gen == gen
}

// waitWhileFrozen parks the read loop durably on s.wake/s.done after a read
// error occurred while frozen for a live transport swap, until unfreeze,
// generation supersession, or session close.
func (s *session) waitWhileFrozen(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.frozen && s.gen == gen && !s.closed && s.connected && !s.closeSent {
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-s.done:
		}
		s.mu.Lock()
	}
}

// backpressured reports whether the incoming queue is at its cap, i.e. the read
// loop is parked (or about to park) waiting for the local consumer to catch up.
// While parked, no frame is read, so a peer's silence watchdog must not treat
// the stall as a dead transport: the transport is alive, we are deliberately
// not draining it.
func (s *session) backpressured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.connected {
		return false
	}
	return s.backpressuredLocked()
}

// freeze stops the read loop from consuming further incoming frames, so the
// receive offset a live reattach reports is stable and matches the offset the
// read loop resumes from: the peer replays from it with no gap and no
// duplication. It returns false when the generation is already superseded or the
// session ended. The write loop keeps running: the outgoing offset is reconciled
// by the reattach's peer receive offset, so only the incoming direction freezes.
func (s *session) freeze(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.gen != gen || !s.connected || s.openPending {
		return false
	}
	s.frozen = true
	s.detachPendingGen = 0
	s.broadcastLocked()
	return true
}

func (s *session) freezeCurrent() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.connected || s.openPending {
		return 0, false
	}
	s.frozen = true
	s.detachPendingGen = 0
	s.broadcastLocked()
	return s.gen, true
}

// unfreeze resumes a frozen read loop (a no-op when it is not frozen). It is
// called on both the success and failure exits of a live swap. If the old
// generation detached while frozen and was not superseded by setReattach, the
// deferred detach fires now.
func (s *session) unfreeze() {
	s.mu.Lock()
	s.frozen = false
	pending := s.detachPendingGen
	s.detachPendingGen = 0
	s.broadcastLocked()
	s.mu.Unlock()
	if pending != 0 {
		s.detach(pending)
	}
}

// pushPingLocked appends a PING send timestamp to the bounded FIFO (mu must
// be held). When already at maxPendingPings, the oldest entry is dropped.
func (s *session) pushPingLocked(now time.Time) {
	if len(s.pingSent) >= maxPendingPings {
		copy(s.pingSent, s.pingSent[1:])
		s.pingSent[len(s.pingSent)-1] = now
		return
	}
	s.pingSent = append(s.pingSent, now)
}

// notePongLocked records the round-trip of the outstanding PING (mu must be
// held) and fans the sample out to any SampleRTT waiter. It returns the sample
// and true when an outstanding PING was matched, so the caller can invoke
// Config.OnRTT after releasing mu.
func (s *session) notePongLocked() (time.Duration, bool) {
	if len(s.pingSent) == 0 {
		return 0, false
	}
	sent := s.pingSent[0]
	copy(s.pingSent, s.pingSent[1:])
	s.pingSent[len(s.pingSent)-1] = time.Time{}
	s.pingSent = s.pingSent[:len(s.pingSent)-1]
	if len(s.pingSent) == 0 {
		s.pingSent = nil
	}
	d := clampRTT(s.clockNow().Sub(sent))
	s.rtt = d
	s.haveRTT = true
	select {
	case s.rttCh <- d:
	default:
	}
	return d, true
}

// writeLoop drains queued control frames and the outgoing replay buffer to one
// transport until it fails or the session ends.
func (s *session) writeLoop(tr net.Conn, gen uint64) {
	frameBuf := make([]byte, frameHeaderLen+maxDataChunk)
	for {
		s.mu.Lock()
		for s.gen == gen && !s.closed && s.connected && !s.hasNextCtrlLocked() && s.inflightRoomLocked() == 0 {
			wake := s.wake
			s.mu.Unlock()
			<-wake
			s.mu.Lock()
		}
		if s.gen != gen || s.closed || !s.connected {
			s.mu.Unlock()
			return
		}
		// Prefer control frames so a PONG or ACK is not stuck behind bulk data,
		// except when CloseWithFlush is draining queued outgoing data ahead of
		// frameClose.
		if f, ok := s.popNextCtrlLocked(); ok {
			if f.typ == framePing {
				s.pushPingLocked(s.clockNow())
			}
			inBuf := len(f.payload) <= maxDataChunk
			var frameLen int
			if inBuf {
				frameLen = frameHeaderLen + len(f.payload)
				frameBuf[0] = f.typ
				binary.BigEndian.PutUint32(frameBuf[1:frameHeaderLen], uint32(len(f.payload)))
				copy(frameBuf[frameHeaderLen:frameLen], f.payload)
			}
			s.mu.Unlock()
			var err error
			if inBuf {
				err = writeAll(tr, frameBuf[:frameLen])
			} else {
				err = writeFrame(tr, f.typ, f.payload)
			}
			if f.typ == frameClose {
				if err == nil && s.waitForPeerClose() {
					// Wait boundedly for the peer to process frameClose and
					// close its transport (which triggers readLoop's detach
					// path to close s.done), rather than treating local write
					// buffer acceptance as delivered.
					t := time.NewTimer(closePeerAckTimeout)
					select {
					case <-s.done:
					case <-t.C:
					}
					t.Stop()
				}
				// CLOSE was delivered (or timed out / undeliverable); either
				// way the session is over.
				s.terminate(net.ErrClosed)
				return
			}
			if err != nil {
				s.detachWithReason(gen, fmt.Errorf("write: %w", err))
				return
			}
			continue
		}
		avail := s.out.at(s.sentOffset)
		n := len(avail)
		if room := s.inflightRoomLocked(); uint64(n) > room {
			n = int(room)
		}
		if n > maxDataChunk {
			n = maxDataChunk
		}
		frameBuf[0] = frameData
		binary.BigEndian.PutUint32(frameBuf[1:frameHeaderLen], uint32(n))
		copy(frameBuf[frameHeaderLen:frameHeaderLen+n], avail[:n])
		if s.writeProbeCh != nil && !s.awaitingPeer && !s.frozen && !s.backpressuredLocked() {
			s.awaitingPeer = true
			s.awaitingSince = s.clockNow()
			select {
			case s.writeProbeCh <- struct{}{}:
			default:
			}
		}
		if end := s.sentOffset + uint64(n); end > s.wireOffset {
			s.wireOffset = end
		}
		s.mu.Unlock()

		if err := writeAll(tr, frameBuf[:frameHeaderLen+n]); err != nil {
			s.detachWithReason(gen, fmt.Errorf("write: %w", err))
			return
		}

		s.mu.Lock()
		if s.gen != gen {
			// A live swap superseded this transport while the chunk was in
			// flight; the new generation owns sentOffset now, so do not advance
			// it (doing so would skip bytes the peer still needs replayed).
			s.mu.Unlock()
			return
		}
		s.sentOffset += uint64(n)
		s.trimLocked()
		s.broadcastLocked()
		s.mu.Unlock()
	}
}

// serve runs both loops for one transport generation and returns when the
// transport detaches (or the session ends). br is the handshake's buffered
// reader, reused so no bytes are lost.
func (s *session) serve(tr net.Conn, br *bufio.Reader, gen uint64) {
	done := make(chan struct{}, 2)
	go func() { s.readLoop(tr, br, gen); done <- struct{}{} }()
	go func() { s.writeLoop(tr, gen); done <- struct{}{} }()
	<-done
	tr.Close() // unblock the sibling loop
	<-done
}

// write appends local bytes to the outgoing buffer, blocking while the buffer
// is at its backpressure cap (DisconnectBuf) so bytes are never dropped.
func (s *session) write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for len(p) > 0 {
		// The buffer (retained replay window + not-yet-sent bytes) is bounded by
		// DisconnectBuf in both states; when it is reached, writes block rather
		// than drop bytes. MaxBackup only governs how much sent history the
		// replay window retains, so it is always the smaller of the two.
		lim := s.cfg.DisconnectBuf
		if lim <= 0 {
			lim = 1
		}
		for {
			if s.closed {
				if total > 0 {
					return total, nil
				}
				return 0, net.ErrClosed
			}
			if s.out.size() < lim {
				break
			}
			wake := s.wake
			wd := s.writeDeadline
			s.mu.Unlock()
			if !wd.IsZero() {
				if d := time.Until(wd); d <= 0 {
					s.mu.Lock()
					return total, os.ErrDeadlineExceeded
				} else if err := s.sleepUntil(wake, d); err {
					s.mu.Lock()
					return total, os.ErrDeadlineExceeded
				}
				s.mu.Lock()
				continue
			}
			<-wake
			s.mu.Lock()
		}
		room := lim - s.out.size()
		if room <= 0 {
			room = 1
		}
		n := len(p)
		if n > room {
			n = room
		}
		if n > maxDataChunk {
			n = maxDataChunk
		}
		s.out.append(p[:n])
		s.sendOffset += uint64(n)
		total += n
		p = p[n:]
		s.broadcastLocked()
	}
	return total, nil
}

// sleepUntil waits on wake or for d to elapse; it returns true if it timed out.
// It does not hold mu.
func (s *session) sleepUntil(wake <-chan struct{}, d time.Duration) (timedOut bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-wake:
		return false
	case <-t.C:
		return true
	}
}

// read returns bytes received from the peer, blocking until data, session
// close, or the read deadline.
func (s *session) read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.inc.len() > 0 {
			wasBackpressured := s.backpressuredLocked()
			n := s.inc.read(p)
			// Wake a read loop parked on receive backpressure when the
			// consumer actually relieved backpressure.
			if wasBackpressured && !s.backpressuredLocked() {
				s.broadcastLocked()
			}
			return n, nil
		}
		if s.closed {
			return 0, s.closeErr
		}
		if !s.readDeadline.IsZero() && !time.Now().Before(s.readDeadline) {
			return 0, os.ErrDeadlineExceeded
		}
		wake := s.wake
		rd := s.readDeadline
		s.mu.Unlock()
		if !rd.IsZero() {
			_ = s.sleepUntil(wake, time.Until(rd))
		} else {
			<-wake
		}
		s.mu.Lock()
	}
}
