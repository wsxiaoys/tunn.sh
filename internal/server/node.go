package server

import (
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

type nodeJSON struct {
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
	Restricted  bool      `json:"restricted"`
	Added       time.Time `json:"added"`
}

func toNodeJSON(nd store.Node) nodeJSON {
	return nodeJSON{
		Name:        nd.Name,
		Fingerprint: nd.Fingerprint(),
		Restricted:  nd.Restricted,
		Added:       nd.Added,
	}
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
	case "add":
		return s.cmdNodeAdd(sess, res, ok)
	case "edit":
		return s.cmdNodeEdit(sess, res, ok)
	case "revoke":
		return s.cmdNodeRevoke(sess, res, ok)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown node subcommand %q\n\n", args[0])
		s.writeNodeHelp(sess.Stderr())
		return 2
	}
}

func (s *Server) authorizeNodeAdmin(sess ssh.Session, res store.LookupResult, ok bool) bool {
	return s.authorizeRoomAdmin(sess, res, ok, "manage nodes")
}

func (s *Server) cmdNodeAdd(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		flags: map[string]mgmtFlagKind{
			"--key":        flagSpan,
			"--name":       flagString,
			"--restricted": flagBool,
			"--json":       flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeNodeAddHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeNodeAddHelp(sess)
		return 0
	}
	if !s.authorizeNodeAdmin(sess, res, ok) {
		return 1
	}

	key := opts.str("--key")
	if !opts.has("--key") {
		line, err := readOneLine(sess)
		if err != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
			return 1
		}
		key = line
	}

	roomID := res.Room.ID
	restricted := true
	if opts.has("--restricted") {
		restricted = opts.flag("--restricted")
	}
	addOpts := store.AddNodeOptions{
		Name:       opts.str("--name"),
		Restricted: restricted,
	}
	nd, err := s.Mesh.AddNodeWithOptions(roomID, key, addOpts)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}

	if opts.flag("--json") {
		return writeJSON(sess, toNodeJSON(nd))
	}
	fmt.Fprintf(sess, "added node %s\n", nd.Name)
	return 0
}

func (s *Server) cmdNodeEdit(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "node name",
		flags: map[string]mgmtFlagKind{
			"--name":       flagString,
			"--restricted": flagBool,
			"--json":       flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeNodeEditHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeNodeEditHelp(sess)
		return 0
	}
	if !opts.has("--name") && !opts.has("--restricted") {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: at least one of --name or --restricted is required")
		fmt.Fprintln(sess.Stderr())
		s.writeNodeEditHelp(sess.Stderr())
		return 2
	}
	if !s.authorizeNodeAdmin(sess, res, ok) {
		return 1
	}

	roomID := res.Room.ID
	target := opts.arg(0)
	var editOpts store.EditNodeOptions
	if opts.has("--name") {
		v := opts.str("--name")
		editOpts.NewName = &v
	}
	if opts.has("--restricted") {
		v := opts.flag("--restricted")
		editOpts.Restricted = &v
	}
	editRes, err := s.Mesh.EditNode(roomID, target, editOpts)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	nd := editRes.Node

	if opts.flag("--json") {
		return writeJSON(sess, toNodeJSON(nd))
	}
	if editRes.Renamed {
		fmt.Fprintf(sess, "renamed %s -> %s\n", target, nd.Name)
	} else {
		fmt.Fprintf(sess, "updated %s\n", nd.Name)
	}
	return 0
}

func (s *Server) cmdNodeRevoke(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "node name",
		flags: map[string]mgmtFlagKind{
			"--json": flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeNodeRevokeHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeNodeRevokeHelp(sess)
		return 0
	}
	if !s.authorizeNodeAdmin(sess, res, ok) {
		return 1
	}

	target := opts.arg(0)
	room, found, err := s.Mesh.Store.Room(res.Room.ID)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	if !found {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrNoRoom)
		return 1
	}
	nd, exists := room.Node(target)
	if !exists {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrNoMember)
		return 1
	}

	_, isDevice := room.DeviceByKey(nd.Key)
	if err := s.Mesh.RemoveNode(room.ID, target); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}

	if opts.flag("--json") {
		return writeJSON(sess, struct {
			Name    string `json:"name"`
			Revoked bool   `json:"revoked"`
		}{
			Name:    target,
			Revoked: true,
		})
	}
	if isDevice {
		fmt.Fprintf(sess, "revoked node %s (keeps device access)\n", target)
	} else {
		fmt.Fprintf(sess, "revoked node %s\n", target)
	}
	return 0
}

func (s *Server) writeNodeHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" node <command> [args]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"add [--key <pubkey>] [--name <name>] [--restricted=<bool>] [--json]", "authorize a node key"},
		{"edit <name> [--name <new>] [--restricted=<bool>] [--json]", "rename or restrict a node"},
		{"revoke <name> [--json]", "revoke a node (disconnects if online)"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeNodeAddHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" node add [--key <pubkey>] [--name <name>] [--restricted=<bool>] [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--key <pubkey>", "authorized_keys public key (reads one line from stdin if omitted)"},
		{"--name <name>", "node name (derived from key comment if omitted)"},
		{"--restricted=<bool>", "restrict the node from reaching other nodes (default true)"},
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeNodeEditHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" node edit <name> [--name <new>] [--restricted=<bool>] [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--name <new>", "rename the node (also renames the same key's device entry, if present)"},
		{"--restricted=<bool>", "set whether the node is restricted (true or false)"},
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeNodeRevokeHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" node revoke <name> [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Revokes the node and disconnects it if online. If the same key is also a device,")
	fmt.Fprintln(w, "its device access is kept.")
}
