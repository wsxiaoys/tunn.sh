package muxer

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// hcStream is an in-process bidirectional terminal stream attached to one hc
// terminal via framed `terminal.attach`. It implements ProtoStream, ProtoUnit,
// ProtoPixelResizer, ProtoFocuser, and ProtoContextFocuser.
type hcStream struct {
	conn       *hcConn
	channel    uint32
	terminalID string

	bufMu              sync.Mutex
	bufCond            *sync.Cond
	liveBuf            []byte
	readErr            error
	unacked            uint32
	initSyncState      uint8
	initSyncQuietGap   time.Duration
	initSyncHardCap    time.Duration
	initSyncQuietGen   uint64
	initSyncStripper   syncOutputStripper
	initSyncQuietTimer *time.Timer
	initSyncCapTimer   *time.Timer

	sizeMu           sync.Mutex
	keepSize         bool
	lastCols         uint16
	lastRows         uint16
	lastCellW        uint16
	lastCellH        uint16
	hasSizeControl   bool
	leading          bool
	coreCols         uint16
	coreRows         uint16
	pendingFactsCols uint16
	pendingFactsRows uint16
	hasPendingFacts  bool
	factsWorkerUp    bool

	closeOnce sync.Once
}

// openHCStream connects a dedicated framed hcConn to sockPath and attaches to
// terminalID (passing initial cols/rows/cellW/cellH with resumed=true and
// scrollback history so attaching never hijacks an active competing viewer).
func openHCStream(ctx context.Context, sockPath, terminalID string, cols, rows, cellW, cellH uint16) (*hcStream, error) {
	return openHCStreamWithKeepSize(ctx, sockPath, terminalID, cols, rows, cellW, cellH, false)
}

