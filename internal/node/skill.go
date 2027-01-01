package node

import "tunn.sh/internal/skill"

// installSkill validates room (and node when non-empty) and writes the locally
// embedded agent skill to the shared cross-agent location
// (~/.agents/skills/tunn/SKILL.md) and refreshes per-agent links where those
// agents are installed. The shared validator and atomic installer live in
// package skill (also used by the caller's `sync` agent); this is the thin
// node-side wrapper it delegates to.
func installSkill(room, node string) error {
	return skill.InstallRoom(room, node)
}
