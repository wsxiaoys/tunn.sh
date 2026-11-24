// Package server is the tunn.sh SSH service: the Wish admin TUI, the
// `connect` / `info` / `download` commands, the node subsystem, and the
// `ssh -J` (direct-tcpip) blind relay.
package server

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"text/tabwriter"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	"charm.land/wish/v2"
	wishtea "charm.land/wish/v2/bubbletea"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/tui"
)

// Config configures the server.
type Config struct {
	Addr        string // listen address
	HostKeyPath string // generated on first run if absent
	RoomsDir    string // room-<id>.json files ("" = in memory)
	ClientPath  string // single `tunn` client binary (server OS/arch)
	ClientsDir  string // directory of tunn-<os>-<arch> binaries (overrides ClientPath)
	Public      string // how clients reach us: "tunn.sh" or "host:port"
}

// Server bundles the SSH server with its shared state.
type Server struct {
	SSH    *ssh.Server
	Mesh   *mesh.Mesh
	Public Public

	clients *clientSet
	tea     ssh.Handler
}

// New builds a tunn.sh server. Call SSH.ListenAndServe or SSH.Serve.
func New(cfg Config) (*Server, error) {
	st, err := store.Open(cfg.RoomsDir)
	if err != nil {
		return nil, err
	}
	clients, err := loadClientSet(cfg.ClientPath, cfg.ClientsDir)
	if err != nil {
		return nil, err
	}
	s := &Server{
		Mesh:    mesh.New(st),
		Public:  ParsePublic(cfg.Public),
		clients: clients,
	}
	s.tea = wishtea.Middleware(func(sess ssh.Session) (tea.Model, []tea.ProgramOption) {
		room, mem, _ := s.Mesh.Store.Lookup(sessionKey(sess))
		m := tui.New(s.Mesh, room.ID, mem.Name, s.Public.Jump(), s.Public.SSH())
		// Bubble Tea's default SIGINT/SIGTERM handlers would trap the
		// *server's* signals while anyone is connected.
		return m, []tea.ProgramOption{tea.WithoutSignalHandler()}
	})(func(ssh.Session) {})

	opts := []ssh.Option{
		wish.WithAddress(cfg.Addr),
		wish.WithVersion("tunn.sh"),
		// Any key may authenticate: unknown keys get a fresh room on
		// `ssh tunn.sh`; every action below checks the key's roles.
		wish.WithPublicKeyAuth(func(ssh.Context, ssh.PublicKey) bool { return true }),
		wish.WithMiddleware(func(ssh.Handler) ssh.Handler { return s.handleSession }),
		wish.WithSubsystem(proto.Subsystem, s.handleNode),
	}
	if cfg.HostKeyPath != "" {
		opts = append(opts, wish.WithHostKeyPath(cfg.HostKeyPath))
	}
	srv, err := wish.NewServer(opts...)
	if err != nil {
		return nil, fmt.Errorf("build ssh server: %w", err)
	}
	// Only sessions (TUI, commands, node subsystem) and ProxyJump forwards.
	srv.ChannelHandlers = map[string]ssh.ChannelHandler{
		"session":      ssh.DefaultSessionHandler,
		"direct-tcpip": s.handleDirectTCPIP,
	}
	srv.LocalPortForwardingCallback = nil
	srv.ReversePortForwardingCallback = nil
	s.SSH = srv
	return s, nil
}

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

// ── sessions ───────────────────────────────────────────────────────────────

func (s *Server) handleSession(sess ssh.Session) {
	args := sess.Command()
	if len(args) == 0 {
		s.shell(sess)
		return
	}
	var code int
	switch args[0] {
	case "connect":
		code = s.cmdConnect(sess, args[1:])
	case "info":
		code = s.cmdInfo(sess)
	case "download":
		code = s.cmdDownload(sess, args[1:])
	case "help", "--help", "-h":
		s.writeHelp(sess)
	default:
		fmt.Fprintf(sess.Stderr(), "tunn.sh: unknown command %q\n\n", args[0])
		s.writeHelp(sess.Stderr())
		code = 2
	}
	_ = sess.Exit(code)
}

