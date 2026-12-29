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
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/user"
	stdpath "path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"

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

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7f {
			return true
		}
	}
	return false
}

// escapeSSHTokens doubles literal '%' characters for OpenSSH ssh_config
// directives that expand %-tokens (ProxyCommand, IdentityFile, IdentityAgent,
// UserKnownHostsFile) per ssh_config(5).
func escapeSSHTokens(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

// unescapeSSHTokens reverses escapeSSHTokens when reading back rendered
// IdentityFile / IdentityAgent directives so Refresh and InstalledIdentity
// round-trip paths containing '%' idempotently.
func unescapeSSHTokens(s string) string {
	return strings.ReplaceAll(s, "%%", "%")
}

func includeDirectiveFor(goos, configPath, sshDir string) string {
	if goos == "windows" {
		cfgDir := stdpath.Dir(stdpath.Clean(strings.ReplaceAll(configPath, `\`, "/")))
		// Win32-OpenSSH fails relative Include resolution on non-ASCII profile
		// paths, so emit a quoted absolute Include directive whenever either
		// configPath or sshDir contains any non-ASCII byte.
		if sshDir != "" && !hasNonASCII(configPath) && !hasNonASCII(sshDir) {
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
	if strings.ContainsAny(p, " \t#") || strings.HasPrefix(p, "=") || hasNonASCII(p) {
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
	p := escapeSSHTokens(stdpath.Clean(strings.ReplaceAll(khPath, `\`, "/")))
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
		slashBin := escapeSSHTokens(strings.ReplaceAll(binPath, `\`, "/"))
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
	id = escapeSSHTokens(id)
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
	return fmt.Sprintf("dial --relay %s -- %%h %%p", escapeSSHTokens(relay))
}

var (
	utf8BOM    = []byte{0xEF, 0xBB, 0xBF}
	utf16LEBOM = []byte{0xFF, 0xFE}
	utf16BEBOM = []byte{0xFE, 0xFF}
)

func hasBOM(b []byte) bool {
	return bytes.HasPrefix(b, utf8BOM) || bytes.HasPrefix(b, utf16LEBOM) || bytes.HasPrefix(b, utf16BEBOM)
}

// decodeConfigBytes decodes raw SSH config bytes into BOM-less UTF-8 text.
// It strips UTF-8 BOMs, decodes UTF-16LE and UTF-16BE BOMs (reporting
// transcoded=true so callers can emit a stderr notice), and fails closed on
// odd-length truncated UTF-16 files or files containing raw NUL bytes.
func decodeConfigBytes(b []byte) (text string, transcoded bool, err error) {
	if len(b) == 0 {
		return "", false, nil
	}
	if bytes.HasPrefix(b, utf8BOM) {
		rest := b[len(utf8BOM):]
		if bytes.IndexByte(rest, 0) >= 0 {
			return "", false, fmt.Errorf("ssh config contains NUL bytes (possibly binary or corrupted); re-save as UTF-8")
		}
		return string(rest), false, nil
	}
	if bytes.HasPrefix(b, utf16LEBOM) || bytes.HasPrefix(b, utf16BEBOM) {
		var order binary.ByteOrder = binary.LittleEndian
		label := "UTF-16LE"
		if bytes.HasPrefix(b, utf16BEBOM) {
			order = binary.BigEndian
			label = "UTF-16BE"
		}
		payload := b[2:]
		if len(payload)%2 != 0 {
			return "", false, fmt.Errorf("truncated %s ssh config (odd byte length %d); re-save as UTF-8", label, len(b))
		}
		u16 := make([]uint16, len(payload)/2)
		for i := range u16 {
			v := order.Uint16(payload[i*2 : i*2+2])
			if v == 0 {
				return "", false, fmt.Errorf("%s ssh config contains NUL code unit (possibly UTF-32 or binary); re-save as UTF-8", label)
			}
			u16[i] = v
		}
		return string(utf16.Decode(u16)), true, nil
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return "", false, fmt.Errorf("ssh config contains NUL bytes (possibly UTF-16 without BOM or binary); re-save as UTF-8")
	}
	return string(b), false, nil
}

// Replace drops any existing managed block from existing and appends block,
// preserving the rest of the file.
func Replace(existing, block string) string {
	existing, _ = stripAllBlocks(existing)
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
	next, _ := ensureIncludeForPath(runtime.GOOS, existing, includeLine, IncludeRel)
	return next
}

type includeToken struct {
	raw   string
	value string
}

type parsedIncludeLine struct {
	indent string
	tokens []includeToken
}

// parseIncludeLine parses an OpenSSH Include directive line per ssh_config(5):
// case-insensitive "Include" followed by whitespace (' '/'	') or '=' (with
// optional surrounding whitespace), strips unquoted trailing "# ..." comments,
// and tokenizes quoted and unquoted path arguments while preserving each
// token's exact raw spelling and quoting.
func parseIncludeLine(line string) (parsedIncludeLine, bool) {
	trimmedRight := strings.TrimRight(line, "\r")
	i := 0
	for i < len(trimmedRight) && (trimmedRight[i] == ' ' || trimmedRight[i] == '\t') {
		i++
	}
	indent := trimmedRight[:i]
	s := trimmedRight[i:]
	const kw = "Include"
	if len(s) <= len(kw) || !strings.EqualFold(s[:len(kw)], kw) {
		return parsedIncludeLine{}, false
	}
	rest := s[len(kw):]
	j := 0
	for j < len(rest) && (rest[j] == ' ' || rest[j] == '\t') {
		j++
	}
	hasWS := j > 0
	if j < len(rest) && rest[j] == '=' {
		j++
		for j < len(rest) && (rest[j] == ' ' || rest[j] == '\t') {
			j++
		}
	} else if !hasWS {
		return parsedIncludeLine{}, false
	}
	args := rest[j:]

	inQuote := false
	for k := 0; k < len(args); k++ {
		if args[k] == '"' {
			inQuote = !inQuote
		} else if !inQuote && args[k] == '#' {
			args = args[:k]
			break
		}
	}
	if inQuote {
		return parsedIncludeLine{}, false
	}

	var tokens []includeToken
	k := 0
	for k < len(args) {
		for k < len(args) && (args[k] == ' ' || args[k] == '\t') {
			k++
		}
		if k >= len(args) {
			break
		}
		start := k
		var val strings.Builder
		for k < len(args) {
			ch := args[k]
			if ch == '"' {
				inQuote = !inQuote
				k++
				continue
			}
			if !inQuote && (ch == ' ' || ch == '\t') {
				break
			}
			val.WriteByte(ch)
			k++
		}
		if inQuote {
			return parsedIncludeLine{}, false
		}
		tokens = append(tokens, includeToken{
			raw:   args[start:k],
			value: val.String(),
		})
	}
	if len(tokens) == 0 {
		return parsedIncludeLine{}, false
	}
	return parsedIncludeLine{
		indent: indent,
		tokens: tokens,
	}, true
}

func normalizeIncludePattern(p string) string {
	return stdpath.Clean(strings.ReplaceAll(p, `\`, "/"))
}

func isManagedIncludePattern(goos, pattern string, targets ...string) bool {
	norm := normalizeIncludePattern(pattern)
	for _, target := range targets {
		if target == "" {
			continue
		}
		want := normalizeIncludePattern(target)
		if goos == "windows" {
			if strings.EqualFold(norm, want) {
				return true
			}
		} else if norm == want {
			return true
		}
	}
	return false
}

func ensureIncludeForPath(goos, existing, includeLine, incPath string) (string, bool) {
	hadUTF8BOM := strings.HasPrefix(existing, string(utf8BOM))
	norm := normalizeConfigText(existing)
	afterBlocks, strippedBlock := stripAllBlocks(norm)

	wantParsed, ok := parseIncludeLine(includeLine)
	var wantRaw, wantVal string
	if ok && len(wantParsed.tokens) > 0 {
		wantRaw = wantParsed.tokens[0].raw
		wantVal = wantParsed.tokens[0].value
	}

	lines := strings.Split(afterBlocks, "\n")
	foundFirst := false
	modifiedInc := false
	var deleteIndices []int

	for i, line := range lines {
		parsed, ok := parseIncludeLine(line)
		if !ok {
			continue
		}
		var userTokens []string
		var managedTokens []includeToken
		firstManagedPos := -1
		for _, tok := range parsed.tokens {
			if isManagedIncludePattern(goos, tok.value, IncludeRel, incPath, wantVal) {
				if firstManagedPos < 0 {
					firstManagedPos = len(userTokens)
				}
				managedTokens = append(managedTokens, tok)
			} else {
				userTokens = append(userTokens, tok.raw)
			}
		}
		if len(managedTokens) == 0 {
			continue
		}

		if !foundFirst {
			foundFirst = true
			if len(userTokens) == 0 {
				if strings.TrimSpace(line) != includeLine {
					lines[i] = parsed.indent + includeLine
					modifiedInc = true
				}
			} else if len(managedTokens) != 1 || (wantRaw != "" && managedTokens[0].raw != wantRaw) {
				rebuilt := make([]string, 0, len(userTokens)+1)
				rebuilt = append(rebuilt, userTokens[:firstManagedPos]...)
				if wantRaw != "" {
					rebuilt = append(rebuilt, wantRaw)
				}
				rebuilt = append(rebuilt, userTokens[firstManagedPos:]...)
				lines[i] = parsed.indent + "Include " + strings.Join(rebuilt, " ")
				modifiedInc = true
			}
			continue
		}

		modifiedInc = true
		if len(userTokens) > 0 {
			lines[i] = parsed.indent + "Include " + strings.Join(userTokens, " ")
		} else {
			deleteIndices = append(deleteIndices, i)
		}
	}

	if foundFirst {
		if !hadUTF8BOM && !strippedBlock && !modifiedInc {
			return existing, false
		}
		for i := len(deleteIndices) - 1; i >= 0; i-- {
			idx := deleteIndices[i]
			before := strings.TrimRight(strings.Join(lines[:idx], "\n"), "\n")
			after := strings.TrimLeft(strings.Join(lines[idx+1:], "\n"), "\n")
			lines = strings.Split(joinAroundRemoval(before, after), "\n")
		}
		return strings.Join(lines, "\n"), true
	}

	trimmed := strings.TrimLeft(afterBlocks, "\n")
	if trimmed == "" {
		return includeLine + "\n", true
	}
	return includeLine + "\n\n" + strings.TrimRight(trimmed, "\n") + "\n", true
}

// Install atomically installs or updates the managed ssh config at
// IncludePath(path) (~/.ssh/config.d/tunn.conf) and ensures path
// (~/.ssh/config) includes it via IncludeLine, migrating any legacy inline
// managed block. Content is written as UTF-8 without BOM using LF line
// endings when modified; untouched BOM-less configs (including read-only CRLF
// and symlinks) are left untouched. When dialMode is true, binPath is used on
// Windows (defaulting to <CacheDir>/tunn.exe when empty).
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

// InstallSplitWithBackup is like InstallSplit, additionally saving a one-time
// backup of path to path+".tunn.bak" before the first mutation of an existing
// non-empty config file. Invalid/truncated UTF-16 or NUL-byte configs fail
// closed before creating any backup or modifying either file.
func InstallSplitWithBackup(path, relay, port string, relayID, targetID HostIdentity, dialMode bool, binPath string) (changed bool, err error) {
	if dialMode && runtime.GOOS == "windows" && binPath == "" {
		binPath = filepath.Join(env.CacheDir(), "tunn.exe")
	}
	return installSplitWithBackupFor(runtime.GOOS, path, relay, port, relayID, targetID, dialMode, binPath, true)
}

// EnsureSplitWithBackup ensures a managed tunn.conf block and its Include
// directive in path exist without overwriting an existing managed block.
//
//   - If IncludePath(path) already contains a managed block (decoded via
//     decodeConfigBytes, supporting UTF-8, UTF-16LE/BE, and BOMs):
//   - When both IncludePath(path) and path are already clean BOM-less UTF-8
//     and path already includes IncludePath(path), neither file is touched.
//   - Otherwise refreshes IncludePath(path) and path (saving a one-time
//     path+".tunn.bak" before mutating an existing non-empty path),
//     preserving the identities and port recorded in tunn.conf.
//   - If IncludePath(path) does not exist or has no managed block:
//   - Installs the managed block with fallbackRelayID and fallbackTargetID
//     via InstallSplitWithBackup.
//
// Truncated UTF-16 or NUL-byte corruption in either file fails closed before
// any backup or write.
func EnsureSplitWithBackup(path, relay, port string, fallbackRelayID, fallbackTargetID HostIdentity, dialMode bool, binPath string) (changed bool, err error) {
	if dialMode && runtime.GOOS == "windows" && binPath == "" {
		binPath = filepath.Join(env.CacheDir(), "tunn.exe")
	}
	return ensureSplitWithBackupFor(runtime.GOOS, path, relay, port, fallbackRelayID, fallbackTargetID, dialMode, binPath, true)
}

func ensureSplitWithBackupFor(goos, path, relay, port string, fallbackRelayID, fallbackTargetID HostIdentity, dialMode bool, binPath string, backup bool) (changed bool, err error) {
	path = absConfigPath(path)
	incPath := IncludePath(path)

	incBytes, incErr := os.ReadFile(incPath)
	if incErr != nil && !os.IsNotExist(incErr) {
		return false, incErr
	}
	if incErr == nil {
		incDecoded, _, err := decodeConfigBytes(incBytes)
		if err != nil {
			return false, err
		}
		incText := normalizeConfigText(incDecoded)
		if _, hasBlock := extractBlock(incText); hasBlock {
			cfgBytes, cfgErr := os.ReadFile(path)
			if cfgErr != nil && !os.IsNotExist(cfgErr) {
				return false, cfgErr
			}
			if cfgErr == nil {
				cfgDecoded, _, err := decodeConfigBytes(cfgBytes)
				if err != nil {
					return false, err
				}
				if !hasBOM(incBytes) && !hasBOM(cfgBytes) {
					incLine := includeDirectiveFor(goos, path, defaultSSHDir(goos))
					if _, cfgChanged := ensureIncludeForPath(goos, cfgDecoded, incLine, incPath); !cfgChanged {
						return false, nil
					}
				}
			}
			return refreshWithBackupFor(goos, path, relay, binPath, backup)
		}
	}
	return installSplitWithBackupFor(goos, path, relay, port, fallbackRelayID, fallbackTargetID, dialMode, binPath, backup)
}

func backupConfigOnce(path string, orig []byte) error {
	if len(orig) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	bak := path + ".tunn.bak"
	if _, err := os.Stat(bak); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(bak, orig, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func installFor(goos, path, relay, port, identity string, dialMode bool, binPath string) (changed bool, err error) {
	id := HostIdentity{File: identity}
	return installSplitFor(goos, path, relay, port, id, id, dialMode, binPath)
}

func installSplitFor(goos, path, relay, port string, relayID, targetID HostIdentity, dialMode bool, binPath string) (changed bool, err error) {
	return installSplitWithBackupFor(goos, path, relay, port, relayID, targetID, dialMode, binPath, false)
}

func installSplitWithBackupFor(goos, path, relay, port string, relayID, targetID HostIdentity, dialMode bool, binPath string, backup bool) (changed bool, err error) {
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

	// Read and decode configPath BEFORE mutating disk so truncated UTF-16 or
	// binary/NUL configs fail closed without modifying either file or writing
	// a backup.
	b, cfgErr := os.ReadFile(path)
	if cfgErr != nil && !os.IsNotExist(cfgErr) {
		return false, cfgErr
	}
	var decoded string
	var transcoded bool
	var hadBOM bool
	if cfgErr == nil {
		hadBOM = hasBOM(b)
		decoded, transcoded, err = decodeConfigBytes(b)
		if err != nil {
			return false, err
		}
	}

	incLine := includeDirectiveFor(goos, path, defaultSSHDir(goos))
	var nextCfg string
	var cfgChanged bool
	if cfgErr != nil {
		nextCfg = incLine + "\n"
		cfgChanged = true
	} else if hadBOM {
		nextCfg, _ = ensureIncludeForPath(goos, normalizeConfigText(decoded), incLine, incPath)
		cfgChanged = true
	} else {
		nextCfg, cfgChanged = ensureIncludeForPath(goos, decoded, incLine, incPath)
	}

	if cfgChanged && backup && cfgErr == nil && len(b) > 0 {
		if err := backupConfigOnce(path, b); err != nil {
			return false, err
		}
	}

	incChanged := incErr != nil || string(incBytes) != blk
	if incChanged {
		if err := writeAtomic(incPath, []byte(blk)); err != nil {
			return false, err
		}
	}
	if cfgChanged {
		if transcoded {
			fmt.Fprintf(os.Stderr, "tunn.sh: transcoded UTF-16 SSH config %s to UTF-8\n", path)
		}
		if err := writeAtomic(path, []byte(nextCfg)); err != nil {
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
	return removeFor(runtime.GOOS, path)
}

func removeFor(goos, path string) (removed bool, err error) {
	path = absConfigPath(path)
	incPath := IncludePath(path)

	// Read and decode configPath BEFORE mutating disk (including deleting
	// incPath) so truncated UTF-16 or binary/NUL configs fail closed cleanly.
	b, cfgErr := os.ReadFile(path)
	if cfgErr != nil && !os.IsNotExist(cfgErr) {
		return false, cfgErr
	}
	var next string
	var cfgNeedsWrite bool
	var transcoded bool
	if cfgErr == nil {
		var decoded string
		decoded, transcoded, err = decodeConfigBytes(b)
		if err != nil {
			return false, err
		}
		existing := normalizeConfigText(decoded)
		var strippedBlock, strippedInc bool
		next, strippedBlock = stripAllBlocks(existing)
		next, strippedInc = stripIncludeLinesFor(goos, next, incPath)
		cfgNeedsWrite = strippedBlock || strippedInc
	}

	if err := os.Remove(incPath); err == nil {
		removed = true
	} else if !os.IsNotExist(err) {
		return false, err
	}

	if !cfgNeedsWrite {
		return removed, nil
	}
	if transcoded {
		fmt.Fprintf(os.Stderr, "tunn.sh: transcoded UTF-16 SSH config %s to UTF-8\n", path)
	}
	if err := writeAtomic(path, []byte(next)); err != nil {
		return false, err
	}
	return true, nil
}

func findBlockLines(lines []string) (startIdx, endIdx int, ok bool) {
	startIdx = -1
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == BlockStart {
			startIdx = i
			continue
		}
		if startIdx >= 0 && t == BlockEnd {
			return startIdx, i, true
		}
	}
	return -1, -1, false
}

func extractBlock(existing string) (string, bool) {
	lines := strings.Split(existing, "\n")
	startIdx, endIdx, ok := findBlockLines(lines)
	if !ok {
		return "", false
	}
	return strings.Join(lines[startIdx:endIdx+1], "\n"), true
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
	lines := strings.Split(existing, "\n")
	startIdx, endIdx, ok := findBlockLines(lines)
	if !ok {
		return existing, false
	}
	before := strings.TrimRight(strings.Join(lines[:startIdx], "\n"), "\n")
	after := strings.TrimLeft(strings.Join(lines[endIdx+1:], "\n"), "\n")
	return joinAroundRemoval(before, after), true
}

func stripIncludeLines(existing, incPath string) (string, bool) {
	return stripIncludeLinesFor(runtime.GOOS, existing, incPath)
}

func stripIncludeLinesFor(goos, existing, incPath string) (string, bool) {
	lines := strings.Split(existing, "\n")
	removed := false
	var deleteIndices []int
	for i, line := range lines {
		parsed, ok := parseIncludeLine(line)
		if !ok {
			continue
		}
		var kept []string
		matched := false
		for _, tok := range parsed.tokens {
			if isManagedIncludePattern(goos, tok.value, IncludeRel, incPath) {
				matched = true
			} else {
				kept = append(kept, tok.raw)
			}
		}
		if !matched {
			continue
		}
		removed = true
		if len(kept) > 0 {
			lines[i] = parsed.indent + "Include " + strings.Join(kept, " ")
		} else {
			deleteIndices = append(deleteIndices, i)
		}
	}
	if !removed {
		return existing, false
	}
	for i := len(deleteIndices) - 1; i >= 0; i-- {
		idx := deleteIndices[i]
		before := strings.TrimRight(strings.Join(lines[:idx], "\n"), "\n")
		after := strings.TrimLeft(strings.Join(lines[idx+1:], "\n"), "\n")
		lines = strings.Split(joinAroundRemoval(before, after), "\n")
	}
	return strings.Join(lines, "\n"), true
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
	return refreshWithBackupFor(goos, path, relay, binPath, false)
}

func refreshWithBackupFor(goos, path, relay, binPath string, backup bool) (changed bool, err error) {
	path = absConfigPath(path)
	incPath := IncludePath(path)
	incBytes, incErr := os.ReadFile(incPath)
	if incErr != nil && !os.IsNotExist(incErr) {
		return false, incErr
	}
	hasIncFile := incErr == nil
	var incText string
	var incTranscoded bool
	if hasIncFile {
		var incDecoded string
		incDecoded, incTranscoded, err = decodeConfigBytes(incBytes)
		if err != nil {
			return false, err
		}
		incText = normalizeConfigText(incDecoded)
	}

	cfgBytes, cfgErr := os.ReadFile(path)
	if cfgErr != nil && !os.IsNotExist(cfgErr) {
		return false, cfgErr
	}
	var decodedCfg string
	var transcoded bool
	var hadBOM bool
	if cfgErr == nil {
		hadBOM = hasBOM(cfgBytes)
		decodedCfg, transcoded, err = decodeConfigBytes(cfgBytes)
		if err != nil {
			return false, err
		}
	}
	existingCfg := normalizeConfigText(decodedCfg)

	var oldBlock string
	if hasIncFile {
		oldBlock = incText
	} else {
		var ok bool
		oldBlock, ok = extractBlock(existingCfg)
		if !ok {
			return false, nil
		}
	}

	port, relayID, targetID := blockIdentities(oldBlock)
	khLine := knownHostsDirectiveFor(goos, env.DataDir(), defaultSSHDir(goos))
	blk := dialBlockSplitFor(goos, relay, port, relayID, targetID, binPath, khLine)

	incLine := includeDirectiveFor(goos, path, defaultSSHDir(goos))
	var nextCfg string
	var cfgChanged bool
	if cfgErr != nil {
		nextCfg = incLine + "\n"
		cfgChanged = true
	} else if hadBOM {
		nextCfg, _ = ensureIncludeForPath(goos, existingCfg, incLine, incPath)
		cfgChanged = true
	} else {
		nextCfg, cfgChanged = ensureIncludeForPath(goos, decodedCfg, incLine, incPath)
	}

	if cfgChanged && backup && cfgErr == nil && len(cfgBytes) > 0 {
		if err := backupConfigOnce(path, cfgBytes); err != nil {
			return false, err
		}
	}

	incChanged := !hasIncFile || string(incBytes) != blk
	if incChanged {
		if incTranscoded {
			fmt.Fprintf(os.Stderr, "tunn.sh: transcoded UTF-16 SSH config %s to UTF-8\n", incPath)
		}
		if err := writeAtomic(incPath, []byte(blk)); err != nil {
			return false, err
		}
	}
	if cfgChanged {
		if transcoded {
			fmt.Fprintf(os.Stderr, "tunn.sh: transcoded UTF-16 SSH config %s to UTF-8\n", path)
		}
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
		if decoded, _, derr := decodeConfigBytes(b); derr == nil {
			s := normalizeConfigText(decoded)
			if blk, ok := extractBlock(s); ok {
				_, relayID, targetID := blockIdentities(blk)
				if relayID.File != "" {
					return relayID.File, true
				}
				return targetID.File, true
			}
		}
	}
	if b, err := os.ReadFile(configPath); err == nil {
		if decoded, _, derr := decodeConfigBytes(b); derr == nil {
			s := normalizeConfigText(decoded)
			if blk, ok := extractBlock(s); ok {
				_, relayID, targetID := blockIdentities(blk)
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
			dst.File = unescapeSSHTokens(unquoteConfigValue(v))
		} else if v, ok := cutConfigDirective(t, "IdentitiesOnly"); ok {
			if strings.EqualFold(strings.TrimSpace(v), "yes") {
				dst.IdentitiesOnly = true
			}
		} else if v, ok := cutConfigDirective(t, "IdentityAgent"); ok && dst.IdentityAgent == "" {
			dst.IdentityAgent = unescapeSSHTokens(unquoteConfigValue(v))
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
if ($sshDir -match '[^\x00-\x7F]') {
  $incLine = 'Include "' + ($inc -replace '\\', '/') + '"'
}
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
  if (
    ($bytes.Length -ge 3 -and $bytes[0] -eq 0xEF -and $bytes[1] -eq 0xBB -and $bytes[2] -eq 0xBF) -or
    ($bytes.Length -ge 2 -and (($bytes[0] -eq 0xFF -and $bytes[1] -eq 0xFE) -or ($bytes[0] -eq 0xFE -and $bytes[1] -eq 0xFF)))
  ) { $hasBOM = $true }
  $rawOrig = [IO.File]::ReadAllText($cfg)
  $raw = $rawOrig -replace "` + "`r`n" + `", "` + "`n" + `"
  $skip = $false
  foreach ($line in ($raw -split "` + "`n" + `")) {
    if (-not $skip -and $line.Trim() -eq $start) { $skip = $true; $buf.Clear(); [void]$buf.Add($line); continue }
    if ($skip) {
      if ($line.Trim() -eq $end) { $skip = $false; $buf.Clear(); $stripped = $true; continue }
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
if ($cfgExists -and $hasInc -and -not $stripped -and -not $hasBOM) {
  # Already includes tunn.conf cleanly; leave $cfg untouched (preserves symlinks/read-only/CRLF).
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
