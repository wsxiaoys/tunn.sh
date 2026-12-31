package sshresolve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	osuser "os/user"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/ssh443"
)

const defaultRelayHandshakeTimeout = 15 * time.Second

// RelayDialOptions configures an in-process desktop SSH connection to a relay
// via DialRelaySSH.
type RelayDialOptions struct {
	// Relay is the target relay address ("host" or "host:port", e.g. "tunn.sh").
	Relay string
	// User is the SSH username (defaults to current OS username or "tunn" when
	// empty; e.g. "expose" for `tunn expose`).
	User string
	// SSH is an optional ssh command prefix (e.g. from TUNN_SSH or Config.SSH).
	// Used for `ssh -G` resolution (HostName, Port, StrictHostKeyChecking,
	// UserKnownHostsFile, GlobalKnownHostsFile, and caller signers when Signers
	// is empty). When empty, TUNN_SSH is consulted if set.
	SSH []string
	// ConfigHost optionally overrides the host passed to `ssh -G` for caller
	// signer resolution when Signers is empty (e.g. DefaultTargetProbeHost for
	// `Host *.tunn` identity lookup). Relay endpoint and host-key lookup always
	// uses Relay.
	ConfigHost string
	// DataDir is the tunn.sh data directory used for Option A
	// `<DataDir>/relay_known_hosts` and `<DataDir>/prefs.json` (when Mode is
	// empty). Defaults to env.DataDir() when empty.
	DataDir string
	// Signers supplies explicit in-memory SSH signers (e.g. node's host_ed25519).
	// When non-empty, DialRelaySSH authenticates strictly with these signers on
	// both :22 and :443 and skips ResolveCallerSigners.
	Signers []ssh.Signer
	// Identities lists explicit -i identity file paths for caller signer
	// resolution when Signers is empty.
	Identities []string
	// HintIdentities lists optional non-strict identity paths for caller signer
	// resolution when Signers is empty.
	HintIdentities []string
	// Mode selects the :443 fallback policy: "auto" (Happy Eyeballs), "always"
	// (:443 only), or "off" (direct :22 only). When empty, resolved via
	// ssh443.SSH443ModeForDir(dataDir).
	Mode string
	// TouchHint, when non-nil, receives a concise prompt when waiting on
	// hardware key / Touch ID confirmation during caller signer resolution.
	TouchHint io.Writer

	// HandshakeTimeout bounds transport dial + SSH handshake when ctx has no
	// tighter deadline (defaults to 15s).
	HandshakeTimeout time.Duration

	// KeepAliveInterval, when > 0, starts a background "keepalive@openssh.com"
	// global request loop on the returned *ssh.Client until the client closes.
	KeepAliveInterval time.Duration
	// KeepAliveMaxMisses is the number of consecutive keepalive intervals
	// without a reply before closing the client (defaults to 3 when
	// KeepAliveInterval > 0).
	KeepAliveMaxMisses int

	// Optional overrides for deterministic testing (nil uses production defaults).
	RunSSHG   ssh443.SSHGRunner
	DialTCP   func(ctx context.Context, addr string) (net.Conn, error)
	DialWS    func(ctx context.Context, rawURL string, signer ssh.Signer) (net.Conn, error)
	WSURLFn   func(relay string) (string, bool)
	DialAgent func(ctx context.Context, addr string) (io.ReadWriteCloser, error)
	UserHome  func() (string, error)
	Getenv    func(string) string
}

