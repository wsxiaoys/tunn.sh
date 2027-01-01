package ssh443

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// PassphraseProtectedError reports that an SSH private key is encrypted with a
// passphrase and cannot be unlocked unattended (no matching key in ssh-agent).
type PassphraseProtectedError struct {
	Path string
}

func (e *PassphraseProtectedError) Error() string {
	return fmt.Sprintf(
		"identity key %s is passphrase-protected; tunn cannot unlock it unattended — use an unencrypted key, or load it into ssh-agent",
		e.Path,
	)
}

// SSHGConfig holds the identity, endpoint, and host-key directives parsed from
// `ssh -G <relay>`.
type SSHGConfig struct {
	IdentityAgent         string
	IdentityAgentSet      bool
	IdentityFiles         []string
	IdentitiesOnly        bool
	HostName              string
	Port                  string
	UserKnownHostsFiles   []string
	GlobalKnownHostsFiles []string
	StrictHostKeyChecking string
}

// ParseSSHGOutput extracts identity, HostName/Port, and known_hosts directives
// from `ssh -G <host>` output. Keys are matched case-insensitively.
func ParseSSHGOutput(out string) SSHGConfig {
	var (
		cfg               SSHGConfig
		identitiesOnlySet bool
	)
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := splitSSHGLine(line)
		if !ok {
			continue
		}
		switch strings.ToLower(key) {
		case "identityagent":
			if !cfg.IdentityAgentSet {
				cfg.IdentityAgent = trimMatchingQuotes(val)
				cfg.IdentityAgentSet = true
			}
		case "identityfile":
			if p := trimMatchingQuotes(val); p != "" {
				cfg.IdentityFiles = append(cfg.IdentityFiles, p)
			}
		case "identitiesonly":
			if !identitiesOnlySet {
				v := trimMatchingQuotes(val)
				cfg.IdentitiesOnly = strings.EqualFold(v, "yes") || strings.EqualFold(v, "true")
				identitiesOnlySet = true
			}
		case "hostname":
			if cfg.HostName == "" {
				cfg.HostName = trimMatchingQuotes(val)
			}
		case "port":
			if cfg.Port == "" {
				cfg.Port = trimMatchingQuotes(val)
			}
		case "userknownhostsfile":
			cfg.UserKnownHostsFiles = append(cfg.UserKnownHostsFiles, splitSSHGPathList(val)...)
		case "globalknownhostsfile":
			cfg.GlobalKnownHostsFiles = append(cfg.GlobalKnownHostsFiles, splitSSHGPathList(val)...)
		case "stricthostkeychecking":
			if cfg.StrictHostKeyChecking == "" {
				cfg.StrictHostKeyChecking = strings.ToLower(trimMatchingQuotes(val))
			}
		}
	}
	return cfg
}

