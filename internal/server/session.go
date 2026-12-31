package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"text/tabwriter"
	"time"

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

func (s *Server) handleSession(sess ssh.Session) {
	sess = s.wrapSessionPty(sess)
	if sess.PublicKey() == nil {
		s.handleKeylessSession(sess)
		return
	}
	res, ok, refused := s.refusedAtDoor(sess)
	if refused {
		return
	}
	if ok {
		connGuardFromContext(sess.Context()).promoteToKnown()
	}
	if sess.User() == skillsUser {
		s.handleSkillsSession(sess, res, ok)
		return
	}
	if sess.User() == exposeUser {
		s.handleExposeSession(sess, res, ok)
		return
	}
	if upstream, routed := s.execUpstreams[sess.User()]; routed {
		s.handleExecSession(sess, sess.User(), upstream, res, ok)
		return
	}
	args := sess.Command()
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
		code = s.cmdDownload(sess, args[1:])
	case "install":
		code = s.cmdInstall(sess, args[1:])
	case "sync":
		code = s.cmdSyncWithLookup(sess, args[1:], res, ok)
	case "signal":
		code = s.cmdSignalWithLookup(sess.Context(), sess, res, ok)
	case "diag":
		code = s.cmdDiag(sess, args[1:])
	case "push":
		code = s.cmdPushWithLookup(sess, args[1:], res, ok)
	case "room":
		code = s.cmdRoom(sess, args[1:], res, ok)
	case "node":
		code = s.cmdNode(sess, args[1:], res, ok)
	case "device":
		code = s.cmdDevice(sess, args[1:], res, ok)
	case "invite":
		code = s.cmdInviteMgmt(sess, args[1:], res, ok)
	case "oidc":
		code = s.cmdOIDCMgmt(sess, args[1:], res, ok)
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
		connGuardFromContext(sess.Context()).promoteToKnown()
		s.metrics.IncRoomCreate("ok")
		detach := s.Mesh.AttachSSH(key)
		defer detach()
		slog.Info("room created", "room", room.ID, "fp", fingerprint(sess.PublicKey()))
		d := room.Devices[0]
		res = store.LookupResult{Room: room, Device: &d}
	}
	if !res.IsDevice() {
		nl := "\n"
		if isPty {
			nl = "\r\n"
		}
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is node %s, not a device; only a device key manages the room. Try: %s connect | sh  or  %s info%s",
			res.Name(), s.Public.SSH(), s.Public.SSH(), nl)
		_ = sess.Exit(1)
		return
	}
	if !isPty {
		s.writeHelp(sess)
		_ = sess.Exit(0)
		return
	}
	tuiSess, tuiCancel := withCancelableContext(sess)
	defer tuiCancel()
	var cs *callerSession
	if s.callers != nil && res.Room.ID != "" {
		cs = &callerSession{
			caller:      key,
			kind:        "tui",
			deviceOnly:  true,
			fingerprint: fingerprint(sess.PublicKey()),
			// Off the notifying goroutine: a slow caller connection must not
			// stall the admin's action or the event subscription.
			close: func() {
				tuiCancel()
				go func() { _ = sess.Close() }()
			},
		}
		remove := s.callers.add(res.Room.ID, cs)
		defer remove()
	}
	s.tea(tuiSess)
	if s.callers != nil && cs != nil {
		s.callers.closed(res.Room.ID, cs)
	}
}

type cancelableSession struct {
	ssh.Session
	ctx ssh.Context
}

func (s *cancelableSession) Context() ssh.Context { return s.ctx }

type cancelableSSHContext struct {
	ssh.Context
	ctx context.Context
}

func (c *cancelableSSHContext) Deadline() (time.Time, bool) { return c.ctx.Deadline() }
func (c *cancelableSSHContext) Done() <-chan struct{}       { return c.ctx.Done() }
func (c *cancelableSSHContext) Err() error                  { return c.ctx.Err() }

func withCancelableContext(sess ssh.Session) (ssh.Session, context.CancelFunc) {
	base := sess.Context()
	if base == nil {
		return sess, func() {}
	}
	ctx, cancel := context.WithCancel(base)
	return &cancelableSession{
		Session: sess,
		ctx:     &cancelableSSHContext{Context: base, ctx: ctx},
	}, cancel
}

