package muxer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Replay implements ProtoReplayer by waiting for GHOSTSNP FINISH + initial
// nonce-tagged resize APC on /api/data (bounded timeout), querying
// com.superlogical.terminal.format (format="vt"), and discarding any live bytes
// buffered before format finished so live output during attach/switch is never
// duplicated.
func (s *rexStream) Replay(ctx context.Context) ([]byte, error) {
	if s.ctrl == nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("rex: control connection not initialized")
	}
	callCtx, cancel := s.replayContext(ctx)
	defer cancel()

	if s.initDone != nil {
		timer := time.NewTimer(rexInitAPCTimeout)
		select {
		case <-s.initDone:
			timer.Stop()
		case <-timer.C:
		case <-callCtx.Done():
			timer.Stop()
			return nil, callCtx.Err()
		}
	}

	out, err := rexReplayBlock(callCtx, s.ctrl, s.sessionID, s.blockID, rexReplayChunkBytes, rexReplayMaxBytes)
	if err != nil {
		if callCtx.Err() != nil {
			return nil, callCtx.Err()
		}
		return nil, err
	}

	// Discard any live bytes buffered before format finished so live output
	// already captured in the snapshot is never duplicated. When the snapshot
	// itself has no visible text (e.g. a freshly spawned shell whose initial
	// prompt arrived while terminal.format was in flight and format only
	// returned ANSI mode/cursor sequences), keep liveBuf so the prompt is not
	// lost.
	if rexHasVisibleText(out) {
		s.bufMu.Lock()
		s.liveBuf = s.liveBuf[:0]
		s.bufMu.Unlock()
	}
	return wrapSynchronizedOutput(out), nil
}

// replayContext derives a context cancelled when either ctx or s.ctx ends,
// returning a cleanup function the caller must defer.
func (s *rexStream) replayContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.ctx == nil {
		if ctx != nil {
			return ctx, func() {}
		}
		return context.Background(), func() {}
	}
	if ctx == nil {
		return s.ctx, func() {}
	}
	merged, cancel := context.WithCancel(s.ctx)
	stop := context.AfterFunc(ctx, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}

func rexReplayBlock(ctx context.Context, ctrl *rexControl, sessionID, blockID string, chunkBytes, maxBytes int) ([]byte, error) {
	if chunkBytes <= 0 {
		chunkBytes = rexReplayChunkBytes
	}
	if maxBytes <= 0 {
		maxBytes = rexReplayMaxBytes
	}
	raw, err := ctrl.Call(ctx, "com.superlogical.terminal.format", map[string]any{
		"session_id": sessionID,
		"block_id":   blockID,
		"args": map[string]any{
			"format":                 "vt",
			"extra_cursor":           true,
			"extra_modes":            true,
			"extra_style":            true,
			"extra_scrolling_region": true,
			"max_bytes":              chunkBytes,
		},
	})
	if err != nil {
		return nil, err
	}
	var first struct {
		Content string `json:"content"`
		EOF     *bool  `json:"eof"`
		ID      uint64 `json:"id"`
		Total   int    `json:"total"`
	}
	if err := json.Unmarshal(raw, &first); err != nil {
		return nil, fmt.Errorf("rex: decode format response: %w", err)
	}
	done := first.ID == 0 || (first.EOF != nil && *first.EOF)
	if done {
		if len(first.Content) > maxBytes {
			prefix := rexLeadingModePrefix(first.Content)
			tail := []byte(first.Content[len(first.Content)-maxBytes:])
			return rexJoinTrimmedReplay(prefix, tail), nil
		}
		return []byte(first.Content), nil
	}

	// Huge scrollback: keep leading terminal mode toggles from the start of
	// the formatted stream and jump straight to the trailing maxBytes window.
	if first.Total > maxBytes {
		prefix := rexLeadingModePrefix(first.Content)
		tail, err := rexReadBlobRange(ctx, ctrl, sessionID, blockID, first.ID, first.Total-maxBytes, first.Total, chunkBytes)
		if err != nil {
			return nil, err
		}
		return rexJoinTrimmedReplay(prefix, tail), nil
	}

	// Multi-chunk replay within budget: read the remainder sequentially.
	rest, err := rexReadBlobRange(ctx, ctrl, sessionID, blockID, first.ID, len(first.Content), first.Total, chunkBytes)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(first.Content)+len(rest))
	out = append(out, first.Content...)
	out = append(out, rest...)
	if len(out) > maxBytes {
		prefix := rexLeadingModePrefix(first.Content)
		return rexJoinTrimmedReplay(prefix, out[len(out)-maxBytes:]), nil
	}
	return out, nil
}

