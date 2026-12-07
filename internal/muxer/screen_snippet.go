package muxer

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// CleanScreenSnippet turns a raw captured terminal screen into a compact,
// plain-text tail snippet suitable for E2EE push alerts and Inbox previews:
//
//  1. Strips residual ANSI CSI / OSC / DCS / APC / ESC escape sequences.
//  2. Normalizes CR/CRLF line endings and removes C0/DEL/C1 control bytes.
//  3. Trims whitespace and enclosing box-border glyphs (`│`, `┃`, `║`) per line,
//     dropping blank lines and pure box-drawing / rule / separator lines.
//  4. Trims unmistakable bottom TUI shortcut/status-bar footer chrome from the
//     tail so real prompt text and numbered choices stay inside the window.
//  5. Keeps the last maxLines meaningful lines (in top-to-bottom order) and
//     truncates UTF-8-safely by rune to at most maxBytes bytes (appending "…"
//     when truncated).
func CleanScreenSnippet(raw string, maxLines, maxBytes int) string {
	if raw == "" || maxLines <= 0 || maxBytes <= 0 {
		return ""
	}
	stripped := stripANSI(raw)
	stripped = strings.ReplaceAll(stripped, "\r\n", "\n")
	stripped = strings.ReplaceAll(stripped, "\r", "\n")

	rawLines := strings.Split(stripped, "\n")
	lines := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		cleaned := cleanSnippetLine(line)
		if cleaned == "" || isRuleOrBorderLine(cleaned) {
			continue
		}
		lines = append(lines, cleaned)
	}

	// Trim unmistakable TUI bottom footer / shortcut / status chrome from the
	// tail only, so real prompts and error messages above are never discarded.
	for len(lines) > 0 && isTuiFooterNoise(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}

	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}

	joined := joinSnippetLinesWithinCap(lines, maxBytes)
	return truncateSnippetUTF8(joined, maxBytes)
}

