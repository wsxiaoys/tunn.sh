package muxer

import (
	"path/filepath"
	"regexp"
	"strings"
)

// tabLabelInput carries the raw naming signals a muxer has for one attach unit
// (tab, pane, window, or block). resolveTabTitle turns these signals into a
// single-line human label using one uniform priority chain across all muxers:
//
//  1. Explicit user-given unit name (ExplicitName)
//  2. Cleaned meaningful OSC 7501 status title (StatusTitle)
//  3. Cleaned meaningful dynamic terminal OSC title (TerminalTitle, unless stale)
//  4. Explicit container name (GroupName: renamed tab / window)
//  5. Structured process/agent identity (registered harness label > non-shell
//     agent/foreground process > shell process), skipped when
//     SkipProcessFallback is set (e.g. herdr's bare tab place convention)
//  6. Muxer fallback (Fallback: tab place, "shell", "Tab #1", or opaque ID)
//
// An optional Suffix (e.g. herdr's " · 2" for multi-pane tabs) is appended
// after the winning base label is chosen.
type tabLabelInput struct {
	ExplicitName string
	StatusTitle  string
	GroupName    string

	TerminalTitle      string
	TerminalTitleStale bool

	Agent        string
	DisplayAgent string
	Foreground   string
	Shell        string

	Cwd            string
	AltCwd         string
	WorkspaceLabel string
	HomeDir        string

	SkipProcessFallback bool
	Fallback            string
	Suffix              string
}

var (
	// A shell's "user@host:" prefix on a terminal title.
	shellPrefixRE = regexp.MustCompile(`^[^:@\s]+@[^:@\s]+:`)
	// Pi / herdr agent glyph and optional status spinner ("π ⠋").
	agentChromeRE = regexp.MustCompile(`^π\s*[^\p{L}\p{N}\s]?\s*`)
	// Leading Braille spinner frames (U+2800..U+28FF) and agent status glyphs
	// (e.g. Claude Code's "✳", "⠐") emitted ahead of an OSC title.
	spinnerPrefixRE = regexp.MustCompile(`^(?:[\x{2800}-\x{28ff}✳✶✻✽✢●◐◓◑◒]+(?:\s+|$))+`)
	// A title that is a path ("/…", "~/…", "C:\…") rather than a name.
	pathTitleRE = regexp.MustCompile(`^(?:~$|~[\\/]|/|[A-Za-z]:[\\/])`)
	// A title that is the home folder written out ("~").
	homeTitleRE = regexp.MustCompile(`^~[\\/]?$`)
	// A run of letters and numbers.
	wordRE = regexp.MustCompile(`[\p{L}\p{N}]+`)
)

// knownShells lists standard interactive shell program names so Tier 4 ranks
// coding agents and foreground tools above a plain shell, and Tier 2 filters
// out bare shell command lines and stale shell-owned OSC titles.
var knownShells = map[string]bool{
	"sh":   true,
	"bash": true,
	"zsh":  true,
	"fish": true,
	"dash": true,
	"ash":  true,
	"ksh":  true,
	"csh":  true,
	"tcsh": true,
	"nu":   true,
	"pwsh": true,
}

// isShellName reports whether name refers to a standard shell executable
// (tolerating a login-shell leading '-' and directory prefixes).
func isShellName(name string) bool {
	prog := strings.ToLower(strings.TrimPrefix(ProgramName(strings.TrimPrefix(strings.TrimSpace(name), "-")), "-"))
	return knownShells[prog]
}

// workspaceLabelForDir turns a cleaned working directory path into a concise
// human workspace label: "~" for homeDir, "/" for root, and the folder
// basename otherwise.
func workspaceLabelForDir(cleanDir, home string) string {
	if cleanDir == "" {
		return ""
	}
	cleanDir = filepath.Clean(cleanDir)
	if home != "" && cleanDir == filepath.Clean(home) {
		return "~"
	}
	return filepath.Base(cleanDir)
}

// normalizeTabLabel takes the first non-blank line and collapses runs of
// whitespace without truncating the title.
func normalizeTabLabel(text string) string {
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if p := strings.Join(strings.Fields(part), " "); p != "" {
			return p
		}
	}
	return ""
}

// resolveTabTitle resolves one attach unit's display title from its raw muxer
// signals without ever returning an empty string when a fallback is provided.
func resolveTabTitle(in tabLabelInput) string {
	base := normalizeTabLabel(in.ExplicitName)
	if base == "" {
		base = cleanStatusTitle(in)
	}
	if base == "" {
		base = cleanTerminalTitle(in)
	}
	if base == "" {
		base = normalizeTabLabel(in.GroupName)
	}
	if base == "" && !in.SkipProcessFallback {
		base = resolveProcessLabel(in)
	}
	if base == "" {
		base = normalizeTabLabel(in.Fallback)
	}
	if base != "" && in.Suffix != "" {
		base += in.Suffix
	}
	return base
}

