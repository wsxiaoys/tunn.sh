package node

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Canonical coding-agent harness IDs as they appear on TermState / Tab,
// conversation replies, and tab-launch requests.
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

// Harness is a coding agent the node knows how to detect, launch, clean titles
// for, bind to a session, and read transcripts from. One implementation
// collects everything tunn.sh knows about that agent.
type Harness interface {
	Name() string
	Label() string
	LaunchCmd() string
	MatchesAlias(alias string) bool
	MatchesProc(exe string, argv []string) bool
	CleanTitle(title string) string
	ResolveSession(ctx context.Context, home string, p paneProc) (transcript, resolveOutcome)
	ReadTranscript(ctx context.Context, tr transcript, cursor, sessionID string) (msgs []convMessage, model, nextCursor string, reset, ok bool)
}

// jsonlHarness is implemented by harnesses whose transcripts are line-delimited
// JSON files parsed one record at a time.
type jsonlHarness interface {
	parseLine(line string) (convMessage, string, bool)
}

// harnesses is the ordered registry of supported coding agents. The order
// matches the client's new-tab picker: Claude leads as the default, followed
// by the remaining agents alphabetically by label.
var harnesses = []Harness{
	claudeHarness{},
	antigravityHarness{},
	codexHarness{},
	opencodeHarness{},
	piHarness{},
}

// lookPath resolves a binary on PATH; replaced in tests.
var lookPath = exec.LookPath

// harnessByName returns the registered Harness whose canonical Name equals
// name, or nil when name is not registered.
func harnessByName(name string) Harness {
	for _, h := range harnesses {
		if h.Name() == name {
			return h
		}
	}
	return nil
}

// harnessCommand is the shell command a harness name launches in a new tab.
// An empty harness launches nothing (a plain shell); a registered harness
// returns its LaunchCmd; any other name is an error (strict allowlist) so a
// tab is never left silently dead.
func harnessCommand(harness string) (string, error) {
	if harness == "" {
		return "", nil
	}
	if h := harnessByName(harness); h != nil {
		return h.LaunchCmd(), nil
	}
	return "", fmt.Errorf("unknown harness %q", harness)
}

// normalizeHarness maps a muxer-reported agent label to our canonical harness
// vocabulary, or "" when unknown.
func normalizeHarness(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return ""
	}
	for _, h := range harnesses {
		if s == h.Name() || h.MatchesAlias(s) {
			return h.Name()
		}
	}
	return ""
}

// displayHarness maps a muxer-reported agent label to its canonical harness
// name when registered, or passes through the lowercased trimmed label for
// read-only display (e.g. an unknown OSC 7501 app name).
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

// classifyProc names the coding agent a process is, from its executable or
// its command line. An executable basename match takes precedence over argv
// so a harness invoked with another harness's name as an argument still
// classifies as itself. Unknown processes classify as "".
func classifyProc(exe string, argv []string) string {
	if exeBase := base(exe); exeBase != "" {
		for _, h := range harnesses {
			if exeBase == h.LaunchCmd() {
				return h.Name()
			}
		}
	}
	for _, h := range harnesses {
		if h.MatchesProc(exe, argv) {
			return h.Name()
		}
	}
	return ""
}

// cleanHarnessTitle applies a registered harness's title cleanup, leaving
// titles for unregistered or empty agents untouched.
func cleanHarnessTitle(title, agent string) string {
	if h := harnessByName(normalizeHarness(agent)); h != nil {
		return h.CleanTitle(title)
	}
	return title
}

// availableHarnesses returns the registered harnesses whose launcher binary is
// installed on PATH, in registry order.
func availableHarnesses() []HarnessInfo {
	var out []HarnessInfo
	for _, h := range harnesses {
		if _, err := lookPath(h.LaunchCmd()); err == nil {
			out = append(out, HarnessInfo{ID: h.Name(), Label: h.Label()})
		}
	}
	return out
}

// matchesProcTokens reports whether a process's executable basename, any argv
// token's basename, or any lowercased argv substring matches the harness's
// binary name or node-wrapped package markers.
func matchesProcTokens(exe string, argv []string, bin string, pkgMarkers ...string) bool {
	if base(exe) == bin {
		return true
	}
	for _, a := range argv {
		if base(a) == bin {
			return true
		}
	}
	for _, a := range argv {
		l := strings.ToLower(a)
		for _, m := range pkgMarkers {
			if strings.Contains(l, m) {
				return true
			}
		}
	}
	return false
}

// readJSONLTranscript reads a line-delimited JSON transcript file from an
// opaque byte-offset cursor, applying line parsing, magic-tag stripping,
// message coalescing, and reset bounding.
func readJSONLTranscript(tr transcript, cursor, sessionID string, parseLine func(string) (convMessage, string, bool)) (msgs []convMessage, model, newCursor string, reset, ok bool) {
	info, err := convStat(tr.path)
	if err != nil {
		return nil, "", cursor, false, false
	}
	size := info.Size()
	off := int64(0)
	if n, err := strconv.ParseInt(cursor, 10, 64); err == nil && n > 0 {
		off = n
	}
	reset = off == 0 || off > size || (sessionID != "" && sessionID != tr.sessionID)
	if reset {
		off = 0
		if size > convByteLimit {
			off = size - convByteLimit
		}
	}
	data, err := readRange(tr.path, off, size)
	if err != nil {
		return nil, "", cursor, false, false
	}
	// Only complete lines count: a trailing partial line is left for the
	// next read, and a tail read's leading partial line is dropped.
	if reset && off > 0 {
		if i := indexByte(data, '\n'); i >= 0 {
			off += int64(i + 1)
			data = data[i+1:]
		}
	}
	consumed := data
	if i := lastIndexByte(data, '\n'); i >= 0 {
		consumed = data[:i+1]
	} else {
		consumed = nil
	}
	msgs, model = parseJSONL(consumed, parseLine)
	if reset {
		msgs = boundMessages(msgs)
	}
	return msgs, model, strconv.FormatInt(off+int64(len(consumed)), 10), reset, true
}
