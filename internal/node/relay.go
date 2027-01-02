package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/buildinfo"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/x/link/listener"
)

// errTunnelNetChanged is returned by runOnce when watchTunnel tore the live
// relay tunnel down because a netmon event (a host wake or an interface switch)
// left it half-open. Run treats it like a deliberate teardown — reset the
// backoff and reconnect at once — rather than a relay outage to back off from.
var errTunnelNetChanged = errors.New("relay tunnel torn down after a network change")

const (
	relayKeepAliveInterval  = 15 * time.Second
	relayKeepAliveMaxMisses = 3
	relaySetupTimeout       = 10 * time.Second
)

// probeSession reports whether the yamux session answers a Ping within timeout
// (defaulting to defaultNetmonPingTimeout when <= 0). A half-open SSH pipe — a
// laptop that slept, or a Wi-Fi switch the relay leg did not ride out — never
// answers, which is exactly the dead link keepalive would otherwise take up to
// 45s to notice.
func probeSession(sess *yamux.Session, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = defaultNetmonPingTimeout
	}
	done := make(chan error, 1)
	go func() { _, err := sess.Ping(); done <- err }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err == nil
	case <-timer.C:
		return false
	}
}

// watchTunnel supervises a live relay session against local network changes. On
// each netmon event it pings the session: a tunnel that answers is left
// undisturbed (a roam the relay leg already rode out), one that does not is
// torn down via teardown, so runOnce returns at once and Run reconnects
// immediately instead of waiting out SSH keepalive. changes is the shared netmon
// change stream (nil disables the watcher); done ends the watcher when runOnce
// returns for any other reason.
func watchTunnel(ctx context.Context, sess *yamux.Session, changes <-chan netmon.Change, pingTimeout time.Duration, log io.Writer, teardown func(), done <-chan struct{}) {
	if changes == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case ch, ok := <-changes:
			if !ok {
				return
			}
			if probeSession(sess, pingTimeout) {
				continue
			}
			fmt.Fprintf(log, "tunn.sh: relay tunnel unresponsive after network change (%s); reconnecting\n", ch.Reason)
			teardown()
			return
		}
	}
}

// nodeRelayDialOptions builds RelayDialOptions for an in-process relay
// connection. When hostSigner is non-nil, authentication is pinned strictly to
// that in-memory signer (host_ed25519); when nil (custom cfg.SSH overrides),
// DialRelaySSH resolves signers via ResolveCallerSigners using cfg.SSH.
func nodeRelayDialOptions(cfg Config, hostSigner ssh.Signer, fallback bool, timeout time.Duration, keepAlive bool) sshresolve.RelayDialOptions {
	mode := cfg.hooks.ssh443Policy(cfg.DataDir)
	if fallback {
		mode = "always"
	}
	var signers []ssh.Signer
	if hostSigner != nil {
		signers = []ssh.Signer{hostSigner}
	}
	opts := sshresolve.RelayDialOptions{
		Relay:            cfg.Server,
		SSH:              cfg.SSH,
		DataDir:          cfg.DataDir,
		Signers:          signers,
		Mode:             mode,
		HandshakeTimeout: timeout,
	}
	if keepAlive {
		opts.KeepAliveInterval = relayKeepAliveInterval
		opts.KeepAliveMaxMisses = relayKeepAliveMaxMisses
	}
	return opts
}

// sshPipeConn joins an in-process ssh.Session stdout/stdin into one stream for
// yamux. Close tears down the client before the session via closeFn (so a
// blackholed socket never blocks sshSess.Close waiting on x/crypto/ssh's
// handshakeTransport.mu) rather than calling stdin.Close(): in x/crypto/ssh,
// sessionStdin.Close mutates channel.sentEOF without synchronization against
// concurrent Write calls from yamux.sendLoop.
type sshPipeConn struct {
	io.Reader
	io.Writer
	closeFn func() error
}

