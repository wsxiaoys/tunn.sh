package muxer

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

// Canonical coding-agent harness IDs as they appear on TermState.Harnesses
// and tab-launch requests.
const (
	harnessClaude      = "claude"
	harnessCodex       = "codex"
	harnessOpencode    = "opencode"
	harnessPi          = "pi"
	harnessAntigravity = "antigravity"
)

// HarnessInfo is one launchable coding agent advertised on TermState.Harnesses.
// ID is the canonical wire name (accepted by `tab new`); Label is the human
// display name for clients.
type HarnessInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// harness is one entry in the launch and title-cleaning table.
type harness struct {
	id         string
	label      string
	cmd        string
	promptFlag string
	aliases    []string
	cleanTitle func(string) string
}

// harnesses is the ordered registry of supported coding agents. The order
// matches the client's new-tab picker: Claude leads as the default, followed
// by the remaining agents alphabetically by label.
var harnesses = []harness{
	{
		id:         harnessClaude,
		label:      "Claude Code",
		cmd:        "claude",
		promptFlag: "--",
		aliases:    []string{"claude", "claude-code", "claudecode"},
	},
	{
		id:         harnessAntigravity,
		label:      "Antigravity",
		cmd:        "agy",
		promptFlag: "--prompt-interactive",
		aliases:    []string{"antigravity", "agy"},
	},
	{
		id:         harnessCodex,
		label:      "Codex",
		cmd:        "codex",
		promptFlag: "--",
		aliases:    []string{"codex", "codex-cli"},
		cleanTitle: codexThreadTitle,
	},
	{
		id:         harnessOpencode,
		label:      "OpenCode",
		cmd:        "opencode",
		promptFlag: "--prompt",
		aliases:    []string{"opencode", "open-code"},
	},
	{
		id:         harnessPi,
		label:      "Pi",
		cmd:        "pi",
		promptFlag: "--",
		aliases:    []string{"pi", "pi-coding-agent"},
	},
}

// codexThreadTitle drops the folder Codex appends after its thread title
// ("Respond to greeting | api"): the row already says where the pane is, in
// full, so only the thread stays. A title that is only the place is left alone.
func codexThreadTitle(title string) string {
	at := strings.LastIndex(title, " | ")
	if at > 0 && strings.TrimSpace(title[:at]) != "" {
		return title[:at]
	}
	return title
}

// lookPath resolves a binary on PATH; replaced in tests.
var lookPath = exec.LookPath

// harnessByName returns the registered harness whose canonical id equals
// name, or nil when name is not registered.
func harnessByName(name string) *harness {
	for i := range harnesses {
		if harnesses[i].id == name {
			return &harnesses[i]
		}
	}
	return nil
}

// harnessDisplayLabel returns the canonical human display label ("Claude Code",
// "Antigravity", "Codex", "OpenCode", "Pi") for a known harness name or alias,
// or "" when name is not a registered harness.
func harnessDisplayLabel(name string) string {
	if h := harnessByName(normalizeHarness(name)); h != nil {
		return h.label
	}
	return ""
}

// harnessCommand builds the argv a harness name (with optional initial prompt)
// launches in a new tab. An empty harness launches nothing (a plain shell) and
// rejects a non-empty prompt; a registered harness returns [cmd] or its
// interactive initial-prompt argv; any other name is an error (strict
// allowlist) so a tab is never left silently dead.
func harnessCommand(name, prompt string) ([]string, error) {
	if strings.ContainsRune(prompt, '\x00') {
		return nil, errors.New("prompt must not contain NUL bytes")
	}
	p := strings.TrimSpace(prompt)
	if name == "" {
		if p != "" {
			return nil, errors.New("prompt requires a coding agent harness")
		}
		return nil, nil
	}
	h := harnessByName(name)
	if h == nil {
		return nil, fmt.Errorf("unknown harness %q", name)
	}
	if p == "" {
		return []string{h.cmd}, nil
	}
	if h.promptFlag == "--" {
		return []string{h.cmd, "--", p}, nil
	}
	// Bind value-taking flags (--prompt, --prompt-interactive) via `=` so
	// prompts starting with `-` (e.g. markdown bullets or `--help`) are never
	// mistaken for separate CLI options by yargs/argparse/clap/flag parsers.
	return []string{h.cmd, h.promptFlag + "=" + p}, nil
}

