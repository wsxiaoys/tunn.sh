// Package skill is the agent skill tunn.sh installs: the markdown a coding
// agent reads to reach the machines in a room. The server embeds it and
// serves it to any room member (`ssh tunn.sh skill | sh`); a node receives
// the same content in its welcome, so this package is the one source of
// truth. It is the skill counterpart of internal/sshconfig.
package skill

import (
	_ "embed"
	"strings"
)

//go:embed SKILL.md
var markdown string

// Markdown returns the agent skill for a room.
func Markdown(room string) string {
	return strings.ReplaceAll(markdown, "{{room}}", room)
}

// snippetDelim ends the heredoc that carries the skill body. It is quoted
// (<<'TUNN_SKILL') so the shell writes the markdown verbatim — no `$` or
// backtick expansion — and it must never appear as a line in SKILL.md.
const snippetDelim = "TUNN_SKILL"

// Snippet is a self-contained POSIX sh program that installs the room's agent
// skill: it writes ~/.agents/skills/tunn/SKILL.md and links it into each
// coding agent that is actually installed (~/.claude, ~/.config/opencode),
// preferring a symlink and falling back to a copy — the same rules as the
// node's Go writer (internal/node). It needs no tunn binary: the caller pipes
// it to its own shell (`ssh tunn.sh skill | sh`). It is idempotent.
func Snippet(room string) string {
	return `#!/bin/sh
# tunn.sh agent-skill installer — pipe me to sh:  ssh tunn.sh skill | sh
set -eu
main="$HOME/.agents/skills/tunn"
mkdir -p "$main"
tmp="$main/SKILL.md.tmp.$$"
trap 'rm -f "$tmp"' EXIT
cat > "$tmp" <<'` + snippetDelim + `'
` + Markdown(room) + snippetDelim + `
mv "$tmp" "$main/SKILL.md"
# Link the skill into each coding agent that is actually installed (its config
# dir exists); an absent agent's home is left alone. A symlink keeps the two in
# step; where symlinks are unavailable a copy stands in.
for spec in ".claude:../../.agents/skills/tunn" ".config/opencode:../../../.agents/skills/tunn"; do
  agent=${spec%%:*}
  rel=${spec#*:}
  [ -d "$HOME/$agent" ] || continue
  mkdir -p "$HOME/$agent/skills"
  dir="$HOME/$agent/skills/tunn"
  rm -rf "$dir"
  ln -s "$rel" "$dir" 2>/dev/null || { mkdir -p "$dir"; cp "$main/SKILL.md" "$dir/SKILL.md"; }
done
echo "tunn.sh: installed the agent skill in $main" >&2
`
}
