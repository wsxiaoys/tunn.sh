# Docs Self-Improvement Loop (`docs-iteration`)

> **Core Principle:** Do not optimize for completing tasks; optimize for continuously improving `tunn.sh`'s user-facing documentation toward the current milestone.

## Scope

- **Branch:** `docs-iteration` (deep iteration on a single branch; no breadth exploration unless explicitly requested by the user)
- **Target files:** `README.md` and `docs/guide.md` (user-facing documentation only)
- **Loop state:** `docs/LOOP.md` (this file — charter, milestone, decision memo, prioritized backlog, and iteration log)
- **Note on publishing:** Keep all content strictly public-safe ("Nothing unpublished": no operator-private values, deployment platform names, real machine/user names, or secrets). When ready to merge to `master`, decide whether to keep `docs/LOOP.md`, move it to `docs/dev/`, or drop it from the PR.

## Loop Design

Every iteration runs the same closed loop:

```text
explore → prioritize → build → inspect → evaluate → refine
```

- **Subagent execution:**
  - Each iteration delegates `build → inspect → evaluate` to a subagent (medium thinking).
  - Whenever priorities are exhausted or stale, delegate `explore → prioritize` to a research subagent (medium thinking).
- **Evidence-first:** Every factual claim (CLI flags, TUI keys, file paths, transport behavior, security guarantees) must be verified against the actual codebase (`cmd/`, `internal/`).
- **Real progress per iteration:** Each iteration must leave `README.md` / `docs/guide.md` measurably better in factual accuracy, scannability, completeness, or developer ergonomics — never fragmented micro-edits.
- **Inspect & evaluate before committing:** Every iteration must verify rendered Markdown structure, links/anchors, command accuracy, tone consistency, and "Nothing unpublished" compliance.

---

## Current Milestone: M1 — Complete, Accurate, Developer-Grade User Documentation

**Goal:** Make `README.md` (the 30-second front door) and `docs/guide.md` (the comprehensive task-oriented handbook) 100% factually aligned with the codebase, mutually reinforcing, scannable, and genuinely useful from first connection to daily power use.

**Completion criteria:**
1. Zero factual drift between `README.md` / `docs/guide.md` and the Go codebase (`cmd/tunn/`, `internal/`).
2. Zero placeholder stubs (`TBD`) or dead/missing cross-links between `README.md` and `docs/guide.md`.
3. Every major user-facing capability is clearly documented in the right place: peer-to-peer QUIC + 4-rung ladder, relay-first + seamless live upgrade + session resume, `:443` fallback, `tunn web`, standard OpenSSH workflows (`scp`/`rsync`/`sftp`/`-L`/`-A`), multiplexers, container/sandbox usage, coding agent skill, access control, and diagnostics.
4. Both documents share a crisp, terminal-native voice consistent with `web/site/index.html` and pass a first-time developer readability check.

**Planned Iteration Sequence:**
- **Iteration 1 (done):** `README.md` Overhaul & IA Bridge — crisp positioning, accurate Quick Start (`ssh tunn.sh info`), concise feature highlights (including session resume & `tunn web`), accurate **How It Works** (relay-first + seamless live upgrade + session resume + 4-rung ladder + `:443` + trust boundary), and prominent links to `docs/guide.md`.
- **Iteration 2 (next):** `docs/guide.md` Core Workflows (§§1–4) — ToC/nav, complete `connect` flags & container/sandbox patterns, aligned `-J` syntax & session resume/upgrade explanation, concrete `scp`/`rsync`/`sftp`/`-L`/`-A` examples, dedicated `tunn web` section, and clean replacement of the `TBD` phone stub.
- **Iteration 3:** `docs/guide.md` Coding Agents, Access Control & Troubleshooting — `ssh tunn.sh skill | sh`, `~/.claude/skills/tunn`, agent permission scoping, TUI power keys (`/`, `space`, `?`), and expanded troubleshooting (`:443` / `TUNN_SSH_443`, `tunn web` PAC conflicts, `TUNN_SSH`).
- **Iteration 4:** Compact Reference & End-to-End Polish — scannable Command, TUI Keybinding & Env Var Reference in `docs/guide.md`, full anchor/link/command audit across both docs, and final tone/conciseness pass.

---

## Decision Memo