// rexCaptureBlockText fetches a read-only, unwrapped plain-text tail of block
// (at most maxBytes trailing bytes) via com.superlogical.terminal.format. When
// scrollback exceeds maxBytes, it reads only the trailing maxBytes range via
// com.superlogical.terminal.blob_read instead of pulling the entire history.
func rexCaptureBlockText(ctx context.Context, ctrl *rexControl, sessionID, blockID string, maxBytes int) (string, error) {
	if maxBytes <= 0 {
		maxBytes = rexCaptureMaxBytes
	}
	raw, err := ctrl.Call(ctx, "com.superlogical.terminal.format", map[string]any{
		"session_id": sessionID,
		"block_id":   blockID,
		"args": map[string]any{
			"format":    "text",
			"trim":      true,
			"unwrap":    true,
			"max_bytes": maxBytes,
		},
	})
	if err != nil {
		return "", err
	}
	var first struct {
		Content string `json:"content"`
		EOF     *bool  `json:"eof"`
		ID      uint64 `json:"id"`
		Total   int    `json:"total"`
	}
	if err := json.Unmarshal(raw, &first); err != nil {
		return "", fmt.Errorf("rex: decode format text response: %w", err)
	}
	done := first.ID == 0 || (first.EOF != nil && *first.EOF)
	if done {
		if len(first.Content) > maxBytes {
			return rexTrimPartialLeadingLine(first.Content[len(first.Content)-maxBytes:]), nil
		}
		return first.Content, nil
	}

	if first.Total > maxBytes {
		tail, err := rexReadBlobRange(ctx, ctrl, sessionID, blockID, first.ID, first.Total-maxBytes, first.Total, maxBytes)
		if err != nil {
			return "", err
		}
		return rexTrimPartialLeadingLine(string(tail)), nil
	}

	rest, err := rexReadBlobRange(ctx, ctrl, sessionID, blockID, first.ID, len(first.Content), first.Total, maxBytes)
	if err != nil {
		return "", err
	}
	out := make([]byte, 0, len(first.Content)+len(rest))
	out = append(out, first.Content...)
	out = append(out, rest...)
	if len(out) > maxBytes {
		return rexTrimPartialLeadingLine(string(out[len(out)-maxBytes:])), nil
	}
	return string(out), nil
}

// rexTrimPartialLeadingLine drops a truncated leading line after byte-slicing
// the tail of a large capture. When the slice contains no newline (e.g. a
// single >16 KiB unwrapped line), it still advances past any leading UTF-8
// continuation bytes so multi-byte characters are never split into U+FFFD.
func rexTrimPartialLeadingLine(tail string) string {
	if idx := strings.IndexByte(tail, '\n'); idx >= 0 {
		return tail[idx+1:]
	}
	i := 0
	for i < len(tail) && !utf8.RuneStart(tail[i]) {
		i++
	}
	return tail[i:]
}

