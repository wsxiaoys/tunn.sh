---
schedule: "0 4 * * *"
enabled: true
description: Prune stale git worktrees for done or abandoned tasks across online nodes
---

# Cron: cleanup

Periodically reclaim disk space across online nodes in the `tunn.sh` room:

1. List tasks and identify those with status `done` or `abandoned`:
   ```sh
   fct list --json
   ```
2. Discover online nodes:
   ```sh
   ssh tunn.sh info
   ```
3. On each online node, list existing `fct` worktrees:
   ```sh
   ssh <node>.tunn 'sh -c '\''for d in "$HOME"/fct/projects/*.worktrees/*; do if [ -d "$d" ]; then printf "%s\n" "$d"; fi; done'\'''
   ```
4. For each worktree whose task is `done` or `abandoned`, remove it and prune stale git metadata:
   ```sh
   ssh <node>.tunn 'git -C "$HOME"/fct/projects/<project> worktree remove --force "$HOME"/fct/projects/<project>.worktrees/<id> 2>/dev/null || (rm -rf "$HOME"/fct/projects/<project>.worktrees/<id> && git -C "$HOME"/fct/projects/<project> worktree prune)'
   ```