func newSSHPipeConn(client *ssh.Client, sshSess *ssh.Session, stdout io.Reader, stdin io.Writer) *sshPipeConn {
	return &sshPipeConn{
		Reader: stdout,
		Writer: stdin,
		closeFn: func() error {
			err := client.Close()
			_ = sshSess.Close()
			return err
		},
	}
}

func (p *sshPipeConn) Close() error {
	if p.closeFn != nil {
		return p.closeFn()
	}
	return nil
}

func runOnce(ctx context.Context, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
	var hostSigner ssh.Signer
	if useHostKeyActive(cfg) {
		hostSigner = srv.hostKey
	}
	dialOpts := nodeRelayDialOptions(cfg, hostSigner, fallback, 15*time.Second, true)
	client, usedWS, err := cfg.hooks.dial()(ctx, dialOpts)
	if err != nil {
		return err
	}
	var sshSess *ssh.Session
	defer func() {
		// Close client before sshSess so a blackholed socket never blocks
		// sshSess.Close waiting on x/crypto/ssh's handshakeTransport.mu.
		_ = client.Close()
		if sshSess != nil {
			_ = sshSess.Close()
		}
	}()

	// Bound session creation and subsystem request so a post-auth blackhole
	// cannot stall runOnce indefinitely.
	setupCtx, setupCancel := context.WithTimeout(ctx, relaySetupTimeout)
	stopSetup := context.AfterFunc(setupCtx, func() { _ = client.Close() })
	sshSess, err = client.NewSession()
	if err != nil {
		stopSetup()
		setupCancel()
		return fmt.Errorf("ssh session: %w", err)
	}
	stdin, err := sshSess.StdinPipe()
	if err != nil {
		stopSetup()
		setupCancel()
		return err
	}
	stdout, err := sshSess.StdoutPipe()
	if err != nil {
		stopSetup()
		setupCancel()
		return err
	}
	stderrPipe, err := sshSess.StderrPipe()
	if err != nil {
		stopSetup()
		setupCancel()
		return err
	}
	stderrTail := newStderrTailWriter(cfg.Log, 4096)
	stderrDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(stderrTail, stderrPipe)
		close(stderrDone)
	}()
	if err := sshSess.RequestSubsystem(proto.Subsystem); err != nil {
		stopSetup()
		setupCancel()
		_ = client.Close()
		_ = sshSess.Close()
		<-stderrDone
		if summary := stderrTail.summary(); summary != "" {
			return fmt.Errorf("ssh subsystem: %w (%s)", err, summary)
		}
		return fmt.Errorf("ssh subsystem: %w", err)
	}
	if !stopSetup() {
		setupCancel()
		_ = client.Close()
		_ = sshSess.Close()
		<-stderrDone
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("ssh subsystem: %w", setupCtx.Err())
	}
	setupCancel()

	stopCtx := context.AfterFunc(ctx, func() {
		_ = client.Close()
	})
	defer stopCtx()

	effectiveFallback := fallback || usedWS
	if !fallback && usedWS {
		fmt.Fprintf(cfg.Log, "tunn.sh: reached %s over :443 fallback\n", cfg.Server)
	}

	conn := newSSHPipeConn(client, sshSess, stdout, stdin)

	sess, err := yamux.Client(conn, yamuxcfg.Config())
	if err != nil {
		_ = conn.Close()
		<-stderrDone
		return err
	}
	defer sess.Close()

	// Probe the live tunnel on every local network change: a session that
	// stops answering is torn down at once — closing the underlying SSH
	// client before yamux so a blackholed socket never blocks teardown —
	// so this function returns and Run reconnects immediately instead of
	// waiting out keepalive.
	tunnelDone := make(chan struct{})
	defer close(tunnelDone)
	var netChanged atomic.Bool
	go watchTunnel(ctx, sess, srv.watch, cfg.hooks.pingTimeout(), cfg.Log, func() {
		netChanged.Store(true)
		_ = client.Close()
		_ = sess.Close()
	}, tunnelDone)

	err = handshake(sess, cfg, srv, direct, connected, effectiveFallback)
	_ = client.Close()
	_ = sess.Close()
	_ = sshSess.Close()
	<-stderrDone
	if netChanged.Load() {
		return errTunnelNetChanged
	}
	if err != nil {
		var fatal *FatalError
		if errors.As(err, &fatal) {
			return err
		}
		if summary := stderrTail.summary(); summary != "" && !strings.Contains(err.Error(), summary) {
			return fmt.Errorf("%w (%s)", err, summary)
		}
		return err
	}
	if summary := stderrTail.summary(); summary != "" {
		return fmt.Errorf("ssh exited (%s)", summary)
	}
	return errors.New("ssh exited")
}

