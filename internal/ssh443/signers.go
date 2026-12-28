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
	"strings"
	"sync"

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

// SSHGConfig holds the identity-related directives parsed from `ssh -G <relay>`.
type SSHGConfig struct {
	IdentityAgent    string
	IdentityAgentSet bool
	IdentityFiles    []string
	IdentitiesOnly   bool
}

// ParseSSHGOutput extracts IdentityAgent, IdentityFile, and IdentitiesOnly
// directives from `ssh -G <host>` output. Keys are matched case-insensitively.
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
		}
	}
	return cfg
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
	// Relay is the target relay host[:port] used for `ssh -G` and cached
	// caller fingerprint prioritization (defaults to "tunn.sh").
	Relay string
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
	// StateDir overrides env.StateDir() for cached caller fingerprint lookups.
	StateDir string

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

func expandHomePath(raw, home string) string {
	if raw == "" {
		return ""
	}
	if raw == "~" && home != "" {
		return home
	}
	if (strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`)) && home != "" {
		rest := strings.ReplaceAll(raw[2:], `\`, "/")
		return filepath.Join(home, filepath.FromSlash(rest))
	}
	return raw
}

func expandSSHPath(raw, home string, getenv func(string) string) string {
	if raw == "" {
		return ""
	}
	expanded := os.Expand(raw, getenv)
	if expanded == "" {
		return ""
	}
	return expandHomePath(expanded, home)
}

func resolveIdentityAgentPath(cfg SSHGConfig, home string, getenv func(string) string) string {
	if cfg.IdentityAgentSet {
		val := strings.TrimSpace(cfg.IdentityAgent)
		if strings.EqualFold(val, "none") {
			return ""
		}
		if val == "SSH_AUTH_SOCK" {
			return strings.TrimSpace(getenv("SSH_AUTH_SOCK"))
		}
		return expandSSHPath(val, home, getenv)
	}
	if sock := strings.TrimSpace(getenv("SSH_AUTH_SOCK")); sock != "" {
		return sock
	}
	return defaultSSHAgentAddr()
}

func isSKKey(pub ssh.PublicKey) bool {
	return pub != nil && strings.HasPrefix(pub.Type(), "sk-")
}

type resolvedSigner struct {
	signer    ssh.Signer
	fromAgent bool
}

type agentPool struct {
	ctx     context.Context
	addr    string
	dial    func(ctx context.Context, addr string) (io.ReadWriteCloser, error)
	dialed  bool
	conn    io.ReadWriteCloser
	signers []ssh.Signer
}

func (a *agentPool) load() []ssh.Signer {
	if a.dialed {
		return a.signers
	}
	a.dialed = true
	if a.addr == "" || a.dial == nil {
		return nil
	}
	rwc, err := a.dial(a.ctx, a.addr)
	if err != nil || rwc == nil {
		return nil
	}
	signers, err := agent.NewClient(rwc).Signers()
	if err != nil || len(signers) == 0 {
		_ = rwc.Close()
		return nil
	}
	a.conn = rwc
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
	a.conn = nil
	var once sync.Once
	return func() {
		once.Do(func() {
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

func prioritizeCachedFP(items []resolvedSigner, cachedFP string) {
	if cachedFP == "" || len(items) <= 1 {
		return
	}
	for i, item := range items {
		if ssh.FingerprintSHA256(item.signer.PublicKey()) == cachedFP {
			if i == 0 {
				return
			}
			chosen := item
			copy(items[1:i+1], items[0:i])
			items[0] = chosen
			return
		}
	}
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
//     1. Cached last-matched caller key fingerprint for the relay
//     2. `ssh -G` `IdentityFile` `.pub` matches (non-`sk-*` before `sk-*`)
//     3. Remaining non-`sk-*` signers (agent, then unencrypted files)
//     4. Remaining `sk-*` agent signers last
//
// The returned cleanup function closes any retained ssh-agent connection once
// and is safe to call multiple times.
func ResolveCallerSigners(ctx context.Context, opts CallerSignerOptions) ([]ssh.Signer, func(), error) {
	items, cleanup, err := resolveCallerSigners(ctx, opts)
	if err != nil {
		return nil, cleanup, err
	}
	return extractSigners(items), cleanup, nil
}

func resolveCallerSigners(ctx context.Context, opts CallerSignerOptions) ([]resolvedSigner, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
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
	sshCmd := opts.SSH
	if len(sshCmd) == 0 {
		sshCmd = strings.Fields(getenv("TUNN_SSH"))
	}
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}

	home, _ := userHome()

	var cfg SSHGConfig
	sshgOK := false
	if runSSHG != nil {
		if out, err := runSSHG(ctx, sshCmd, relay); err == nil && len(out) > 0 {
			cfg = ParseSSHGOutput(string(out))
			sshgOK = true
		}
	}

	agentPath := resolveIdentityAgentPath(cfg, home, getenv)
	ag := &agentPool{
		ctx:  ctx,
		addr: agentPath,
		dial: dialAgent,
	}

	cachedFP := LoadCachedCallerFP(opts.StateDir, relay)

	// Determine explicit -i identities (opts.Identities or -i flags in TUNN_SSH).
	explicitIDs := opts.Identities
	if len(explicitIDs) == 0 {
		explicitIDs = IdentityFlags(sshCmd)
	}

	// Mode 1: Explicit -i identity paths (strictly return ONLY matching signers).
	if len(explicitIDs) > 0 {
		var (
			kept      []resolvedSigner
			seenPub   = make(map[string]struct{}, len(explicitIDs))
			seenPath  = make(map[string]struct{}, len(explicitIDs))
			firstErr  error
			passError error
		)
		for _, raw := range explicitIDs {
			p := expandHomePath(strings.TrimSpace(raw), home)
			if p == "" {
				continue
			}
			if _, dup := seenPath[p]; dup {
				continue
			}
			seenPath[p] = struct{}{}

			res, err := resolveIdentityFile(p, ag)
			if err != nil {
				var pe *PassphraseProtectedError
				if errors.As(err, &pe) && passError == nil {
					passError = err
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
		if len(kept) == 0 {
			ag.closeNow()
			if passError != nil {
				return nil, func() {}, passError
			}
			if firstErr != nil {
				return nil, func() {}, firstErr
			}
			return nil, func() {}, errors.New("ssh443: no matching SSH identity found")
		}
		if len(kept) > 1 {
			kept = orderNonSKBeforeSK(kept)
			prioritizeCachedFP(kept, cachedFP)
		}
		cleanup := ag.finalizeCleanup(kept)
		return kept, cleanup, nil
	}

	// Build candidate IdentityFile list.
	var rawIdentityFiles []string
	if sshgOK && (len(cfg.IdentityFiles) > 0 || cfg.IdentitiesOnly) {
		rawIdentityFiles = append(rawIdentityFiles, cfg.IdentityFiles...)
	} else {
		rawIdentityFiles = append(rawIdentityFiles, defaultFallbackIdentityFiles...)
	}
	rawIdentityFiles = append(rawIdentityFiles, opts.HintIdentities...)

	seenPaths := make(map[string]struct{}, len(rawIdentityFiles))
	var identityPaths []string
	for _, raw := range rawIdentityFiles {
		p := expandSSHPath(strings.TrimSpace(raw), home, getenv)
		if p == "" {
			continue
		}
		if _, dup := seenPaths[p]; dup {
			continue
		}
		seenPaths[p] = struct{}{}
		identityPaths = append(identityPaths, p)
	}

	// Mode 2: IdentitiesOnly yes (strictly return ONLY signers matching
	// configured IdentityFiles — never leak unrelated agent keys).
	if cfg.IdentitiesOnly {
		var (
			kept    []resolvedSigner
			seenPub = make(map[string]struct{}, len(identityPaths))
		)
		for _, p := range identityPaths {
			res, err := resolveIdentityFile(p, ag)
			if err != nil {
				continue
			}
			keyBlob := string(res.signer.PublicKey().Marshal())
			if _, dup := seenPub[keyBlob]; dup {
				continue
			}
			seenPub[keyBlob] = struct{}{}
			kept = append(kept, res)
		}
		if len(kept) == 0 {
			ag.closeNow()
			return nil, func() {}, errors.New("ssh443: no SSH identity matching IdentitiesOnly configuration")
		}
		kept = orderNonSKBeforeSK(kept)
		prioritizeCachedFP(kept, cachedFP)
		cleanup := ag.finalizeCleanup(kept)
		return kept, cleanup, nil
	}

	// Mode 3: Normal discovery with tiered ordering:
	//   1. Cached caller fingerprint match (hoisted to front below)
	//   2. ssh -G IdentityFile .pub matches in agent (non-sk-* before sk-*)
	//   3. Remaining non-sk-* signers (agent, then unencrypted files)
	//   4. Remaining sk-* agent signers last
	seenPub := make(map[string]struct{})
	var (
		tier2NonSK   []resolvedSigner
		tier2SK      []resolvedSigner
		tier3Agent   []resolvedSigner
		tier3Files   []resolvedSigner
		tier4SKAgent []resolvedSigner
	)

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
				keyBlob := string(as.PublicKey().Marshal())
				if _, dup := seenPub[keyBlob]; !dup {
					seenPub[keyBlob] = struct{}{}
					item := resolvedSigner{signer: as, fromAgent: true}
					if isSKKey(as.PublicKey()) {
						tier2SK = append(tier2SK, item)
					} else {
						tier2NonSK = append(tier2NonSK, item)
					}
				}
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
					seenPub[keyBlob] = struct{}{}
					item := resolvedSigner{signer: as, fromAgent: true}
					if isSKKey(as.PublicKey()) {
						tier2SK = append(tier2SK, item)
					} else {
						tier2NonSK = append(tier2NonSK, item)
					}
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
				keyBlob := string(as.PublicKey().Marshal())
				if _, dup := seenPub[keyBlob]; !dup {
					seenPub[keyBlob] = struct{}{}
					item := resolvedSigner{signer: as, fromAgent: true}
					if isSKKey(as.PublicKey()) {
						tier2SK = append(tier2SK, item)
					} else {
						tier2NonSK = append(tier2NonSK, item)
					}
				}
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

	if len(combined) == 0 {
		ag.closeNow()
		return nil, func() {}, errors.New("ssh443: no SSH identity (ssh-agent, -i, or ~/.ssh/id_ed25519)")
	}

	prioritizeCachedFP(combined, cachedFP)
	cleanup := ag.finalizeCleanup(combined)
	return combined, cleanup, nil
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
// `ssh -G` IdentityAgent resolution matches the target relay.
func CheckIdentityWithOptions(ctx context.Context, identity string, opts CallerSignerOptions) error {
	if identity == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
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

	home, _ := userHome()
	path := expandHomePath(identity, home)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if _, err := ssh.ParsePrivateKey(b); err == nil {
		return nil
	} else {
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
		var cfg SSHGConfig
		if runSSHG != nil {
			if out, serr := runSSHG(ctx, sshCmd, relay); serr == nil && len(out) > 0 {
				cfg = ParseSSHGOutput(string(out))
			}
		}
		ag := &agentPool{
			ctx:  ctx,
			addr: resolveIdentityAgentPath(cfg, home, getenv),
			dial: dialAgent,
		}
		defer ag.closeNow()
		if _, ok := ag.match(pub); ok {
			return nil
		}
		return &PassphraseProtectedError{Path: identity}
	}
}

// SignersFromEnv returns the SSH identities a caller can authenticate the :443
// upgrade with via ResolveCallerSigners.
//
// Note: any ssh-agent connection opened by SignersFromEnv stays open for the
// lifetime of the returned agent signers. Callers performing a single dial
// should use DialWithIdentities / DialWithOptions / ResolveCallerSigners so
// the agent connection is closed once authentication completes.
func SignersFromEnv(identity string) ([]ssh.Signer, error) {
	var ids []string
	if identity != "" {
		ids = []string{identity}
	}
	signers, _, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{
		Identities: ids,
	})
	return signers, err
}