// DialRelaySSH dials the relay in-process over direct TCP (:22) and/or :443
// WebSocket (per Mode), verifies the relay's SSH host key under Option A
// policy, authenticates via public-key auth, and returns (*ssh.Client, usedWS, err).
func DialRelaySSH(ctx context.Context, opts RelayDialOptions) (*ssh.Client, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	hsTimeout := opts.HandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultRelayHandshakeTimeout
	}
	dctx, cancel := withBoundedTimeout(ctx, hsTimeout)
	defer cancel()

	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	userHome := opts.UserHome
	if userHome == nil {
		userHome = os.UserHomeDir
	}
	home, _ := userHome()

	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = env.DataDir()
	}

	relay := strings.TrimSpace(opts.Relay)
	if relay == "" {
		relay = "tunn.sh"
	}

	sshCmd := opts.SSH
	if len(sshCmd) == 0 {
		sshCmd = strings.Fields(getenv("TUNN_SSH"))
	}
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}

	runSSHG := opts.RunSSHG
	if runSSHG == nil {
		runSSHG = RunSSHG
	}

	// Run `ssh -G` once for relay (bounded so a broken wrapper cannot consume
	// the whole handshake budget). When `ssh` is absent on the machine (e.g. a
	// minimal container), gracefully fall back to the raw relay host:port and
	// Option A <DataDir>/relay_known_hosts policy.
	var (
		sshgRaw []byte
		sshgCfg ssh443.SSHGConfig
		sshgOK  bool
	)
	if runSSHG != nil {
		gctx, gcancel := withBoundedTimeout(dctx, targetSSHGTimeout)
		out, err := runSSHG(gctx, sshCmd, relay)
		gcancel()
		if err == nil && len(out) > 0 {
			sshgRaw = out
			sshgCfg = ssh443.ParseSSHGOutput(string(out))
			sshgOK = true
		}
	}

	rawHost, rawPort := ssh443.SplitRelay(relay)
	dialHost, dialPort := rawHost, rawPort
	if sshgOK {
		if sshgCfg.HostName != "" {
			dialHost = sshgCfg.HostName
		}
		if sshgCfg.Port != "" {
			dialPort = sshgCfg.Port
		}
	}
	if dialPort == "" {
		dialPort = "22"
	}
	tcpAddr := net.JoinHostPort(dialHost, dialPort)

	// Resolve signers: caller-supplied in-memory signers take strict precedence;
	// otherwise resolve via ssh443.ResolveCallerSigners (reusing cached ssh -G
	// output when ConfigHost matches Relay).
	signers := opts.Signers
	cleanupSigners := func() {}
	if len(signers) == 0 {
		cachedRunSSHG := runSSHG
		if sshgOK && runSSHG != nil {
			cachedOut := sshgRaw
			cachedRelay := relay
			cachedRunSSHG = func(c context.Context, cmd []string, target string) ([]byte, error) {
				if target == cachedRelay {
					return cachedOut, nil
				}
				return runSSHG(c, cmd, target)
			}
		}
		resolved, cleanup, err := ssh443.ResolveCallerSigners(dctx, ssh443.CallerSignerOptions{
			Relay:          relay,
			ConfigHost:     opts.ConfigHost,
			SSH:            sshCmd,
			Identities:     opts.Identities,
			HintIdentities: opts.HintIdentities,
			RunSSHG:        cachedRunSSHG,
			DialAgent:      opts.DialAgent,
			UserHome:       userHome,
			Getenv:         getenv,
		})
		if err != nil {
			return nil, false, err
		}
		cleanupSigners = cleanup
		if opts.TouchHint != nil {
			signers = make([]ssh.Signer, len(resolved))
			for i, sg := range resolved {
				signers[i] = ssh443.WrapSignerWithTouchHint(sg, opts.TouchHint, true)
			}
		} else {
			signers = resolved
		}
	}
	defer cleanupSigners()
	if len(signers) == 0 {
		return nil, false, errors.New("sshresolve: no SSH signers available for relay")
	}

	// Determine transport mode and :443 WebSocket applicability.
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = ssh443.SSH443ModeForDir(dataDir)
	}
	wsURLFn := opts.WSURLFn
	if wsURLFn == nil {
		wsURLFn = ssh443.SSH443URL
	}
	wsURL, hasWS := wsURLFn(relay)
	// If `ssh -G` resolved a custom non-22 Port (e.g. a local/dev relay alias)
	// and no explicit TUNN_SSH_443_URL or custom WSURLFn was supplied, do not
	// synthesize wss://<alias>:443.
	if hasWS && opts.WSURLFn == nil && strings.TrimSpace(getenv(ssh443.SSH443URLEnv)) == "" && dialPort != "22" {
		hasWS = false
		wsURL = ""
	}

	dialTCP := opts.DialTCP
	if dialTCP == nil {
		dialTCP = func(c context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(c, "tcp", addr)
		}
	}
	dialWS := opts.DialWS
	if dialWS == nil {
		dialWS = ssh443.DialURL
	}
	dialWSWithSigners := func(c context.Context) (net.Conn, error) {
		var lastErr error
		for _, sg := range signers {
			if err := c.Err(); err != nil {
				return nil, err
			}
			conn, err := dialWS(c, wsURL, sg)
			if err != nil {
				if ssh443.IsUnauthorized(err) {
					lastErr = err
					continue
				}
				return nil, err
			}
			return conn, nil
		}
		if lastErr == nil {
			lastErr = errors.New("ssh443: relay rejected the credential")
		}
		return nil, lastErr
	}

	var (
		conn   net.Conn
		usedWS bool
		err    error
	)
	switch {
	case mode == "off" || !hasWS:
		conn, err = dialTCP(dctx, tcpAddr)
		usedWS = false
	case mode == "always":
		conn, err = dialWSWithSigners(dctx)
		usedWS = true
	default: // "auto"
		conn, usedWS, err = ssh443.DialSSH443AutoResult(dctx,
			func(c context.Context) (net.Conn, error) {
				return dialTCP(c, tcpAddr)
			},
			dialWSWithSigners,
		)
	}
	if err != nil {
		return nil, false, err
	}

	// Best-effort TCP keepalive on direct TCP connections.
	if tc, ok := conn.(interface {
		SetKeepAlive(bool) error
		SetKeepAlivePeriod(time.Duration) error
	}); ok {
		_ = tc.SetKeepAlive(true)
		period := opts.KeepAliveInterval
		if period <= 0 {
			period = 15 * time.Second
		}
		_ = tc.SetKeepAlivePeriod(period)
	}

	// Bound the SSH handshake with dctx + SetDeadline, then clear the deadline
	// immediately after handshake so the long-lived connection is not killed.
	deadline := time.Now().Add(hsTimeout)
	if dl, ok := dctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(dctx, func() {
		_ = conn.Close()
	})

	hkCfg := buildRelayHostKeyConfig(sshgCfg, sshgOK, home, dataDir, dialHost, dialPort)
	user := resolveSSHUser(opts.User, getenv)
	sshCfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback: buildRelayHostKeyCallback(hkCfg),
	}

	sc, chans, reqs, err := ssh.NewClientConn(conn, hkCfg.targetAddr, sshCfg)
	if !stop() {
		if sc != nil {
			_ = sc.Close()
		}
		_ = conn.Close()
		if dctx.Err() != nil {
			return nil, false, fmt.Errorf("ssh handshake %s: %w", hkCfg.targetAddr, dctx.Err())
		}
		return nil, false, err
	}
	if err != nil {
		_ = conn.Close()
		return nil, false, err
	}
	_ = conn.SetDeadline(time.Time{})

	client := ssh.NewClient(sc, chans, reqs)
	if opts.KeepAliveInterval > 0 {
		maxMisses := opts.KeepAliveMaxMisses
		if maxMisses <= 0 {
			maxMisses = 3
		}
		startClientKeepAlive(client, opts.KeepAliveInterval, maxMisses)
	}
	return client, usedWS, nil
}

func withBoundedTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= d {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func resolveSSHUser(explicit string, getenv func(string) string) string {
	if u := strings.TrimSpace(explicit); u != "" {
		return u
	}
	if cur, err := osuser.Current(); err == nil && strings.TrimSpace(cur.Username) != "" {
		return cur.Username
	}
	if getenv != nil {
		if u := strings.TrimSpace(getenv("USER")); u != "" {
			return u
		}
	}
	return "tunn"
}

// startClientKeepAlive sends periodic "keepalive@openssh.com" global requests
// on client until client closes, closing client if a request fails or remains
// unanswered for maxMisses * interval.
func startClientKeepAlive(client *ssh.Client, interval time.Duration, maxMisses int) {
	closed := make(chan struct{})
	go func() {
		_ = client.Wait()
		close(closed)
	}()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		replyTimeout := time.Duration(maxMisses) * interval
		for {
			select {
			case <-closed:
				return
			case <-ticker.C:
			}
			errCh := make(chan error, 1)
			go func() {
				_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
				errCh <- err
			}()
			timer := time.NewTimer(replyTimeout)
			select {
			case err := <-errCh:
				timer.Stop()
				if err != nil {
					_ = client.Close()
					return
				}
			case <-timer.C:
				_ = client.Close()
				return
			case <-closed:
				timer.Stop()
				return
			}
		}
	}()
}
