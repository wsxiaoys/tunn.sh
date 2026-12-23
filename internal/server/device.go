package server

import (
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/store"
)

type deviceJSON struct {
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
	Added       time.Time `json:"added"`
}

func toDeviceJSON(d store.Device) deviceJSON {
	return deviceJSON{
		Name:        d.Name,
		Fingerprint: d.Fingerprint(),
		Added:       d.Added,
	}
}

func (s *Server) cmdDevice(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	if len(args) == 0 {
		s.writeDeviceHelp(sess)
		return 0
	}
	switch args[0] {
	case "help", "-h", "--help":
		s.writeDeviceHelp(sess)
		return 0
	case "add":
		return s.cmdDeviceAdd(sess, res, ok)
	case "edit":
		return s.cmdDeviceEdit(sess, res, ok)
	case "revoke":
		return s.cmdDeviceRevoke(sess, res, ok)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown device subcommand %q\n\n", args[0])
		s.writeDeviceHelp(sess.Stderr())
		return 2
	}
}

func (s *Server) cmdDeviceAdd(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		flags: map[string]mgmtFlagKind{
			"--key":  flagSpan,
			"--name": flagString,
			"--json": flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeDeviceAddHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeDeviceAddHelp(sess)
		return 0
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage devices") {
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

	dev, err := s.Mesh.AddDevice(res.Room.ID, key, opts.str("--name"))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if opts.flag("--json") {
		return writeJSON(sess, toDeviceJSON(dev))
	}
	fmt.Fprintf(sess, "added device %s\n", dev.Name)
	return 0
}

func (s *Server) cmdDeviceEdit(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "device name",
		flags: map[string]mgmtFlagKind{
			"--name": flagString,
			"--json": flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeDeviceEditHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeDeviceEditHelp(sess)
		return 0
	}
	if !opts.has("--name") {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: --name <new-name> is required")
		fmt.Fprintln(sess.Stderr())
		s.writeDeviceEditHelp(sess.Stderr())
		return 2
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage devices") {
		return 1
	}

	roomID := res.Room.ID
	target := opts.arg(0)
	newName := opts.str("--name")
	var dev store.Device
	renamed := false

	if newName != target {
		dev, err = s.Mesh.RenameDevice(roomID, target, newName)
		if err != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
			return 1
		}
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
		var exists bool
		dev, exists = room.Device(target)
		if !exists {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrNoMember)
			return 1
		}
	}

	if opts.flag("--json") {
		return writeJSON(sess, toDeviceJSON(dev))
	}
	if renamed {
		fmt.Fprintf(sess, "renamed %s -> %s\n", target, dev.Name)
	} else {
		fmt.Fprintf(sess, "updated %s\n", dev.Name)
	}
	return 0
}

func (s *Server) cmdDeviceRevoke(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		minPos:  1,
		maxPos:  1,
		posName: "device name",
		flags: map[string]mgmtFlagKind{
			"--json": flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeDeviceRevokeHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeDeviceRevokeHelp(sess)
		return 0
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage devices") {
		return 1
	}

	target := opts.arg(0)
	if err := s.Mesh.RemoveDevice(res.Room.ID, target); err != nil {
		if errors.Is(err, store.ErrLastDevice) {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: cannot remove the room's last device; close the room instead (%s room close --confirm %s)\n", s.Public.SSH(), res.Room.ID)
			return 1
		}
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
	fmt.Fprintf(sess, "revoked device %s\n", target)
	return 0
}

func (s *Server) writeDeviceHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" device <command> [args]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"add [--key <pubkey>] [--name <name>] [--json]", "authorize a device key"},
		{"edit <name> --name <new> [--json]", "rename a device"},
		{"revoke <name> [--json]", "revoke a device key"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeDeviceAddHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" device add [--key <pubkey>] [--name <name>] [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--key <pubkey>", "authorized_keys public key (reads one line from stdin if omitted)"},
		{"--name <name>", "device name (derived from key comment if omitted)"},
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeDeviceEditHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" device edit <name> --name <new> [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--name <new>", "rename the device (also renames the same key's node entry, if present)"},
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeDeviceRevokeHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" device revoke <name> [--json]")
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
	fmt.Fprintln(w, "The room's last device cannot be removed; close the room instead.")
}
