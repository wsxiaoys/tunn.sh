---
schedule: "0 4 * * *"
enabled: true
description: Prune stale git worktrees for done, abandoned, or removed tasks
---

# Cron: cleanup

Periodically reclaim disk space across online nodes in the `tunn.sh` room.

1. Preview candidates (dry-run):
   ```sh
   fct cleanup
   ```
2. Apply removal for worktrees whose task is `done`, `abandoned`, or no longer present in `$FCT_HOME/projects/`:
   ```sh
   fct cleanup --apply
   ```
