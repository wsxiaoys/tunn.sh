package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/winconsole"
)

// errKeyRotated is returned by handshake/runOnce after the server commits
// TypeRotateKey and the local daemon persists UseHostKey=true, signalling Run
// to immediately reconnect using the isolated host_ed25519 uplink without
// backoff.
var errKeyRotated = errors.New("node key rotated to host_ed25519; reconnecting")

// IsDefaultSSH reports whether sshCmd represents the default stock ssh binary
// with no custom arguments or overrides (nil, empty, or ["ssh"] / ["ssh.exe"]).
func IsDefaultSSH(sshCmd []string) bool {
	if len(sshCmd) == 0 {
		return true
	}
	if len(sshCmd) != 1 {
		return false
	}
	base := strings.ToLower(strings.TrimSpace(sshCmd[0]))
	return base == "" || base == "ssh" || base == "ssh.exe"
}

// HostKeySSHArgs builds the isolated ssh argv prefix that authenticates
// exclusively with hostKeyPath (<dataDir>/host_ed25519), bypassing
// ~/.ssh/config IdentityAgent / Secretive / YubiKey / default user keys.
// Arguments are kept as an argv slice (never shell-split) so paths containing
// spaces (such as Windows user profile paths) work verbatim.
func HostKeySSHArgs(sshBin, hostKeyPath string) []string {
	bin := strings.TrimSpace(sshBin)
	if bin == "" {
		bin = "ssh"
	}
	return []string{
		bin,
		"-i", hostKeyPath,
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityAgent=none",
	}
}

// useHostKeyActive reports whether cfg should dial the relay using the
// isolated <DataDir>/host_ed25519 identity instead of stock ssh's ~/.ssh/config
// and ssh-agent resolution.
func useHostKeyActive(cfg Config) bool {
	if strings.TrimSpace(cfg.DataDir) == "" || !IsDefaultSSH(cfg.SSH) {
		return false
	}
	if cfg.UseHostKey {
		return true
	}
	p, err := prefs.Load(cfg.DataDir)
	return err == nil && p.Node.UseHostKey
}

// effectiveSSH returns the ssh argv prefix to invoke for cfg: isolated
// HostKeySSHArgs when useHostKeyActive(cfg), otherwise cfg.SSH (defaulting to
// ["ssh"]).
func effectiveSSH(cfg Config) []string {
	if useHostKeyActive(cfg) {
		bin := "ssh"
		if len(cfg.SSH) > 0 && strings.TrimSpace(cfg.SSH[0]) != "" {
			bin = cfg.SSH[0]
		}
		return HostKeySSHArgs(bin, HostKeyPath(cfg.DataDir))
	}
	if len(cfg.SSH) == 0 {
		return []string{"ssh"}
	}
	return cfg.SSH
}

// EnrollOptions configures a one-shot `connect --enroll-only` call using the
// node's isolated <DataDir>/host_ed25519 identity.
type EnrollOptions struct {
	Ticket string    // self-enrollment ticket (--enroll-ticket, sent as --ticket)
	Code   string    // room invite code (--code)
	Name   string    // optional node name (--name)
	Stderr io.Writer // live progress / error output stream from the relay
}

// EnrollResult is the JSON payload returned by the relay's `connect --enroll-only`.
type EnrollResult struct {
	Name       string `json:"name"`
	Room       string `json:"room"`
	Restricted bool   `json:"restricted"`
}

// EnrollError wraps an enrollment failure. AlreadyReported is true when the
// relay already wrote a human-readable `tunn.sh: ...` diagnostic to Stderr.
type EnrollError struct {
	AlreadyReported bool
	Detail          string
	Err             error
}

func (e *EnrollError) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "enrollment failed"
}

func (e *EnrollError) Unwrap() error { return e.Err }

