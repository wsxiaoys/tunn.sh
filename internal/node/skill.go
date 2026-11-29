package node

import "tunn.sh/internal/skill"

// installSkill writes the room's agent skill to the shared cross-agent
// location (~/.agents/skills/tunn/SKILL.md) and refreshes per-agent links
// where those agents are installed. The content comes from the server in the
// welcome (M12), so the client no longer embeds it. The shared atomic
// installer lives in package skill (it is also used by the caller's `sync`
// agent); this is the thin node-side wrapper it delegates to.
func installSkill(content string) error {
	return skill.Install(content)
}