1. **Voice & Tone:** Terminal-native, concise, grounded, zero hype. Show real commands and concrete behavior rather than marketing adjectives. Match the crisp style of `web/site/index.html`.
2. **Information Architecture Split:**
   - `README.md` = **Front door** (~100–140 lines, scannable in ~30 seconds): what tunn.sh is, why use it, Quick Start, high-level capabilities, How It Works + trust boundary, link to `docs/guide.md`, License.
   - `docs/guide.md` = **Handbook & Reference**: step-by-step setup, container/sandbox patterns, daily SSH & browser (`tunn web`) workflows, coding agent integration, room access control, troubleshooting, and compact command/keybinding reference.
3. **Canonical `-J` Syntax:** Standardize on `ssh -J tunn.sh <node>` in both `README.md` and `docs/guide.md` (matching `internal/mesh/resolve.go`), and document `ssh -J tunn.sh node+<node>` as the escape hatch when local `~/.ssh/config` already defines `Host <node>`.
4. **Neutral Examples Only:** Use neutral host/node names like `builder` or `workstation-a`. Never include operator-private infrastructure, domains, or personal machine names.
5. **Prebuilt Client Targets:** Verify against `Makefile` / `Dockerfile` — prebuilt binaries ship for `linux/amd64`, `linux/arm64`, and `darwin/arm64` (no `darwin/amd64`).

---

## Prioritized Backlog

### P0 — Factual Accuracy & First-Impression Gaps
- [x] **P0-1 (`README.md`)**: Update **How It Works** to reflect relay-first racing, seamless background path upgrades, and session resume (not a static one-shot race), and add prominent links to `docs/guide.md`.
- [ ] **P0-2 (`docs/guide.md`)**: Replace the literal `TBD — TestFlight link to come.` stub in §4 cleanly.
- [ ] **P0-3 (`README.md`, `docs/guide.md`)**: Document `tunn web on` / `tunn web off` (`http(s)://<node>.tunn:<port>`). *(README slice done in Iter 1; `docs/guide.md` section pending Iter 2.)*
- [ ] **P0-4 (`docs/guide.md`)**: Fix §5 coding agent skill docs (`ssh tunn.sh skill | sh`, `~/.claude/skills/tunn` symlink, and scoping agent reach via node-only keys).

### P1 — Developer Workflows & Usability
- [x] **P1-1 (`README.md`)**: Add grounded "Why tunn.sh" / capability highlights + supported platforms (`linux/amd64`, `linux/arm64`, `darwin/arm64`) + `ssh tunn.sh info` in Quick Start.
- [ ] **P1-2 (`docs/guide.md`)**: Flesh out §3 with copy-pasteable `scp`, `rsync`, `sftp`, `-L` loopback forwarding (and `-R` disabled note), and `-A` agent forwarding examples.
- [ ] **P1-3 (`docs/guide.md`)**: Complete `connect` & container/sandbox patterns (`--shell '<cmd>'`, `--foreground`, `--peer-relay=false`, `TUNN_SSH`, detached vs entrypoint).
- [ ] **P1-4 (`docs/guide.md`)**: Standardize `-J` examples to `ssh -J tunn.sh <node>` (with `node+<node>` noted for local config conflicts) and mention session resume / live upgrade in §2.

### P2 — Reference & Polish
- [ ] **P2-1 (`docs/guide.md`)**: Add compact Command, TUI Keybinding, and Environment Variable Reference (`status`, `logs`, `disconnect`, `netcheck`, `ping --bw`, `web`, `version`, `TUNN_SSH_443`, etc.).
- [ ] **P2-2 (`README.md`, `docs/guide.md`)**: Add Table of Contents & bidirectional links, expand troubleshooting (`:443` fallback, `tunn web` PAC conflicts), and run full link/command audit.

---

## Iteration Log

| Iter | Date | Scope | Status | Summary / Evaluation |
| --- | --- | --- | --- | --- |
| 0 | 2026-12-04 | Explore & Prioritize | Done | Audited `README.md` & `docs/guide.md` against Go codebase; defined M1, Decision Memo, and P0–P2 backlog. |
| 1 | 2026-12-04 | `README.md` Overhaul & IA Bridge | Done | Overhauled `README.md` (79 → 125 lines): added `ssh tunn.sh info` to Quick Start, 6-bullet capability highlights (incl. `tunn web`, resume, skill, exact prebuilt targets `linux/amd64`, `linux/arm64`, `darwin/arm64`), accurate relay-first + live-upgrade + resume architecture, and Documentation links to `docs/guide.md`. Verified all 10 links & codebase claims. Next: Iteration 2 (`docs/guide.md` §§1–4). |
