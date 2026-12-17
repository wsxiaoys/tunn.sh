package server

import (
	"fmt"
	"io"
	"log/slog"
	"text/tabwriter"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

func sessionKey(sess ssh.Session) string {
	if pk := sess.PublicKey(); pk != nil {
		return store.KeyString(pk)
	}
	return ""
}

func contextKey(ctx ssh.Context) string {
	if pk, ok := ctx.Value(ssh.ContextKeyPublicKey).(ssh.PublicKey); ok && pk != nil {
		return store.KeyString(pk)
	}
	return ""
}

func fingerprint(pk ssh.PublicKey) string {
	if pk == nil {
		return "?"
	}
	return gossh.FingerprintSHA256(pk)
}

// refusedAtDoor refuses any session at the SSH front door while the rooms
// cannot be read (an outage is no answer about the key, so it is not told it
// has no room). Otherwise it returns the key's membership, ok=false for a key
// in no room.
func (s *Server) refusedAtDoor(sess ssh.Session) (res store.LookupResult, ok, refused bool) {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		slog.Warn("ssh door lookup failed", "fp", fingerprint(sess.PublicKey()), "err", err)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		_ = sess.Exit(1)
		return store.LookupResult{}, false, true
	}
	return res, ok, false
}

// appCommands are the commands a paired app (the pairing link's client) may
// run: the client discovery, dial, and push registration surface, plus help.
// A paired app is access-only: it cannot open the room TUI or administer the
// room, and the node and onboarding commands (connect, download, install,
// skill, sync) are refused. `ssh -J` to a node is handleDirectTCPIP's. An ssh
// device (a key added from the TUI, kind "ssh") is not limited here: it is the
// room owner's key, manages the room, and may also be a node.
var appCommands = map[string]bool{
	"info": true, "resolve": true, "punch": true, "relay": true, "signal": true, "diag": true, "push": true,
	"help": true, "--help": true, "-h": true,
}

// refusedApp refuses a paired app's session that is not one of appCommands
// (including empty args, i.e. opening the room TUI), with exit code 1.
func refusedApp(sess ssh.Session, res store.LookupResult, args []string) bool {
	if len(args) > 0 && appCommands[args[0]] {
		return false
	}
	nl := "\n"
	if _, _, isPty := sess.Pty(); isPty {
		nl = "\r\n"
	}
	if len(args) == 0 {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a paired app (%s) and is access-only; it cannot open the room TUI or administer the room (use an ssh device key instead)%s", res.Name(), nl)
	} else {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a paired app (%s); it may not run %q (an app is access-only: it may run info, resolve, punch, relay, signal, diag, push, and ssh -J to a node)%s", res.Name(), args[0], nl)
	}
	_ = sess.Exit(1)
	return true
}

func (s *Server) handleSession(sess ssh.Session) {
	res, ok, refused := s.refusedAtDoor(sess)
	if refused {
		return
	}
	args := sess.Command()
	if ok && res.IsApp() && refusedApp(sess, res, args) {
		return
	}
	if len(args) == 0 {
		s.shellWithLookup(sess, res, ok)
		return
	}
	var code int
	switch args[0] {
	case "connect":
		code = s.cmdConnect(sess, res, ok)
	case "info":
		code = s.cmdInfoWithLookup(sess, args[1:], res, ok)
	case "download":
		code = s.cmdDownloadWithLookup(sess, args[1:], ok)
	case "install":
		code = s.cmdInstall(sess, args[1:])
	case "skill":
		code = s.cmdSkillWithLookup(sess, args[1:], res, ok)
	case "sync":
		code = s.cmdSyncWithLookup(sess, args[1:], res, ok)
	case "resolve":
		code = s.cmdResolve(sess, args[1:])
	case "punch":
		code = s.cmdPunch(sess, args[1:])
	case "relay":
		code = s.cmdRelay(sess, args[1:])
	case "signal":
		code = s.cmdSignal(sess)
	case "diag":
		code = s.cmdDiag(sess, args[1:])
	case "push":
		code = s.cmdPush(sess, args[1:])
	case "rig":
		if s.rigUpstream == nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown command %q\n\n", args[0])
			s.writeHelp(sess.Stderr())
			code = 2
		} else {
			code = s.cmdRig(sess, args[1:], res, ok)
		}
	case "help", "--help", "-h":
		s.writeHelp(sess)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown command %q\n\n", args[0])
		s.writeHelp(sess.Stderr())
		code = 2
	}
	_ = sess.Exit(code)
}

// shell opens the room TUI, creating a room for a new key.
func (s *Server) shell(sess ssh.Session) {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\r\n", store.ErrUnavailable)
		_ = sess.Exit(1)
		return
	}
	s.shellWithLookup(sess, res, ok)
}

