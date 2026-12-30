package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

type mgmtFlagKind int

const (
	flagBool mgmtFlagKind = iota
	flagString
	flagSpan
	flagRepeat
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
	multi  map[string][]string
	bools  map[string]bool
	seen   map[string]bool
}

func (p mgmtParsed) has(flag string) bool      { return p.seen[flag] }
func (p mgmtParsed) str(flag string) string    { return p.values[flag] }
func (p mgmtParsed) strs(flag string) []string { return p.multi[flag] }
func (p mgmtParsed) flag(flag string) bool     { return p.bools[flag] }
func (p mgmtParsed) arg(i int) string {
	if i < len(p.pos) {
		return p.pos[i]
	}
	return ""
}

type mgmtHelp struct {
	usage  string
	rows   [][2]string
	footer []string
}

type mgmtHandler func(ssh.Session, store.LookupResult, bool) int

var (
	jsonOnlyFlags = map[string]mgmtFlagKind{"--json": flagBool}
	jsonFlagRows  = [][2]string{{"--json", "print result as JSON"}}
)

func writeMgmtHelp(w io.Writer, usage string, rows [][2]string, footer ...string) {
	fmt.Fprintln(w, "usage: "+usage)
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	for _, r := range rows {
		fmt.Fprintf(tw, "  %s\t%s\n", r[0], r[1])
	}
	tw.Flush()
	if len(footer) > 0 {
		fmt.Fprintln(w)
		for _, line := range footer {
			fmt.Fprintln(w, line)
		}
	}
}

func (h mgmtHelp) write(w io.Writer, sshCmd string) {
	writeMgmtHelp(w, sshCmd+" "+h.usage, h.rows, h.footer...)
}

func (s *Server) mgmtUsageErr(sess ssh.Session, msg string, help mgmtHelp) int {
	fmt.Fprintf(sess.Stderr(), "tunn.sh: %s\n\n", msg)
	help.write(sess.Stderr(), s.Public.SSH())
	return 2
}

func (s *Server) dispatchMgmtGroup(sess ssh.Session, group string, args []string, res store.LookupResult, ok bool, help mgmtHelp, subs map[string]mgmtHandler) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		help.write(sess, s.Public.SSH())
		return 0
	}
	if fn, exists := subs[args[0]]; exists {
		return fn(sess, res, ok)
	}
	return s.mgmtUsageErr(sess, fmt.Sprintf("unknown %s subcommand %q", group, args[0]), help)
}

func (s *Server) parseMgmtSubcmd(sess ssh.Session, posName string, flags map[string]mgmtFlagKind, help mgmtHelp) (mgmtParsed, int, bool) {
	spec := mgmtSpec{flags: flags}
	if posName != "" {
		spec.minPos, spec.maxPos, spec.posName = 1, 1, posName
	}
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, spec)
	if err != nil {
		return opts, s.mgmtUsageErr(sess, err.Error(), help), false
	}
	if opts.help {
		help.write(sess, s.Public.SSH())
		return opts, 0, false
	}
	return opts, 0, true
}

func readMgmtKey(sess ssh.Session, opts mgmtParsed) (string, bool) {
	if opts.has("--key") {
		return opts.str("--key"), true
	}
	line, err := readOneLine(sess)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return "", false
	}
	return line, true
}

// parseMgmtArgs parses a room-management subcommand from the raw SSH exec
// string. OpenSSH joins caller argv with spaces, so multi-word values like
// `--note "gpu box"` and `--key "ssh-ed25519 AAAA..."` arrive unquoted.
//
// skip is the number of leading command words (e.g. 2 for `node add`).
// Positional arguments precede flags; flagSpan flags consume raw spans until
// the next known flag (or any unquoted `--...` token).
func parseMgmtArgs(raw string, skip int, spec mgmtSpec) (mgmtParsed, error) {
	out := mgmtParsed{
		values: map[string]string{},
		multi:  map[string][]string{},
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

				case flagSpan:
					j := i + 1
					for j < len(words) && !isFlag(words[j]) {
						j++
					}
					var v string
					if hasEq {
						if eqVal == "" {
							return out, fmt.Errorf("%s requires a value", name)
						}
						v = eqVal
						if j > i+1 {
							v += " " + raw[words[i+1].start:words[j-1].end]
						}
					} else {
						switch j - (i + 1) {
						case 0:
							return out, fmt.Errorf("%s requires a value", name)
						case 1:
							v = words[i+1].s
						default:
							v = raw[words[i+1].start:words[j-1].end]
						}
						if strings.TrimSpace(v) == "" {
							return out, fmt.Errorf("%s requires a value", name)
						}
					}
					out.values[name] = v
					out.seen[name] = true
					i = j - 1

				case flagRepeat:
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
					out.multi[name] = append(out.multi[name], v)
					out.seen[name] = true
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