// splitSSHGPathList splits a whitespace-separated path list emitted by `ssh -G`
// (e.g. UserKnownHostsFile / GlobalKnownHostsFile), honoring single- or
// double-quoted paths containing spaces while keeping Windows backslashes intact.
func splitSSHGPathList(val string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	inTok := false
	for i := 0; i < len(val); i++ {
		c := val[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(val) && val[i+1] == '"' {
				cur.WriteByte('"')
				i++
				continue
			}
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if c == ' ' || c == '\t' {
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			inTok = true
			continue
		}
		inTok = true
		cur.WriteByte(c)
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}

func splitSSHGLine(line string) (key, val string, ok bool) {
	idx := strings.IndexAny(line, " \t")
	if idx <= 0 {
		return "", "", false
	}
	key = line[:idx]
	val = strings.TrimSpace(line[idx+1:])
	if val == "" {
		return "", "", false
	}
	return key, val, true
}

func trimMatchingQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

// SSHGRunner executes `ssh -G` for relay using sshCmd and returns its stdout.
type SSHGRunner func(ctx context.Context, sshCmd []string, relay string) ([]byte, error)

var (
	defaultSSHGMu sync.RWMutex
	defaultSSHG   SSHGRunner
)

// RegisterSSHG sets the process-wide default SSHGRunner used by
// ResolveCallerSigners when CallerSignerOptions.RunSSHG is nil, returning a
// restore function. Desktop binaries register sshresolve.RunSSHG here via
// package initialization so internal/ssh443 stays free of os/exec for embedded
// mobile/desktop libraries (deps_test.go).
func RegisterSSHG(fn SSHGRunner) func() {
	defaultSSHGMu.Lock()
	prev := defaultSSHG
	defaultSSHG = fn
	defaultSSHGMu.Unlock()
	return func() {
		defaultSSHGMu.Lock()
		defaultSSHG = prev
		defaultSSHGMu.Unlock()
	}
}

func getDefaultSSHG() SSHGRunner {
	defaultSSHGMu.RLock()
	fn := defaultSSHG
	defaultSSHGMu.RUnlock()
	return fn
}

// CallerSignerOptions configures unified desktop caller SSH signer resolution.
type CallerSignerOptions struct {
	// Relay is the target relay host[:port] used as the default `ssh -G` host
	// when ConfigHost is empty (defaults to "tunn.sh").
	Relay string
	// ConfigHost, when non-empty, overrides the host passed to `ssh -G` for
	// identity lookup (e.g. "gpu.tunn" or "probe.tunn" to resolve `Host *.tunn`
	// instead of `Host <relay>`).
	ConfigHost string
	// SSH is an optional ssh command prefix (e.g. from TUNN_SSH). When empty,
	// Getenv("TUNN_SSH") is parsed if non-empty.
	SSH []string
	// Identities lists explicit -i identity file paths. When non-empty, only
	// signers matching these paths (on disk or via pubkey in ssh-agent) are
	// returned — unrelated agent keys are never leaked.
	Identities []string
	// HintIdentities lists optional non-strict IdentityFile paths appended to
	// `ssh -G` IdentityFile candidates without enabling strict filtering.
	HintIdentities []string
	// IncludeAllAgents, when true, causes DiscoverCallerPublicKeys to probe
	// SSH_AUTH_SOCK and the platform default agent even when `ssh -G` reports
	// `IdentityAgent none`.
	IncludeAllAgents bool
	// SelfHealIdentityPath, when non-empty, allows DiscoverCallerPublicKeys to
	// probe ambient/default agents despite `IdentityAgent none` when `ssh -G`
	// pins this identity file path (used by node SSH config sync to self-heal
	// a workstation whose tunn.conf previously pinned host_ed25519).
	SelfHealIdentityPath string

	// Optional OS/process overrides for deterministic testing.
	RunSSHG   SSHGRunner
	DialAgent func(ctx context.Context, addr string) (io.ReadWriteCloser, error)
	UserHome  func() (string, error)
	Getenv    func(string) string
}

var defaultFallbackIdentityFiles = []string{
	"~/.ssh/id_ed25519",
	"~/.ssh/id_ecdsa",
	"~/.ssh/id_rsa",
	"~/.ssh/id_ed25519_sk",
	"~/.ssh/id_ecdsa_sk",
}

func replacePercentPercent(s string) string {
	if !strings.Contains(s, "%%") {
		return s
	}
	return strings.ReplaceAll(s, "%%", "%")
}

func expandBracedEnv(s string, getenv func(string) string) string {
	if getenv == nil || !strings.Contains(s, "${") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '$' && s[i+1] == '{' {
			if end := strings.IndexByte(s[i+2:], '}'); end > 0 {
				b.WriteString(getenv(s[i+2 : i+2+end]))
				i += 2 + end + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// ExpandSSHPathTokens expands OpenSSH path tokens commonly used in
// IdentityFile, UserKnownHostsFile, and GlobalKnownHostsFile: leading ~,
// %d (home), %h (remote hostname), %p (remote port, defaulting to 22), and
// %% -> %. It intentionally does NOT expand $VAR or ${ENV}.
func ExpandSSHPathTokens(raw, home, host, port string) string {
	if raw == "" {
		return ""
	}
	if port == "" {
		port = "22"
	}
	if raw == "~" {
		if home != "" {
			return home
		}
		return raw
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		expandedRest := expandSSHPercentTokens(raw[2:], home, host, port)
		if home != "" {
			return filepath.Join(home, filepath.FromSlash(strings.ReplaceAll(expandedRest, `\`, "/")))
		}
		return raw[:2] + expandedRest
	}
	return expandSSHPercentTokens(raw, home, host, port)
}

func expandSSHPercentTokens(s, home, host, port string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+1 < len(s) {
			switch s[i+1] {
			case '%':
				b.WriteByte('%')
				i++
				continue
			case 'd':
				if home != "" {
					b.WriteString(home)
				} else {
					b.WriteString("%d")
				}
				i++
				continue
			case 'h':
				if host != "" {
					b.WriteString(host)
				} else {
					b.WriteString("%h")
				}
				i++
				continue
			case 'p':
				b.WriteString(port)
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ExpandSSHPath expands OpenSSH IdentityFile path tokens: leading ~, leading
// %d / %d/ / %d\, and %% -> %. It intentionally does NOT expand $VAR or
// ${ENV}, preserving literal $ characters in Windows/Unix paths.
func ExpandSSHPath(raw, home string) string {
	if raw == "" {
		return ""
	}
	if raw == "~" || raw == "%d" {
		if home != "" {
			return home
		}
		return raw
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		rest := replacePercentPercent(raw[2:])
		if home != "" {
			return filepath.Join(home, filepath.FromSlash(strings.ReplaceAll(rest, `\`, "/")))
		}
		return raw[:2] + rest
	}
	if strings.HasPrefix(raw, "%d/") || strings.HasPrefix(raw, `%d\`) {
		rest := replacePercentPercent(raw[3:])
		if home != "" {
			return filepath.Join(home, filepath.FromSlash(strings.ReplaceAll(rest, `\`, "/")))
		}
		return raw[:3] + rest
	}
	return replacePercentPercent(raw)
}

// expandIdentityAgentPath expands OpenSSH IdentityAgent syntax: braced ${ENV}
// references (not bare $VAR), followed by ~, leading %d, and %%.
func expandIdentityAgentPath(raw, home string, getenv func(string) string) string {
	if raw == "" {
		return ""
	}
	expanded := expandBracedEnv(raw, getenv)
	if expanded == "" {
		return ""
	}
	return ExpandSSHPath(expanded, home)
}

func resolveIdentityAgentPath(cfg SSHGConfig, home string, getenv func(string) string) string {
	return resolveIdentityAgentPathWithDefault(cfg, home, getenv, defaultSSHAgentAddr)
}

func resolveIdentityAgentPathWithDefault(cfg SSHGConfig, home string, getenv func(string) string, defaultAddr func() string) string {
	if cfg.IdentityAgentSet {
		val := strings.TrimSpace(cfg.IdentityAgent)
		if strings.EqualFold(val, "none") {
			return ""
		}
		if val == "SSH_AUTH_SOCK" {
			if sock := strings.TrimSpace(getenv("SSH_AUTH_SOCK")); sock != "" {
				return sock
			}
			if defaultAddr != nil {
				return defaultAddr()
			}
			return ""
		}
		return expandIdentityAgentPath(val, home, getenv)
	}
	if sock := strings.TrimSpace(getenv("SSH_AUTH_SOCK")); sock != "" {
		return sock
	}
	if defaultAddr != nil {
		return defaultAddr()
	}
	return ""
}

func isSKKey(pub ssh.PublicKey) bool {
	return pub != nil && strings.HasPrefix(pub.Type(), "sk-")
}

type resolvedSigner struct {
	signer    ssh.Signer
	fromAgent bool
}

// agentListTimeout caps how long ResolveCallerSigners waits for an ssh-agent
// to dial and reply to List()/Signers() before abandoning the wedged agent so
// fallback to on-disk IdentityFile retains budget within callers such as
// exit.DialSession (dialSessionAuthTimeout).
var agentListTimeout = 2 * time.Second

type onceRWC struct {
	rwc  io.ReadWriteCloser
	once sync.Once
	err  error
}

func newOnceRWC(rwc io.ReadWriteCloser) *onceRWC {
	return &onceRWC{rwc: rwc}
}

func (o *onceRWC) Read(p []byte) (int, error)  { return o.rwc.Read(p) }
func (o *onceRWC) Write(p []byte) (int, error) { return o.rwc.Write(p) }
func (o *onceRWC) Close() error {
	o.once.Do(func() {
		o.err = o.rwc.Close()
	})
	return o.err
}

type agentPool struct {
	ctx     context.Context
	addr    string
	dial    func(ctx context.Context, addr string) (io.ReadWriteCloser, error)
	dialed  bool
	conn    io.ReadWriteCloser
	stopCtx func() bool
	signers []ssh.Signer
}

func (a *agentPool) load() []ssh.Signer {
	if a.dialed {
		return a.signers
	}
	a.dialed = true
	if a.addr == "" || a.dial == nil || a.ctx.Err() != nil {
		return nil
	}

	listTimeout := agentListTimeout
	if dl, ok := a.ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return nil
		}
		if half := rem / 2; half < listTimeout {
			listTimeout = half
		}
	}
	listCtx, listCancel := context.WithTimeout(a.ctx, listTimeout)
	defer listCancel()

	rwc, err := a.dial(listCtx, a.addr)
	if err != nil || rwc == nil {
		return nil
	}
	closer := newOnceRWC(rwc)

	stopList := context.AfterFunc(listCtx, func() {
		_ = closer.Close()
	})
	signers, err := agent.NewClient(closer).Signers()
	if !stopList() {
		_ = closer.Close()
		return nil
	}
	if err != nil || len(signers) == 0 {
		_ = closer.Close()
		return nil
	}

	// Bind retained agent connection teardown to the caller's ctx so a stalled
	// signer.Sign() (e.g. wedged third-party agent or unconfirmed hardware
	// prompt) unblocks promptly on ctx cancellation or deadline.
	a.stopCtx = context.AfterFunc(a.ctx, func() {
		_ = closer.Close()
	})
	a.conn = closer
	a.signers = signers
	return a.signers
}

func (a *agentPool) match(pub ssh.PublicKey) (ssh.Signer, bool) {
	if pub == nil {
		return nil, false
	}
	want := pub.Marshal()
	for _, s := range a.load() {
		if bytes.Equal(s.PublicKey().Marshal(), want) {
			return s, true
		}
	}
	return nil, false
}

func (a *agentPool) closeNow() {
	if a.stopCtx != nil {
		a.stopCtx()
		a.stopCtx = nil
	}
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
}

func (a *agentPool) finalizeCleanup(kept []resolvedSigner) func() {
	if a.conn == nil {
		return func() {}
	}
	used := false
	for _, item := range kept {
		if item.fromAgent {
			used = true
			break
		}
	}
	if !used {
		a.closeNow()
		return func() {}
	}
	conn := a.conn
	stopCtx := a.stopCtx
	a.conn = nil
	a.stopCtx = nil
	var once sync.Once
	return func() {
		once.Do(func() {
			if stopCtx != nil {
				stopCtx()
			}
			_ = conn.Close()
		})
	}
}

func readAuthorizedPublicKey(path string) ssh.PublicKey {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		return nil
	}
	return pub
}

// resolveIdentityFile resolves one identity path: first as an unencrypted
// private key on disk, then (on any parse failure — passphrase-protected key,
// FIDO2 SK key-handle stub, .pub file, or missing private key with sibling
// .pub) by matching the public key against the resolved ssh-agent.
func resolveIdentityFile(path string, ag *agentPool) (resolvedSigner, error) {
	b, rerr := os.ReadFile(path)
	if rerr != nil {
		if pub := readAuthorizedPublicKey(path + ".pub"); pub != nil {
			if as, ok := ag.match(pub); ok {
				return resolvedSigner{signer: as, fromAgent: true}, nil
			}
		}
		return resolvedSigner{}, rerr
	}

	s, perr := ssh.ParsePrivateKey(b)
	if perr == nil {
		return resolvedSigner{signer: s, fromAgent: false}, nil
	}

	var (
		pub     ssh.PublicKey
		passErr *ssh.PassphraseMissingError
	)
	isPassErr := errors.As(perr, &passErr)
	if isPassErr && passErr.PublicKey != nil {
		pub = passErr.PublicKey
	}
	if pub == nil {
		if parsed, _, _, _, aerr := ssh.ParseAuthorizedKey(b); aerr == nil {
			pub = parsed
		}
	}
	if pub == nil {
		pub = readAuthorizedPublicKey(path + ".pub")
	}
	if pub != nil {
		if as, ok := ag.match(pub); ok {
			return resolvedSigner{signer: as, fromAgent: true}, nil
		}
	}
	if isPassErr {
		return resolvedSigner{}, &PassphraseProtectedError{Path: path}
	}
	return resolvedSigner{}, perr
}

func orderNonSKBeforeSK(items []resolvedSigner) []resolvedSigner {
	if len(items) <= 1 {
		return items
	}
	nonSK := make([]resolvedSigner, 0, len(items))
	sk := make([]resolvedSigner, 0)
	for _, item := range items {
		if isSKKey(item.signer.PublicKey()) {
			sk = append(sk, item)
		} else {
			nonSK = append(nonSK, item)
		}
	}
	return append(nonSK, sk...)
}

func extractSigners(items []resolvedSigner) []ssh.Signer {
	out := make([]ssh.Signer, len(items))
	for i, item := range items {
		out[i] = item.signer
	}
	return out
}

// ResolveCallerSigners discovers desktop SSH signers for a relay using a
// single unified pipeline shared by :443 WebSocket fallback and desktop Exit
// Node auth:
//
//   - Parses `ssh -G <relay>` (`IdentityAgent`, `IdentityFile`, `IdentitiesOnly`)
//     and dials Unix sockets or Windows named pipes via the resolved agent.
//   - Honors explicit `-i` flags and `IdentitiesOnly yes`, falling back from
//     any `ssh.ParsePrivateKey` failure (passphrase-protected keys, FIDO2 SK
//     key-handle stubs, or `.pub`-only hardware stubs) to exact marshaled
//     public-key matching in the resolved `ssh-agent`, without leaking unrelated
//     agent keys.
//   - Orders discovered signers when not constrained to a single explicit `-i`:
//     1. `ssh -G` `IdentityFile` `.pub` matches (non-`sk-*` before `sk-*`)
//     2. Remaining non-`sk-*` signers (agent, then unencrypted files)
//     3. Remaining `sk-*` agent signers last
//
// The returned cleanup function closes any retained ssh-agent connection once
// and is safe to call multiple times.
func ResolveCallerSigners(ctx context.Context, opts CallerSignerOptions) ([]ssh.Signer, func(), error) {
	items, cleanup, err := resolveCallerSigners(ctx, opts)
	if err != nil {
		return nil, func() {}, err
	}
	return extractSigners(items), cleanup, nil
}

type callerEnv struct {
	getenv    func(string) string
	dialAgent func(ctx context.Context, addr string) (io.ReadWriteCloser, error)
	runSSHG   SSHGRunner
	sshCmd    []string
	sshgHost  string
	home      string
}

func newCallerEnv(opts CallerSignerOptions) callerEnv {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	userHome := opts.UserHome
	if userHome == nil {
		userHome = os.UserHomeDir
	}
	dialAgent := opts.DialAgent
	if dialAgent == nil {
		dialAgent = dialSSHAgent
	}
	runSSHG := opts.RunSSHG
	if runSSHG == nil {
		runSSHG = getDefaultSSHG()
	}

	relay := strings.TrimSpace(opts.Relay)
	if relay == "" {
		relay = "tunn.sh"
	}
	sshgHost := strings.TrimSpace(opts.ConfigHost)
	if sshgHost == "" {
		sshgHost = relay
	}
	sshCmd := opts.SSH
	if len(sshCmd) == 0 {
		sshCmd = strings.Fields(getenv("TUNN_SSH"))
	}
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	home, _ := userHome()

	return callerEnv{
		getenv:    getenv,
		dialAgent: dialAgent,
		runSSHG:   runSSHG,
		sshCmd:    sshCmd,
		sshgHost:  sshgHost,
		home:      home,
	}
}

func (e callerEnv) loadSSHG(ctx context.Context) (SSHGConfig, bool) {
	if e.runSSHG == nil {
		return SSHGConfig{}, false
	}
	out, err := e.runSSHG(ctx, e.sshCmd, e.sshgHost)
	if err != nil || len(out) == 0 {
		return SSHGConfig{}, false
	}
	return ParseSSHGOutput(string(out)), true
}

func (e callerEnv) newAgentPool(ctx context.Context, addr string) *agentPool {
	return &agentPool{
		ctx:  ctx,
		addr: addr,
		dial: e.dialAgent,
	}
}

func expandUniquePaths(raws []string, home string) []string {
	seen := make(map[string]struct{}, len(raws))
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		p := ExpandSSHPath(strings.TrimSpace(raw), home)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func resolveStrictIdentityPaths(ctx context.Context, paths []string, ag *agentPool) (kept []resolvedSigner, firstPassErr, firstErr error) {
	seenPub := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		res, err := resolveIdentityFile(p, ag)
		if err != nil {
			var pe *PassphraseProtectedError
			if errors.As(err, &pe) && firstPassErr == nil {
				firstPassErr = err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		keyBlob := string(res.signer.PublicKey().Marshal())
		if _, dup := seenPub[keyBlob]; dup {
			continue
		}
		seenPub[keyBlob] = struct{}{}
		kept = append(kept, res)
	}
	if ctx.Err() != nil {
		return nil, nil, nil
	}
	return orderNonSKBeforeSK(kept), firstPassErr, firstErr
}

func finalizeResolvedSigners(ctx context.Context, ag *agentPool, items []resolvedSigner, emptyErr error) ([]resolvedSigner, func(), error) {
	if err := ctx.Err(); err != nil {
		ag.closeNow()
		return nil, func() {}, err
	}
	if len(items) == 0 {
		ag.closeNow()
		return nil, func() {}, emptyErr
	}
	return items, ag.finalizeCleanup(items), nil
}

func resolveCallerSigners(ctx context.Context, opts CallerSignerOptions) ([]resolvedSigner, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, func() {}, err
	}
	env := newCallerEnv(opts)
	cfg, sshgOK := env.loadSSHG(ctx)
	ag := env.newAgentPool(ctx, resolveIdentityAgentPath(cfg, env.home, env.getenv))

	// Determine explicit -i identities (opts.Identities or -i flags in TUNN_SSH).
	explicitIDs := opts.Identities
	if len(explicitIDs) == 0 {
		explicitIDs = IdentityFlags(env.sshCmd)
	}

	// Mode 1: Explicit -i identity paths (strictly return ONLY matching signers).
	if len(explicitIDs) > 0 {
		kept, firstPassErr, firstErr := resolveStrictIdentityPaths(ctx, expandUniquePaths(explicitIDs, env.home), ag)
		emptyErr := firstPassErr
		if emptyErr == nil {
			emptyErr = firstErr
		}
		if emptyErr == nil && len(kept) == 0 {
			emptyErr = errors.New("ssh443: no matching SSH identity found")
		}
		return finalizeResolvedSigners(ctx, ag, kept, emptyErr)
	}

	// Build candidate IdentityFile list.
	var rawIdentityFiles []string
	if sshgOK && (len(cfg.IdentityFiles) > 0 || cfg.IdentitiesOnly) {
		rawIdentityFiles = append(rawIdentityFiles, cfg.IdentityFiles...)
	} else {
		rawIdentityFiles = append(rawIdentityFiles, defaultFallbackIdentityFiles...)
	}
	rawIdentityFiles = append(rawIdentityFiles, opts.HintIdentities...)
	identityPaths := expandUniquePaths(rawIdentityFiles, env.home)

	// Mode 2: IdentitiesOnly yes (strictly return ONLY signers matching
	// configured IdentityFiles — never leak unrelated agent keys).
	if cfg.IdentitiesOnly {
		kept, _, _ := resolveStrictIdentityPaths(ctx, identityPaths, ag)
		return finalizeResolvedSigners(ctx, ag, kept, errors.New("ssh443: no SSH identity matching IdentitiesOnly configuration"))
	}

	// Mode 3: Normal discovery with tiered ordering:
	//   1. ssh -G IdentityFile .pub matches in agent (non-sk-* before sk-*)
	//   2. Remaining non-sk-* signers (agent, then unencrypted files)
	//   3. Remaining sk-* agent signers last
	seenPub := make(map[string]struct{})
	var (
		tier2NonSK   []resolvedSigner
		tier2SK      []resolvedSigner
		tier3Agent   []resolvedSigner
		tier3Files   []resolvedSigner
		tier4SKAgent []resolvedSigner
	)
	addTier2Agent := func(as ssh.Signer) {
		keyBlob := string(as.PublicKey().Marshal())
		if _, dup := seenPub[keyBlob]; dup {
			return
		}
		seenPub[keyBlob] = struct{}{}
		item := resolvedSigner{signer: as, fromAgent: true}
		if isSKKey(as.PublicKey()) {
			tier2SK = append(tier2SK, item)
		} else {
			tier2NonSK = append(tier2NonSK, item)
		}
	}

	// Collect IdentityFile .pub -> agent matches (Tier 2) and unencrypted
	// disk keys (Tier 3 files).
	for _, p := range identityPaths {
		pub := readAuthorizedPublicKey(p + ".pub")
		var fileBytes []byte
		var readDone bool
		if pub == nil {
			if b, err := os.ReadFile(p); err == nil {
				fileBytes = b
				readDone = true
				if parsed, _, _, _, aerr := ssh.ParseAuthorizedKey(b); aerr == nil {
					pub = parsed
				}
			}
		}
		if pub != nil {
			if as, ok := ag.match(pub); ok {
				addTier2Agent(as)
				continue
			}
		}

		if !readDone {
			var err error
			fileBytes, err = os.ReadFile(p)
			if err != nil {
				continue
			}
		}
		s, perr := ssh.ParsePrivateKey(fileBytes)
		if perr == nil {
			keyBlob := string(s.PublicKey().Marshal())
			if _, dup := seenPub[keyBlob]; !dup {
				if as, ok := ag.match(s.PublicKey()); ok {
					addTier2Agent(as)
				} else {
					seenPub[keyBlob] = struct{}{}
					tier3Files = append(tier3Files, resolvedSigner{signer: s, fromAgent: false})
				}
			}
			continue
		}
		var passErr *ssh.PassphraseMissingError
		if errors.As(perr, &passErr) && passErr.PublicKey != nil {
			if as, ok := ag.match(passErr.PublicKey); ok {
				addTier2Agent(as)
			}
		}
	}

	// Remaining agent signers: non-sk-* go into Tier 3 (before unencrypted
	// files), sk-* go into Tier 4 (very last).
	for _, s := range ag.load() {
		keyBlob := string(s.PublicKey().Marshal())
		if _, dup := seenPub[keyBlob]; dup {
			continue
		}
		seenPub[keyBlob] = struct{}{}
		item := resolvedSigner{signer: s, fromAgent: true}
		if isSKKey(s.PublicKey()) {
			tier4SKAgent = append(tier4SKAgent, item)
		} else {
			tier3Agent = append(tier3Agent, item)
		}
	}

	combined := make([]resolvedSigner, 0, len(tier2NonSK)+len(tier2SK)+len(tier3Agent)+len(tier3Files)+len(tier4SKAgent))
	combined = append(combined, tier2NonSK...)
	combined = append(combined, tier2SK...)
	combined = append(combined, tier3Agent...)
	combined = append(combined, tier3Files...)
	combined = append(combined, tier4SKAgent...)

	return finalizeResolvedSigners(ctx, ag, combined, errors.New("ssh443: no SSH identity (ssh-agent, -i, or ~/.ssh/id_ed25519)"))
}

// CheckIdentity reports whether identity can be used unattended by stock ssh.
// It returns *PassphraseProtectedError when the key is encrypted and no
// matching signer is held by the resolved ssh-agent (`ssh -G` IdentityAgent or
// SSH_AUTH_SOCK). It returns nil for an unencrypted key, a FIDO2 SK key-handle
// stub, an empty path, or a path that does not exist or cannot be read.
func CheckIdentity(identity string) error {
	return CheckIdentityWithOptions(context.Background(), identity, CallerSignerOptions{})
}

// CheckIdentityWithOptions is CheckIdentity with explicit relay/ssh options so
// `ssh -G` IdentityAgent resolution matches the target host/relay.
func CheckIdentityWithOptions(ctx context.Context, identity string, opts CallerSignerOptions) error {
	if identity == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	env := newCallerEnv(opts)
	path := ExpandSSHPath(identity, env.home)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	_, err = ssh.ParsePrivateKey(b)
	if err == nil {
		return nil
	}
	var perr *ssh.PassphraseMissingError
	if !errors.As(err, &perr) {
		return nil
	}
	pub := perr.PublicKey
	if pub == nil {
		pub = readAuthorizedPublicKey(path + ".pub")
	}
	if pub == nil {
		return &PassphraseProtectedError{Path: identity}
	}
	cfg, _ := env.loadSSHG(ctx)
	ag := env.newAgentPool(ctx, resolveIdentityAgentPath(cfg, env.home, env.getenv))
	defer ag.closeNow()
	if _, ok := ag.match(pub); ok {
		return nil
	}
	return &PassphraseProtectedError{Path: identity}
}

func publicKeyFromIdentityFile(path string) ssh.PublicKey {
	if pub := readAuthorizedPublicKey(path + ".pub"); pub != nil {
		return pub
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if pub, _, _, _, aerr := ssh.ParseAuthorizedKey(b); aerr == nil {
		return pub
	}
	if s, perr := ssh.ParsePrivateKey(b); perr == nil {
		return s.PublicKey()
	} else {
		var passErr *ssh.PassphraseMissingError
		if errors.As(perr, &passErr) && passErr.PublicKey != nil {
			return passErr.PublicKey
		}
	}
	return nil
}

// maxDiscoverSSHGBudget caps how long DiscoverCallerPublicKeys spends waiting
// on `ssh -G` so a slow subprocess (e.g. cold AV scan on Windows) never
// starves fallback disk-key or SSH-agent discovery.
const maxDiscoverSSHGBudget = time.Second

func sshgBudgetContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := maxDiscoverSSHGBudget
	if dl, ok := ctx.Deadline(); ok {
		if half := time.Until(dl) / 2; half < budget {
			if half <= 0 {
				half = time.Millisecond
			}
			budget = half
		}
	}
	return context.WithTimeout(ctx, budget)
}

// canonicalAgentDedupKey normalizes Windows named pipe spellings
// (`//./pipe/...`, `\\.\pipe\...`, `\.\pipe\...`, `//?/pipe/...`,
// `\\?\pipe\...`, `\?\pipe\...`, case-insensitively) so DiscoverCallerPublicKeys
// never dials the exact same Windows named pipe twice under different spellings.
func canonicalAgentDedupKey(addr string) string {
	replaced := strings.ToLower(strings.ReplaceAll(addr, "/", `\`))
	switch {
	case strings.HasPrefix(replaced, `\\.\pipe\`), strings.HasPrefix(replaced, `\\?\pipe\`):
		return replaced
	case strings.HasPrefix(replaced, `\.\pipe\`), strings.HasPrefix(replaced, `\?\pipe\`):
		return `\` + replaced
	default:
		return addr
	}
}

func sameIdentityFilePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if ca == cb {
		return true
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(strings.ReplaceAll(ca, "/", `\`), strings.ReplaceAll(cb, "/", `\`))
	}
	return false
}

func sshgPinsIdentityPath(cfg SSHGConfig, home, targetPath string) bool {
	targetPath = strings.TrimSpace(targetPath)
	if targetPath == "" {
		return false
	}
	want := ExpandSSHPath(targetPath, home)
	for _, raw := range cfg.IdentityFiles {
		if sameIdentityFilePath(ExpandSSHPath(strings.TrimSpace(raw), home), want) {
			return true
		}
	}
	return false
}

// DiscoverLocalDiskPublicKeys reads local SSH public keys from explicit
// Identities, -i flags in SSH, HintIdentities, and standard ~/.ssh/id_* files
// (including .pub-only hardware key stubs) without spawning `ssh -G` or
// dialing any SSH agent.
func DiscoverLocalDiskPublicKeys(opts CallerSignerOptions) []ssh.PublicKey {
	env := newCallerEnv(opts)
	var (
		out     []ssh.PublicKey
		seenPub = make(map[string]struct{})
	)
	addPub := func(pub ssh.PublicKey) {
		if pub == nil {
			return
		}
		blob := string(pub.Marshal())
		if _, dup := seenPub[blob]; dup {
			return
		}
		seenPub[blob] = struct{}{}
		out = append(out, pub)
	}
	rawPaths := make([]string, 0, len(opts.Identities)+len(opts.HintIdentities)+len(defaultFallbackIdentityFiles))
	rawPaths = append(rawPaths, opts.Identities...)
	rawPaths = append(rawPaths, IdentityFlags(env.sshCmd)...)
	rawPaths = append(rawPaths, opts.HintIdentities...)
	rawPaths = append(rawPaths, defaultFallbackIdentityFiles...)

	seenPaths := make(map[string]struct{}, len(rawPaths))
	for _, p := range expandUniquePaths(rawPaths, env.home) {
		clean := filepath.Clean(p)
		if _, dup := seenPaths[clean]; dup {
			continue
		}
		seenPaths[clean] = struct{}{}
		addPub(publicKeyFromIdentityFile(clean))
	}
	return out
}

// DiscoverCallerPublicKeys discovers all local SSH public keys available to
// the caller across `ssh -G` IdentityFile entries, explicit/hint identities,
// standard ~/.ssh/id_* files, and any reachable SSH agent (from `ssh -G`
// IdentityAgent, SSH_AUTH_SOCK, or the platform default agent such as Windows
// `\\.\pipe\openssh-ssh-agent`).
//
// `ssh -G` runs under a capped sub-budget so a slow subprocess never prevents
// reading on-disk keys or probing agents. Explicit `IdentityAgent none` is
// respected unless opts.IncludeAllAgents is true or opts.SelfHealIdentityPath
// is pinned in `ssh -G`. If ctx expires while probing agents, already-collected
// keys are still returned alongside ctx.Err().
//
// Unlike ResolveCallerSigners, it never decrypts passphrase-protected keys,
// never triggers hardware signing prompts, and closes every agent connection
// before returning.
func DiscoverCallerPublicKeys(ctx context.Context, opts CallerSignerOptions) ([]ssh.PublicKey, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	env := newCallerEnv(opts)
	sshgCtx, sshgCancel := sshgBudgetContext(ctx)
	cfg, _ := env.loadSSHG(sshgCtx)
	sshgCancel()

	var (
		out     []ssh.PublicKey
		seenPub = make(map[string]struct{})
	)
	addPub := func(pub ssh.PublicKey) {
		if pub == nil {
			return
		}
		blob := string(pub.Marshal())
		if _, dup := seenPub[blob]; dup {
			return
		}
		seenPub[blob] = struct{}{}
		out = append(out, pub)
	}

	rawPaths := make([]string, 0, len(opts.Identities)+len(cfg.IdentityFiles)+len(opts.HintIdentities)+len(defaultFallbackIdentityFiles))
	rawPaths = append(rawPaths, opts.Identities...)
	rawPaths = append(rawPaths, IdentityFlags(env.sshCmd)...)
	rawPaths = append(rawPaths, cfg.IdentityFiles...)
	rawPaths = append(rawPaths, opts.HintIdentities...)
	rawPaths = append(rawPaths, defaultFallbackIdentityFiles...)

	seenPaths := make(map[string]struct{}, len(rawPaths))
	for _, p := range expandUniquePaths(rawPaths, env.home) {
		clean := filepath.Clean(p)
		if _, dup := seenPaths[clean]; dup {
			continue
		}
		seenPaths[clean] = struct{}{}
		addPub(publicKeyFromIdentityFile(clean))
	}

	agentDisabled := cfg.IdentityAgentSet && strings.EqualFold(strings.TrimSpace(cfg.IdentityAgent), "none")
	if agentDisabled && (opts.IncludeAllAgents || sshgPinsIdentityPath(cfg, env.home, opts.SelfHealIdentityPath)) {
		agentDisabled = false
	}
	if agentDisabled {
		return out, nil
	}

	var agentAddrs []string
	seenAgents := make(map[string]struct{})
	addAgent := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		key := canonicalAgentDedupKey(addr)
		if _, dup := seenAgents[key]; dup {
			return
		}
		seenAgents[key] = struct{}{}
		agentAddrs = append(agentAddrs, addr)
	}
	addAgent(resolveIdentityAgentPath(cfg, env.home, env.getenv))
	addAgent(env.getenv("SSH_AUTH_SOCK"))
	addAgent(defaultSSHAgentAddr())

	for _, addr := range agentAddrs {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		ag := env.newAgentPool(ctx, addr)
		for _, sg := range ag.load() {
			addPub(sg.PublicKey())
		}
		ag.closeNow()
	}
	return out, ctx.Err()
}
