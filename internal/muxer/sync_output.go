package muxer

import (
	"bytes"
	"strconv"
)

const (
	// syncOutputBegin enables DEC Mode 2026 (Synchronized Output).
	syncOutputBegin = "\x1b[?2026h"
	// syncOutputEnd disables DEC Mode 2026 (Synchronized Output).
	syncOutputEnd = "\x1b[?2026l"

	// syncOutputMaxPending caps the buffered partial CSI candidate length so a
	// malformed ESC [ ? 00000... sequence cannot grow unboundedly.
	syncOutputMaxPending = 64
)

// syncOutputStripper removes DEC private mode 2026 (Synchronized Output)
// toggles (\x1b[?2026h / \x1b[?2026l, including multi-parameter forms such as
// \x1b[?25;2026l -> \x1b[?25l) from a VT byte stream across arbitrary chunk
// boundaries.
type syncOutputStripper struct {
	pending []byte
}

// Feed processes data and returns filtered bytes, holding any trailing
// incomplete \x1b[?... candidate until subsequent Feed or Flush calls.
func (s *syncOutputStripper) Feed(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	var src []byte
	if len(s.pending) > 0 {
		src = make([]byte, len(s.pending)+len(data))
		copy(src, s.pending)
		copy(src[len(s.pending):], data)
		s.pending = s.pending[:0]
	} else {
		// Fast path: if there is no ESC byte at all, return data directly.
		if bytes.IndexByte(data, 0x1b) < 0 {
			return data
		}
		src = data
	}

	out := make([]byte, 0, len(src))
	i := 0
	for i < len(src) {
		esc := bytes.IndexByte(src[i:], 0x1b)
		if esc < 0 {
			out = append(out, src[i:]...)
			break
		}
		if esc > 0 {
			out = append(out, src[i:i+esc]...)
			i += esc
		}
		// src[i] == 0x1b. Inspect candidate \x1b[?[0-9;]*[hl].
		rem := len(src) - i
		if rem == 1 {
			s.pending = append(s.pending[:0], src[i:]...)
			break
		}
		if src[i+1] != '[' {
			out = append(out, 0x1b)
			i++
			continue
		}
		if rem == 2 {
			s.pending = append(s.pending[:0], src[i:]...)
			break
		}
		if src[i+2] != '?' {
			out = append(out, 0x1b, '[')
			i += 2
			continue
		}
		// Scan digits and semicolons after \x1b[?.
		j := i + 3
		for j < len(src) && j-i < syncOutputMaxPending && ((src[j] >= '0' && src[j] <= '9') || src[j] == ';') {
			j++
		}
		if j-i >= syncOutputMaxPending {
			out = append(out, src[i:j]...)
			i = j
			continue
		}
		if j == len(src) {
			s.pending = append(s.pending[:0], src[i:]...)
			break
		}
		final := src[j]
		if (final == 'h' || final == 'l') && j > i+3 {
			params := src[i+3 : j]
			filtered, changed := filterSyncOutputParams(params)
			if !changed {
				out = append(out, src[i:j+1]...)
			} else if len(filtered) > 0 {
				out = append(out, 0x1b, '[', '?')
				out = append(out, filtered...)
				out = append(out, final)
			}
			// If changed && len(filtered) == 0, drop the entire sequence.
			i = j + 1
			continue
		}
		// Not a DEC private mode set/reset sequence: emit up to j (not
		// consuming src[j], which might itself be 0x1b).
		out = append(out, src[i:j]...)
		i = j
	}
	return out
}

// Flush emits any trailing incomplete escape sequence bytes verbatim and resets
// the stripper state.
func (s *syncOutputStripper) Flush() []byte {
	if len(s.pending) == 0 {
		return nil
	}
	out := make([]byte, len(s.pending))
	copy(out, s.pending)
	s.pending = s.pending[:0]
	return out
}

// filterSyncOutputParams removes any semicolon-delimited parameter equal to
// 2026. It returns the rewritten parameter bytes and whether any parameter was
// removed.
func filterSyncOutputParams(params []byte) ([]byte, bool) {
	if !bytes.Contains(params, []byte("2026")) {
		return params, false
	}
	parts := bytes.Split(params, []byte{';'})
	var kept [][]byte
	removed := false
	for _, part := range parts {
		if len(part) > 0 {
			if v, err := strconv.Atoi(string(part)); err == nil && v == 2026 {
				removed = true
				continue
			}
		}
		kept = append(kept, part)
	}
	if !removed {
		return params, false
	}
	if len(kept) == 0 {
		return nil, true
	}
	return bytes.Join(kept, []byte{';'}), true
}

// stripSynchronizedOutput removes all DEC Mode 2026 toggles from data.
func stripSynchronizedOutput(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	var s syncOutputStripper
	out := s.Feed(data)
	tail := s.Flush()
	if len(tail) == 0 {
		return out
	}
	res := make([]byte, len(out)+len(tail))
	copy(res, out)
	copy(res[len(out):], tail)
	return res
}

// wrapSynchronizedOutput strips any embedded DEC Mode 2026 toggles from data
// and wraps non-empty output in \x1b[?2026h ... \x1b[?2026l so VT terminals
// present the replay atomically in a single frame.
func wrapSynchronizedOutput(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	stripped := stripSynchronizedOutput(data)
	if len(stripped) == 0 {
		return nil
	}
	out := make([]byte, 0, len(syncOutputBegin)+len(stripped)+len(syncOutputEnd))
	out = append(out, syncOutputBegin...)
	out = append(out, stripped...)
	out = append(out, syncOutputEnd...)
	return out
}