func (s *Server) writeHelp(w io.Writer) {
	c := s.Public.SSH()
	fmt.Fprintln(w, "tunn.sh — end-to-end encrypted SSH to your machines, wherever they are.")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	lines := [][2]string{
		{c, "the room TUI (creates a room for a new key)"},
		{c + " connect [--foreground] [--name <name>] [--shell '<cmd>'] | sh", "connect this machine as its authorized node"},
		{c + " connect --code <code> [--name <name>] | sh", "join with an invite code minted in the TUI or via `invite create`"},
		{c + " install [--ps1] | sh", "install tunn, ssh config, and agent skill on this machine (--ps1 for PowerShell)"},
		{c + " info [--json] [--watch]", "the nodes you can reach: OS and commands to use"},
		{"ssh <name>.tunn", "login shell on a node (or its --shell command) (E2EE)"},
		{"ssh <name>.tunn '<cmd>'", "run a command; scp/sftp/rsync work too"},
		{"ssh -N -L <port>:127.0.0.1:<port> <name>.tunn", "forward a node's loopback port to your machine"},
	}
	for _, l := range lines {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
	fmt.Fprintln(w)
	fmt.Fprintln(w, "The <name>.tunn target needs the ssh config block once: install it with")
	fmt.Fprintln(w, "`"+c+" install | sh` (`connect` installs it on a node). Coding agents read")
	fmt.Fprintln(w, "the room's agent skill, included in `install` and `connect`.")
	fmt.Fprintln(w, "An agent reaches the room as the key of the machine it runs on, so its reach")
	fmt.Fprintln(w, "is that member's access; enrol a node with a node-only key to bound it.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Room management (device keys; run `<cmd> --help` for subcommands):")
	mtw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	mgmt := [][2]string{
		{c + " room", "create or close a room"},
		{c + " node", "add, edit, or revoke nodes"},
		{c + " device", "add, rename, or revoke devices"},
		{c + " invite", "mint and approve node invites or device pairing links"},
	}
	for _, l := range mgmt {
		fmt.Fprintf(mtw, "  %s\t%s\n", l[0], l[1])
	}
	mtw.Flush()
}

// maxNodeSubsystemsPerConn caps concurrent `tunn.sh` node subsystems on a
// single SSH connection. A real node opens 1 subsystem per connection; allowing
// 2 accommodates brief reconnect overlap while capping worst-case unauthorized
// refusal yamux memory per connection to <=512 KiB.
const maxNodeSubsystemsPerConn = 2

// connNodeSubsystemTracker tracks active `tunn.sh` subsystem handlers per
// *gossh.ServerConn. Entries are removed as soon as the last subsystem on a
// connection returns so closed connections leave no residual state.
type connNodeSubsystemTracker struct {
	mu     sync.Mutex
	active map[*gossh.ServerConn]int
}

func (t *connNodeSubsystemTracker) acquire(conn *gossh.ServerConn, limit int) bool {
	if conn == nil || limit <= 0 {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		t.active = make(map[*gossh.ServerConn]int)
	}
	if t.active[conn] >= limit {
		return false
	}
	t.active[conn]++
	return true
}

func (t *connNodeSubsystemTracker) release(conn *gossh.ServerConn) {
	if conn == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if n := t.active[conn]; n <= 1 {
		delete(t.active, conn)
	} else {
		t.active[conn] = n - 1
	}
}

func (t *connNodeSubsystemTracker) total() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, c := range t.active {
		n += c
	}
	return n
}

var activeNodeSubsystems connNodeSubsystemTracker

func sessionServerConn(sess ssh.Session) *gossh.ServerConn {
	if ctx := sess.Context(); ctx != nil {
		if conn, ok := ctx.Value(ssh.ContextKeyConn).(*gossh.ServerConn); ok {
			return conn
		}
	}
	return nil
}

// handleNode serves the outbound tunnel of a node.
func (s *Server) handleNode(sess ssh.Session) {
	if sess.PublicKey() == nil {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: an SSH public key is required for the node subsystem")
		_ = sess.Exit(1)
		return
	}
	conn := sessionServerConn(sess)
	if !activeNodeSubsystems.acquire(conn, maxNodeSubsystemsPerConn) {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: too many concurrent node subsystems")
		_ = sess.Exit(1)
		return
	}
	defer activeNodeSubsystems.release(conn)

	res, ok, refused := s.refusedAtDoor(sess)
	if refused {
		return
	}
	key := sessionKey(sess)
	fp := fingerprint(sess.PublicKey())
	slog.Info("node tunnel up", "fp", fp)
	err := s.Mesh.ServeWithLookup(sess, key, clientIP(sess.RemoteAddr()), res, ok)
	if err != nil {
		slog.Warn("node tunnel error", "fp", fp, "err", err)
	}
	slog.Info("node tunnel down", "fp", fp)
}