// handshake runs the control stream and the accept loop.
func handshake(sess *yamux.Session, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	cfg.Log = syncLogWriter(cfg.Log)

	st, err := sess.OpenStream()
	if err != nil {
		return err
	}
	ctrl := proto.NewConn(st)
	nPath := notesPath(cfg.ConfigDir)
	initNoteStat := statNoteFile(nPath)
	initNote := ""
	if initNoteStat.exists {
		initNote = readNoteFromFile(nPath)
	}
	if err := ctrl.Send(proto.Msg{
		Type:       proto.TypeHello,
		Version:    proto.Version,
		HostKey:    srv.hostKeyString(),
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
		Shell:      cfg.Shell,
		Streams:    advertisedStreams(direct, cfg.NoRelay, direct.ResumeEnabled()),
		Candidates: direct.Candidates(),
		NAT:        direct.NATClass(),
		Client:     clientBuild(cfg),
		Note:       initNote,
	}); err != nil {
		return err
	}
	w, err := ctrl.Recv()
	if err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	switch w.Type {
	case proto.TypeError:
		return &FatalError{w.Error}
	case proto.TypeWelcome:
	default:
		return fmt.Errorf("handshake: unexpected %q", w.Type)
	}
	// From here a STUN-driven srflx change can push a live candidates refresh
	// on this stream; clear it when the connection ends.
	srv.setControl(ctrl)
	defer srv.setControl(nil)
	if cfg.SignalOpener != nil {
		if w.SignalStream {
			cfg.SignalOpener.set(sess)
			defer cfg.SignalOpener.clear(sess)
		} else {
			cfg.SignalOpener.set(nil)
		}
	}
	// Inject room ID, live-counts opt-in, and authorized recipients BEFORE
	// attaching the control stream so the initial sealed agent snapshot has
	// them populated.
	srv.setRoom(w.Room)
	srv.agents.setRoom(w.Room, w.Name)
	srv.uplink.SetRoom(w.Room, w.Name)
	direct.SetRoom(w.Room, w.Name)
	srv.agents.setLiveCounts(w.LiveCounts)
	srv.uplink.SetLiveCounts(w.LiveCounts)
	srv.setKeys(w.AuthorizedKeys)
	syncSSHConfigFromControl(cfg, w, srv.hostKey.PublicKey())
	srv.agents.setControl(ctrl)
	defer srv.agents.setControl(nil)
	srv.uplink.SetControl(ctrl)
	defer srv.uplink.SetControl(nil)

	notesDone := make(chan struct{})
	defer close(notesDone)
	go watchNotes(nPath, initNoteStat, initNote, cfg.hooks.notePoll(), func(note string) error {
		return ctrl.Send(proto.Msg{Type: proto.TypeNote, Note: note})
	}, notesDone)

	srv.lastConnectedFallback.Store(fallback)

	// Record the live connection for `tunn status` (best-effort; the writer
	// drops any error). The direct fields are re-refreshed later by the STUN
	// keepalive via statusWriter.updateDirect, so a not-yet-complete first
	// gather here just shows the port with no NAT class yet.
	if srv.status != nil {
		nat, port, cands := direct.NATClass(), direct.Port(), len(direct.Candidates())
		srv.markConnected(liveStatus{
			Room:       w.Room,
			Node:       w.Name,
			Relay:      cfg.Server,
			Transport:  transportLabel(fallback),
			NAT:        nat,
			DirectPort: port,
			Candidates: cands,
			Shell:      cfg.Shell,
			Since:      time.Now(),
		})
	}
	// The agent skill is rendered locally from the embedded template using the
	// validated room ID and node name from the welcome, refreshed on every
	// connect when enabled in prefs.
	if p, _ := prefs.Load(cfg.DataDir); p.Skill && w.Room != "" {
		if err := installSkill(w.Room, w.Name); err != nil {
			fmt.Fprintf(cfg.Log, "tunn.sh: skill: %v\n", err)
		}
	}

	verb := "connected to"
	if *connected || srv.everConnected.Load() {
		verb = "reconnected to"
	}
	srv.everConnected.Store(true)
	*connected = true
	detail := strings.Join(labels(), ", ")
	if cfg.Shell != "" {
		detail += "  shell: " + cfg.Shell
	}
	fmt.Fprintf(cfg.Log, "✔ %s %s as %s  %s\n", verb, w.Room, w.Name, detail)

	fatal := make(chan error, 1)
	ctrlDone := make(chan struct{})
	go func() {
		defer close(ctrlDone)
		for {
			m, err := ctrl.Recv()
			if err != nil {
				return
			}
			switch m.Type {
			case proto.TypeKeys:
				srv.agents.setLiveCounts(m.LiveCounts)
				srv.uplink.SetLiveCounts(m.LiveCounts)
				srv.setKeys(m.AuthorizedKeys)
				syncSSHConfigFromControl(cfg, m, srv.hostKey.PublicKey())
			case proto.TypeError:
				fatal <- &FatalError{m.Error}
				sess.Close()
				return
			}
		}
	}()
	defer func() {
		_ = sess.Close()
		<-ctrlDone
	}()

	if upgradeAvailable(cfg, w.Build) {
		upgradeCfg := cfg
		upgradeCfg.sshFallback = fallback
		upgradeCfg.downloadURL = w.DownloadURL
		srv.upgradeOnWelcome(upgradeCfg, w.Build)
	} else if isUpgradeLeft(cfg, w.Build) {
		fmt.Fprintf(cfg.Log, "tunn.sh: server advertises (%s…), the build this node just left; keeping the current build\n", sumPrefix(w.Build))
	}

	for {
		st, err := sess.AcceptStream()
		if err != nil {
			select {
			case f := <-fatal:
				return f
			case <-time.After(50 * time.Millisecond):
			}
			return err
		}
		go srv.serveStream(st)
	}
}