// joinSnippetLinesWithinCap joins lines with "\n". When the combined output
// exceeds maxBytes across multiple lines, it allocates space via water-filling
// so short trailing choices (e.g. "❯ 1. Yes", "2. No") stay intact while any
// single long unwrapped line (e.g. a 300B command) shrinks to fit.
func joinSnippetLinesWithinCap(lines []string, maxBytes int) string {
	joined := strings.Join(lines, "\n")
	if len(joined) <= maxBytes || len(lines) <= 1 {
		return joined
	}
	avail := maxBytes - (len(lines) - 1)
	if avail < len(lines)*4 {
		return joined
	}

	out := make([]string, len(lines))
	copy(out, lines)
	fixed := make([]bool, len(out))
	remainingBytes := avail
	remainingCount := len(out)

	for remainingCount > 0 {
		share := remainingBytes / remainingCount
		progressed := false
		for i, line := range out {
			if fixed[i] {
				continue
			}
			if len(line) <= share {
				fixed[i] = true
				remainingBytes -= len(line)
				remainingCount--
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}

	if remainingCount > 0 {
		baseCap := remainingBytes / remainingCount
		extra := remainingBytes % remainingCount
		for i, line := range out {
			if fixed[i] {
				continue
			}
			capBytes := baseCap
			if extra > 0 {
				capBytes++
				extra--
			}
			out[i] = truncateSnippetUTF8(line, capBytes)
		}
	}
	return strings.Join(out, "\n")
}

// stripANSI removes 7-bit ESC sequences (CSI, OSC, DCS/SOS/PM/APC, and short
// ESC sequences) and 8-bit C1 CSI/OSC sequences from s.
func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if c == 0x1b {
			if i+1 >= n {
				break
			}
			next := s[i+1]
			switch next {
			case '[':
				// CSI: ESC [ params intermediates final (0x40..0x7E)
				i += 2
				for i < n && s[i] >= 0x30 && s[i] <= 0x3f {
					i++
				}
				for i < n && s[i] >= 0x20 && s[i] <= 0x2f {
					i++
				}
				if i < n && s[i] >= 0x40 && s[i] <= 0x7e {
					i++
				}
			case ']':
				// OSC: ESC ] ... (BEL | ST)
				i += 2
				for i < n {
					if s[i] == 0x07 {
						i++
						break
					}
					if s[i] == 0x1b && i+1 < n && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			case 'P', 'X', '^', '_':
				// DCS, SOS, PM, APC: terminated by ST (ESC \) or BEL.
				i += 2
				for i < n {
					if s[i] == 0x07 {
						i++
						break
					}
					if s[i] == 0x1b && i+1 < n && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			default:
				// Short ESC sequence: ESC intermediates(0x20..0x2F)* final(0x30..0x7E).
				i++
				for i < n && s[i] >= 0x20 && s[i] <= 0x2f {
					i++
				}
				if i < n && s[i] >= 0x30 && s[i] <= 0x7e {
					i++
				}
			}
			continue
		}
		// 8-bit C1 CSI (U+009B -> 0xC2 0x9B) and OSC (U+009D -> 0xC2 0x9D).
		if c == 0xc2 && i+1 < n && (s[i+1] == 0x9b || s[i+1] == 0x9d) {
			kind := s[i+1]
			i += 2
			if kind == 0x9b {
				for i < n && s[i] >= 0x30 && s[i] <= 0x3f {
					i++
				}
				for i < n && s[i] >= 0x20 && s[i] <= 0x2f {
					i++
				}
				if i < n && s[i] >= 0x40 && s[i] <= 0x7e {
					i++
				}
			} else {
				for i < n {
					if s[i] == 0x07 {
						i++
						break
					}
					if s[i] == 0xc2 && i+1 < n && s[i+1] == 0x9c {
						i += 2
						break
					}
					if s[i] == 0x1b && i+1 < n && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			}
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// cleanSnippetLine strips C0/DEL/C1 control characters, converts tabs to spaces,
// trims surrounding whitespace, and strips enclosing vertical box borders.
func cleanSnippetLine(line string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, line)
	cleaned = strings.TrimSpace(cleaned)
	for cleaned != "" {
		trimmed := strings.TrimFunc(cleaned, isVerticalBoxBorder)
		trimmed = strings.TrimSpace(trimmed)
		if trimmed == cleaned {
			break
		}
		cleaned = trimmed
	}
	return cleaned
}

func isVerticalBoxBorder(r rune) bool {
	switch r {
	case '│', '┃', '║', '┆', '┇', '┊', '┋', '▏', '▕':
		return true
	}
	return false
}

// isRuleOrBorderLine reports whether line consists solely of whitespace,
// box-drawing / block-element glyphs, or ASCII/Unicode horizontal rule and
// border characters.
func isRuleOrBorderLine(line string) bool {
	for _, r := range line {
		if unicode.IsSpace(r) {
			continue
		}
		if (r >= 0x2500 && r <= 0x257f) || (r >= 0x2580 && r <= 0x259f) {
			continue
		}
		switch r {
		case '-', '_', '=', '~', '*', '+', '|', '/', '\\', '.', ':', '·', '•', '–', '—', '―', '‒', '‾', '¯':
			continue
		}
		return false
	}
	return true
}

// isTuiFooterNoise identifies unmistakable TUI bottom keyhint, mode-toggle,
// bare empty prompt, or model/context status-bar lines. It is applied only to
// trailing lines from the bottom so real prompt text or errors above are never
// dropped.
func isTuiFooterNoise(line string) bool {
	if line == "" {
		return true
	}
	// Bare empty prompt glyph at the bottom of a TUI input box.
	switch line {
	case "❯", ">", "›", "»", "$", "%":
		return true
	}

	lower := strings.ToLower(line)

	// Unmistakable TUI keyboard shortcut / navigation hint footers.
	for _, sub := range []string{
		"? for shortcuts",
		"shift+tab to cycle",
		"esc to cancel",
		"esc to interrupt",
		"esc to dismiss",
		"ctrl+c to cancel",
		"ctrl+c to exit",
		"ctrl+c again to exit",
		"ctrl+d to exit",
		"↑/↓ to navigate",
		"enter to select",
		"enter to confirm",
		"tab to amend",
		"tab to add additional instructions",
		"ctrl+e to explain",
	} {
		if strings.Contains(lower, sub) {
			return true
		}
	}

	// Bottom agent status bar lines (e.g. "Opus 4.6 | 42% ctx | ~/repo",
	// "gpt-5.4 · 85% context left · ~/repo", "claude | 42.1k tokens | ~/repo").
	// Require both a status-bar separator and a context/numeric-token metric
	// (and no error keywords) so real API/auth errors mentioning "tokens" or
	// percentages are never dropped.
	hasStatusSep := strings.Contains(line, " | ") ||
		strings.Contains(line, " · ") ||
		strings.Contains(line, " • ")
	if hasStatusSep && !hasErrorKeyword(lower) && (strings.Contains(lower, "% ctx") ||
		strings.Contains(lower, "% context") ||
		strings.Contains(lower, "% left") ||
		hasNumericTokenMetric(lower)) {
		return true
	}
	if strings.HasPrefix(lower, "context:") && strings.Contains(lower, "%") {
		return true
	}

	return false
}

func hasErrorKeyword(lower string) bool {
	for _, kw := range []string{"error", "failed", "invalid", "denied", "exceeded", "remaining", "limit", "panic", "fatal"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// hasNumericTokenMetric reports whether lower contains a status-bar token count
// such as "42.1k tokens", "12,340 tokens", or "8500 tok".
func hasNumericTokenMetric(lower string) bool {
	fields := strings.Fields(lower)
	for i := 1; i < len(fields); i++ {
		if !strings.HasPrefix(fields[i], "token") {
			continue
		}
		prev := strings.TrimRight(fields[i-1], "km")
		if prev == "" {
			continue
		}
		hasDigit := false
		allNum := true
		for _, r := range prev {
			if r >= '0' && r <= '9' {
				hasDigit = true
				continue
			}
			if r == '.' || r == ',' {
				continue
			}
			allNum = false
			break
		}
		if hasDigit && allNum {
			return true
		}
	}
	return false
}

// truncateSnippetUTF8 truncates s to at most maxBytes UTF-8 bytes without
// splitting a multi-byte rune, appending "…" when truncated (still strictly
// <= maxBytes bytes).
func truncateSnippetUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…" // 3 UTF-8 bytes
	if maxBytes < len(ellipsis) {
		return truncateUTF8Bytes(s, maxBytes)
	}
	prefix := truncateUTF8Bytes(s, maxBytes-len(ellipsis))
	prefix = strings.TrimRight(prefix, " \t\n")
	if prefix == "" {
		return ellipsis
	}
	return prefix + ellipsis
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}
