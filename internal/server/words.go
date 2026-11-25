package server

import (
	"errors"
	"strings"
)

// word is one shell word and its byte span in the raw string.
type word struct {
	s          string
	start, end int
}

// splitWords splits an SSH exec string into words like a POSIX shell would
// (single quotes, double quotes with \ escapes, backslash escapes), without
// any expansion.
func splitWords(s string) ([]string, error) {
	ws, err := splitWordSpans(s)
	var out []string
	for _, w := range ws {
		out = append(out, w.s)
	}
	return out, err
}

func splitWordSpans(s string) ([]word, error) {
	var (
		words []word
		cur   strings.Builder
		inW   bool
		start int
	)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inW && c != ' ' && c != '\t' && c != '\n' {
			start = i
		}
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			if inW {
				words = append(words, word{cur.String(), start, i})
				cur.Reset()
				inW = false
			}
		case c == '\'':
			inW = true
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("unterminated ' quote")
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case c == '"':
			inW = true
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\\n", s[i+1]) >= 0 {
					i++
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New(`unterminated " quote`)
			}
		case c == '\\':
			inW = true
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			}
		default:
			inW = true
			cur.WriteByte(c)
		}
	}
	if inW {
		words = append(words, word{cur.String(), start, len(s)})
	}
	return words, nil
}
