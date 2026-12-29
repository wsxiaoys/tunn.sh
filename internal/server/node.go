package server

import (
	"fmt"
	"time"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

type nodeJSON struct {
	Name        string    `json:"name"`
	Room        string    `json:"room,omitempty"`
	Fingerprint string    `json:"fingerprint"`
	Restricted  bool      `json:"restricted"`
	Added       time.Time `json:"added"`
}

func toNodeJSON(nd store.Node, roomID string) nodeJSON {
	return nodeJSON{
		Name:        nd.Name,
		Room:        roomID,
		Fingerprint: nd.Fingerprint(),
		Restricted:  nd.Restricted,
		Added:       nd.Added,
	}
}

var (
	nodeHelp = mgmtHelp{
		usage: "node <command> [args]",
		rows: [][2]string{
			{"add [--key <pubkey>] [--name <name>] [--restricted=<bool>] [--json]", "authorize a node key"},
			{"edit <name> [--name <new>] [--restricted=<bool>] [--json]", "rename or restrict a node"},
			{"revoke <name> [--json]", "revoke a node (disconnects if online)"},
		},
	}
	nodeAddHelp = mgmtHelp{
		usage: "node add [--key <pubkey>] [--name <name>] [--restricted=<bool>] [--json]",
		rows: [][2]string{
			{"--key <pubkey>", "authorized_keys public key (reads one line from stdin if omitted)"},
			{"--name <name>", "node name (derived from key comment if omitted)"},
			{"--restricted=<bool>", "restrict the node from reaching other nodes (default true)"},
			{"--json", "print result as JSON"},
		},
	}
	nodeEditHelp = mgmtHelp{
		usage: "node edit <name> [--name <new>] [--restricted=<bool>] [--json]",
		rows: [][2]string{
			{"--name <new>", "rename the node (also renames the same key's device entry, if present)"},
			{"--restricted=<bool>", "set whether the node is restricted (true or false)"},
			{"--json", "print result as JSON"},
		},
	}
	nodeRevokeHelp = mgmtHelp{
		usage: "node revoke <name> [--json]",
		rows:  jsonFlagRows,
		footer: []string{
			"Revokes the node and disconnects it if online. If the same key is also a device,",
			"its device access is kept.",
		},
	}
)

func (s *Server) cmdNode(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	return s.dispatchMgmtGroup(sess, "node", args, res, ok, nodeHelp, map[string]mgmtHandler{
		"add":    s.cmdNodeAdd,
		"edit":   s.cmdNodeEdit,
		"revoke": s.cmdNodeRevoke,
	})
}

func (s *Server) cmdNodeAdd(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, code, cont := s.parseMgmtSubcmd(sess, "", map[string]mgmtFlagKind{
		"--key": flagSpan, "--name": flagString, "--restricted": flagBool, "--json": flagBool,
	}, nodeAddHelp)
	if !cont {
		return code
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage nodes") {
		return 1
	}

	key, keyOK := readMgmtKey(sess, opts)
	if !keyOK {
		return 1
	}

	roomID := res.Room.ID
	restricted := true
	if opts.has("--restricted") {
		restricted = opts.flag("--restricted")
	}
	name := opts.str("--name")
	var (
		hostKey               string
		rotateMatchingHostKey bool
	)
	if pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(key)); err == nil && isEd25519PublicKey(pk) {
		hostKey = store.KeyString(pk)
		rotateMatchingHostKey = true
	}
	nd, err := s.Mesh.EnrollNode(roomID, key, store.EnrollNodeOptions{
		Name:                  name,
		HostKey:               hostKey,
		Restricted:            restricted,
		RotateMatchingHostKey: rotateMatchingHostKey,
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if name != "" && name != nd.Name {
		updated, uerr := s.Mesh.UpdateNode(roomID, nd.Name, name)
		if uerr != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", uerr)
			return 1
		}
		nd = updated
	}

	if opts.flag("--json") {
		return writeJSON(sess, toNodeJSON(nd, roomID))
	}
	fmt.Fprintf(sess, "added node %s\n", nd.Name)
	return 0
}

func (s *Server) cmdNodeEdit(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, code, cont := s.parseMgmtSubcmd(sess, "node name", map[string]mgmtFlagKind{
		"--name": flagString, "--restricted": flagBool, "--json": flagBool,
	}, nodeEditHelp)
	if !cont {
		return code
	}
	if !opts.has("--name") && !opts.has("--restricted") {
		return s.mgmtUsageErr(sess, "at least one of --name or --restricted is required", nodeEditHelp)
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage nodes") {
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
		return writeJSON(sess, toNodeJSON(nd, roomID))
	}
	if editRes.Renamed {
		fmt.Fprintf(sess, "renamed %s -> %s\n", target, nd.Name)
	} else {
		fmt.Fprintf(sess, "updated %s\n", nd.Name)
	}
	return 0
}

func (s *Server) cmdNodeRevoke(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, code, cont := s.parseMgmtSubcmd(sess, "node name", jsonOnlyFlags, nodeRevokeHelp)
	if !cont {
		return code
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage nodes") {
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
