package server

import (
	"fmt"
	"io"
	"log/slog"
	"text/tabwriter"

	"charm.land/ssh"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/store"
)

func (s *Server) cmdRoom(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	if len(args) == 0 {
		s.writeRoomHelp(sess)
		return 0
	}
	switch args[0] {
	case "help", "-h", "--help":
		s.writeRoomHelp(sess)
		return 0
	case "create":
		return s.cmdRoomCreate(sess, ok)
	case "close":
		return s.cmdRoomClose(sess, res, ok)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown room subcommand %q\n\n", args[0])
		s.writeRoomHelp(sess.Stderr())
		return 2
	}
}

func (s *Server) cmdRoomCreate(sess ssh.Session, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		flags: map[string]mgmtFlagKind{
			"--name": flagString,
			"--json": flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeRoomCreateHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeRoomCreateHelp(sess)
		return 0
	}
	if ok {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrRoomCreated)
		return 1
	}
	wantName := opts.str("--name")
	if wantName != "" && !naming.ValidName(wantName) {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrBadName)
		return 1
	}
	if allowed, scope := s.roomCreateLimiter.allow(sess.RemoteAddr()); !allowed {
		s.metrics.IncRoomCreate("rate_limited_" + scope)
		slog.Warn("room creation rate limited", "scope", scope, "ip", clientIP(sess.RemoteAddr()), "fp", fingerprint(sess.PublicKey()))
		fmt.Fprintln(sess.Stderr(), "tunn.sh: too many rooms created recently; please try again later")
		return 1
	}
	key := sessionKey(sess)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		s.metrics.IncRoomCreate("error")
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	s.metrics.IncRoomCreate("ok")
	slog.Info("room created", "room", room.ID, "fp", fingerprint(sess.PublicKey()))

	selfName := room.Devices[0].Name
	rev := room.Rev
	if wantName != "" && wantName != selfName {
		dev, err := s.Mesh.RenameDevice(room.ID, selfName, wantName)
		if err != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
			return 1
		}
		selfName = dev.Name
		if updated, found, err := s.Mesh.Store.Room(room.ID); err == nil && found {
			rev = updated.Rev
		}
	}

	if opts.flag("--json") {
		return writeJSON(sess, struct {
			Room string `json:"room"`
			Self string `json:"self"`
			Rev  uint64 `json:"rev"`
		}{
			Room: room.ID,
			Self: selfName,
			Rev:  rev,
		})
	}
	fmt.Fprintf(sess, "created room %s (device %s)\n", room.ID, selfName)
	return 0
}

func (s *Server) cmdRoomClose(sess ssh.Session, res store.LookupResult, ok bool) int {
	opts, err := parseMgmtArgs(sess.RawCommand(), 2, mgmtSpec{
		flags: map[string]mgmtFlagKind{
			"--confirm": flagString,
			"--json":    flagBool,
		},
	})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n\n", err)
		s.writeRoomCloseHelp(sess.Stderr())
		return 2
	}
	if opts.help {
		s.writeRoomCloseHelp(sess)
		return 0
	}
	if !opts.has("--confirm") {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: --confirm <room-id> is required\n\n")
		s.writeRoomCloseHelp(sess.Stderr())
		return 2
	}
	if !s.authorizeRoomAdmin(sess, res, ok, "close the room") {
		return 1
	}
	if opts.str("--confirm") != res.Room.ID {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: --confirm must match room id %s\n", res.Room.ID)
		return 1
	}
	if err := s.Mesh.CloseRoom(res.Room.ID); err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	if opts.flag("--json") {
		return writeJSON(sess, struct {
			Room   string `json:"room"`
			Closed bool   `json:"closed"`
		}{
			Room:   res.Room.ID,
			Closed: true,
		})
	}
	fmt.Fprintf(sess, "closed room %s\n", res.Room.ID)
	return 0
}

func (s *Server) writeRoomHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" room <command> [args]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"create [--name <name>] [--json]", "create a room with this key as its first device"},
		{"close --confirm <room-id> [--json]", "close the room and release all of its keys"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeRoomCreateHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" room create [--name <name>] [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--name <name>", "name for the room's first device"},
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) writeRoomCloseHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "usage: "+c+" room close --confirm <room-id> [--json]")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{"--confirm <room-id>", "confirm by repeating the room id (required)"},
		{"--json", "print result as JSON"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}