// Enroll ensures <cfg.DataDir>/host_ed25519 exists and invokes
// `connect --enroll-only` against cfg.Server using that isolated key,
// supporting :443 fallback when :22 is unreachable and streaming relay stderr
// progress (such as invite approval wait notices) directly to opts.Stderr.
func Enroll(ctx context.Context, cfg Config, opts EnrollOptions) (EnrollResult, error) {
	ticket := strings.TrimSpace(opts.Ticket)
	code := strings.TrimSpace(opts.Code)
	name := strings.TrimSpace(opts.Name)
	if (ticket == "") == (code == "") {
		return EnrollResult{}, errors.New("enroll: exactly one of --enroll-ticket or --code is required")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return EnrollResult{}, errors.New("enroll: no data dir ($TUNN_DATA, $XDG_DATA_HOME and $HOME all unset)")
	}
	hostKeyPath, _, _, err := EnsureHostKey(cfg.DataDir)
	if err != nil {
		return EnrollResult{}, fmt.Errorf("enroll host key: %w", err)
	}

	remote := enrollRemoteArgs(ticket, code, name)
	policy := cfg.hooks.ssh443Policy(cfg.DataDir)
	can443 := ssh443Applies(cfg)

	run443 := func() (EnrollResult, string, error) {
		res, errText, err := runEnrollOnce(ctx, cfg, hostKeyPath, true, []string{hostKeyPath}, remote, opts.Stderr)
		if err == nil || ctx.Err() != nil || enrollServerAnswered(errText) {
			return res, errText, err
		}
		// On first-time Device self-enroll over a :22-blocked network,
		// host_ed25519 is not yet a room member so the outer :443 WebSocket
		// upgrade needs the caller's existing room identity while the inner
		// SSH session still exclusively authenticates with host_ed25519.
		if ticket != "" {
			if fallbackIDs := enrollFallbackWSIdentities(cfg); fallbackIDs != nil {
				return runEnrollOnce(ctx, cfg, hostKeyPath, true, fallbackIDs, remote, opts.Stderr)
			}
		}
		return res, errText, err
	}

	var (
		res     EnrollResult
		errText string
	)
	if policy == "always" && can443 {
		res, errText, err = run443()
	} else {
		res, errText, err = runEnrollOnce(ctx, cfg, hostKeyPath, false, nil, remote, opts.Stderr)
		if err != nil && ctx.Err() == nil && policy == "auto" && can443 && !enrollServerAnswered(errText) {
			res, errText, err = run443()
		}
	}
	if err != nil {
		return EnrollResult{}, wrapEnrollErr(errText, err)
	}
	return res, nil
}

func enrollRemoteArgs(ticket, code, name string) []string {
	remote := []string{"connect", "--enroll-only"}
	if ticket != "" {
		remote = append(remote, "--ticket", shQuoteSafeToken(ticket))
	}
	if code != "" {
		remote = append(remote, "--code", shQuoteSafeToken(code))
	}
	if name != "" {
		remote = append(remote, "--name", shQuoteSafeToken(name))
	}
	return remote
}

func shQuoteSafeToken(s string) string {
	if s == "" {
		return "''"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == ':'
		if !ok {
			return shQuote(s)
		}
	}
	return s
}

func enrollSSHPrefix(cfg Config, hostKeyPath string) []string {
	bin := "ssh"
	if len(cfg.SSH) > 0 && strings.TrimSpace(cfg.SSH[0]) != "" {
		bin = cfg.SSH[0]
	}
	out := HostKeySSHArgs(bin, hostKeyPath)
	for i := 1; i < len(cfg.SSH); i++ {
		arg := cfg.SSH[i]
		switch {
		case arg == "-i" || arg == "-identity":
			i++ // skip custom identity operand
		case strings.HasPrefix(arg, "-i") && len(arg) > 2:
			// skip glued -i<path>
		default:
			out = append(out, arg)
		}
	}
	return out
}

