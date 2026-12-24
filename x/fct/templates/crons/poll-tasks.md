---
schedule: "*/5 * * * *"
enabled: true
description: Poll active tasks and wake the Manager only when attention is needed
---

# Cron: poll-tasks

Run `fct check` on a schedule.

```sh
output=$(fct check --stale 30m)
[ -z "$output" ] && exit 0
```

- When nothing needs attention (`backlog`, `need-human`, `done`, or fresh `running`), `fct check` prints nothing and exits `0` so the Manager LLM is not woken unnecessarily.
- When tasks are returned (`todo`, `review`, or `running` past `--stale`), inspect the latest `steps/*.md` via `fct show <project> <id>`, follow `~/fct/SKILL.md` to start the next role (`fct start`), or set `--status need-human` and append an escalation item to `~/fct/inbox.md`.
