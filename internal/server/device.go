package server

import (
	"errors"
	"fmt"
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

var (
	deviceHelp = mgmtHelp{
		usage: "device <command> [args]",
		rows: [][2]string{
			{"add [--key <pubkey>] [--name <name>] [--json]", "authorize a device key"},
			{"edit <name> --name <new> [--json]", "rename a device"},
			{"revoke <name> [--json]", "revoke a device key"},
		},
	}
	deviceAddHelp = mgmtHelp{
		usage: "device add [--key <pubkey>] [--name <name>] [--json]",
		rows: [][2]string{
			{"--key <pubkey>", "authorized_keys public key (reads one line from stdin if omitted)"},
			{"--name <name>", "device name (derived from key comment if omitted)"},
			{"--json", "print result as JSON"},
		},
	}
	deviceEditHelp = mgmtHelp{
		usage: "device edit <name> --name <new> [--json]",
		rows: [][2]string{
			{"--name <new>", "rename the device (also renames the same key's node entry, if present)"},
			{"--json", "print result as JSON"},
		},
	}
	deviceRevokeHelp = mgmtHelp{
		usage:  "device revoke <name> [--json]",
		rows:   jsonFlagRows,
		footer: []string{"The room's last device cannot be removed; close the room instead."},
	}
)

func (s *Server) cmdDevice(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	return s.dispatchMgmtGroup(sess, "device", args, res, ok, deviceHelp, map[string]mgmtHandler{
		"add":    s.cmdDeviceAdd,
		"edit":   s.cmdDeviceEdit,
		"revoke": s.cmdDeviceRevoke,
	})
}

func (s *Server) cmdDeviceAdd(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, code, cont := s.parseMgmtSubcmd(sess, "", map[string]mgmtFlagKind{
		"--key": flagSpan, "--name": flagString, "--json": flagBool,
	}, deviceAddHelp)
	if !cont {
		return code
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "manage devices") {
		return 1
	}

	key, keyOK := readMgmtKey(sess, opts)
	if !keyOK {
		return 1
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
	opts, code, cont := s.parseMgmtSubcmd(sess, "device name", map[string]mgmtFlagKind{"--name": flagString, "--json": flagBool}, deviceEditHelp)
	if !cont {
		return code
	}
	if !opts.has("--name") {
		return s.mgmtUsageErr(sess, "--name <new-name> is required", deviceEditHelp)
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
		var err error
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
	opts, code, cont := s.parseMgmtSubcmd(sess, "device name", jsonOnlyFlags, deviceRevokeHelp)
	if !cont {
		return code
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
