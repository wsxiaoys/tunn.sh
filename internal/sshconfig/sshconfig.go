// Package sshconfig renders the managed ssh config tunn.sh installs: a
// standalone file (`~/.ssh/config.d/tunn.conf`) included from the top of
// `~/.ssh/config` via `Include config.d/tunn.conf`. It holds the identity a
// node pins and the `Host *.tunn` entry that gives every caller the short
// `ssh <name>.tunn` form. Both the node client (via `connect`, which pins the
// node's identity) and the server (which serves the installer to any machine
// with `ssh tunn.sh install | sh`) write the same layout, migrating any legacy
// inline block out of `~/.ssh/config`. For the agent skill, internal/skill
// embeds the template served over `skills@tunn.sh` via SFTP/SCP
// (`mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/`).
//
// The `Host *.tunn` entry has two modes. The default (what `install`
// and `tunn connect` install) writes a `ProxyCommand` that runs the tunn
// client's `dial` agent (LAN direct with a relay fallback). The opt-out
// `--dial=false` mode writes a `ProxyJump`, which needs nothing installed and
// works on any machine. `tunn connect` installs the dial mode, because a node
// already has `~/.local/bin/tunn`.
package sshconfig

import (
	"fmt"
	"os"
	"os/user"
	stdpath "path"
	"path/filepath"
	"runtime"
	"strings"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/env"
	"tunn.sh/internal/naming"
)

// The markers delimit the managed block inside the included config file (and
// legacy inline blocks written into ~/.ssh/config before the Include switch).
const (
	BlockStart = "# >>> tunn.sh connect (managed) >>>"
	BlockEnd   = "# <<< tunn.sh connect (managed) <<<"

	// IncludeRel is the relative path inside ~/.ssh/ that holds tunn.sh's
	// managed ssh config. OpenSSH resolves relative Include paths against
	// ~/.ssh/ on both Unix and Windows, avoiding spaces in user home paths.
	IncludeRel = "config.d/tunn.conf"

	// IncludeLine is the directive prepended to ~/.ssh/config. Placing it
	// before any Host/Match block keeps it unconditional per ssh_config(5).
	IncludeLine = "Include " + IncludeRel
)

// IncludePath returns the absolute path to the managed include file paired
// with the ssh config at configPath (e.g. ~/.ssh/config -> ~/.ssh/config.d/tunn.conf).
func IncludePath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), filepath.FromSlash(IncludeRel))
}

func absConfigPath(configPath string) string {
	if configPath == "" || filepath.IsAbs(configPath) {
		return configPath
	}
	if abs, err := filepath.Abs(configPath); err == nil {
		return abs
	}
	return configPath
}

// IncludeDirective returns the Include directive line to write into configPath.
// When configPath lives in the user's real OpenSSH home directory (<pw_dir>/.ssh
// on Unix, %USERPROFILE%\.ssh on Windows), it returns the portable relative
// directive (`Include config.d/tunn.conf`). Otherwise — e.g. in containers or
// tests where $HOME != pw_dir, or when using a custom `-F` path — it returns an
// absolute Include directive (quoted when containing whitespace), because
// portable OpenSSH resolves relative Include paths against pw_dir/.ssh rather
// than $HOME/.ssh or dirname(-F).
func IncludeDirective(configPath string) string {
	return includeDirectiveFor(runtime.GOOS, absConfigPath(configPath), defaultSSHDir(runtime.GOOS))
}

func defaultSSHDir(goos string) string {
	if goos == "windows" {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			return filepath.Join(h, ".ssh")
		}
		return ""
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return filepath.Join(u.HomeDir, ".ssh")
	}
	return ""
}