func enrollDialArgs(cfg Config, hostKeyPath string, use443 bool, wsIdentities, remote []string) (string, []string) {
	prefix := enrollSSHPrefix(cfg, hostKeyPath)
	host, port := splitServer(cfg.Server)
	args := append([]string(nil), prefix[1:]...)
	args = append(args, "-T", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3")
	if use443 {
		args = append(args, "-o", "ProxyCommand="+ssh443.ProxyCommand(ssh443Exe(), ssh443URL(cfg), wsIdentities))
	} else {
		args = append(args, "-o", "ProxyCommand=none")
	}
	if port != "" {
		args = append(args, "-p", port)
	}
	args = append(args, host)
	args = append(args, remote...)
	return prefix[0], args
}

func enrollFallbackWSIdentities(cfg Config) []string {
	var ids []string
	for _, id := range ssh443.IdentityFlags(cfg.SSH) {
		if ssh443.CheckIdentity(id) == nil {
			ids = append(ids, id)
		}
	}
	host, port := splitServer(cfg.Server)
	if id := sshresolve.ResolveIdentity(cfg.SSH, host, port); id != "" && ssh443.CheckIdentity(id) == nil {
		found := false
		for _, cur := range ids {
			if cur == id {
				found = true
				break
			}
		}
		if !found {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		// Empty slice (non-nil) tells _ssh443 to use SignersFromEnv (ssh-agent / default keys).
		return []string{}
	}
	return ids
}

func runEnrollOnce(ctx context.Context, cfg Config, hostKeyPath string, use443 bool, wsIdentities, remote []string, stderr io.Writer) (EnrollResult, string, error) {
	bin, args := enrollDialArgs(cfg, hostKeyPath, use443, wsIdentities, remote)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)

	var stdout, errBuf bytes.Buffer
	cmd.Stdout = &stdout
	if stderr != nil {
		cmd.Stderr = io.MultiWriter(stderr, &errBuf)
	} else {
		cmd.Stderr = &errBuf
	}

	if err := cmd.Run(); err != nil {
		return EnrollResult{}, errBuf.String(), err
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 {
		return EnrollResult{}, errBuf.String(), errors.New("relay returned empty enrollment response")
	}
	var res EnrollResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return EnrollResult{}, errBuf.String(), fmt.Errorf("parse enrollment response: %w", err)
	}
	if strings.TrimSpace(res.Room) == "" || strings.TrimSpace(res.Name) == "" {
		return EnrollResult{}, errBuf.String(), fmt.Errorf("incomplete enrollment response: %s", string(raw))
	}
	return res, errBuf.String(), nil
}

func enrollServerAnswered(stderr string) bool {
	return strings.Contains(stderr, "tunn.sh:")
}

func wrapEnrollErr(stderr string, err error) error {
	trimmed := strings.TrimSpace(stderr)
	if enrollServerAnswered(trimmed) {
		return &EnrollError{
			AlreadyReported: true,
			Detail:          lastNonEmptyLine(trimmed),
			Err:             err,
		}
	}
	if line := lastNonEmptyLine(trimmed); line != "" {
		return &EnrollError{
			Detail: fmt.Sprintf("%v (%s)", err, line),
			Err:    err,
		}
	}
	return &EnrollError{Err: err}
}

func lastNonEmptyLine(s string) string {
	var last string
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			last = t
		}
	}
	return last
}

// shouldAutoRotateKey enforces the eligibility guard for legacy-node automatic
// key rotation to <dataDir>/host_ed25519:
//   - persistent managed daemon (!Foreground, prefs.Node.Enabled == true),
//   - not already using host_ed25519 (!cfg.UseHostKey && !prefs.Node.UseHostKey),
//   - no custom non-default TUNN_SSH override (IsDefaultSSH(cfg.SSH)),
//   - server advertised RotateChallenge and NodeKey in TypeWelcome.
func shouldAutoRotateKey(cfg Config, w proto.Msg) bool {
	if cfg.Foreground || cfg.UseHostKey || cfg.crashRecoveryProbe {
		return false
	}
	if strings.TrimSpace(cfg.DataDir) == "" || !IsDefaultSSH(cfg.SSH) {
		return false
	}
	if w.RotateChallenge == "" || w.Room == "" || strings.TrimSpace(w.NodeKey) == "" {
		return false
	}
	p, err := prefs.Load(cfg.DataDir)
	if err != nil {
		return false
	}
	return p.Node.Enabled && !p.Node.UseHostKey
}

// sendRotateKey signs the domain-separated RotateKeyTranscript with the node's
// persistent ed25519 host key and sends TypeRotateKey over ctrl.
func sendRotateKey(ctrl *proto.Conn, srv *innerServer, w proto.Msg) error {
	oldKey := strings.TrimSpace(w.NodeKey)
	newKey := srv.hostKeyString()
	transcript := proto.RotateKeyTranscript(w.Room, oldKey, newKey, w.RotateChallenge)
	sig, err := srv.hostKey.Sign(rand.Reader, transcript)
	if err != nil {
		return fmt.Errorf("sign rotate transcript: %w", err)
	}
	return ctrl.Send(proto.Msg{
		Type:      proto.TypeRotateKey,
		NewKey:    newKey,
		Sig:       base64.StdEncoding.EncodeToString(ssh.Marshal(sig)),
		Challenge: w.RotateChallenge,
	})
}

// handleRotateKeyAck processes the relay's TypeRotateKeyAck. On OK it persists
// UseHostKey=true (and role-aware NoSSHIdentity), refreshes ~/.ssh/config.d/tunn.conf
// when prefs.SSHConfig is enabled, and returns true so the caller triggers a
// clean immediate reconnect using isolated host_ed25519. On failure it logs a
// warning and returns false so the node keeps running on its current key.
func handleRotateKeyAck(cfg Config, m proto.Msg) bool {
	if !m.OK {
		reason := strings.TrimSpace(m.Error)
		if reason == "" {
			reason = "unknown error"
		}
		fmt.Fprintf(cfg.Log, "tunn.sh: key migration to host_ed25519 declined (%s); staying on current SSH key\n", reason)
		return false
	}

	noSSHIdentity := m.IsDevice || m.Restricted
	updated, err := prefs.Update(cfg.DataDir, func(cur *prefs.Prefs) error {
		cur.Node.UseHostKey = true
		cur.Node.NoSSHIdentity = noSSHIdentity
		return nil
	})
	if err != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: key migration prefs update failed: %v\n", err)
		updated, _ = prefs.Load(cfg.DataDir)
	}
	if updated.SSHConfig {
		id := HostKeyPath(cfg.DataDir)
		if noSSHIdentity {
			id = ""
		}
		if _, err := InstallSSHConfigWithIdentity(cfg, id); err != nil {
			fmt.Fprintf(cfg.Log, "tunn.sh: key migration ssh config refresh: %v\n", err)
		}
	}
	fmt.Fprintf(cfg.Log, "tunn.sh: migrated node key to %s; reconnecting\n", HostKeyPath(cfg.DataDir))
	return true
}