type shellDialect int

const (
	shellDialectUnknown shellDialect = iota
	shellDialectPOSIX
	shellDialectPowerShell
	shellDialectCmd
)

// classifyShell maps a shell path or command string (e.g. "/bin/zsh",
// "C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe",
// `"C:\Program Files\PowerShell\7\pwsh.exe" -NoLogo`, "cmd.exe") to its
// quoting dialect.
func classifyShell(shell string) shellDialect {
	exe := shellExecutable(shell)
	if exe == "" {
		return shellDialectUnknown
	}
	if idx := strings.LastIndexAny(exe, `/\`); idx >= 0 {
		exe = exe[idx+1:]
	}
	base := strings.TrimSuffix(strings.ToLower(exe), ".exe")
	switch base {
	case "powershell", "pwsh":
		return shellDialectPowerShell
	case "sh", "bash", "zsh", "dash", "ash", "ksh", "mksh", "pdksh":
		return shellDialectPOSIX
	case "cmd":
		return shellDialectCmd
	default:
		return shellDialectUnknown
	}
}

func shellExecutable(shell string) string {
	s := strings.TrimSpace(shell)
	if s == "" {
		return ""
	}
	if s[0] == '"' || s[0] == '\'' {
		q := s[0]
		if end := strings.IndexByte(s[1:], q); end >= 0 {
			return strings.TrimSpace(s[1 : 1+end])
		}
		return strings.TrimSpace(s[1:])
	}
	// Preserve unquoted Windows paths with spaces like
	// `C:\Program Files\PowerShell\7\pwsh.exe -NoLogo`.
	lower := strings.ToLower(s)
	if idx := strings.Index(lower, ".exe"); idx >= 0 {
		end := idx + len(".exe")
		if end == len(s) || s[end] == ' ' || s[end] == '\t' {
			return s[:end]
		}
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// shellJoinFor joins argv into a command line for the target pane's shell
// (used by muxers like herdr whose `pane run` accepts a command string rather
// than an argv array). It uses POSIX single-quote escaping only for POSIX
// shells, PowerShell single-quote doubling (including Unicode smart single
// quotes) only for powershell/pwsh, and fails closed on unsafe metacharacters
// for cmd.exe or unknown shells rather than emitting wrong-shell quoting.
func shellJoinFor(argv []string, shell string) (string, error) {
	if len(argv) == 0 {
		return "", nil
	}
	for _, w := range argv {
		if strings.ContainsRune(w, '\x00') {
			return "", errors.New("shell argument must not contain NUL bytes")
		}
	}
	switch classifyShell(shell) {
	case shellDialectPOSIX:
		return shellJoinPOSIX(argv), nil
	case shellDialectPowerShell:
		return shellJoinPowerShell(argv), nil
	case shellDialectCmd:
		return shellJoinCmd(argv, shell)
	default:
		// Unknown shell: allow strictly bare safe words (e.g. launching a bare
		// harness like ["claude"] with no prompt), but fail closed on any word
		// requiring quoting or containing whitespace/metacharacters.
		for _, w := range argv {
			if !cmdBareWordSafe(w) {
				return "", fmt.Errorf("cannot safely quote command for unknown shell %q", shell)
			}
		}
		return strings.Join(argv, " "), nil
	}
}

func shellJoinPOSIX(argv []string) string {
	parts := make([]string, len(argv))
	for i, w := range argv {
		if shellWordSafe(w) {
			parts[i] = w
		} else {
			parts[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
	}
	return strings.Join(parts, " ")
}

// psSingleQuoteReplacer doubles every character PowerShell's lexer treats as a
// single-quoted string delimiter: ASCII apostrophe plus U+2018..U+201B.
var psSingleQuoteReplacer = strings.NewReplacer(
	"'", "''",
	"\u2018", "\u2018\u2018",
	"\u2019", "\u2019\u2019",
	"\u201a", "\u201a\u201a",
	"\u201b", "\u201b\u201b",
)

func psSingleQuote(s string) string {
	return "'" + psSingleQuoteReplacer.Replace(s) + "'"
}

func shellJoinPowerShell(argv []string) string {
	parts := make([]string, len(argv))
	for i, w := range argv {
		if i == 0 {
			if psBareCommandSafe(w) {
				parts[i] = w
			} else {
				parts[i] = "& " + psSingleQuote(w)
			}
			continue
		}
		if psArgSafe(w) {
			parts[i] = w
		} else {
			parts[i] = psSingleQuote(w)
		}
	}
	return strings.Join(parts, " ")
}

func psBareCommandSafe(w string) bool {
	if len(w) == 0 || w[0] == '-' {
		return false
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '.', '-':
			continue
		default:
			return false
		}
	}
	return true
}

func psArgSafe(w string) bool {
	// Quote any leading `-` argument (`--`, `--prompt=...`) so PowerShell never
	// swallows `--` or splits comma/operator expressions when invoking `.ps1`
	// wrappers (e.g. npm-installed claude.ps1/opencode.ps1).
	if len(w) == 0 || w[0] == '-' {
		return false
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '.', '/', '-':
			continue
		default:
			return false
		}
	}
	return true
}

// shellJoinCmd joins argv for Windows cmd.exe, failing closed on any cmd.exe
// metacharacter (&|<>^%!"\), newline, or control character so user prompts can
// never break out of quotes or expand environment variables.
func shellJoinCmd(argv []string, shell string) (string, error) {
	parts := make([]string, len(argv))
	for i, w := range argv {
		if cmdBareWordSafe(w) {
			parts[i] = w
			continue
		}
		if i == 0 || !cmdQuotedWordSafe(w) {
			return "", fmt.Errorf("cannot safely quote command for %s: argument contains unsupported shell metacharacters", shell)
		}
		parts[i] = `"` + w + `"`
	}
	return strings.Join(parts, " "), nil
}

func cmdBareWordSafe(w string) bool {
	if len(w) == 0 {
		return false
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '.', ':', '/', '=', '-':
			continue
		default:
			return false
		}
	}
	return true
}

func cmdQuotedWordSafe(w string) bool {
	for i := 0; i < len(w); i++ {
		c := w[i]
		if c < 0x20 || c == 0x7f {
			return false
		}
		switch c {
		case '&', '|', '<', '>', '^', '%', '!', '"', '\\':
			return false
		}
	}
	return true
}

func shellWordSafe(w string) bool {
	if len(w) == 0 {
		return false
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '@', '%', '+', '=', ':', ',', '.', '/', '-':
			continue
		default:
			return false
		}
	}
	return true
}

// normalizeHarness maps a muxer-reported agent label to our canonical harness
// vocabulary, or "" when unknown.
func normalizeHarness(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return ""
	}
	for i := range harnesses {
		if s == harnesses[i].id || slices.Contains(harnesses[i].aliases, s) {
			return harnesses[i].id
		}
	}
	return ""
}

// displayHarness maps a muxer-reported agent label to its canonical harness
// name when registered, or passes through the lowercased trimmed label.
func displayHarness(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return ""
	}
	if h := normalizeHarness(s); h != "" {
		return h
	}
	return s
}

// cleanHarnessTitle applies a registered harness's title cleanup, leaving
// titles for unregistered or empty agents untouched.
func cleanHarnessTitle(title, agent string) string {
	if h := harnessByName(normalizeHarness(agent)); h != nil && h.cleanTitle != nil {
		return h.cleanTitle(title)
	}
	return title
}

// CanonicalHarnesses returns the full ordered registry of supported coding
// agents, independent of which launcher binaries are installed on PATH.
func CanonicalHarnesses() []HarnessInfo {
	out := make([]HarnessInfo, len(harnesses))
	for i, h := range harnesses {
		out[i] = HarnessInfo{ID: h.id, Label: h.label}
	}
	return out
}

// AvailableHarnesses returns the registered harnesses whose launcher binary is
// installed on PATH, in registry order.
func AvailableHarnesses() []HarnessInfo {
	var out []HarnessInfo
	for _, h := range harnesses {
		if _, err := lookPath(h.cmd); err == nil {
			out = append(out, HarnessInfo{ID: h.id, Label: h.label})
		}
	}
	return out
}