func includeDirectiveFor(goos, configPath, sshDir string) string {
	if goos == "windows" {
		cfgDir := stdpath.Dir(stdpath.Clean(strings.ReplaceAll(configPath, `\`, "/")))
		if sshDir != "" {
			wantDir := stdpath.Clean(strings.ReplaceAll(sshDir, `\`, "/"))
			if strings.EqualFold(cfgDir, wantDir) {
				return IncludeLine
			}
		}
		return formatIncludeLine(stdpath.Join(cfgDir, IncludeRel))
	}
	if sshDir != "" {
		cfgDir := filepath.Clean(filepath.Dir(configPath))
		wantDir := filepath.Clean(sshDir)
		if cfgDir == wantDir {
			return IncludeLine
		}
	}
	return formatIncludeLine(IncludePath(configPath))
}

func formatIncludeLine(incPath string) string {
	p := stdpath.Clean(strings.ReplaceAll(incPath, `\`, "/"))
	if strings.ContainsAny(p, " \t") {
		return fmt.Sprintf(`Include "%s"`, p)
	}
	return "Include " + p
}

// HostIdentity describes the SSH identity directives rendered inside one
// managed Host stanza (`Host <relay>` or `Host *.tunn`). When File is empty
// (after trimming), all identity directives are omitted for that stanza.
type HostIdentity struct {
	File           string
	IdentitiesOnly bool
	IdentityAgent  string
}

// IsolatedIdentity returns a HostIdentity pinned exclusively to file
// (`IdentityFile <file>`, `IdentitiesOnly yes`, `IdentityAgent none`) so
// OpenSSH authenticates unattended with file without consulting ssh-agent or
// hardware-backed agents (e.g. Secretive). Returns the zero value when file
// is blank.
func IsolatedIdentity(file string) HostIdentity {
	if strings.TrimSpace(file) == "" {
		return HostIdentity{}
	}
	return HostIdentity{
		File:           file,
		IdentitiesOnly: true,
		IdentityAgent:  "none",
	}
}

// Block renders the managed block. relay is the ssh host callers reach
// ("tunn.sh"); port and identity are optional: the outer `Host <relay>` entry
// is written only when either is set, and `Host *.tunn` always carries the
// ProxyJump that defines the short form.
func Block(relay, port, identity string) string {
	id := HostIdentity{File: identity}
	return blockSplit(relay, port, id, id, "", "  ProxyJump "+relay+"\n")
}

// DialBlock is the default (dial) mode: `Host *.tunn` carries a
// ProxyCommand that invokes the tunn `dial` agent directly (LAN direct with a
// relay fallback), and on default-port relays `Host <relay>` carries the same
// ProxyCommand so `ssh <relay>` gets automatic :22 → :443 fallback without
// disabling OpenSSH keepalives on the relay itself.
//
// ServerAliveInterval 0 disables OpenSSH's own keepalive on `Host *.tunn`:
// liveness of the connection is owned by `tunn dial`, whose resume engine holds
// the byte stream across a transport drop (lid-close, Wi-Fi↔5G roam) and
// detects a dead path with its own heartbeat. Without this, OpenSSH would tear
// the whole SSH session down — and `tunn dial` would exit — the moment a
// keepalive is not answered during a network blip, defeating the resume. The
// plain ProxyJump block (Block) is untouched: it has no resume engine behind it.
func DialBlock(relay, port, identity string) string {
	return DialBlockFor("unix", relay, port, identity, "")
}

const defaultKnownHostsFile = "~/.local/share/tunn.sh/known_hosts"

func knownHostsDirectiveFor(goos, dataDir, sshDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return "UserKnownHostsFile " + defaultKnownHostsFile
	}
	if goos == "windows" {
		gotData := stdpath.Clean(strings.ReplaceAll(dataDir, `\`, "/"))
		if sshDir != "" {
			pwDir := stdpath.Dir(stdpath.Clean(strings.ReplaceAll(sshDir, `\`, "/")))
			wantData := stdpath.Join(pwDir, ".local/share/tunn.sh")
			if strings.EqualFold(gotData, wantData) {
				return "UserKnownHostsFile " + defaultKnownHostsFile
			}
		}
		return formatKnownHostsLine(stdpath.Join(gotData, "known_hosts"))
	}
	gotData := filepath.Clean(dataDir)
	if sshDir != "" {
		pwDir := filepath.Dir(filepath.Clean(sshDir))
		wantData := filepath.Join(pwDir, ".local", "share", "tunn.sh")
		if gotData == wantData {
			return "UserKnownHostsFile " + defaultKnownHostsFile
		}
	}
	return formatKnownHostsLine(filepath.Join(gotData, "known_hosts"))
}

func formatKnownHostsLine(khPath string) string {
	p := stdpath.Clean(strings.ReplaceAll(khPath, `\`, "/"))
	if strings.ContainsAny(p, " \t") {
		return fmt.Sprintf(`UserKnownHostsFile "%s"`, p)
	}
	return "UserKnownHostsFile " + p
}

// DialBlockSplit renders the Unix dial managed block with independent identity
// directives for `Host <relay>` and `Host *.tunn`.
func DialBlockSplit(relay, port string, relayID, targetID HostIdentity) string {
	return DialBlockSplitFor("unix", relay, port, relayID, targetID, "")
}

// DialBlockFor renders the dial managed block for goos. On Unix it invokes
// `~/.local/bin/tunn dial` directly. On Windows it invokes tunn.exe directly
// with forward slashes and double quotes (avoiding PowerShell cold-start
// latency and working across Win32-OpenSSH, PowerShell, VS Code/Cursor
// Remote-SSH, and Git Bash).
func DialBlockFor(goos, relay, port, identity, binPath string) string {
	id := HostIdentity{File: identity}
	return DialBlockSplitFor(goos, relay, port, id, id, binPath)
}

// DialBlockSplitFor renders the dial managed block for goos with independent
// identity settings for `Host <relay>` and `Host *.tunn`.
func DialBlockSplitFor(goos, relay, port string, relayID, targetID HostIdentity, binPath string) string {
	return dialBlockSplitFor(goos, relay, port, relayID, targetID, binPath, "UserKnownHostsFile "+defaultKnownHostsFile)
}

func dialBlockSplitFor(goos, relay, port string, relayID, targetID HostIdentity, binPath, knownHostsLine string) string {
	var pc string
	if goos == "windows" {
		if binPath == "" {
			binPath = "tunn.exe"
		}
		slashBin := strings.ReplaceAll(binPath, `\`, "/")
		pc = fmt.Sprintf(`"%s" %s`, slashBin, dialArgs(relay))
	} else {
		pc = proxyCommand(relay)
	}
	relayLine := ""
	if relay != "" && (port == "" || port == "22") {
		relayLine = "  ProxyCommand " + pc + "\n"
	}
	hostLines := "  ProxyCommand " + pc + "\n  ServerAliveInterval 0\n"
	if knownHostsLine != "" {
		hostLines += "  " + knownHostsLine + "\n"
	}
	return blockSplit(relay, port, relayID, targetID, relayLine, hostLines)
}

// formatIdentityValue renders an IdentityFile / IdentityAgent operand for
// OpenSSH ssh_config: normalizing backslashes to forward slashes and
// double-quoting paths that contain whitespace so Windows and spaced paths
// parse cleanly and round-trip identically through Refresh.
func formatIdentityValue(identity string) string {
	id := strings.TrimSpace(identity)
	if id == "" {
		return ""
	}
	if len(id) >= 2 && id[0] == '"' && id[len(id)-1] == '"' {
		id = id[1 : len(id)-1]
	}
	if strings.Contains(id, `\`) {
		id = strings.ReplaceAll(id, `\`, "/")
	}
	if strings.ContainsAny(id, " \t") {
		return fmt.Sprintf(`"%s"`, id)
	}
	return id
}

func writeHostIdentity(b *strings.Builder, id HostIdentity) {
	file := formatIdentityValue(id.File)
	if file == "" {
		return
	}
	fmt.Fprintf(b, "  IdentityFile %s\n", file)
	if id.IdentitiesOnly {
		b.WriteString("  IdentitiesOnly yes\n")
	}
	if agent := formatIdentityValue(id.IdentityAgent); agent != "" {
		fmt.Fprintf(b, "  IdentityAgent %s\n", agent)
	}
}

func blockSplit(relay, port string, relayID, targetID HostIdentity, relayLine, hostLine string) string {
	relayFile := formatIdentityValue(relayID.File)
	var b strings.Builder
	b.WriteString(BlockStart + "\n")
	if relayLine != "" || relayFile != "" || (port != "" && port != "22") {
		fmt.Fprintf(&b, "Host %s\n", relay)
		if port != "" && port != "22" {
			fmt.Fprintf(&b, "  Port %s\n", port)
		}
		if relayLine != "" {
			b.WriteString(relayLine)
		}
		writeHostIdentity(&b, relayID)
	}
	b.WriteString("Host *" + naming.TargetSuffix + "\n")
	b.WriteString(hostLine)
	writeHostIdentity(&b, targetID)
	b.WriteString(BlockEnd + "\n")
	return b.String()
}

// proxyCommand is the Unix dial ProxyCommand value. OpenSSH substitutes %h / %p
// and expands ~ via the user's shell. The relay flag is omitted for the default
// relay ("tunn.sh") since `tunn dial` defaults to it.
func proxyCommand(relay string) string {
	return "~/.local/bin/tunn " + dialArgs(relay)
}

func dialArgs(relay string) string {
	if relay == "" || relay == "tunn.sh" {
		return "dial -- %h %p"
	}
	return fmt.Sprintf("dial --relay %s -- %%h %%p", relay)
}

// Replace drops any existing managed block from existing and appends block,
// preserving the rest of the file.
func Replace(existing, block string) string {
	if i := strings.Index(existing, BlockStart); i >= 0 {
		if rel := strings.Index(existing[i+len(BlockStart):], BlockEnd); rel >= 0 {
			j := i + len(BlockStart) + rel
			existing = existing[:i] + existing[j+len(BlockEnd):]
		}
	}
	existing = strings.TrimRight(existing, "\n")
	if existing == "" {
		return block
	}
	return existing + "\n\n" + block
}

// EnsureInclude strips any legacy inline managed block from existing and
// prepends IncludeLine at the top of the file if not already present.
func EnsureInclude(existing string) string {
	return EnsureIncludeFor(existing, IncludeLine)
}

// EnsureIncludeFor strips any legacy inline managed block from existing and
// prepends includeLine at the top of the file if not already present (leaving
// an existing includeLine in its current position; note that in OpenSSH,
// moving Include below a Host/Match block requires `Host *` or `Match all`
// above it to keep the Include unconditional).
func EnsureIncludeFor(existing, includeLine string) string {
	return ensureIncludeForPath(existing, includeLine, IncludeRel)
}

func ensureIncludeForPath(existing, includeLine, incPath string) string {
	existing = normalizeConfigText(existing)
	existing, _ = stripAllBlocks(existing)

	candidates := managedIncludeCandidates(incPath)
	candidates[includeLine] = true

	lines := strings.Split(existing, "\n")
	foundIdx := -1
	var staleIndices []int
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if !candidates[t] {
			continue
		}
		if foundIdx < 0 {
			foundIdx = i
		} else {
			staleIndices = append(staleIndices, i)
		}
	}
	if foundIdx >= 0 {
		// Replace the first managed Include line in place if its form changed
		// (e.g. relative <-> absolute), and drop any duplicate managed lines.
		lines[foundIdx] = includeLine
		if len(staleIndices) == 0 {
			return strings.Join(lines, "\n")
		}
		for i := len(staleIndices) - 1; i >= 0; i-- {
			idx := staleIndices[i]
			before := strings.TrimRight(strings.Join(lines[:idx], "\n"), "\n")
			after := strings.TrimLeft(strings.Join(lines[idx+1:], "\n"), "\n")
			lines = strings.Split(joinAroundRemoval(before, after), "\n")
		}
		return strings.Join(lines, "\n")
	}
	trimmed := strings.TrimLeft(existing, "\n")
	if trimmed == "" {
		return includeLine + "\n"
	}
	return includeLine + "\n\n" + strings.TrimRight(trimmed, "\n") + "\n"
}

func managedIncludeCandidates(incPath string) map[string]bool {
	absSlash := stdpath.Clean(strings.ReplaceAll(incPath, `\`, "/"))
	return map[string]bool{
		IncludeLine:                           true,
		formatIncludeLine(incPath):            true,
		"Include " + absSlash:                 true,
		fmt.Sprintf(`Include "%s"`, absSlash): true,
	}
}

// Install atomically installs or updates the managed ssh config at
// IncludePath(path) (~/.ssh/config.d/tunn.conf) and ensures path
// (~/.ssh/config) includes it via IncludeLine, migrating any legacy inline
// managed block. Content is written as UTF-8 without BOM using LF line
// endings. When dialMode is true, binPath is used on Windows (defaulting to
// <CacheDir>/tunn.exe when empty).
func Install(path, relay, port, identity string, dialMode bool, binPath string) (changed bool, err error) {
	id := HostIdentity{File: identity}
	return InstallSplit(path, relay, port, id, id, dialMode, binPath)
}

// InstallSplit is like Install but allows independent HostIdentity settings
// for `Host <relay>` and `Host *.tunn`.
func InstallSplit(path, relay, port string, relayID, targetID HostIdentity, dialMode bool, binPath string) (changed bool, err error) {
	if dialMode && runtime.GOOS == "windows" && binPath == "" {
		binPath = filepath.Join(env.CacheDir(), "tunn.exe")
	}
	return installSplitFor(runtime.GOOS, path, relay, port, relayID, targetID, dialMode, binPath)
}

func installFor(goos, path, relay, port, identity string, dialMode bool, binPath string) (changed bool, err error) {
	id := HostIdentity{File: identity}
	return installSplitFor(goos, path, relay, port, id, id, dialMode, binPath)
}

func installSplitFor(goos, path, relay, port string, relayID, targetID HostIdentity, dialMode bool, binPath string) (changed bool, err error) {
	path = absConfigPath(path)
	var blk string
	if dialMode {
		khLine := knownHostsDirectiveFor(goos, env.DataDir(), defaultSSHDir(goos))
		blk = dialBlockSplitFor(goos, relay, port, relayID, targetID, binPath, khLine)
	} else {
		blk = blockSplit(relay, port, relayID, targetID, "", "  ProxyJump "+relay+"\n")
	}

	incPath := IncludePath(path)
	incBytes, incErr := os.ReadFile(incPath)
	if incErr != nil && !os.IsNotExist(incErr) {
		return false, incErr
	}
	incChanged := incErr != nil || string(incBytes) != blk
	if incChanged {
		if err := writeAtomic(incPath, []byte(blk)); err != nil {
			return false, err
		}
	}

	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	raw := string(b)
	incLine := includeDirectiveFor(goos, path, defaultSSHDir(goos))
	next := ensureIncludeForPath(raw, incLine, incPath)
	cfgChanged := err != nil || next != raw
	if cfgChanged {
		if err := writeAtomic(path, []byte(next)); err != nil {
			return false, err
		}
	}
	return incChanged || cfgChanged, nil
}

// Remove deletes the managed include file paired with path and strips both
// managed Include lines (relative and absolute) and any legacy inline managed
// block from path, preserving the rest of the file and trimming excess blank
// lines. It returns (false, nil) when nothing managed exists.
func Remove(path string) (removed bool, err error) {
	path = absConfigPath(path)
	incPath := IncludePath(path)
	if err := os.Remove(incPath); err == nil {
		removed = true
	} else if !os.IsNotExist(err) {
		return false, err
	}

	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return removed, nil
		}
		return false, err
	}
	existing := normalizeConfigText(string(b))
	next, strippedBlock := stripAllBlocks(existing)
	next, strippedInc := stripIncludeLines(next, incPath)
	if !strippedBlock && !strippedInc {
		return removed, nil
	}
	if err := writeAtomic(path, []byte(next)); err != nil {
		return false, err
	}
	return true, nil
}

func stripAllBlocks(existing string) (string, bool) {
	removed := false
	for {
		next, ok := stripBlock(existing)
		if !ok {
			return existing, removed
		}
		existing = next
		removed = true
	}
}

func stripBlock(existing string) (string, bool) {
	start := strings.Index(existing, BlockStart)
	if start < 0 {
		return existing, false
	}
	relEnd := strings.Index(existing[start+len(BlockStart):], BlockEnd)
	if relEnd < 0 {
		return existing, false
	}
	end := start + len(BlockStart) + relEnd
	afterEnd := end + len(BlockEnd)
	if afterEnd < len(existing) && existing[afterEnd] == '\n' {
		afterEnd++
	}
	before := strings.TrimRight(existing[:start], "\n")
	after := strings.TrimLeft(existing[afterEnd:], "\n")
	return joinAroundRemoval(before, after), true
}

func stripIncludeLines(existing, incPath string) (string, bool) {
	candidates := managedIncludeCandidates(incPath)
	removed := false
	for {
		lines := strings.Split(existing, "\n")
		idx := -1
		for i, line := range lines {
			if candidates[strings.TrimSpace(line)] {
				idx = i
				break
			}
		}
		if idx < 0 {
			return existing, removed
		}
		removed = true
		before := strings.TrimRight(strings.Join(lines[:idx], "\n"), "\n")
		after := strings.TrimLeft(strings.Join(lines[idx+1:], "\n"), "\n")
		existing = joinAroundRemoval(before, after)
	}
}

func joinAroundRemoval(before, after string) string {
	switch {
	case before == "" && after == "":
		return ""
	case before == "":
		return strings.TrimRight(after, "\n") + "\n"
	case after == "":
		return before + "\n"
	default:
		return before + "\n\n" + strings.TrimRight(after, "\n") + "\n"
	}
}

// normalizeConfigText strips a leading UTF-8 BOM and normalizes CRLF to LF so
// managed edits stay clean UTF-8 without BOM and LF endings.
func normalizeConfigText(s string) string {
	s = strings.TrimPrefix(s, "\xef\xbb\xbf")
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// Refresh rewrites the managed ssh config with a fresh DialBlock (dial is the
// default mode). When IncludePath(path) exists it refreshes that file in place
// and ensures path includes it; when only a legacy inline managed block exists
// in path it migrates it to IncludePath(path) + IncludeLine. Any IdentityFile
// and Port pinned in the previous managed block are preserved. When neither is
// present it is a no-op: (false, nil).
func Refresh(path, relay string) (changed bool, err error) {
	binPath := ""
	if runtime.GOOS == "windows" {
		binPath = filepath.Join(env.CacheDir(), "tunn.exe")
	}
	return refreshFor(runtime.GOOS, path, relay, binPath)
}

func refreshFor(goos, path, relay, binPath string) (changed bool, err error) {
	path = absConfigPath(path)
	incPath := IncludePath(path)
	incBytes, incErr := os.ReadFile(incPath)
	if incErr != nil && !os.IsNotExist(incErr) {
		return false, incErr
	}
	hasIncFile := incErr == nil

	cfgBytes, cfgErr := os.ReadFile(path)
	if cfgErr != nil && !os.IsNotExist(cfgErr) {
		return false, cfgErr
	}
	rawCfg := string(cfgBytes)
	existingCfg := normalizeConfigText(rawCfg)

	var oldBlock string
	if hasIncFile {
		oldBlock = normalizeConfigText(string(incBytes))
	} else {
		start := strings.Index(existingCfg, BlockStart)
		if start < 0 {
			return false, nil
		}
		relEnd := strings.Index(existingCfg[start+len(BlockStart):], BlockEnd)
		if relEnd < 0 {
			return false, nil
		}
		end := start + len(BlockStart) + relEnd
		oldBlock = existingCfg[start : end+len(BlockEnd)]
	}

	port, relayID, targetID := blockIdentities(oldBlock)
	khLine := knownHostsDirectiveFor(goos, env.DataDir(), defaultSSHDir(goos))
	blk := dialBlockSplitFor(goos, relay, port, relayID, targetID, binPath, khLine)

	incChanged := !hasIncFile || string(incBytes) != blk
	if incChanged {
		if err := writeAtomic(incPath, []byte(blk)); err != nil {
			return false, err
		}
	}

	incLine := includeDirectiveFor(goos, path, defaultSSHDir(goos))
	nextCfg := ensureIncludeForPath(rawCfg, incLine, incPath)
	cfgChanged := cfgErr != nil || nextCfg != rawCfg
	if cfgChanged {
		if err := writeAtomic(path, []byte(nextCfg)); err != nil {
			return false, err
		}
	}
	return incChanged || cfgChanged, nil
}

// InstalledIdentity inspects the managed tunn.sh ssh config block (in
// config.d/tunn.conf or legacy inline in configPath) and reports whether a
// managed block is present along with its pinned IdentityFile value ("" when
// the block omits IdentityFile).
func InstalledIdentity(configPath string) (identity string, installed bool) {
	if b, err := os.ReadFile(IncludePath(configPath)); err == nil {
		s := string(b)
		if strings.Contains(s, BlockStart) {
			_, relayID, targetID := blockIdentities(s)
			if relayID.File != "" {
				return relayID.File, true
			}
			return targetID.File, true
		}
	}
	if b, err := os.ReadFile(configPath); err == nil {
		s := string(b)
		if start := strings.Index(s, BlockStart); start >= 0 {
			if end := strings.Index(s[start:], BlockEnd); end >= 0 {
				_, relayID, targetID := blockIdentities(s[start : start+end+len(BlockEnd)])
				if relayID.File != "" {
					return relayID.File, true
				}
				return targetID.File, true
			}
		}
	}
	return "", false
}

func unquoteConfigValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		v = v[1 : len(v)-1]
	}
	return v
}

func cutConfigDirective(line, keyword string) (string, bool) {
	if len(line) <= len(keyword) {
		return "", false
	}
	if !strings.EqualFold(line[:len(keyword)], keyword) {
		return "", false
	}
	sep := line[len(keyword)]
	if sep != ' ' && sep != '\t' && sep != '=' {
		return "", false
	}
	return strings.TrimSpace(line[len(keyword)+1:]), true
}

// blockIdentities extracts the Port and independent per-Host identity settings
// (`Host <relay>` vs `Host *.tunn`) from a rendered managed block so Refresh
// preserves split identity configurations faithfully.
func blockIdentities(block string) (port string, relayID, targetID HostIdentity) {
	const (
		secNone = iota
		secRelay
		secTarget
	)
	section := secNone
	targetHost := "*" + naming.TargetSuffix

	for _, line := range strings.Split(block, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if pat, ok := cutConfigDirective(t, "Host"); ok {
			if pat == targetHost || strings.HasSuffix(pat, "+*") {
				section = secTarget
			} else {
				section = secRelay
			}
			continue
		}
		if v, ok := cutConfigDirective(t, "Port"); ok && port == "" && section != secTarget {
			port = strings.TrimSpace(v)
			continue
		}
		var dst *HostIdentity
		switch section {
		case secRelay:
			dst = &relayID
		case secTarget:
			dst = &targetID
		default:
			continue
		}
		if v, ok := cutConfigDirective(t, "IdentityFile"); ok && dst.File == "" {
			dst.File = unquoteConfigValue(v)
		} else if v, ok := cutConfigDirective(t, "IdentitiesOnly"); ok {
			if strings.EqualFold(strings.TrimSpace(v), "yes") {
				dst.IdentitiesOnly = true
			}
		} else if v, ok := cutConfigDirective(t, "IdentityAgent"); ok && dst.IdentityAgent == "" {
			dst.IdentityAgent = unquoteConfigValue(v)
		}
	}
	if relayID.File == "" {
		relayID = HostIdentity{}
	}
	if targetID.File == "" {
		targetID = HostIdentity{}
	}
	return port, relayID, targetID
}

// writeAtomic writes b to path through a unique temp file in the same
// directory, then renames it into place (atomic). The file is mode 0600, the
// mode an ssh config should have.
func writeAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return atomicfile.Write(path, "config.*.tmp", b, 0o600)
}

// Snippet is a self-contained POSIX sh program that installs the managed
// config at $HOME/.ssh/config.d/tunn.conf and includes it from
// $HOME/.ssh/config (migrating any legacy inline block). It needs no tunn
// binary: the caller pipes it to its own shell (`ssh tunn.sh install
// --dial=false | sh`). It is idempotent.
func Snippet(relay, port, identity string) string {
	return InstallScript(relay, Block(relay, port, identity))
}

// InstallScript is the standalone sh program that installs block. A caller that
// needs a preamble first (an optional client download, say) prepends it before
// the BlockInstaller part.
func InstallScript(relay, block string) string {
	return `#!/bin/sh
# tunn.sh ssh config installer — pipe me to sh:  ssh ` + relay + ` install --dial=false | sh
set -eu
` + BlockInstaller(relay, block)
}

// BlockInstaller is the part of the installer after the shebang and `set -eu`:
// it writes the managed config to $HOME/.ssh/config.d/tunn.conf and ensures
// $HOME/.ssh/config includes it at the top, stripping any legacy inline block
// while preserving the rest of the file (and leaving $HOME/.ssh/config
// untouched when already up to date, preserving symlinks and read-only files).
func BlockInstaller(relay, block string) string {
	return `umask 077
mkdir -p "$HOME/.ssh/config.d"
inc="$HOME/.ssh/` + IncludeRel + `"
inc_tmp="$inc.tunn.$$"
cfg="$HOME/.ssh/config"
tmp="$cfg.tunn.$$"
trap 'rm -f "$inc_tmp" "$tmp"' EXIT
cat > "$inc_tmp" <<'TUNN_BLOCK'
` + block + `TUNN_BLOCK
chmod 600 "$inc_tmp"
mv "$inc_tmp" "$inc"
inc_line=` + shq(IncludeLine) + `
pw_dir=$(getent passwd "$(id -u)" 2>/dev/null | cut -d: -f6 || true)
if [ -z "$pw_dir" ]; then
  u=$(id -un 2>/dev/null || true)
  case "$u" in ''|*[!A-Za-z0-9._-]*) ;; *) eval "pw_dir=~$u"; [ "$pw_dir" != "~$u" ] || pw_dir="" ;; esac
fi
if [ -n "$pw_dir" ] && [ "$HOME" != "$pw_dir" ]; then
  case "$inc" in
    *" "*|*"	"*) inc_line="Include \"$inc\"" ;;
    *) inc_line="Include $inc" ;;
  esac
fi
if [ -f "$cfg" ]; then
  INC_LINE="$inc_line" awk -v s=` + shq(BlockStart) + ` -v e=` + shq(BlockEnd) + ` -v bom="$(printf '\357\273\277')" '
    BEGIN { inc = ENVIRON["INC_LINE"] }
    NR==1 && index($0,bom)==1 { $0=substr($0,length(bom)+1); norm=1 }
    { if (sub(/\r$/, "")) norm=1 }
    !skip && index($0,s)==1 { skip=1; bn=0; buf[++bn]=$0; next }
    skip {
      if (index($0,e)==1) { skip=0; bn=0; stripped=1; next }
      buf[++bn]=$0
      next
    }
    {
      trimmed=$0; sub(/^[ \t]+/, "", trimmed); sub(/[ \t]+$/, "", trimmed)
      if (trimmed == inc) has_inc=1
      lines[++n]=$0
    }
    END {
      if (skip) {
        for (i=1;i<=bn;i++) lines[++n]=buf[i]
      }
      if (has_inc && !stripped && !norm) {
        for (i=1;i<=n;i++) print lines[i]
        exit 0
      }
      while (n>0 && lines[n]=="") n--
      first=1
      while (first<=n && lines[first]=="") first++
      if (!has_inc) {
        print inc
        if (first<=n) print ""
      }
      for (i=first;i<=n;i++) print lines[i]
    }
  ' "$cfg" > "$tmp"
  if ! cmp -s "$tmp" "$cfg" 2>/dev/null; then
    chmod 600 "$tmp"
    mv "$tmp" "$cfg"
  else
    rm -f "$tmp"
  fi
else
  printf '%s\n' "$inc_line" > "$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$cfg"
fi
echo "tunn.sh: installed ssh config in $inc (included from $cfg)" >&2
`
}

// shq single-quotes s for POSIX sh.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// SnippetPS1 is a self-contained PowerShell (5.1 and 7+) program that installs
// the managed ProxyJump config into %USERPROFILE%\.ssh\config.d\tunn.conf and
// includes it from %USERPROFILE%\.ssh\config as UTF-8 without BOM. The body is
// wrapped in `& { ... }` so `$ErrorActionPreference` and local variables stay
// isolated from the caller's interactive session when piped to
// `Invoke-Expression`.
func SnippetPS1(relay, port, identity string) string {
	return "# tunn.sh ssh config installer (PowerShell) — run:  ssh " + relay + " install --dial=false --ps1 | Out-String | iex\n" +
		"& {\n" +
		"$ErrorActionPreference = 'Stop'\n" +
		BlockInstallerPS1(relay, Block(relay, port, identity)) +
		"}\n"
}

// BlockInstallerPS1 is the PowerShell fragment that atomically writes the
// managed block to %USERPROFILE%\.ssh\config.d\tunn.conf and ensures
// %USERPROFILE%\.ssh\config includes it at the top (stripping any legacy
// inline block), writing UTF-8 without BOM and LF endings. Compatible with
// both Windows PowerShell 5.1 and PowerShell 7+.
func BlockInstallerPS1(relay, block string) string {
	body := strings.TrimRight(block, "\n")
	return `$sshDir = Join-Path $env:USERPROFILE '.ssh'
$incDir = Join-Path $sshDir 'config.d'
if (-not (Test-Path -LiteralPath $incDir)) {
  New-Item -ItemType Directory -Path $incDir -Force | Out-Null
}
$inc = Join-Path $incDir 'tunn.conf'
$cfg = Join-Path $sshDir 'config'
$start = ` + psq(BlockStart) + `
$end = ` + psq(BlockEnd) + `
$incLine = ` + psq(IncludeLine) + `
$block = @'
` + body + `
'@
$block = ($block -replace "` + "`r`n" + `", "` + "`n" + `") + "` + "`n" + `"
$incTmp = "$inc.tunn.$PID"
try {
  [IO.File]::WriteAllText($incTmp, $block, [Text.UTF8Encoding]::new($false))
  Move-Item -LiteralPath $incTmp -Destination $inc -Force
} finally {
  if (Test-Path -LiteralPath $incTmp) { Remove-Item -LiteralPath $incTmp -Force -ErrorAction SilentlyContinue }
}
$kept = New-Object System.Collections.Generic.List[string]
$buf = New-Object System.Collections.Generic.List[string]
$hasInc = $false
$stripped = $false
$cfgExists = Test-Path -LiteralPath $cfg
$rawOrig = ''
$hasBOM = $false
if ($cfgExists) {
  $bytes = [IO.File]::ReadAllBytes($cfg)
  if ($bytes.Length -ge 3 -and $bytes[0] -eq 0xEF -and $bytes[1] -eq 0xBB -and $bytes[2] -eq 0xBF) { $hasBOM = $true }
  $rawOrig = [IO.File]::ReadAllText($cfg)
  $raw = $rawOrig -replace "` + "`r`n" + `", "` + "`n" + `"
  $skip = $false
  foreach ($line in ($raw -split "` + "`n" + `")) {
    if (-not $skip -and $line.StartsWith($start)) { $skip = $true; $buf.Clear(); [void]$buf.Add($line); continue }
    if ($skip) {
      if ($line.StartsWith($end)) { $skip = $false; $buf.Clear(); $stripped = $true; continue }
      [void]$buf.Add($line)
      continue
    }
    if ($line.Trim() -eq $incLine) { $hasInc = $true }
    [void]$kept.Add($line)
  }
  if ($skip) { $kept.AddRange($buf) }
  while ($kept.Count -gt 0 -and $kept[$kept.Count - 1] -eq '') {
    $kept.RemoveAt($kept.Count - 1)
  }
  while ($kept.Count -gt 0 -and $kept[0] -eq '') {
    $kept.RemoveAt(0)
  }
}
if ($cfgExists -and $hasInc -and -not $stripped -and -not $hasBOM -and -not $rawOrig.Contains("` + "`r`n" + `")) {
  # Already includes tunn.conf cleanly; leave $cfg untouched (preserves symlinks/read-only).
} else {
  if ($hasInc) {
    $out = ($kept -join "` + "`n" + `") + "` + "`n" + `"
  } elseif ($kept.Count -gt 0) {
    $out = $incLine + "` + "`n`n" + `" + ($kept -join "` + "`n" + `") + "` + "`n" + `"
  } else {
    $out = $incLine + "` + "`n" + `"
  }
  $tmp = "$cfg.tunn.$PID"
  try {
    [IO.File]::WriteAllText($tmp, $out, [Text.UTF8Encoding]::new($false))
    Move-Item -LiteralPath $tmp -Destination $cfg -Force
  } finally {
    if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
  }
}
[Console]::Error.WriteLine("tunn.sh: installed ssh config in $inc (included from $cfg)")
`
}

// psq single-quotes s for PowerShell.
func psq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
