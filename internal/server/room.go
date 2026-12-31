package server

import (
	"fmt"
	"log/slog"

	"charm.land/ssh"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/store"
)

var (
	roomHelp = mgmtHelp{
		usage: "room <command> [args]",
		rows: [][2]string{
			{"create [--name <name>] [--json]", "create a room with this key as its first device"},
			{"close --confirm <room-id> [--json]", "close the room and release all of its keys"},
		},
	}
	roomCreateHelp = mgmtHelp{
		usage: "room create [--name <name>] [--json]",
		rows: [][2]string{
			{"--name <name>", "name for the room's first device"},
			{"--json", "print result as JSON"},
		},
	}
	roomCloseHelp = mgmtHelp{
		usage: "room close --confirm <room-id> [--json]",
		rows: [][2]string{
			{"--confirm <room-id>", "confirm by repeating the room id (required)"},
			{"--json", "print result as JSON"},
		},
	}
)

func (s *Server) cmdRoom(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	return s.dispatchMgmtGroup(sess, "room", args, res, ok, roomHelp, map[string]mgmtHandler{
		"create": s.cmdRoomCreate,
		"close":  s.cmdRoomClose,
	})
}

func (s *Server) cmdRoomCreate(sess ssh.Session, _ store.LookupResult, ok bool) int {
	opts, code, cont := s.parseMgmtSubcmd(sess, "", map[string]mgmtFlagKind{"--name": flagString, "--json": flagBool}, roomCreateHelp)
	if !cont {
		return code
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
	room, err := s.Mesh.Store.CreateRoomWithName(key, wantName)
	if err != nil {
		s.metrics.IncRoomCreate("error")
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	connGuardFromContext(sess.Context()).promoteToKnown()
	s.metrics.IncRoomCreate("ok")
	slog.Info("room created", "room", room.ID, "fp", fingerprint(sess.PublicKey()))

	selfName := room.Devices[0].Name
	rev := room.Rev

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
	opts, code, cont := s.parseMgmtSubcmd(sess, "", map[string]mgmtFlagKind{"--confirm": flagString, "--json": flagBool}, roomCloseHelp)
	if !cont {
		return code
	}
	if !opts.has("--confirm") {
		return s.mgmtUsageErr(sess, "--confirm <room-id> is required", roomCloseHelp)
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
