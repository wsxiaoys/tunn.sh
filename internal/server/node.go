package server

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

type nodeSetOpts struct {
	help    bool
	target  string
	hasName bool
	name    string
	hasNote bool
	note    string
}

type nodeRmOpts struct {
	help   bool
	target string
	force  bool
}

func (s *Server) cmdNode(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	if len(args) == 0 {
		s.writeNodeHelp(sess)
		return 0
	}
	switch args[0] {
	case "help", "-h", "--help":
		s.writeNodeHelp(sess)
		return 0
	case "set":
		return s.cmdNodeSet(sess, res, ok)
	case "rm":
		return s.cmdNodeRm(sess, args[1:], res, ok)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown node subcommand %q\n\n", args[0])
		s.writeNodeHelp(sess.Stderr())
		return 2
	}
}

func (s *Server) authorizeNodeAdmin(sess ssh.Session, res store.LookupResult, ok bool) bool {
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return false
	}
	if res.IsApp() {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a paired app (%s) and is access-only; it cannot manage nodes (use an ssh device key instead)\n", res.Name())
		return false
	}
	if !res.IsDevice() || res.Device.Kind != store.KindSSH {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is node %s, not a device; only an ssh device key may manage nodes\n", res.Name())
		return false
	}
	return true
}

// parseNodeSetArgs parses `node set <name> [--name <new>] [--note <text>]` from
// the raw SSH exec string. OpenSSH joins the caller's argv with spaces, so
// `node set box1 --note "gpu box"` arrives as `node set box1 --note gpu box`.
// Once <name> has been seen, --note consumes words up to the next known flag;
// if <name> has not yet been seen, --note takes a single word so the trailing
// <name> is preserved.
func parseNodeSetArgs(raw string) (nodeSetOpts, error) {
	var o nodeSetOpts
	words, err := splitWordSpans(raw)
	if err != nil {
		return o, err
	}
	if len(words) < 2 || words[0].s != "node" || words[1].s != "set" {
		return o, errors.New("bad command")
	}
	isFlag := func(w word) bool {
		switch w.s {
		case "--name", "--note", "-h", "--help":
			return true
		}
		if strings.HasPrefix(w.s, "--name=") || strings.HasPrefix(w.s, "--note=") {
			return true
		}
		return len(w.s) > 2 && strings.HasPrefix(w.s, "--") && w.start < len(raw) && raw[w.start] != '"' && raw[w.start] != '\''
	}
	for i := 2; i < len(words); i++ {
		w := words[i].s
		switch {
		case w == "-h" || w == "--help":
			o.help = true
			return o, nil
		case strings.HasPrefix(w, "--name="):
			_, v, _ := strings.Cut(w, "=")
			v = strings.TrimSpace(v)
			if v == "" {
				return o, errors.New("--name requires a value")
			}
			o.name = v
			o.hasName = true
		case w == "--name":
			if i+1 >= len(words) {
				return o, errors.New("--name requires a value")
			}
			v := strings.TrimSpace(words[i+1].s)
			if v == "" || strings.HasPrefix(v, "-") {
				return o, errors.New("--name requires a value")
			}
			o.name = v
			o.hasName = true
			i++
		case strings.HasPrefix(w, "--note="):
			_, v, _ := strings.Cut(w, "=")
			if o.target != "" && v != "" {
				j := i + 1
				for j < len(words) && !isFlag(words[j]) {
					j++
				}
				if j > i+1 {
					v = v + " " + raw[words[i+1].start:words[j-1].end]
					i = j - 1
				}
			}
			o.note = v
			o.hasNote = true
		case w == "--note":
			if o.target == "" {
				if i+1 >= len(words) || isFlag(words[i+1]) {
					return o, errors.New("--note requires a value (use --note= to clear)")
				}
				o.note = words[i+1].s
				o.hasNote = true
				i++
				continue
			}
			j := i + 1
			for j < len(words) && !isFlag(words[j]) {
				j++
			}
			switch n := j - (i + 1); {
			case n == 0:
				return o, errors.New("--note requires a value (use --note= to clear)")
			case n == 1:
				o.note = words[i+1].s
			default:
				o.note = raw[words[i+1].start:words[j-1].end]
			}
			o.hasNote = true
			i = j - 1
		case strings.HasPrefix(w, "-"):
			return o, fmt.Errorf("unknown flag %s", w)
		default:
			if o.target != "" {
				return o, fmt.Errorf("unexpected argument %q", w)
			}
			o.target = w
		}
	}
	if o.target == "" {
		return o, errors.New("missing node name")
	}
	if !o.hasName && !o.hasNote {
		return o, errors.New("at least one of --name or --note is required")
	}
	return o, nil
}