func openHCStreamWithKeepSize(ctx context.Context, sockPath, terminalID string, cols, rows, cellW, cellH uint16, keepSize bool) (*hcStream, error) {
	if terminalID == "" {
		return nil, errors.New("hc: terminal id required")
	}
	if cols == 0 || rows == 0 {
		cols, rows = 80, 24
	}
	conn, err := hcConnect(ctx, sockPath, nil)
	if err != nil {
		return nil, err
	}

	params := map[string]any{
		"terminal": terminalID,
		"cols":     cols,
		"rows":     rows,
		"history":  hcAttachHistoryLines,
		"resumed":  true,
	}
	if conn.hasFeature("size_control") {
		params["size_control"] = true
	}
	if !keepSize && cellW > 0 && cellH > 0 {
		params["display"] = map[string]any{
			"cell": []uint16{cellW, cellH},
		}
	}

	raw, err := conn.Call(ctx, "terminal.attach", params)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	var resp struct {
		Channel     uint32     `json:"channel"`
		SizeControl bool       `json:"size_control"`
		Terminal    hcTerminal `json:"terminal"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("hc: decode terminal.attach: %w", err)
	}
	if resp.Channel == 0 {
		_ = conn.Close()
		return nil, errors.New("hc: terminal.attach returned zero channel")
	}

	resolved := firstNonEmpty(resp.Terminal.Address, terminalID)
	s := &hcStream{
		conn:           conn,
		channel:        resp.Channel,
		terminalID:     resolved,
		keepSize:       keepSize,
		lastCols:       cols,
		lastRows:       rows,
		lastCellW:      cellW,
		lastCellH:      cellH,
		hasSizeControl: resp.SizeControl,
		coreCols:       resp.Terminal.Cols,
		coreRows:       resp.Terminal.Rows,
	}
	s.bufCond = sync.NewCond(&s.bufMu)

	if keepSize && resp.Terminal.Cols > 0 && resp.Terminal.Rows > 0 &&
		(resp.Terminal.Cols != cols || resp.Terminal.Rows != rows) {
		s.lastCols, s.lastRows = resp.Terminal.Cols, resp.Terminal.Rows
		_ = s.sendFactsSize(resp.Terminal.Cols, resp.Terminal.Rows)
	}

	conn.RegisterChannel(resp.Channel, hcChannelHandler{
		onFrame: s.handleFrame,
		onClose: func(error) {
			s.setReadErr(io.EOF)
		},
	})
	return s, nil
}

func (s *hcStream) sendFactsSize(cols, rows uint16) error {
	raw, err := json.Marshal(map[string]any{
		"size": map[string]uint16{"cols": cols, "rows": rows},
	})
	if err != nil {
		return err
	}
	return s.conn.SendFrame(s.channel, hcFrameFacts, raw)
}

// enqueueFactsSizeLocked schedules a coalesced async sendFactsSize off
// hcConn.readLoop() so incoming resize/size-control frames never block the
// reader on a synchronous Unix socket write. Caller must hold s.sizeMu.
func (s *hcStream) enqueueFactsSizeLocked(cols, rows uint16) {
	s.pendingFactsCols, s.pendingFactsRows = cols, rows
	s.hasPendingFacts = true
	if !s.factsWorkerUp {
		s.factsWorkerUp = true
		go s.drainFactsSize()
	}
}

func (s *hcStream) drainFactsSize() {
	for {
		s.sizeMu.Lock()
		if !s.hasPendingFacts {
			s.factsWorkerUp = false
			s.sizeMu.Unlock()
			return
		}
		cols, rows := s.pendingFactsCols, s.pendingFactsRows
		s.hasPendingFacts = false
		s.sizeMu.Unlock()
		if err := s.sendFactsSize(cols, rows); err != nil {
			s.sizeMu.Lock()
			s.hasPendingFacts = false
			s.factsWorkerUp = false
			s.sizeMu.Unlock()
			return
		}
	}
}

func (s *hcStream) appendLiveBufLocked(p []byte) {
	if len(p) == 0 {
		return
	}
	s.liveBuf = append(s.liveBuf, p...)
	if len(s.liveBuf) > hcLiveBufMaxBytes {
		drop := len(s.liveBuf) - hcLiveBufMaxBytes
		copy(s.liveBuf, s.liveBuf[drop:])
		s.liveBuf = s.liveBuf[:hcLiveBufMaxBytes]
	}
}

func (s *hcStream) closeInitSyncLocked() {
	if s.initSyncQuietTimer != nil {
		s.initSyncQuietTimer.Stop()
		s.initSyncQuietTimer = nil
	}
	if s.initSyncCapTimer != nil {
		s.initSyncCapTimer.Stop()
		s.initSyncCapTimer = nil
	}
	if s.initSyncState == hcInitSyncActive {
		s.initSyncState = hcInitSyncDone
		s.appendLiveBufLocked(s.initSyncStripper.Flush())
		s.appendLiveBufLocked([]byte(syncOutputEnd))
		return
	}
	s.initSyncState = hcInitSyncDone
}

func (s *hcStream) closeInitSync() {
	s.bufMu.Lock()
	if s.initSyncState == hcInitSyncActive {
		s.closeInitSyncLocked()
		s.bufCond.Broadcast()
	}
	s.bufMu.Unlock()
}

func (s *hcStream) closeInitSyncForGen(gen uint64) {
	s.bufMu.Lock()
	if s.initSyncState == hcInitSyncActive && s.initSyncQuietGen == gen {
		s.closeInitSyncLocked()
		s.bufCond.Broadcast()
	}
	s.bufMu.Unlock()
}

func (s *hcStream) handleFrame(kind uint8, payload []byte) {
	switch kind {
	case hcFrameData:
		if len(payload) == 0 {
			return
		}
		s.bufMu.Lock()
		switch s.initSyncState {
		case hcInitSyncPending:
			s.initSyncState = hcInitSyncActive
			s.appendLiveBufLocked([]byte(syncOutputBegin))
			s.appendLiveBufLocked(s.initSyncStripper.Feed(payload))
			quietGap := s.initSyncQuietGap
			if quietGap <= 0 {
				quietGap = hcInitSyncQuietGap
			}
			hardCap := s.initSyncHardCap
			if hardCap <= 0 {
				hardCap = hcInitSyncHardCap
			}
			s.initSyncQuietGen++
			gen := s.initSyncQuietGen
			s.initSyncQuietTimer = time.AfterFunc(quietGap, func() { s.closeInitSyncForGen(gen) })
			s.initSyncCapTimer = time.AfterFunc(hardCap, s.closeInitSync)
		case hcInitSyncActive:
			s.appendLiveBufLocked(s.initSyncStripper.Feed(payload))
			quietGap := s.initSyncQuietGap
			if quietGap <= 0 {
				quietGap = hcInitSyncQuietGap
			}
			if s.initSyncQuietTimer != nil {
				s.initSyncQuietTimer.Stop()
			}
			s.initSyncQuietGen++
			gen := s.initSyncQuietGen
			s.initSyncQuietTimer = time.AfterFunc(quietGap, func() { s.closeInitSyncForGen(gen) })
		default:
			s.appendLiveBufLocked(payload)
		}
		s.bufCond.Broadcast()
		s.bufMu.Unlock()

	case hcFrameClose:
		s.setReadErr(io.EOF)

	case hcFrameResize:
		if len(payload) >= 4 {
			cols := binary.LittleEndian.Uint16(payload[0:2])
			rows := binary.LittleEndian.Uint16(payload[2:4])
			s.sizeMu.Lock()
			s.coreCols, s.coreRows = cols, rows
			if s.keepSize && cols > 0 && rows > 0 && (cols != s.lastCols || rows != s.lastRows) {
				s.lastCols, s.lastRows = cols, rows
				if s.hasSizeControl {
					s.enqueueFactsSizeLocked(cols, rows)
				}
			}
			s.sizeMu.Unlock()
		}

	case hcFrameSizeControl:
		if len(payload) >= 5 {
			cols := binary.LittleEndian.Uint16(payload[0:2])
			rows := binary.LittleEndian.Uint16(payload[2:4])
			flags := payload[4]
			s.sizeMu.Lock()
			s.hasSizeControl = true
			s.coreCols, s.coreRows = cols, rows
			s.leading = (flags & 1) != 0
			if s.keepSize && cols > 0 && rows > 0 && (cols != s.lastCols || rows != s.lastRows) {
				s.lastCols, s.lastRows = cols, rows
				s.enqueueFactsSizeLocked(cols, rows)
			}
			s.sizeMu.Unlock()
		}
	}
}

func (s *hcStream) setReadErr(err error) {
	s.bufMu.Lock()
	s.closeInitSyncLocked()
	if s.readErr == nil {
		s.readErr = err
	}
	s.bufCond.Broadcast()
	s.bufMu.Unlock()
}

// UnitID implements protoUnit, returning the concrete hc terminal address.
func (s *hcStream) UnitID() string { return s.terminalID }

// Read returns terminal output bytes from the attach channel, returning CREDIT
// frames back to herdr-core as bytes are consumed so high-throughput output
// never stalls.
func (s *hcStream) Read(p []byte) (int, error) {
	if s.bufCond == nil {
		return 0, io.EOF
	}
	var creditToSend uint32
	s.bufMu.Lock()
	for len(s.liveBuf) == 0 && s.readErr == nil {
		s.bufCond.Wait()
	}
	if len(s.liveBuf) > 0 {
		n := copy(p, s.liveBuf)
		s.liveBuf = s.liveBuf[n:]
		if len(s.liveBuf) == 0 {
			s.liveBuf = s.liveBuf[:0]
		}
		s.unacked += uint32(n)
		if s.unacked >= hcCreditBatchBytes {
			creditToSend = s.unacked
			s.unacked = 0
		}
		s.bufMu.Unlock()
		if creditToSend > 0 && s.conn != nil {
			_ = s.conn.SendCredit(s.channel, creditToSend)
		}
		return n, nil
	}
	err := s.readErr
	s.bufMu.Unlock()
	return 0, err
}

// Write forwards raw terminal input bytes as DATA frames on the attach channel,
// splitting large writes into bounded chunks.
func (s *hcStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > hcWriteChunkBytes {
			chunk = p[:hcWriteChunkBytes]
		}
		if err := s.conn.SendFrame(s.channel, hcFrameData, chunk); err != nil {
			return written, err
		}
		written += len(chunk)
		p = p[len(chunk):]
	}
	return written, nil
}

// Resize updates the attach stream's terminal grid dimensions.
func (s *hcStream) Resize(cols, rows uint16) error {
	return s.ResizePixels(cols, rows, 0, 0)
}

// ResizePixels implements protoPixelResizer. When the requested geometry
// matches what was already announced (including the initial terminal.attach
// dims), it is a no-op so passive attach never claims size control away from a
// competing viewer. When size_control was negotiated and this viewer is not
// currently leading, preferred grid updates flow through FACTS instead of
// RESIZE so they do not steal control; otherwise RESIZE (plus FACTS when cell
// pixel dims changed) is sent.
func (s *hcStream) ResizePixels(cols, rows, cellW, cellH uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	s.sizeMu.Lock()
	s.keepSize = false
	s.hasPendingFacts = false
	sizeChanged := cols != s.lastCols || rows != s.lastRows
	cellChanged := cellW > 0 && cellH > 0 && (cellW != s.lastCellW || cellH != s.lastCellH)
	if !sizeChanged && !cellChanged {
		s.sizeMu.Unlock()
		return nil
	}
	s.lastCols, s.lastRows = cols, rows
	if cellW > 0 && cellH > 0 {
		s.lastCellW, s.lastCellH = cellW, cellH
	}
	passiveFacts := s.hasSizeControl && !s.leading
	s.sizeMu.Unlock()

	if passiveFacts {
		facts := map[string]any{}
		if sizeChanged {
			facts["size"] = map[string]uint16{"cols": cols, "rows": rows}
		}
		if cellW > 0 && cellH > 0 {
			facts["cell"] = []uint16{cellW, cellH}
		}
		if len(facts) > 0 {
			raw, err := json.Marshal(facts)
			if err != nil {
				return err
			}
			return s.conn.SendFrame(s.channel, hcFrameFacts, raw)
		}
		return nil
	}

	if sizeChanged {
		var buf [4]byte
		binary.LittleEndian.PutUint16(buf[0:2], cols)
		binary.LittleEndian.PutUint16(buf[2:4], rows)
		if err := s.conn.SendFrame(s.channel, hcFrameResize, buf[:]); err != nil {
			return err
		}
	}
	if cellChanged {
		raw, err := json.Marshal(map[string]any{
			"cell": []uint16{cellW, cellH},
		})
		if err != nil {
			return err
		}
		return s.conn.SendFrame(s.channel, hcFrameFacts, raw)
	}
	return nil
}

// hcFocusTimeout bounds Focus/Blur frame writes so a stuck herdr-core socket
// cannot wedge the sequential control loop.
var hcFocusTimeout = 3 * time.Second

var _ ProtoContextFocuser = (*hcStream)(nil)

// FocusContext implements ProtoContextFocuser by sending FOCUS([1]) on the
// attach channel within ctx's deadline.
func (s *hcStream) FocusContext(ctx context.Context) error {
	if s.conn == nil {
		return nil
	}
	return s.conn.SendFrameContext(ctx, s.channel, hcFrameFocus, []byte{1})
}

// Focus implements ProtoFocuser by sending FOCUS([1]) on the attach channel,
// bounded by hcFocusTimeout.
func (s *hcStream) Focus() error {
	ctx, cancel := context.WithTimeout(context.Background(), hcFocusTimeout)
	defer cancel()
	return s.FocusContext(ctx)
}

// BlurContext implements ProtoContextFocuser by sending FOCUS([0]) on the
// attach channel within ctx's deadline.
func (s *hcStream) BlurContext(ctx context.Context) error {
	if s.conn == nil {
		return nil
	}
	return s.conn.SendFrameContext(ctx, s.channel, hcFrameFocus, []byte{0})
}

// Blur implements ProtoFocuser by sending FOCUS([0]) on the attach channel,
// bounded by hcFocusTimeout.
func (s *hcStream) Blur() error {
	ctx, cancel := context.WithTimeout(context.Background(), hcFocusTimeout)
	defer cancel()
	return s.BlurContext(ctx)
}

// ReleaseSize implements ProtoSizeReleaser: re-enables keep-size mode, syncs
// preferred FACTS size to the core's current dimensions so future Focus/Write
// never triggers a resize, and blurs this viewer.
func (s *hcStream) ReleaseSize() error {
	var syncCols, syncRows uint16
	s.sizeMu.Lock()
	s.keepSize = true
	if s.coreCols > 0 && s.coreRows > 0 && (s.coreCols != s.lastCols || s.coreRows != s.lastRows) {
		s.lastCols, s.lastRows = s.coreCols, s.coreRows
		syncCols, syncRows = s.coreCols, s.coreRows
	}
	s.sizeMu.Unlock()
	if syncCols > 0 && syncRows > 0 {
		if err := s.sendFactsSize(syncCols, syncRows); err != nil {
			return err
		}
	}
	return s.Blur()
}

// CurrentSize implements ProtoSizer, returning the terminal's current grid
// dimensions as reported by herdr-core (falling back to lastCols/lastRows).
func (s *hcStream) CurrentSize() (uint16, uint16) {
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	if s.coreCols > 0 && s.coreRows > 0 {
		return s.coreCols, s.coreRows
	}
	return s.lastCols, s.lastRows
}

// Close detaches cleanly by sending an empty CLOSE frame on the attach channel
// and closing the dedicated hcConn.
func (s *hcStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.setReadErr(io.EOF)
		_ = s.conn.SendFrame(s.channel, hcFrameClose, nil)
		s.conn.UnregisterChannel(s.channel)
		closeErr = s.conn.Close()
	})
	return closeErr
}