// shell opens the admin TUI, creating a room for a new key.
func (s *Server) shell(sess ssh.Session) {
	key := sessionKey(sess)
	_, _, isPty := sess.Pty()
	_, mem, ok := s.Mesh.Store.Lookup(key)
	if !ok {
		if !isPty {
			s.writeHelp(sess)
			_ = sess.Exit(0)
			return
		}
		room, err := s.Mesh.Store.CreateRoom(key)
		if err != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\r\n", err)
			_ = sess.Exit(1)
			return
		}
		log.Printf("room %s created by %s", room.ID, fingerprint(sess.PublicKey()))
		mem, _ = room.Member("admin")
	}
	if !mem.Admin {
		nl := "\n"
		if isPty {
			nl = "\r\n"
		}
		fmt.Fprintf(sess.Stderr(), "tunn.sh: this key is a node (%s), not an admin. Try: %s connect | sh%s",
			mem.Role, s.Public.SSH(), nl)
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
	c, j := s.Public.SSH(), s.Public.Jump()
	fmt.Fprintln(w, "tunn.sh — one agent that thinks, many boxes that execute.")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	for _, l := range [][2]string{
		{c, "admin TUI (creates a room for a new key)"},
		{c + " connect [--daemon] | sh", "connect this machine as its authorized agent/box"},
		{c + " info", "online boxes and their labels"},
		{"ssh -J " + j + " agent", "attach to the agent's terminal (E2EE)"},
		{"ssh -J " + j + " box+<name> '<cmd>'", "run on a box (E2EE); scp/sftp/rsync work too"},
	} {
		fmt.Fprintf(tw, "  %s\t%s\n", l[0], l[1])
	}
	tw.Flush()
}

func (s *Server) cmdConnect(sess ssh.Session, args []string) int {
	daemon := false
	for _, a := range args {
		switch a {
		case "--daemon", "-daemon":
			daemon = true
		default:
			fmt.Fprintf(sess, "echo 'tunn.sh: unknown connect flag %s' >&2; exit 2\n", a)
			return 2
		}
	}
	key := sessionKey(sess)
	_, mem, ok := s.Mesh.Store.Lookup(key)
	if _, isNode := mesh.NodeRole(mem); !ok || !isNode {
		fmt.Fprint(sess, deniedScript(s.Public, key))
		return 0
	}
	fmt.Fprint(sess, bootstrapScript(s.Public, s.clients, daemon))
	return 0
}

func (s *Server) cmdDownload(sess ssh.Session, args []string) int {
	if _, _, ok := s.Mesh.Store.Lookup(sessionKey(sess)); !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied")
		return 1
	}
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: download <os>/<arch>")
		return 2
	}
	c, ok := s.clients.get(args[0])
	if !ok {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s (available: %s)\n", args[0], s.clients.list())
		return 1
	}
	f, err := os.Open(c.path)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no tunn client for %s on this server\n", args[0])
		return 1
	}
	defer f.Close()
	if _, err := io.Copy(sess, f); err != nil {
		return 1
	}
	return 0
}

// handleNode serves the outbound tunnel of an agent or box.
func (s *Server) handleNode(sess ssh.Session) {
	key := sessionKey(sess)
	fp := fingerprint(sess.PublicKey())
	log.Printf("node %s: tunnel up", fp)
	err := s.Mesh.Serve(sess, key)
	if err != nil {
		log.Printf("node %s: %v", fp, err)
	}
	log.Printf("node %s: tunnel down", fp)
}

// ── ProxyJump (direct-tcpip) ───────────────────────────────────────────────

type forwardData struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

func (s *Server) handleDirectTCPIP(_ *ssh.Server, _ *gossh.ServerConn, nc gossh.NewChannel, ctx ssh.Context) {
	var d forwardData
	if err := gossh.Unmarshal(nc.ExtraData(), &d); err != nil {
		_ = nc.Reject(gossh.ConnectionFailed, "bad forward request")
		return
	}
	node, err := s.Mesh.Resolve(contextKey(ctx), d.DestAddr)
	if err != nil {
		reason := gossh.ConnectionFailed
		if errors.Is(err, mesh.ErrDenied) {
			reason = gossh.Prohibited
		}
		_ = nc.Reject(reason, err.Error())
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	go gossh.DiscardRequests(reqs)
	_ = s.Mesh.Relay(node, ch, ch.CloseWrite)
}

func fingerprint(pk ssh.PublicKey) string {
	if pk == nil {
		return "?"
	}
	return gossh.FingerprintSHA256(pk)
}
