package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/winconsole"
)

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

// UseHostKeyActive reports whether cfg should dial the relay using the
// isolated <DataDir>/host_ed25519 identity (always active when DataDir is set
// and no custom cfg.SSH override is configured).
func UseHostKeyActive(cfg Config) bool {
	return strings.TrimSpace(cfg.DataDir) != "" && IsDefaultSSH(cfg.SSH)
}

func useHostKeyActive(cfg Config) bool { return UseHostKeyActive(cfg) }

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
	Code   string    // room invite code (--code)
	OIDC   string    // OIDC JWT enrollment token (--oidc)
	Name   string    // optional node name (--name)
	Stderr io.Writer // live progress / error output stream from the relay
}

// SelfEnrollOptions configures local Device-key self-enrollment for bare
// `tunn connect [--name <name>]`.
type SelfEnrollOptions struct {
	Name   string    // optional node name (--name)
	Stderr io.Writer // live progress / error output stream from the relay
}

// EnrollResult is the JSON payload returned by `connect --enroll-only` or
// `node add --json`.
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
	code := strings.TrimSpace(opts.Code)
	oidc := strings.TrimSpace(opts.OIDC)
	name := strings.TrimSpace(opts.Name)
	methods := 0
	if code != "" {
		methods++
	}
	if oidc != "" {
		methods++
	}
	if methods != 1 {
		return EnrollResult{}, errors.New("enroll: exactly one of --code or --oidc is required")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return EnrollResult{}, errors.New("enroll: no data dir ($TUNN_DATA, $XDG_DATA_HOME and $HOME all unset)")
	}
	hostKeyPath, _, _, err := EnsureHostKey(cfg.DataDir)
	if err != nil {
		return EnrollResult{}, fmt.Errorf("enroll host key: %w", err)
	}

	remote := enrollRemoteArgs(code, oidc, name)
	policy := cfg.hooks.ssh443Policy(cfg.DataDir)
	can443 := ssh443Applies(cfg)

	res, errText, err := runWithSSH443Fallback(ctx, policy, can443, func(use443 bool) (EnrollResult, string, error) {
		var wsIDs []string
		if use443 {
			wsIDs = []string{hostKeyPath}
		}
		return runEnrollOnce(ctx, cfg, hostKeyPath, use443, wsIDs, remote, opts.Stderr)
	})
	if err != nil {
		return EnrollResult{}, wrapEnrollErr(errText, err)
	}
	return res, nil
}