func (s *Server) cmdNodeSet(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseNodeSetArgs(sess.RawCommand())
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeNodeSetHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeNodeSetHelp(sess)
		return 0
	}
	if !s.authorizeNodeAdmin(sess, res, ok) {
		return 1
	}

	roomID := res.Room.ID
	curName := opts.target
	renamed := false

	if opts.hasName {
		if opts.name != curName {
			if _, err := s.Mesh.UpdateNode(roomID, curName, opts.name); err != nil {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
				return 1
			}
			curName = opts.name
			renamed = true
		} else {
			room, found, err := s.Mesh.Store.Room(roomID)
			if err != nil {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
				return 1
			}
			if !found {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrNoRoom)
				return 1
			}
			if _, exists := room.Node(curName); !exists {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrNoMember)
				return 1
			}
		}
	}

	if opts.hasNote {
		if _, err := s.Mesh.SetNodeNote(roomID, curName, opts.note); err != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
			return 1
		}
	}

	if renamed {
		fmt.Fprintf(sess, "renamed %s -> %s\n", opts.target, curName)
	} else {
		fmt.Fprintf(sess, "updated %s\n", curName)
	}
	return 0
}

func parseNodeRmArgs(args []string) (nodeRmOpts, error) {
	var o nodeRmOpts
	for _, a := range args {
		switch {
		case a == "-h" || a == "--help":
			o.help = true
			return o, nil
		case a == "-f" || a == "--force":
			o.force = true
		case strings.HasPrefix(a, "-"):
			return o, fmt.Errorf("unknown flag %s", a)
		default:
			if o.target != "" {
				return o, fmt.Errorf("unexpected argument %q", a)
			}
			o.target = a
		}
	}
	if o.target == "" {
		return o, errors.New("missing node name")
	}
	return o, nil
}

func (s *Server) cmdNodeRm(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	opts, err := parseNodeRmArgs(args)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeNodeRmHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeNodeRmHelp(sess)
		return 0
	}
	if !s.authorizeNodeAdmin(sess, res, ok) {
		return 1
	}

	room, found, err := s.Mesh.Store.Room(res.Room.ID)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	if !found {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrNoRoom)
		return 1
	}
	nd, exists := room.Node(opts.target)
	if !exists {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrNoMember)
		return 1
	}

	if !opts.force {
		for _, on := range s.Mesh.Online(room.ID) {
			if on.Key == nd.Key {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: node %q is online; pass --force to disconnect and remove it\n", opts.target)
				return 1
			}
		}
	}

	_, isDevice := room.DeviceByKey(nd.Key)
	if err := s.Mesh.RemoveNode(room.ID, opts.target); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}

	if isDevice {
		fmt.Fprintf(sess, "removed %s (keeps ssh access)\n", opts.target)
	} else {
		fmt.Fprintf(sess, "removed %s\n", opts.target)
	}
	return 0
}

func (s *Server) writeNodeHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" node <command> [args]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"set <name> [--name <new>] [--note <text>]", "rename a node or set/clear its note (--note= clears)"},
		{"rm <name> [-f|--force]", "remove a node (--force disconnects an online node)"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeNodeSetHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" node set <name> [--name <new>] [--note <text>]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--name <new>", "rename the node"},
		{"--note <text>", "set the node's note (--note= clears it)"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeNodeRmHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" node rm <name> [-f|--force]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"-f, --force", "disconnect and remove the node if it is currently online"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}
