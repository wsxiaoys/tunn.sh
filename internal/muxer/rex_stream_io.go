package muxer

import (
	"context"
	"io"
	"time"
)

// UnitID implements protoUnit, returning the concrete rex block ID this stream
// is attached to.
func (s *rexStream) UnitID() string { return s.blockID }

// AttachNotice implements ProtoNoticer, returning the fallback dim notice
// shown at most once per SSH session when Replay is unavailable or fails.
func (s *rexStream) AttachNotice() []byte {
	return []byte(RexAttachNotice)
}

// Read returns live VT output bytes from the rex terminal block, already
// stripped of the initial GHOSTSNP snapshot and Rex channel-nonce APC records.
func (s *rexStream) Read(p []byte) (int, error) {
	if s.bufCond == nil {
		return 0, io.EOF
	}
	s.bufMu.Lock()
	defer s.bufMu.Unlock()
	for len(s.liveBuf) == 0 && s.readErr == nil {
		s.bufCond.Wait()
	}
	if len(s.liveBuf) > 0 {
		n := copy(p, s.liveBuf)
		s.liveBuf = s.liveBuf[n:]
		if len(s.liveBuf) == 0 {
			s.liveBuf = s.liveBuf[:0]
		}
		return n, nil
	}
	return 0, s.readErr
}

// rexFocusTimeout bounds Focus/Blur RPC sequences (own_block + resize, or
// disown_block) so a slow rex server cannot wedge the sequential control loop
// for 10-20s.
var rexFocusTimeout = 3 * time.Second

// boundContext derives a context from ctx that is also cancelled when s.ctx
// ends, preserving caller deadlines and values. Callers must defer the returned
// cancel func.
func (s *rexStream) boundContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		if s.ctx != nil {
			return s.ctx, func() {}
		}
		return context.Background(), func() {}
	}
	if s.ctx == nil {
		return ctx, func() {}
	}
	merged, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	if s.ctx.Err() != nil {
		cancel()
	}
	return merged, func() {
		stop()
		cancel()
	}
}

// FocusContext implements ProtoContextFocuser by claiming block ownership
// (mode="take") and resizing the block within ctx's deadline (and s.ctx).
func (s *rexStream) FocusContext(ctx context.Context) error {
	if s.ctrl == nil {
		return nil
	}
	fctx, cancel := s.boundContext(ctx)
	defer cancel()
	return s.takeOwnership(fctx)
}

// Focus implements ProtoFocuser by claiming block ownership (mode="take") and
// resizing the block to the client's recorded geometry, bounded by rexFocusTimeout.
func (s *rexStream) Focus() error {
	ctx, cancel := context.WithTimeout(context.Background(), rexFocusTimeout)
	defer cancel()
	return s.FocusContext(ctx)
}

// BlurContext implements ProtoContextFocuser by releasing block ownership via
// session.disown_block within ctx's deadline (and s.ctx). Ignores bad_request
// when the block is already closed.
func (s *rexStream) BlurContext(ctx context.Context) error {
	if s.ctrl == nil {
		return nil
	}
	fctx, cancel := s.boundContext(ctx)
	defer cancel()
	s.ownOpMu.Lock()
	defer s.ownOpMu.Unlock()
	_, err := s.ctrl.Call(fctx, "session.disown_block", map[string]any{
		"session_id": s.sessionID,
		"block_ids":  []string{s.blockID},
	})
	s.setOwning(false)
	if err != nil && isRexBadRequest(err) {
		return nil
	}
	return err
}

// Blur implements ProtoFocuser by releasing block ownership via
// session.disown_block, bounded by rexFocusTimeout.
func (s *rexStream) Blur() error {
	ctx, cancel := context.WithTimeout(context.Background(), rexFocusTimeout)
	defer cancel()
	return s.BlurContext(ctx)
}

// ReleaseSize implements ProtoSizeReleaser: clears recorded client geometry so
// subsequent Focus/Write calls never resize the block, then releases block
// ownership via Blur.
func (s *rexStream) ReleaseSize() error {
	s.ownMu.Lock()
	s.lastCols, s.lastRows = 0, 0
	s.lastCellW, s.lastCellH = 0, 0
	s.ownMu.Unlock()
	return s.Blur()
}

// CurrentSize implements ProtoSizer, returning the block's current grid
// dimensions from resize APCs (or the last applied resize as fallback).
func (s *rexStream) CurrentSize() (uint16, uint16) {
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	if s.coreCols > 0 && s.coreRows > 0 {
		return s.coreCols, s.coreRows
	}
	return s.lastCols, s.lastRows
}

// Write forwards raw terminal input bytes through com.superlogical.terminal.write.
// On real user input (non-empty and not a bare terminal report — see
// isBareTerminalReport) while not owning the block, it dynamically claims
// ownership (mode="take") first.
// Incomplete trailing UTF-8 sequences are held until the next Write, and large
// inputs are split into JSON-safe chunks without breaking multi-byte runes.
func (s *rexStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.clientID != "" && !isBareTerminalReport(p) && !s.isOwning() {
		_ = s.Focus()
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	buf := append(s.utf8Buf, p...)
	send, rem := splitIncompleteUTF8(buf)
	sendStr := string(send)
	s.utf8Buf = append(s.utf8Buf[:0], rem...)
	if len(sendStr) == 0 {
		return len(p), nil
	}

	chunks := rexSplitWriteChunks(sendStr, rexWriteMaxEncodedBytes)
	for _, chunk := range chunks {
		_, err := s.ctrl.Call(s.ctx, "com.superlogical.terminal.write", map[string]any{
			"session_id": s.sessionID,
			"block_id":   s.blockID,
			"args":       map[string]any{"data": chunk},
		})
		if err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s *rexStream) sendResize(ctx context.Context, cols, rows, cellW, cellH uint16) error {
	if s.ctrl == nil || cols == 0 || rows == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	args := map[string]any{
		"columns": cols,
		"rows":    rows,
	}
	if cellW > 0 && cellH > 0 {
		args["cell_width_px"] = cellW
		args["cell_height_px"] = cellH
	}
	_, err := s.ctrl.Call(ctx, "com.superlogical.terminal.resize", map[string]any{
		"session_id": s.sessionID,
		"block_id":   s.blockID,
		"args":       args,
	})
	if err == nil {
		s.ownMu.Lock()
		s.coreCols, s.coreRows = cols, rows
		s.ownMu.Unlock()
	}
	return err
}

// Resize updates the rex block's terminal dimensions via
// com.superlogical.terminal.resize.
func (s *rexStream) Resize(cols, rows uint16) error {
	return s.ResizePixels(cols, rows, 0, 0)
}

// ResizePixels implements protoPixelResizer, recording the client's desired
// terminal geometry and sending com.superlogical.terminal.resize only while
// this stream owns the block.
func (s *rexStream) ResizePixels(cols, rows, cellW, cellH uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	s.ownMu.Lock()
	s.lastCols, s.lastRows = cols, rows
	if cellW > 0 && cellH > 0 {
		s.lastCellW, s.lastCellH = cellW, cellH
	}
	owning := s.owning
	s.ownMu.Unlock()
	if !owning {
		return nil
	}
	s.ownOpMu.Lock()
	defer s.ownOpMu.Unlock()
	s.ownMu.Lock()
	owning = s.owning
	cols, rows, cw, ch := s.lastCols, s.lastRows, s.lastCellW, s.lastCellH
	s.ownMu.Unlock()
	if !owning || cols == 0 || rows == 0 {
		return nil
	}
	return s.sendResize(s.ctx, cols, rows, cw, ch)
}