// resolveTabApp returns the canonical registered coding-agent harness ID or
// explicit non-shell program name for a tab, or "" for a plain shell or
// regular command.
func resolveTabApp(in tabLabelInput) string {
	for _, candidate := range []string{in.Agent, in.Foreground, in.Shell} {
		if h := normalizeHarness(candidate); h != "" {
			return h
		}
	}
	if a := displayHarness(in.Agent); a != "" && !isShellName(a) {
		return a
	}
	return ""
}

// cleanStatusTitle cleans an OSC 7501 program_status title using the same
// chrome stripping and noise filters as cleanTerminalTitle.
func cleanStatusTitle(in tabLabelInput) string {
	return cleanDynamicTitle(in.StatusTitle, in)
}

// cleanTerminalTitle cleans a dynamic terminal OSC title and rejects titles
// that carry no task name beyond what the workspace, agent, or shell already
// says (stale shell titles, user@host prefixes, spinners, home/cwd paths,
// bare command lines, or generic agent+folder titles).
func cleanTerminalTitle(in tabLabelInput) string {
	if in.TerminalTitleStale {
		return ""
	}
	return cleanDynamicTitle(in.TerminalTitle, in)
}

func cleanDynamicTitle(rawTitle string, in tabLabelInput) string {
	raw := normalizeTabLabel(rawTitle)
	if raw == "" {
		return ""
	}

	canonicalAgent := firstNonEmpty(
		normalizeHarness(in.Agent),
		normalizeHarness(in.Foreground),
		normalizeHarness(in.Shell),
	)
	agentHint := firstNonEmpty(canonicalAgent, displayHarness(in.Agent))

	title := strings.TrimSpace(stripTerminalTitleChrome(raw, agentHint))
	if title == "" || isHomeTitlePath(title, in.HomeDir) {
		return ""
	}

	title = stripFolderSuffix(title, in)
	title = strings.TrimSpace(title)
	if title == "" || isHomeTitlePath(title, in.HomeDir) {
		return ""
	}

	title = shortPathTitle(title)
	if title == "" || isHomeTitlePath(title, in.HomeDir) {
		return ""
	}
	if isFolderTitle(title, in) || isCommandLineTitle(title, agentHint, in) || isGenericTitle(title, agentHint, in) {
		return ""
	}
	return normalizeTabLabel(title)
}

// stripTerminalTitleChrome removes a shell's user@host: prefix, leading
// spinner / status glyphs (Braille frames, Claude sparkles, Pi/herdr "π ⠋"),
// and any harness-specific chrome (such as Codex's trailing " | <folder>").
func stripTerminalTitleChrome(title, agent string) string {
	s := strings.TrimSpace(shellPrefixRE.ReplaceAllString(title, ""))
	if agent != "" || strings.HasPrefix(s, "π ") || strings.HasPrefix(s, "π\t") {
		s = strings.TrimSpace(agentChromeRE.ReplaceAllString(s, ""))
	}
	s = strings.TrimSpace(spinnerPrefixRE.ReplaceAllString(s, ""))
	if agent != "" {
		s = strings.TrimSpace(cleanHarnessTitle(s, agent))
	}
	return s
}

// stripFolderSuffix drops a trailing " | <folder>" or " - <folder>" when
// <folder> restates the unit's current directory or workspace label.
func stripFolderSuffix(title string, in tabLabelInput) string {
	folders := contextFolders(in)
	if len(folders) == 0 {
		return title
	}
	for _, sep := range []string{" | ", " - "} {
		at := strings.LastIndex(title, sep)
		if at <= 0 {
			continue
		}
		prefix := strings.TrimSpace(title[:at])
		suffix := strings.TrimSpace(title[at+len(sep):])
		if prefix == "" || suffix == "" {
			continue
		}
		for _, f := range folders {
			if suffix == f {
				return prefix
			}
		}
	}
	return title
}

func contextFolders(in tabLabelInput) []string {
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || name == "~" || name == "/" {
			return
		}
		for _, existing := range out {
			if existing == name {
				return
			}
		}
		out = append(out, name)
	}
	for _, path := range []string{in.Cwd, in.AltCwd} {
		if path != "" {
			add(folderName(path))
		}
	}
	if in.WorkspaceLabel != "" {
		add(in.WorkspaceLabel)
	}
	return out
}