func (s *Server) shellWithLookup(sess ssh.Session, res store.LookupResult, ok bool) {
	key := sessionKey(sess)
	_, _, isPty := sess.Pty()
	if !ok {
		if !isPty {
			s.writeHelp(sess)
			_ = sess.Exit(0)
			return
		}
		if allowed, scope := s.roomCreateLimiter.allow(sess.RemoteAddr()); !allowed {
			s.metrics.IncRoomCreate("rate_limited_" + scope)
			slog.Warn("room creation rate limited", "scope", scope, "ip", clientIP(sess.RemoteAddr()), "fp", fingerprint(sess.PublicKey()))
			fmt.Fprintf(sess.Stderr(), "tunn.sh: too many rooms created recently; please try again later\r\n")
			_ = sess.Exit(1)
			return
		}
		room, err := s.Mesh.Store.CreateRoom(key)
		if err != nil {
			s.metrics.IncRoomCreate("error")
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\r\n", err)
			_ = sess.Exit(1)
			return
		}
		s.metrics.IncRoomCreate("ok")
		detach := s.Mesh.AttachSSH(key)
		defer detach()
		slog.Info("room created", "room", room.ID, "fp", fingerprint(sess.PublicKey()))
		d := room.Devices[0]
		res = store.LookupResult{Room: room, Device: &d}
	}
	if !res.IsDevice() || res.Device.Kind != store.KindSSH {
		nl := "\n"
		if isPty {
			nl = "\r\n"
		}
		if res.IsApp() {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a paired app (%s) and is access-only; it cannot open the room TUI or administer the room (use an ssh device key instead)%s",
				res.Name(), nl)
		} else {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is node %s, not a device; only a device key manages the room. Try: %s connect | sh  or  %s info%s",
				res.Name(), s.Public.SSH(), s.Public.SSH(), nl)
		}
		_ = sess.Exit(1)
		return
	}
	if !isPty {
		s.writeHelp(sess)
		_ = sess.Exit(0)
		return
	}
	s.tea(sess)
}

func (s *Server) writeHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "tunn.sh — end-to-end encrypted SSH to your machines, wherever they are.")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{c, "the room TUI (creates a room for a new key)"},
		{c + " connect [--foreground] [--shell '<cmd>'] | sh", "connect this machine as its authorized node"},
		{c + " connect --code <code> | sh", "join with an invite code minted in the TUI ([1] nodes → i)"},
		{c + " install [--ps1] | sh", "install tunn, ssh config, and agent skill on this machine (--ps1 for PowerShell)"},
		{c + " skill [--ps1] | sh", "install the agent skill for coding agents (once; --ps1 for PowerShell)"},
		{c + " info [--json]", "the nodes you can reach: OS and commands to use"},
		{c + " push register --platform <ios|android> --env <prod|sandbox> --token <token>", "register an app's push token"},
		{c + " push live --enabled <true|false> [flags]", "configure opt-in live status summaries"},
		{c + " push unregister", "remove an app's push token"},
		{"ssh <name>.tunn", "login shell on a node (or its --shell command) (E2EE)"},
		{"ssh <name>.tunn '<cmd>'", "run a command; scp/sftp/rsync work too"},
		{"ssh -N -L <port>:127.0.0.1:<port> <name>.tunn", "forward a node's loopback port to your machine"},
	}
	if s.rigUpstream != nil {
		lines = append(lines, [2]string{c + " rig ...", "manage rigs (run `" + c + " rig --help` for usage)"})
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
	fmt.Fprintln(w)
	fmt.Fprintln(w, "The <name>.tunn target needs the ssh config block once: install it with")
	fmt.Fprintln(w, "`"+c+" install | sh` (`connect` installs it on a node). Coding agents read")
	fmt.Fprintln(w, "the room's agent skill, included in `install` and `connect` (or standalone")
	fmt.Fprintln(w, "with `"+c+" skill | sh`).")
	fmt.Fprintln(w, "An agent reaches the room as the key of the machine it runs on, so its reach")
	fmt.Fprintln(w, "is that member's access; enrol a node with a node-only key to bound it.")
}

// handleNode serves the outbound tunnel of a node.
func (s *Server) handleNode(sess ssh.Session) {
	if _, _, refused := s.refusedAtDoor(sess); refused {
		return
	}
	key := sessionKey(sess)
	fp := fingerprint(sess.PublicKey())
	slog.Info("node tunnel up", "fp", fp)
	err := s.Mesh.Serve(sess, key, clientIP(sess.RemoteAddr()))
	if err != nil {
		slog.Warn("node tunnel error", "fp", fp, "err", err)
	}
	slog.Info("node tunnel down", "fp", fp)
}
