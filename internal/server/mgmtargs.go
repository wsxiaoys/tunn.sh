package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

type mgmtFlagKind int

const (
	flagBool mgmtFlagKind = iota
	flagString
	flagSpan
	flagSpanAllowEmpty
)

type mgmtSpec struct {
	minPos  int
	maxPos  int
	posName string
	flags   map[string]mgmtFlagKind
}

type mgmtParsed struct {
	help   bool
	pos    []string
	values map[string]string
	bools  map[string]bool
	seen   map[string]bool
}

func (p mgmtParsed) has(flag string) bool   { return p.seen[flag] }
func (p mgmtParsed) str(flag string) string { return p.values[flag] }
func (p mgmtParsed) flag(flag string) bool  { return p.bools[flag] }
func (p mgmtParsed) arg(i int) string {
	if i < len(p.pos) {
		return p.pos[i]
	}
	return ""
}

// parseMgmtArgs parses a room-management subcommand from the raw SSH exec
// string. OpenSSH joins caller argv with spaces, so multi-word values like
// `--note "gpu box"` and `--key "ssh-ed25519 AAAA..."` arrive unquoted.
//
// skip is the number of leading command words (e.g. 2 for `node add`).
// Positional arguments precede flags; flagSpan / flagSpanAllowEmpty flags
// consume raw spans until the next known flag (or any unquoted `--...` token).
func parseMgmtArgs(raw string, skip int, spec mgmtSpec) (mgmtParsed, error) {
	out := mgmtParsed{
		values: map[string]string{},
		bools:  map[string]bool{},
		seen:   map[string]bool{},
	}
	words, err := splitWordSpans(raw)
	if err != nil {
		return out, err
	}
	if len(words) < skip {
		return out, errors.New("bad command")
	}

	isFlag := func(w word) bool {
		if w.s == "-h" || w.s == "--help" {
			return true
		}
		if w.s == "--" && w.start < len(raw) && raw[w.start] != '"' && raw[w.start] != '\'' {
			return true
		}
		if _, ok := spec.flags[w.s]; ok {
			return true
		}
		if k, _, hasEq := strings.Cut(w.s, "="); hasEq {
			if _, ok := spec.flags[k]; ok {
				return true
			}
		}
		return len(w.s) > 2 && strings.HasPrefix(w.s, "--") && w.start < len(raw) && raw[w.start] != '"' && raw[w.start] != '\''
	}

	endOfFlags := false
	for i := skip; i < len(words); i++ {
		w := words[i].s
		if !endOfFlags {
			if w == "--" {
				endOfFlags = true
				continue
			}
			if w == "-h" || w == "--help" {
				out.help = true
				return out, nil
			}
			if strings.HasPrefix(w, "-") {
				name, eqVal, hasEq := strings.Cut(w, "=")
				kind, ok := spec.flags[name]
				if !ok {
					return out, fmt.Errorf("unknown flag %s", w)
				}
				switch kind {
				case flagBool:
					val := true
					if hasEq {
						b, err := strconv.ParseBool(eqVal)
						if err != nil {
							return out, fmt.Errorf("%s requires a boolean value (true or false)", name)
						}
						val = b
					}
					out.bools[name] = val
					out.seen[name] = true

				case flagString:
					var v string
					if hasEq {
						v = strings.TrimSpace(eqVal)
						if v == "" {
							return out, fmt.Errorf("%s requires a value", name)
						}
					} else {
						if i+1 >= len(words) {
							return out, fmt.Errorf("%s requires a value", name)
						}
						v = strings.TrimSpace(words[i+1].s)
						if v == "" || strings.HasPrefix(v, "-") {
							return out, fmt.Errorf("%s requires a value", name)
						}
						i++
					}
					out.values[name] = v
					out.seen[name] = true

				case flagSpan, flagSpanAllowEmpty:
					allowEmpty := kind == flagSpanAllowEmpty
					if hasEq {
						v := eqVal
						if v == "" {
							if !allowEmpty {
								return out, fmt.Errorf("%s requires a value", name)
							}
						} else {
							j := i + 1
							for j < len(words) && !isFlag(words[j]) {
								j++
							}
							if j > i+1 {
								v = v + " " + raw[words[i+1].start:words[j-1].end]
								i = j - 1
							}
						}
						out.values[name] = v
						out.seen[name] = true
					} else {
						j := i + 1
						for j < len(words) && !isFlag(words[j]) {
							j++
						}
						n := j - (i + 1)
						if n == 0 {
							if allowEmpty {
								return out, fmt.Errorf("%s requires a value (use %s= to clear)", name, name)
							}
							return out, fmt.Errorf("%s requires a value", name)
						}
						var v string
						if n == 1 {
							v = words[i+1].s
						} else {
							v = raw[words[i+1].start:words[j-1].end]
						}
						if !allowEmpty && strings.TrimSpace(v) == "" {
							return out, fmt.Errorf("%s requires a value", name)
						}
						out.values[name] = v
						out.seen[name] = true
						i = j - 1
					}
				}
				continue
			}
		}

		if len(out.pos) >= spec.maxPos {
			return out, fmt.Errorf("unexpected argument %q", w)
		}
		out.pos = append(out.pos, w)
	}

	if len(out.pos) < spec.minPos {
		return out, fmt.Errorf("missing %s", spec.posName)
	}
	return out, nil
}

func (s *Server) authorizeRoomAdmin(sess ssh.Session, res store.LookupResult, ok bool, what string) bool {
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return false
	}
	if !res.IsDevice() {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is node %s, not a device; only a device key may %s\n", res.Name(), what)
		return false
	}
	return true
}

func readOneLine(r io.Reader) (string, error) {
	sc := bufio.NewScanner(r)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return "", err
		}
		return "", nil
	}
	return strings.TrimSpace(sc.Text()), nil
}

func writeJSON(w io.Writer, v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(w, "tunn.sh: %v\n", err)
		return 1
	}
	fmt.Fprintln(w, string(b))
	return 0
}