// shortPathTitle shows a path title as its last folder ("/work/api" is "api");
// any other title is left alone.
func shortPathTitle(title string) string {
	t := strings.TrimSpace(title)
	if pathTitleRE.MatchString(t) {
		return folderName(t)
	}
	return title
}

// folderName is a path's last folder, split on either platform's separator.
func folderName(path string) string {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return path
	}
	return parts[len(parts)-1]
}

// isHomeTitle reports whether a title is a bare home folder ("~"), which names
// no project.
func isHomeTitle(title string) bool {
	return homeTitleRE.MatchString(strings.TrimSpace(title))
}

// isHomeTitlePath reports whether title names the home directory, either as
// "~" or as the explicit homeDir path.
func isHomeTitlePath(title, home string) bool {
	t := strings.TrimSpace(title)
	if isHomeTitle(t) {
		return true
	}
	if home != "" && filepath.IsAbs(t) && filepath.Clean(t) == filepath.Clean(home) {
		return true
	}
	return false
}

// isFolderTitle reports whether a title merely restates the unit's folder or
// workspace name.
func isFolderTitle(title string, in tabLabelInput) bool {
	for _, f := range contextFolders(in) {
		if title == f {
			return true
		}
	}
	return false
}

// commandLine reports whether a title is the agent's own command line: its
// first word is the agent, or a path to it.
func commandLine(text, agent string) bool {
	if agent == "" {
		return false
	}
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	first := strings.TrimPrefix(fields[0], "-")
	return first == agent || strings.HasSuffix(first, "/"+agent)
}

// isCommandLineTitle reports whether title is only the agent's own command
// line, a bare shell invocation, or a bare process name matching Foreground.
func isCommandLineTitle(title, agent string, in tabLabelInput) bool {
	if agent != "" {
		if commandLine(title, agent) {
			return true
		}
		if h := harnessByName(normalizeHarness(agent)); h != nil {
			if commandLine(title, h.cmd) {
				return true
			}
			for _, alias := range h.aliases {
				if commandLine(title, alias) {
					return true
				}
			}
		}
	}
	fields := strings.Fields(title)
	if len(fields) == 1 {
		tok := strings.TrimPrefix(fields[0], "-")
		if isShellName(tok) {
			return true
		}
		prog := strings.TrimPrefix(ProgramName(tok), "-")
		if fg := strings.TrimPrefix(ProgramName(strings.TrimPrefix(strings.TrimSpace(in.Foreground), "-")), "-"); fg != "" && strings.EqualFold(prog, fg) {
			return true
		}
		if sh := strings.TrimPrefix(ProgramName(strings.TrimPrefix(strings.TrimSpace(in.Shell), "-")), "-"); sh != "" && strings.EqualFold(prog, sh) {
			return true
		}
	}
	return false
}

// isGenericTitle reports whether a title is made only of words already stated
// by the unit's agent identity and folder/workspace context (e.g. "π",
// "π - tunn.sh", "Claude Code").
func isGenericTitle(title, agent string, in tabLabelInput) bool {
	named := words(title)
	if len(named) == 0 {
		return true
	}
	said := map[string]bool{}
	addWords := func(s string) {
		for _, w := range words(s) {
			said[w] = true
		}
	}
	addWords(agent)
	addWords(in.Agent)
	addWords(in.DisplayAgent)
	if h := harnessByName(normalizeHarness(agent)); h != nil {
		addWords(h.id)
		addWords(h.label)
		addWords(h.cmd)
		for _, alias := range h.aliases {
			addWords(alias)
		}
	}
	for _, f := range contextFolders(in) {
		addWords(f)
	}
	for _, w := range named {
		if !said[w] {
			return false
		}
	}
	return true
}

// resolveProcessLabel derives a human label from structured agent and process
// metadata: canonical registered harness label first, then non-shell agent,
// then non-shell foreground process, then shell process.
func resolveProcessLabel(in tabLabelInput) string {
	for _, candidate := range []string{in.Agent, in.Foreground, in.Shell} {
		if lbl := harnessDisplayLabel(candidate); lbl != "" {
			return lbl
		}
	}
	if a := normalizeTabLabel(in.Agent); a != "" && !isShellName(a) {
		return a
	}
	if fg := normalizeTabLabel(in.Foreground); fg != "" && !isShellName(fg) {
		return fg
	}
	for _, candidate := range []string{in.Foreground, in.Shell, in.Agent} {
		if p := normalizeTabLabel(candidate); p != "" {
			return p
		}
	}
	return ""
}

// words is a text's letters and numbers, lower-cased.
func words(text string) []string {
	return wordRE.FindAllString(strings.ToLower(text), -1)
}
