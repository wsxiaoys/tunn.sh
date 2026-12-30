package muxer

import (
	"bytes"
	"unicode/utf8"
)

// isBareTerminalReport reports whether p is nothing but terminal REPORT
// sequences: the answers an engine emits on its own (focus in/out, device
// attributes, DSR, DECRPM, kitty keyboard flags, cursor position, XTWINOPS
// geometry, OSC colour and clipboard replies).
//
// A report is not user activity, so it must NOT claim block ownership the way
// real input does. A program re-asks its queries after a resize, so two clients
// attached to one session would otherwise answer alternately and hand the shared
// terminal size back and forth: whoever answered last would own the block.
func isBareTerminalReport(p []byte) bool {
	if len(p) == 0 {
		return false
	}
	rest := p
	for len(rest) > 0 {
		n := terminalReportLen(rest)
		if n <= 0 {
			return false
		}
		rest = rest[n:]
	}
	return true
}

// terminalReportLen returns the length of the terminal report sequence at the
// start of p, or 0 when p does not begin with a complete one. A request, a key
// event or a plain byte is not a report.
func terminalReportLen(p []byte) int {
	if len(p) < 2 || p[0] != 0x1b {
		return 0
	}
	switch p[1] {
	case '[':
		return csiReportLen(p)
	case ']':
		return stringReplyLen(p) // OSC ... BEL | ESC \
	case 'P', '_', '^':
		return stringReplyLen(p) // DCS / APC / PM ... ESC \
	}
	return 0
}

// stringReplyLen matches a BEL- or ST-terminated string sequence (OSC answers,
// DCS/APC/PM replies). A raw ESC that does not open an ST makes it a non-report,
// so a mixed buffer still claims ownership.
func stringReplyLen(p []byte) int {
	for i := 2; i < len(p); i++ {
		switch {
		case p[i] == 0x07:
			return i + 1
		case p[i] == 0x1b:
			if i+1 < len(p) && p[i+1] == '\\' {
				return i + 2
			}
			return 0
		}
	}
	return 0
}

// csiReportLen matches the CSI answers a terminal engine emits on its own —
// focus in/out, device attributes, DSR, DECRPM, kitty keyboard flags, cursor
// position, XTWINOPS geometry — so they can be told apart from key events, which
// usually share the same CSI shape but carry no private marker.
func csiReportLen(p []byte) int {
	i := 2
	var priv byte
	if i < len(p) && (p[i] == '?' || p[i] == '>' || p[i] == '=') {
		priv = p[i]
		i++
	}
	start := i
	for i < len(p) && p[i] >= 0x20 && p[i] <= 0x3f { // parameter and intermediate bytes
		i++
	}
	if i >= len(p) {
		return 0
	}
	final := p[i]
	body := p[start:i]
	hasSep := bytes.IndexByte(body, ';') >= 0
	switch final {
	case 'c': // DA1 (CSI ? … c) / DA2 (CSI > … c)
		if priv == '?' || priv == '>' {
			return i + 1
		}
	case 'q': // XTVERSION answer (CSI > … q)
		if priv == '>' {
			return i + 1
		}
	case 'y': // DECRPM answer (CSI ? … $ y)
		if priv == '?' && bytes.IndexByte(body, '$') >= 0 {
			return i + 1
		}
	case 'u': // kitty keyboard flags (CSI ? … u); a kitty key event is unprivate
		if priv == '?' {
			return i + 1
		}
	case 'R': // cursor position report (CSI row ; col R)
		if priv == 0 && hasSep {
			return i + 1
		}
	case 't': // XTWINOPS geometry/size answer (CSI 4|6|8;… t)
		if priv == 0 && hasSep {
			return i + 1
		}
	case 'n': // DSR answer (CSI 0 n)
		if priv == 0 && bytes.Equal(body, []byte("0")) {
			return i + 1
		}
	case 'I', 'O': // focus in/out
		if priv == 0 && len(body) == 0 {
			return i + 1
		}
	}
	return 0
}

// jsonEscapedRuneLen returns the byte length of r when JSON-encoded by
// encoding/json inside a string literal.
func jsonEscapedRuneLen(r rune, size int) int {
	if r == utf8.RuneError && size == 1 {
		return 6 // encoding/json replaces each invalid UTF-8 byte with \ufffd
	}
	switch r {
	case '"', '\\':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6 // encoding/json escapes HTML chars and line/paragraph separators as \uXXXX
	}
	if r < 0x20 {
		return 6 // \u00XX (worst-case upper bound; \b/\f/\n/\r/\t are 2, still <= 6)
	}
	return size
}

// rexSplitWriteChunks splits s into non-empty substrings whose JSON-encoded
// length (including surrounding quotes) each fits within maxEncoded bytes,
// without splitting multi-byte UTF-8 runes.
func rexSplitWriteChunks(s string, maxEncoded int) []string {
	if len(s) == 0 {
		return nil
	}
	if maxEncoded < 8 {
		maxEncoded = 8
	}
	var chunks []string
	start := 0
	encLen := 2 // surrounding JSON quotes
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		rl := jsonEscapedRuneLen(r, size)
		if encLen > 2 && encLen+rl > maxEncoded {
			chunks = append(chunks, s[start:i])
			start = i
			encLen = 2
		}
		encLen += rl
		i += size
	}
	if start < len(s) {
		chunks = append(chunks, s[start:])
	}
	return chunks
}

// splitIncompleteUTF8 separates a trailing incomplete UTF-8 rune prefix (up to
// 3 bytes) from buf so it can be completed on the next Write.
func splitIncompleteUTF8(buf []byte) (send, rem []byte) {
	n := len(buf)
	if n == 0 {
		return nil, nil
	}
	// Find the start of the last rune (at most 3 bytes back).
	start := n - 1
	for i := 0; i < 3 && start > 0 && !utf8.RuneStart(buf[start]); i++ {
		start--
	}
	if utf8.FullRune(buf[start:]) {
		return buf, nil
	}
	return buf[:start], buf[start:]
}
