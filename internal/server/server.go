// Package server wires the SSH server: auth, channel handlers, session UI.
package server

import (
	"fmt"
	"log"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	"charm.land/wish/v2"
	wishtea "charm.land/wish/v2/bubbletea"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/auth"
	"tunn.sh/internal/config"
	"tunn.sh/internal/proxy"
	"tunn.sh/internal/registry"
	"tunn.sh/internal/tui"
)

// Server bundles the SSH server with its shared state.
type Server struct {
	SSH       *ssh.Server
	Registry  *registry.Registry
	Allowlist *auth.Allowlist
}

// New builds a tunn.sh server from cfg. The returned Server is not yet
// serving; call SSH.ListenAndServe or SSH.Serve.
func New(cfg config.Config) (*Server, error) {
	reg := registry.New(registry.Config{
		DownBytesPerSec: cfg.DownBytesPerSec,
		UpBytesPerSec:   cfg.UpBytesPerSec,
		Burst:           cfg.Burst,
		MaxConns:        cfg.MaxConns,
	})
	allow := auth.New(cfg.AllowedKeys)

	opts := []ssh.Option{
		wish.WithAddress(cfg.Addr),
		wish.WithVersion("tunn.sh"),
		wish.WithPublicKeyAuth(publicKeyHandler(allow, reg)),
		wish.WithMiddleware(sessionMiddleware(reg, cfg.TUI)),
	}
	if cfg.HostKeyPath != "" {
		opts = append(opts, wish.WithHostKeyPath(cfg.HostKeyPath))
	}

	s, err := wish.NewServer(opts...)
	if err != nil {
		return nil, fmt.Errorf("build ssh server: %w", err)
	}

	// Start from the defaults (notably "session") so the session/TUI and the
	// proxy coexist, then register the proxy channel handler.
	if s.ChannelHandlers == nil {
		s.ChannelHandlers = map[string]ssh.ChannelHandler{}
	}
	for name, h := range ssh.DefaultChannelHandlers {
		s.ChannelHandlers[name] = h
	}
	s.ChannelHandlers["direct-tcpip"] = proxy.NewHandler(reg).Handle

	return &Server{SSH: s, Registry: reg, Allowlist: allow}, nil
}

// publicKeyHandler authorizes keys against the allowlist and enforces the
// per-key concurrency cap. The key state is stored on the connection context
// and released when the connection ends.
func publicKeyHandler(allow *auth.Allowlist, reg *registry.Registry) ssh.PublicKeyHandler {
	return func(ctx ssh.Context, key ssh.PublicKey) bool {
		fp := gossh.FingerprintSHA256(key)
		if !allow.Contains(key) {
			log.Printf("auth: rejected key %s (not allowlisted)", fp)
			return false
		}
		st, ok := reg.Acquire(fp)
		if !ok {
			log.Printf("auth: rejected key %s (max conns %d reached)", fp, reg.MaxConns())
			return false
		}
		ctx.SetValue(proxy.KeyStateKey, st)
		go func() {
			<-ctx.Done()
			reg.Release(fp)
		}()
		log.Printf("auth: accepted key %s", fp)
		return true
	}
}

// sessionMiddleware serves the Bubble Tea TUI on PTY sessions and a short
// status line otherwise. Non-session channels are unaffected.
func sessionMiddleware(reg *registry.Registry, enableTUI bool) wish.Middleware {
	var bt wish.Middleware
	if enableTUI {
		// Bubble Tea v2 detects the client's color profile from the session
		// environment/TERM and downsamples styles automatically; alt screen is
		// requested declaratively by the view.
		bt = wishtea.Middleware(func(sess ssh.Session) (tea.Model, []tea.ProgramOption) {
			// Bubble Tea installs SIGINT/SIGTERM handlers by default. Over
			// SSH those would trap the *server's* signals while anyone is
			// connected, making the process unkillable without SIGKILL.
			return tui.New(sess, reg), []tea.ProgramOption{tea.WithoutSignalHandler()}
		})
	}
	return func(next ssh.Handler) ssh.Handler {
		if bt == nil {
			return func(sess ssh.Session) {
				writeStatus(sess, reg)
				_ = sess.Exit(0)
			}
		}
		handler := bt(next)
		return func(sess ssh.Session) {
			if _, _, ok := sess.Pty(); !ok {
				writeStatus(sess, reg)
				_ = sess.Exit(0)
				return
			}
			handler(sess)
		}
	}
}

func writeStatus(sess ssh.Session, reg *registry.Registry) {
	down, up := reg.Limits()
	fmt.Fprintf(sess, "tunn.sh\r\n")
	fmt.Fprintf(sess, "download:     %s\r\n", config.FormatRate(down))
	fmt.Fprintf(sess, "upload:       %s\r\n", config.FormatRate(up))
	fmt.Fprintf(sess, "ssh sessions: up to %d at once\r\n", reg.MaxConns())
	if pk, ok := sess.Context().Value(ssh.ContextKeyPublicKey).(ssh.PublicKey); ok {
		fmt.Fprintf(sess, "you are:      %s\r\n", gossh.FingerprintSHA256(pk))
	}
}