// clientBuild returns the hello's ClientBuild describing the binary this node
// is running: release version and VCS commit from buildinfo, and binary sha256
// from the selfBuild hook.
func clientBuild(cfg Config) *proto.ClientBuild {
	return &proto.ClientBuild{
		Version: strings.TrimSpace(buildinfo.Version),
		Commit:  buildinfo.Commit(),
		SHA256:  cfg.hooks.build(),
	}
}

// advertisedStreams is the stream-kind set a node puts in its hello: the base
// kinds it always serves (StreamSSHResume only when resume is enabled; the
// diagnostic stream always), plus StreamRelay when its direct listener has a
// bound UDP port and it has not opted out (--peer-relay=false). Advertising
// StreamRelay signals willingness to serve as an in-room peer relay R (and
// exit node), so omitting it keeps the node out of PickRelays and info's relay
// flag; the node still advertises StreamPunch and accepts StreamRelay with
// Role "target" so callers can reach it via AMP or an in-room peer relay.
// Resume is advertised exactly when the listener's resume manager is active, so
// the punch's PunchResp.Resume and this set agree.
func advertisedStreams(direct *listener.Listener, noRelay, resume bool) []string {
	streams := []string{proto.StreamSSH}
	if resume {
		streams = append(streams, proto.StreamSSHResume)
	}
	streams = append(streams, proto.StreamPunch, proto.StreamDiag)
	if direct != nil && direct.Port() > 0 && !noRelay {
		streams = append(streams, proto.StreamRelay)
	}
	return streams
}
