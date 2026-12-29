package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/buildinfo"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/winconsole"
	"tunn.sh/internal/x/link/listener"
)

// errTunnelNetChanged is returned by runOnce when watchTunnel tore the live
// relay tunnel down because a netmon event (a host wake or an interface switch)
// left it half-open. Run treats it like a deliberate teardown — reset the
// backoff and reconnect at once — rather than a relay outage to back off from.
var errTunnelNetChanged = errors.New("relay tunnel torn down after a network change")

// probeSession reports whether the yamux session answers a Ping within timeout
// (defaulting to defaultNetmonPingTimeout when <= 0). A half-open SSH pipe — a
// laptop that slept, or a Wi-Fi switch the relay leg did not ride out — never
// answers, which is exactly the dead link OpenSSH's ServerAlive would otherwise
// take up to 45s to notice.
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
// immediately instead of waiting out ServerAlive. changes is the shared netmon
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

type sshProxyMode int

const (
	sshProxyDirect sshProxyMode = iota // -o ProxyCommand=none
	sshProxyAuto                       // Happy Eyeballs: -o ProxyCommand=<exe> _ssh443 --tcp ...
	sshProxy443                        // :443 only: -o ProxyCommand=<exe> _ssh443 ...
)

func sshArgsMode(cfg Config, fallback bool) sshProxyMode {
	if fallback {
		return sshProxy443
	}
	if cfg.hooks.ssh443Policy(cfg.DataDir) == "auto" && ssh443Applies(cfg) {
		return sshProxyAuto
	}
	return sshProxyDirect
}

// sshDialArgs builds the ssh argument vector (excluding argv[0]) for dialing
// the relay, sharing identity flags, fallback ProxyCommand, port, and host
// between the long-lived tunnel and one-shot client downloads.
func sshDialArgs(cfg Config, fallback bool, opts, remote []string) []string {
	mode := sshProxyDirect
	if fallback {
		mode = sshProxy443
	}
	return sshDialArgsWithMode(cfg, mode, opts, remote)
}

func sshDialArgsWithMode(cfg Config, mode sshProxyMode, opts, remote []string) []string {
	host, port := splitServer(cfg.Server)
	sshCmd := effectiveSSH(cfg)
	var args []string
	if len(sshCmd) > 1 {
		args = append(args, sshCmd[1:]...)
	}
	args = append(args, "-T")
	args = append(args, opts...)
	switch mode {
	case sshProxy443:
		args = append(args, "-o", "ProxyCommand="+ssh443ProxyCommand(cfg))
	case sshProxyAuto:
		args = append(args, "-o", "ProxyCommand="+ssh443AutoProxyCommand(cfg))
	default:
		args = append(args, "-o", "ProxyCommand=none")
	}
	if port != "" {
		args = append(args, "-p", port)
	}
	args = append(args, host)
	return append(args, remote...)
}

// sshArgs builds the stock ssh invocation opening the node subsystem. When
// fallback is set, ssh reaches the relay through the :443 WebSocket bridge;
// in auto mode (when :443 applies and fallback is false), ssh dials through
// the Happy Eyeballs helper (`_ssh443 --tcp`) racing direct :22 against :443.
func sshArgs(cfg Config, fallback bool) []string {
	return sshDialArgsWithMode(cfg, sshArgsMode(cfg, fallback),
		[]string{"-s", "-o", "ConnectTimeout=5", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3"},
		[]string{proto.Subsystem},
	)
}

func setEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+val)
}

// pipeConn joins an ssh subprocess's stdout/stdin into one stream.
type pipeConn struct {
	io.Reader
	io.WriteCloser
	kill func() error
}

func (p *pipeConn) Close() error {
	_ = p.WriteCloser.Close()
	if p.kill != nil {
		_ = p.kill()
	}
	return nil
}

func newRelayCmd(ctx context.Context, cfg Config, fallback bool) *exec.Cmd {
	sshCmd := effectiveSSH(cfg)
	cmd := exec.CommandContext(ctx, sshCmd[0], sshArgs(cfg, fallback)...)
	configureRelayCmd(cmd, cfg.hooks.waitDelay())
	winconsole.HideWindow(cmd)
	return cmd
}