func rexReadBlobRange(ctx context.Context, ctrl *rexControl, sessionID, blockID string, blobID uint64, startOffset, knownTotal, chunkBytes int) ([]byte, error) {
	if startOffset < 0 {
		startOffset = 0
	}
	var out []byte
	offset := startOffset
	for i := 0; i < rexReplayMaxChunks; i++ {
		raw, err := ctrl.Call(ctx, "com.superlogical.terminal.blob_read", map[string]any{
			"session_id": sessionID,
			"block_id":   blockID,
			"args": map[string]any{
				"id":        blobID,
				"offset":    offset,
				"max_bytes": chunkBytes,
			},
		})
		if err != nil {
			return nil, err
		}
		var chunk struct {
			Data  string `json:"data"`
			EOF   bool   `json:"eof"`
			Total int    `json:"total"`
		}
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return nil, fmt.Errorf("rex: decode blob_read response: %w", err)
		}
		if len(chunk.Data) > 0 {
			out = append(out, chunk.Data...)
			offset += len(chunk.Data)
		}
		total := knownTotal
		if chunk.Total > 0 {
			total = chunk.Total
		}
		if chunk.EOF || len(chunk.Data) == 0 || (total > 0 && offset >= total) {
			return out, nil
		}
	}
	return out, nil
}

// rexHasVisibleText reports whether b contains at least one non-whitespace
// printable byte outside ANSI/VT escape sequences (CSI, OSC, APC/DCS/PM/SOS,
// and 2-byte ESC sequences). Used by Replay to distinguish a genuinely blank
// freshly spawned terminal (whose format output may still contain mode/cursor
// escape sequences) from a populated screen.
func rexHasVisibleText(b []byte) bool {
	for i := 0; i < len(b); {
		c := b[i]
		if c == 0x1b {
			if i+1 >= len(b) {
				break
			}
			next := b[i+1]
			switch next {
			case '[': // CSI: ESC [ params intermediates final(0x40..0x7e)
				i += 2
				for i < len(b) && (b[i] < 0x40 || b[i] > 0x7e) {
					i++
				}
				if i < len(b) {
					i++
				}
			case ']': // OSC: terminated by BEL (0x07) or ST (ESC \)
				i += 2
				for i < len(b) {
					if b[i] == 0x07 {
						i++
						break
					}
					if b[i] == 0x1b && i+1 < len(b) && b[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			case '_', 'P', '^', 'X': // APC, DCS, PM, SOS: terminated by ST (ESC \)
				i += 2
				for i < len(b) {
					if b[i] == 0x1b && i+1 < len(b) && b[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			default: // 2-byte ESC sequence (or 3-byte charset designator)
				i += 2
				if (next == '(' || next == ')' || next == '*' || next == '+') && i < len(b) {
					i++
				}
			}
			continue
		}
		if c > 0x20 && c != 0x7f {
			return true
		}
		i++
	}
	return false
}

// rexLeadingModePrefix extracts leading CSI mode-set/reset sequences
// (`ESC [ ... h` or `ESC [ ... l`, e.g. `?1049h`, `?2004h`, `?25l`) emitted
// at the start of `com.superlogical.terminal.format` output before screen text.
func rexLeadingModePrefix(s string) string {
	i := 0
	for i+2 < len(s) && s[i] == 0x1b && s[i+1] == '[' {
		j := i + 2
		for j < len(s) && s[j] >= 0x20 && s[j] <= 0x3f {
			j++
		}
		if j >= len(s) || (s[j] != 'h' && s[j] != 'l') {
			break
		}
		i = j + 1
	}
	return s[:i]
}

// rexJoinTrimmedReplay trims a tail slice to the next line boundary so we
// never start mid-escape-sequence, then prepends leading mode toggles and SGR
// reset.
func rexJoinTrimmedReplay(prefix string, tail []byte) []byte {
	if idx := bytes.IndexByte(tail, '\n'); idx >= 0 {
		tail = tail[idx+1:]
	}
	out := make([]byte, 0, len(prefix)+len("\x1b[0m")+len(tail))
	out = append(out, prefix...)
	out = append(out, "\x1b[0m"...)
	out = append(out, tail...)
	return out
}
