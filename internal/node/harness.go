package node

import (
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
	aliases    []string
	cleanTitle func(string) string
}

// harnesses is the ordered registry of supported coding agents. The order
// matches the client's new-tab picker: Claude leads as the default, followed
// by the remaining agents alphabetically by label.
var harnesses = []harness{
	{
		id:      harnessClaude,
		label:   "Claude Code",
		cmd:     "claude",
		aliases: []string{"claude", "claude-code", "claudecode"},
	},
	{
		id:      harnessAntigravity,
		label:   "Antigravity",
		cmd:     "agy",
		aliases: []string{"antigravity", "agy"},
	},
	{
		id:         harnessCodex,
		label:      "Codex",
		cmd:        "codex",
		aliases:    []string{"codex", "codex-cli"},
		cleanTitle: codexThreadTitle,
	},
	{
		id:      harnessOpencode,
		label:   "OpenCode",
		cmd:     "opencode",
		aliases: []string{"opencode", "open-code"},
	},
	{
		id:      harnessPi,
		label:   "Pi",
		cmd:     "pi",
		aliases: []string{"pi", "pi-coding-agent"},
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

// harnessCommand is the shell command a harness name launches in a new tab.
// An empty harness launches nothing (a plain shell); a registered harness
// returns its cmd; any other name is an error (strict allowlist) so a tab is
// never left silently dead.
func harnessCommand(name string) (string, error) {
	if name == "" {
		return "", nil
	}
	if h := harnessByName(name); h != nil {
		return h.cmd, nil
	}
	return "", fmt.Errorf("unknown harness %q", name)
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

// availableHarnesses returns the registered harnesses whose launcher binary is
// installed on PATH, in registry order.
func availableHarnesses() []HarnessInfo {
	var out []HarnessInfo
	for _, h := range harnesses {
		if _, err := lookPath(h.cmd); err == nil {
			out = append(out, HarnessInfo{ID: h.id, Label: h.label})
		}
	}
	return out
}