func runOnce(ctx context.Context, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
	cmd := newRelayCmd(ctx, cfg, fallback)
	rp := prepareRelayProc(cmd)
	if sshArgsMode(cfg, fallback) == sshProxyAuto {
		if tf, err := os.CreateTemp("", "tunn-transport-*"); err == nil {
			path := tf.Name()
			_ = tf.Close()
			defer os.Remove(path)
			cfg.transportFile = path
			cmd.Env = setEnvVar(os.Environ(), ssh443.TransportReportEnv, path)
		}
	}
	stderrTail := newStderrTailWriter(cfg.Log, 4096)
	cmd.Stderr = stderrTail
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ssh: %w", err)
	}
	rp.Attach()
	trackChild(cmd)
	waitErr := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		rp.Finish()
		untrackChild(cmd)
		waitErr <- err
	}()
	conn := &pipeConn{Reader: stdout, WriteCloser: stdin, kill: rp.Kill}

	sess, err := yamux.Client(conn, yamuxcfg.Config())
	if err != nil {
		conn.Close()
		<-waitErr
		return err
	}
	defer sess.Close()

	// Probe the live tunnel on every local network change: a session that
	// stops answering is torn down at once — the yamux session closed and the
	// ssh child killed — so this function returns and Run reconnects
	// immediately, instead of the node serving nothing on a half-open socket
	// until OpenSSH's ServerAlive fires 45s later. netChanged marks that the
	// teardown was this watcher's doing, so the sentinel below lets Run skip
	// the reconnect backoff.
	tunnelDone := make(chan struct{})
	defer close(tunnelDone)
	var netChanged atomic.Bool
	go watchTunnel(ctx, sess, srv.watch, cfg.hooks.pingTimeout(), cfg.Log, func() {
		netChanged.Store(true)
		_ = conn.Close()
		_ = sess.Close()
	}, tunnelDone)

	result := make(chan error, 1)
	go func() {
		result <- handshake(sess, cfg, srv, direct, connected, fallback)
	}()

	formatWaitErr := func(werr error) error {
		if werr == nil {
			return errors.New("ssh exited")
		}
		if summary := stderrTail.summary(); summary != "" {
			return fmt.Errorf("ssh: %w (%s)", werr, summary)
		}
		return fmt.Errorf("ssh: %w", werr)
	}

	select {
	case err := <-result:
		if netChanged.Load() {
			sess.Close()
			<-waitErr
			return errTunnelNetChanged
		}
		if errors.Is(err, errKeyRotated) {
			_ = conn.Close()
			<-waitErr
			return errKeyRotated
		}
		if err != nil {
			var fatal *FatalError
			if errors.As(err, &fatal) {
				sess.Close()
				<-waitErr
				return err
			}
		}
		// Handshake or yamux saw EOF/broken pipe/session shutdown, which often
		// races slightly ahead of cmd.Wait when ssh exits on an auth/connect
		// failure. Close stdin without killing the child yet and give cmd.Wait
		// a brief grace window to reap an already-exiting ssh process and drain
		// stderrTail so OpenSSH/ssh443 diagnostics are preserved.
		_ = stdin.Close()
		grace := time.NewTimer(500 * time.Millisecond)
		defer grace.Stop()
		select {
		case werr := <-waitErr:
			sess.Close()
			if werr != nil {
				return formatWaitErr(werr)
			}
			if err != nil {
				return err
			}
			return errors.New("ssh exited")
		case <-ctx.Done():
			sess.Close()
			<-waitErr
			return err
		case <-grace.C:
			sess.Close()
			werr := <-waitErr
			if werr != nil && stderrTail.summary() != "" {
				return formatWaitErr(werr)
			}
			return err
		}
	case err := <-waitErr:
		// ssh exited (network / auth failure, or the server hung up).
		// Close the yamux session so handshake unblocks and joins before
		// runOnce returns, ensuring any write to *connected happens-before
		// Run reads attemptConnected.
		sess.Close()
		herr := <-result
		if netChanged.Load() {
			return errTunnelNetChanged
		}
		if errors.Is(herr, errKeyRotated) {
			return errKeyRotated
		}
		if herr != nil {
			var fatal *FatalError
			if errors.As(herr, &fatal) {
				return herr
			}
		}
		return formatWaitErr(err)
	}
}

