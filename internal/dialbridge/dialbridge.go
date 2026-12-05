// Package dialbridge embeds the `tunn dial` engine behind a local loopback
// listener, so a GUI app (the Flutter macOS client) can hand its own SSH
// library a plain 127.0.0.1:<port> socket and get LAN direct, WAN UDP/QUIC
// hole punching and relay fallback — with no `exec`, and no VPN/NetworkExtension.
//
// The app holds its own Ed25519 key (Keychain) and connects the loopback socket
// to one target; each accepted loopback connection runs one dial race (a fresh
// punch, a fresh STUN gather, a fresh QUIC probe) and pipes the caller's bytes
// to the winning path. The relay side runs entirely in-process
// (dial.NewRelayClient), so nothing is shelled out.
package dialbridge

import (
	"context"
	"io"
	"log"
	"net"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/env"
)

// Config configures one dial proxy: which relay to talk to, which node to reach
// and the key to authenticate with.
type Config struct {
	Relay   string              // relay ssh host (or host:port): "tunn.sh"
	User    string              // ssh user; the relay authorizes by public key
	Target  string              // node as named: "tunn.sh+gpu"
	Port    string              // inner ssh port ("" => 22)
	Signer  ssh.Signer          // the app's key
	HostKey    ssh.HostKeyCallback // relay host-key pin; nil accepts any (the app must pin)
	HostKeyPin string              // canonical relay host-key pin identity for RelayPool keying
	Log        io.Writer           // diagnostics; nil discards

	// OnRoute, when set, is called with the live session's route each time it is
	// set or changes (initial race, resume reattach, background upgrade). It must
	// not block; the Proxy records the latest route before forwarding.
	OnRoute func(dial.Route)

	// OnLink, when set, is called with the resume transport's link state each
	// time it changes: false while it is detached and redialing, true again on
	// reattach. The session survives a detached link (the engine buffers the
	// app's bytes and replays them), so a GUI renders this as "reconnecting",
	// not "lost". It must not block; the Proxy records the latest state before
	// forwarding.
	OnLink func(up bool)
}

// newTransport builds the relay transport. It is a seam so a test can inject a
// fake relay; production always uses the in-process client, which draws its
// connection from the process-wide dial.DefaultRelayPool — so every Proxy (every
// tunn_dial_start terminal open) for the same relay/identity/pin shares one warm
// relay *ssh.Client instead of dialing a new TCP + SSH connection apiece.
var newTransport = func(cfg Config) dial.RelayTransport {
	return dial.NewRelayClient(dial.RelayClientConfig{
		Relay: cfg.Relay, User: cfg.User, Target: cfg.Target, Port: cfg.Port,
		Signer: cfg.Signer, HostKey: cfg.HostKey, HostKeyPin: cfg.HostKeyPin,
	})
}

// Proxy is a running loopback dial proxy.
type Proxy struct {
	ln     net.Listener
	cfg    dial.Config
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	// route is the live session's most recent route; hasRoute distinguishes "no
	// route chosen yet" (a session still racing) from a zero Route.
	route    dial.Route
	hasRoute bool
	// linkUp is the resume transport's latest state for the live session;
	// hasLink distinguishes "no session has reported yet" (unknown, so the
	// status reply omits it) from a detached link.
	linkUp  bool
	hasLink bool
	// onLink is the caller's Config.OnLink, forwarded to after the state is
	// cached. Nil when the caller does not want it.
	onLink func(up bool)
}

// Start listens on 127.0.0.1:0 and returns the running proxy. Call Close to
// stop it. quic-go's buffer-size advisory (which the kernel's rmem_max can force
// even on a plain *net.UDPConn) is silenced unless TUNN_DEBUG is true, so the
// embedding GUI's stderr stays clean.
func Start(cfg Config) (*Proxy, error) {
	if !env.Bool("TUNN_DEBUG", false) {
		log.SetOutput(io.Discard)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Proxy{
		ln:     ln,
		cancel: cancel,
		ctx:    ctx,
		conns:  map[net.Conn]struct{}{},
	}
	onRoute := cfg.OnRoute
	p.onLink = cfg.OnLink
	p.cfg = dial.Config{
		Relay: cfg.Relay, Target: cfg.Target, Port: cfg.Port, Log: logw,
		RelayTransport: newTransport(cfg),
		OnRoute: func(rt dial.Route) {
			p.mu.Lock()
			p.route = rt
			p.hasRoute = true
			p.mu.Unlock()
			if onRoute != nil {
				onRoute(rt)
			}
		},
		OnLink: p.recordLink,
	}
	p.wg.Add(1)
	go p.serve()
	return p, nil
}

// Route returns the most recent route the proxy's live session settled on and
// whether a route has been chosen yet. Before the first winner the second
// result is false (the caller reports "pending").
func (p *Proxy) Route() (dial.Route, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.route, p.hasRoute
}

// Link returns the resume transport's latest state for the proxy's live session
// and whether the engine has reported one yet. The second result is false until
// a session has come up and reported its state, so a caller omits the field
// rather than guessing ("unknown" is not "down": before the first report the
// session may simply not have started).
func (p *Proxy) Link() (up bool, known bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.linkUp, p.hasLink
}

// recordLink caches a link-state report from the dial engine and forwards it to
// the caller's Config.OnLink, if any. It is the Proxy's Config.OnLink.
func (p *Proxy) recordLink(up bool) {
	p.mu.Lock()
	p.linkUp = up
	p.hasLink = true
	onLink := p.onLink
	p.mu.Unlock()
	if onLink != nil {
		onLink(up)
	}
}

// Addr is the loopback address ("127.0.0.1:<port>") the app connects to.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

func (p *Proxy) serve() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		p.conns[c] = struct{}{}
		p.mu.Unlock()
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.handle(c)
		}()
	}
}

// handle runs one dial race for one accepted loopback connection and pipes it.
func (p *Proxy) handle(c net.Conn) {
	defer func() {
		p.mu.Lock()
		delete(p.conns, c)
		p.mu.Unlock()
		_ = c.Close()
	}()
	cfg := p.cfg
	cfg.Stdin = c
	cfg.Stdout = c
	_ = dial.Run(p.ctx, cfg)
}

// Close stops the listener, cancels in-flight races and unblocks every pipe.
func (p *Proxy) Close() error {
	p.cancel()
	err := p.ln.Close()
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
	return err
}