// canCrashRecoverHostKey reports whether a legacy daemon whose auth failed may
// probe connecting with an already-present <DataDir>/host_ed25519 key (recovering
// from a crash right after server-side RotateNodeKey committed before local
// prefs.json was written).
func canCrashRecoverHostKey(cfg Config, hostKeyExisted bool) bool {
	if !hostKeyExisted || cfg.Foreground || cfg.UseHostKey {
		return false
	}
	if strings.TrimSpace(cfg.DataDir) == "" || !IsDefaultSSH(cfg.SSH) {
		return false
	}
	p, err := prefs.Load(cfg.DataDir)
	if err != nil {
		return false
	}
	return p.Node.Enabled && !p.Node.UseHostKey
}

// isAuthFailureError reports whether err from a legacy-key attempt indicates
// that the legacy SSH key was rejected by the relay (mesh ErrNotNodeKey,
// OpenSSH Permission denied, or :443 unauthorized).
func isAuthFailureError(err error) bool {
	if err == nil {
		return false
	}
	var fatal *FatalError
	if errors.As(err, &fatal) {
		msg := strings.ToLower(fatal.Msg)
		return strings.Contains(msg, "not authorized as a node") ||
			strings.Contains(msg, "permission denied")
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "ssh443: unauthorized")
}

// completeCrashRecovery persists UseHostKey=true and refreshes tunn.conf after
// a crash-recovery probe succeeds with <DataDir>/host_ed25519.
func completeCrashRecovery(cfg Config) {
	updated, err := prefs.Update(cfg.DataDir, func(cur *prefs.Prefs) error {
		cur.Node.UseHostKey = true
		if cur.Device.Enabled {
			cur.Node.NoSSHIdentity = true
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: crash recovery prefs update failed: %v\n", err)
		return
	}
	if updated.SSHConfig {
		id := HostKeyPath(cfg.DataDir)
		if updated.Node.NoSSHIdentity {
			id = ""
		}
		if _, err := InstallSSHConfigWithIdentity(cfg, id); err != nil {
			fmt.Fprintf(cfg.Log, "tunn.sh: crash recovery ssh config refresh: %v\n", err)
		}
	}
	fmt.Fprintf(cfg.Log, "tunn.sh: recovered node key migration using %s\n", HostKeyPath(cfg.DataDir))
}

// stderrTailWriter forwards writes to dst while retaining the last maxBytes
// of stderr output so runOnce can inspect OpenSSH auth failures (e.g.
// "Permission denied (publickey).").
type stderrTailWriter struct {
	mu       sync.Mutex
	dst      io.Writer
	maxBytes int
	buf      []byte
}

func newStderrTailWriter(dst io.Writer, maxBytes int) *stderrTailWriter {
	if maxBytes <= 0 {
		maxBytes = 4096
	}
	return &stderrTailWriter{dst: dst, maxBytes: maxBytes}
}

func (w *stderrTailWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		w.mu.Lock()
		if len(p) >= w.maxBytes {
			w.buf = append(w.buf[:0], p[len(p)-w.maxBytes:]...)
		} else {
			if extra := len(w.buf) + len(p) - w.maxBytes; extra > 0 {
				w.buf = append(w.buf[:0], w.buf[extra:]...)
			}
			w.buf = append(w.buf, p...)
		}
		w.mu.Unlock()
	}
	if w.dst != nil {
		return w.dst.Write(p)
	}
	return len(p), nil
}

func (w *stderrTailWriter) summary() string {
	w.mu.Lock()
	text := strings.TrimSpace(string(w.buf))
	w.mu.Unlock()
	if text == "" {
		return ""
	}
	var last string
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if strings.Contains(low, "permission denied") || strings.Contains(low, "ssh443: unauthorized") {
			return t
		}
		last = t
	}
	return last
}