// SelfEnroll ensures <cfg.DataDir>/host_ed25519 is enrolled as a node when
// UseHostKeyActive(cfg) is true:
//
//  1. If <DataDir>/host_ed25519 already exists on disk and opts.Name == "", it
//     probes `info --json` using the isolated host_ed25519 key with
//     BatchMode=yes (and :443 fallback using host_ed25519). If exit 0, the
//     node is already enrolled (including headless/invited/restricted nodes)
//     and SelfEnroll returns (EnrollResult{}, false, nil) without touching
//     ssh-agent or prompting Touch ID.
//  2. Otherwise (key absent, opts.Name != "", or probe failed), it ensures
//     <DataDir>/host_ed25519 exists and invokes
//     `<cfg.SSH> <relay> node add --restricted=false [--name <name>] --json`
//     passing `<host_ed25519.pub>\n` on stdin (with :443 fallback using the
//     caller's normal cfg.SSH). On exit 0, it returns (res, true, nil).
//
// When !UseHostKeyActive(cfg) (custom TUNN_SSH override or empty DataDir),
// SelfEnroll skips self-enrollment cleanly and returns (EnrollResult{}, false, nil).
func SelfEnroll(ctx context.Context, cfg Config, opts SelfEnrollOptions) (EnrollResult, bool, error) {
	if !useHostKeyActive(cfg) {
		return EnrollResult{}, false, nil
	}
	if host, _ := splitServer(cfg.Server); host == "" {
		return EnrollResult{}, false, nil
	}
	name := strings.TrimSpace(opts.Name)
	hostKeyPath := HostKeyPath(cfg.DataDir)
	policy := cfg.hooks.ssh443Policy(cfg.DataDir)
	can443 := ssh443Applies(cfg)

	// 1. Probe with isolated host_ed25519 when the key already exists and no
	//    explicit rename was requested.
	if name == "" {
		if _, statErr := os.Stat(hostKeyPath); statErr == nil {
			if probeHostKeyEnrolled(ctx, cfg, hostKeyPath, policy, can443) {
				return EnrollResult{}, false, nil
			}
			if ctx.Err() != nil {
				return EnrollResult{}, false, ctx.Err()
			}
		}
	}

	// 2. Ensure host_ed25519 exists and self-enroll via `node add` on stdin
	//    using the caller's normal cfg.SSH (Device Key).
	_, _, pub, err := EnsureHostKey(cfg.DataDir)
	if err != nil {
		return EnrollResult{}, false, fmt.Errorf("enroll host key: %w", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + "\n"
	remote := selfEnrollRemoteArgs(name)

	res, errText, err := runWithSSH443Fallback(ctx, policy, can443, func(use443 bool) (EnrollResult, string, error) {
		return runSelfEnrollOnce(ctx, cfg, use443, remote, pubLine, opts.Stderr)
	})
	if err != nil {
		return EnrollResult{}, false, wrapEnrollErr(errText, err)
	}
	return res, true, nil
}

// runWithSSH443Fallback executes attempt under the node's :443 policy:
//   - "always" (when can443): runs once over :443.
//   - "auto" (when can443): tries direct :22 first and retries once over :443
//     if the direct attempt fails without context cancellation and without a
//     relay diagnostic on stderr.
//   - otherwise ("off" or !can443): runs once over direct :22.
func runWithSSH443Fallback[T any](
	ctx context.Context,
	policy string,
	can443 bool,
	attempt func(use443 bool) (T, string, error),
) (T, string, error) {
	if policy == "always" && can443 {
		return attempt(true)
	}
	res, errText, err := attempt(false)
	if err != nil && ctx.Err() == nil && policy == "auto" && can443 && !enrollServerAnswered(errText) {
		return attempt(true)
	}
	return res, errText, err
}

func probeHostKeyEnrolled(ctx context.Context, cfg Config, hostKeyPath, policy string, can443 bool) bool {
	_, _, err := runWithSSH443Fallback(ctx, policy, can443, func(use443 bool) (struct{}, string, error) {
		var wsIDs []string
		if use443 {
			wsIDs = []string{hostKeyPath}
		}
		bin, args := hostKeyDialArgs(cfg, hostKeyPath, use443, wsIDs, true, []string{"info", "--json"})
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = env.SubprocessEnv()
		winconsole.HideWindow(cmd)
		var errBuf bytes.Buffer
		cmd.Stdout = io.Discard
		cmd.Stderr = &errBuf
		err := cmd.Run()
		return struct{}{}, errBuf.String(), err
	})
	return err == nil
}

func selfEnrollRemoteArgs(name string) []string {
	remote := []string{"node", "add", "--restricted=false"}
	if name != "" {
		remote = append(remote, "--name", shQuoteSafeToken(name))
	}
	remote = append(remote, "--json")
	return remote
}

func selfEnrollDialArgs(cfg Config, use443 bool, remote []string) (string, []string) {
	sshCmd := cfg.SSH
	if len(sshCmd) == 0 || strings.TrimSpace(sshCmd[0]) == "" {
		sshCmd = []string{"ssh"}
	}
	host, port := splitServer(cfg.Server)
	args := append([]string(nil), sshCmd[1:]...)
	args = append(args, "-T", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3")
	if use443 {
		pc, _ := ssh443.ResolveProxyCommand(ssh443.ProxyCommandOptions{
			Mode:      "always",
			Relay:     cfg.Server,
			SSH:       sshCmd,
			OmitRelay: true,
			ForceURL:  true,
		})
		args = append(args, "-o", "ProxyCommand="+pc)
	} else {
		args = append(args, "-o", "ProxyCommand=none")
	}
	if port != "" {
		args = append(args, "-p", port)
	}
	args = append(args, host)
	args = append(args, remote...)
	return sshCmd[0], args
}

func runSelfEnrollOnce(ctx context.Context, cfg Config, use443 bool, remote []string, pubLine string, stderr io.Writer) (EnrollResult, string, error) {
	bin, args := selfEnrollDialArgs(cfg, use443, remote)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env.SubprocessEnv()
	cmd.Stdin = strings.NewReader(pubLine)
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
	return parseEnrollResult(stdout.Bytes(), errBuf.String())
}

func enrollRemoteArgs(code, oidc, name string) []string {
	remote := []string{"connect", "--enroll-only"}
	if code != "" {
		remote = append(remote, "--code", shQuoteSafeToken(code))
	}
	if oidc != "" {
		remote = append(remote, "--oidc", shQuoteSafeToken(oidc))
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

func hostKeyDialArgs(cfg Config, hostKeyPath string, use443 bool, wsIdentities []string, batchMode bool, remote []string) (string, []string) {
	prefix := enrollSSHPrefix(cfg, hostKeyPath)
	host, port := splitServer(cfg.Server)
	args := append([]string(nil), prefix[1:]...)
	if batchMode {
		args = append(args, "-o", "BatchMode=yes")
	}
	args = append(args, "-T", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3")
	if use443 {
		pc, _ := ssh443.ResolveProxyCommand(ssh443.ProxyCommandOptions{
			Mode:       "always",
			Relay:      cfg.Server,
			Identities: wsIdentities,
			OmitRelay:  true,
			ForceURL:   true,
		})
		args = append(args, "-o", "ProxyCommand="+pc)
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

func runEnrollOnce(ctx context.Context, cfg Config, hostKeyPath string, use443 bool, wsIdentities, remote []string, stderr io.Writer) (EnrollResult, string, error) {
	bin, args := hostKeyDialArgs(cfg, hostKeyPath, use443, wsIdentities, false, remote)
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
	return parseEnrollResult(stdout.Bytes(), errBuf.String())
}

func parseEnrollResult(rawBytes []byte, errText string) (EnrollResult, string, error) {
	raw := bytes.TrimSpace(rawBytes)
	if len(raw) == 0 {
		return EnrollResult{}, errText, errors.New("relay returned empty enrollment response")
	}
	var res EnrollResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return EnrollResult{}, errText, fmt.Errorf("parse enrollment response: %w", err)
	}
	if strings.TrimSpace(res.Room) == "" || strings.TrimSpace(res.Name) == "" {
		return EnrollResult{}, errText, fmt.Errorf("incomplete enrollment response: %s", string(raw))
	}
	return res, errText, nil
}

func enrollServerAnswered(stderr string) bool {
	for _, line := range strings.Split(stderr, "\n") {
		t := strings.TrimSpace(line)
		idx := strings.Index(t, "tunn.sh:")
		if idx < 0 {
			continue
		}
		// Local `tunn _ssh443` ProxyCommand errors start with "tunn.sh: ssh443:"
		// and are client-side transport diagnostics, not relay answers.
		if strings.HasPrefix(t[idx:], "tunn.sh: ssh443:") {
			continue
		}
		return true
	}
	return false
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

// localDeviceKeyMatchesAuthorizedKeys reports whether any local SSH identity on
// this machine (excluding <DataDir>/host_ed25519) matches a room Device entry
// in authorizedKeys (entries explicitly annotated as peer nodes without a
// device role — `node=...` without `device=...` — are skipped).
func localDeviceKeyMatchesAuthorizedKeys(cfg Config, authorizedKeys []string, hostPub ssh.PublicKey) bool {
	if hostPub == nil && strings.TrimSpace(cfg.DataDir) != "" {
		if b, err := os.ReadFile(HostKeyPath(cfg.DataDir)); err == nil {
			if sg, err := ssh.ParsePrivateKey(b); err == nil {
				hostPub = sg.PublicKey()
			}
		}
	}
	var hostMarshal string
	if hostPub != nil {
		hostMarshal = string(hostPub.Marshal())
	}
	authKeys := make(map[string]bool, len(authorizedKeys))
	for _, line := range authorizedKeys {
		pk, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			continue
		}
		m := string(pk.Marshal())
		if m == hostMarshal {
			continue
		}
		pid := proto.ParseAuthorizedKeyComment(comment)
		if pid.Device == "" && pid.Node != "" {
			continue
		}
		authKeys[m] = true
	}
	if len(authKeys) == 0 {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pubKeys, err := ssh443.DiscoverCallerPublicKeys(ctx, ssh443.CallerSignerOptions{
		Relay: cfg.Server,
		SSH:   cfg.SSH,
	})
	if err != nil {
		return false
	}
	for _, pub := range pubKeys {
		if authKeys[string(pub.Marshal())] {
			return true
		}
	}
	return false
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
		if strings.Contains(low, "permission denied") || strings.Contains(low, "relay rejected the credential") {
			return t
		}
		last = t
	}
	return last
}
