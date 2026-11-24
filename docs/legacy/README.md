# Legacy — tunn.sh (pre-pivot)

These documents describe the **first, unrelated product** under the `tunn.sh`
name: an SSH **egress proxy** (`ssh -D`) with per-key bandwidth caps, a
concurrent-connection limit, and a Bubble Tea TUI. That work was implemented
(P0–P4 in `legacy/PLAN.md`) and is **not** the design this repo now pursues.

The project has been repurposed for the **mesh** design in
[`../PLAN.md`](../PLAN.md): machines dial *out* to `tunn.sh` and are assembled
into rooms with two node roles (`agent` / `box`) managed by room `admin` keys.

## Why these are kept

They are archived rather than deleted because the earlier repo history contains
useful Go/Wish scaffolding (`cmd/`, `internal/`, TUI widgets) that a future
agent may want to read or reuse.

## Where to find the original versions

These files are preserved verbatim in git history. The current commit contains
them under this directory; the originals and their full context live at:

| What | Commit |
| --- | --- |
| Docs first added (`PLAN.md`, `PRD.md`) — initial egress-proxy implementation | `d7ffda50cf05d32d235237b2cd88f64734c9db15` |
| `TUI.md` added / TUI refactor | `c0193f8e907687bb60232cb0b654ef74f0a4a123` |
| Last commit before the pivot (all three docs as published) | `c46c6177cb303bd79f1d04542cb0964009a05874` |

Inspect with, e.g.:

```sh
git show c46c6177cb303bd79f1d04542cb0964009a05874:docs/PLAN.md
git log --follow -- docs/legacy/TUI.md
```