// handshake runs the control stream and the accept loop.
func handshake(sess *yamux.Session, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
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
	direct.SetRoom(w.Room, w.Name)
	srv.agents.setLiveCounts(w.LiveCounts)
	srv.setKeys(w.AuthorizedKeys)
	if !cfg.crashRecoveryProbe {
		syncSSHConfigFromControl(cfg, w, srv.hostKey.PublicKey())
	}
	srv.agents.setControl(ctrl)
	defer srv.agents.setControl(nil)

	notesDone := make(chan struct{})
	defer close(notesDone)
	go watchNotes(nPath, initNoteStat, initNote, cfg.hooks.notePoll(), func(note string) error {
		return ctrl.Send(proto.Msg{Type: proto.TypeNote, Note: note})
	}, notesDone)

	effectiveFallback := fallback
	if !effectiveFallback && cfg.transportFile != "" {
		if b, rerr := os.ReadFile(cfg.transportFile); rerr == nil && strings.TrimSpace(string(b)) == "443" {
			effectiveFallback = true
			fmt.Fprintf(cfg.Log, "tunn.sh: reached %s over :443 fallback\n", cfg.Server)
		}
	}
	srv.lastConnectedFallback.Store(effectiveFallback)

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
			Transport:  transportLabel(effectiveFallback),
			NAT:        nat,
			DirectPort: port,
			Candidates: cands,
			Shell:      cfg.Shell,
			Since:      time.Now(),
		})
	}
	// The agent skill is rendered locally from the embedded template using the
	// validated room ID from the welcome, refreshed on every connect when
	// enabled in prefs.
	if p, _ := prefs.Load(cfg.DataDir); p.Skill && w.Room != "" {
		if err := installSkill(w.Room); err != nil {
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

	if upgradeAvailable(cfg, w.Build) {
		cfg.sshFallback = effectiveFallback
		cfg.downloadURL = w.DownloadURL
		srv.upgradeOnWelcome(cfg, w.Build)
	} else if isUpgradeLeft(cfg, w.Build) {
		fmt.Fprintf(cfg.Log, "tunn.sh: server advertises (%s…), the build this node just left; keeping the current build\n", sumPrefix(w.Build))
	}

	fatal := make(chan error, 1)
	var rotated atomic.Bool
	var crashRoleAck chan proto.Msg
	ctrlDone := make(chan struct{})
	if cfg.crashRecoveryProbe {
		crashRoleAck = make(chan proto.Msg, 1)
	}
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
				srv.setKeys(m.AuthorizedKeys)
				syncSSHConfigFromControl(cfg, m, srv.hostKey.PublicKey())
			case proto.TypeRotateKeyAck:
				if cfg.crashRecoveryProbe {
					select {
					case crashRoleAck <- m:
					default:
					}
					continue
				}
				if handleRotateKeyAck(cfg, m) {
					rotated.Store(true)
					sess.Close()
					return
				}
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

	var crashRecoveryDone chan struct{}
	if cfg.crashRecoveryProbe {
		if noID, dev := crashRecoveryImpliesNoSSHIdentity(cfg, w, srv.hostKey.PublicKey()); noID {
			completeCrashRecovery(cfg, true, dev)
		} else if w.SignalStream {
			completeCrashRecovery(cfg, false, false)
		} else if w.RotateChallenge != "" && strings.TrimSpace(w.NodeKey) != "" {
			// Query authoritative Restricted status via a zero-mutation no-op
			// TypeRotateKey (oldKey == newKey == host_ed25519) before deciding
			// whether to pin IdentityFile <host_ed25519>. Fail safe to
			// routing-only tunn.conf if the server rejects or does not reply.
			if err := sendRotateKey(ctrl, srv, w); err != nil {
				completeCrashRecovery(cfg, true, false)
			} else {
				crashRecoveryDone = make(chan struct{})
				go func() {
					defer close(crashRecoveryDone)
					timer := time.NewTimer(500 * time.Millisecond)
					defer timer.Stop()
					noID := true
					dev := false
					select {
					case ack := <-crashRoleAck:
						if ack.OK {
							dev = ack.IsDevice
							if !ack.IsDevice && !ack.Restricted {
								noID = false
							}
						}
					case <-ctrlDone:
					case <-timer.C:
					}
					completeCrashRecovery(cfg, noID, dev)
				}()
			}
		} else {
			// Cannot prove non-Device & non-Restricted: fail safe to routing-only tunn.conf.
			completeCrashRecovery(cfg, true, false)
		}
	}
	if crashRecoveryDone != nil {
		defer func() {
			_ = sess.Close()
			<-crashRecoveryDone
		}()
	}

	if !cfg.crashRecoveryProbe && shouldAutoRotateKey(cfg, w) && srv.rotateAttempted.CompareAndSwap(false, true) {
		if err := sendRotateKey(ctrl, srv, w); err != nil {
			fmt.Fprintf(cfg.Log, "tunn.sh: key migration request failed: %v\n", err)
		}
	}

	for {
		st, err := sess.AcceptStream()
		if err != nil {
			if rotated.Load() {
				return errKeyRotated
			}
			select {
			case f := <-fatal:
				return f
			case <-time.After(50 * time.Millisecond):
			}
			if rotated.Load() {
				return errKeyRotated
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
