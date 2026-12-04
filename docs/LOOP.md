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
  - Whenever priorities are exhausted or direction shifts, delegate `explore → prioritize` to a research subagent (medium thinking).
- **Use-case first, zero wordsmithing:** Prioritize uncovering and documenting **real, high-value shipped features and end-to-end user workflows** (web integration, dev/IDE integration, containers/sandboxes, coding agents, browser/mobile clients, multi-node networking) over polishing existing prose.
- **Evidence-first:** Every factual claim (CLI flags, TUI keys, file paths, transport behavior, explicit limits) must be verified against the actual codebase (`cmd/`, `internal/`, `web/`, `flutter/`).
- **Inspect & evaluate before committing:** Verify command accuracy, links/anchors, explicit limitations (e.g., loopback-only forwarding, no `-R`, first-time host-key trust for `tunn web`), and "Nothing unpublished" compliance.

---

## Current Milestone: M1 — Cover Every Real User-Facing Capability & Use Case

**Goal:** Ensure `docs/guide.md` (and `README.md` as its front door) covers every real, shipped user-facing workflow in `tunn.sh` with concrete, copy-pasteable examples and honest boundaries — leaving zero major features undiscovered.

**Completion criteria:**
1. **Dev & IDE integration** is thoroughly covered: `scp`/`rsync`/`sftp`, `-L` & `-D` port forwarding (with IPv4/IPv6 `localhost`, loopback-only, and no-`-R` rules), `ssh -A` agent forwarding, and Remote-SSH IDEs (VS Code, Cursor, Zed).
2. **Web integration** is thoroughly covered: both `tunn web on/off` (`http(s)://<node>.tunn:<port>`, WebSockets/HMR, safe PAC + Clash/Mihomo & Surge rules, first-time host-key trust) AND the browser web app (`https://app.tunn.sh` E2EE terminal, Files/Changes/Docs drawer, QR/link pairing, iOS PWA).
3. **Containers / sandboxes, coding agents, and multi-node workflows** are thoroughly covered: `--foreground`, `--shell`, `TUNN_DATA` (persistent host key), `TUNN_SSH`, `--peer-relay=false`, `ssh tunn.sh skill | sh` + `~/.claude/skills/tunn`, node notes for agent routing, agent blast-radius isolation, `herdr` vs `tmux`/`zellij`, node-to-node SSH, and `TUNN_SSH_443` firewall traversal.
4. Zero `TBD` stubs or dead cross-links; every claim verified against code.

**Planned Iteration Sequence:**
- **Iteration 1 (done):** `README.md` Overhaul & IA Bridge — Quick Start (`ssh tunn.sh info`), highlights, accurate relay-first + live-upgrade + resume architecture, and `docs/guide.md` links.
- **Iteration 2 (done):** **Dev, IDE & `tunn web` Integration (`docs/guide.md`)** — concrete `scp`/`rsync`/`sftp`, `-L` & `-D` SOCKS5 (with loopback/IPv6/`-R` boundaries), `ssh -A` agent forwarding, VS Code Remote-SSH / Cursor / Zed, dedicated `tunn web on/off` browser proxy section (PAC, Clash/Mihomo & Surge rules, first-time host-key trust), and aligned `-J` syntax in §2.
- **Iteration 3 (next):** **Containers/Sandboxes, Coding Agents & Multi-Node Networking (`docs/guide.md`)** — dedicated container/sandbox recipes (`--foreground`, `--shell`, `TUNN_DATA`, `TUNN_SSH`, `--peer-relay=false`), expanded coding agent & `herdr` section (`ssh tunn.sh skill | sh`, `~/.claude/skills/tunn`, node notes, blast-radius isolation, `herdr` AI Chat/OSC 8), node-to-node workflows, and `:443` firewall traversal (`TUNN_SSH_443`).
- **Iteration 4:** **Web App (`https://app.tunn.sh`) & Native App (`docs/guide.md` + `README.md`)** — replace `§4 TBD` with real browser web app (`app.tunn.sh` pairing, `/n/<node>`, Files/Changes/Docs drawer, iOS PWA) + native iOS/macOS app capabilities, and update `README.md` highlights & Documentation links to surface all newly documented use cases.

---

## Decision Memo

1. **No Wordsmithing ("不要雕花") [2026-12-04 user feedback]:** Every iteration must unlock real, previously undocumented features or end-to-end use cases verified in code. Never burn an iteration on micro-copy tweaks.
2. **Voice & Tone:** Terminal-native, concise, grounded, zero hype. Show real commands, real workflows, and explicit limits (e.g., loopback-only forwarding, no `-R`, first-time host-key trust for `tunn web`).
3. **Information Architecture Split:**
   - `README.md` = **Front door** (~110–140 lines): what tunn.sh is, Quick Start, high-level capabilities, How It Works + trust boundary, links into `docs/guide.md`, License.
   - `docs/guide.md` = **Task-oriented Handbook**: setup, dev/IDE integration, `tunn web`, browser/phone access (`app.tunn.sh` + native app), containers/sandboxes, coding agents & `herdr`, access control & multi-node networking, troubleshooting.
4. **Canonical `-J` Syntax:** Standardize on `ssh -J tunn.sh <node>` (with `node+<node>` noted as the local `~/.ssh/config` collision escape hatch).
5. **Neutral Examples & Prebuilt Targets:** Neutral host names (`builder`, `workstation-a`). Prebuilt binaries target `linux/amd64`, `linux/arm64`, and `darwin/arm64`. Never include internal/hidden plumbing (`_sync`, `_signal`, etc.) or unpublished operator values.

---

## Prioritized Backlog

### P0 — Major Uncovered Use Cases
- [x] **P0-1 (`docs/guide.md`)**: **Dev & IDE integration** — concrete `scp`/`rsync`/`sftp`, `-L` (IPv4/IPv6 `localhost`, loopback-only, no `-R`), `-D` SOCKS5, `ssh -A` agent forwarding, and VS Code Remote-SSH / Cursor / Zed over `tunn.sh+<node>`.
- [x] **P0-2 (`docs/guide.md`)**: **Local browser proxy (`tunn web on/off`)** — `http(s)://<node>.tunn:<port>` (HTTP/HTTPS/WebSockets), first-time host-key trust (`ssh tunn.sh+<node>`), safe auto-PAC on macOS/GNOME/KDE, and Clash/Mihomo & Surge rules.
- [ ] **P0-3 (`docs/guide.md`, `README.md`)**: **Browser Web App (`https://app.tunn.sh`) & Native App** — replace `§4 TBD` with real pairing (`[2] devices → a`), `/n/<node>` tabs, Files/Changes/Docs drawer, iOS PWA, and native iOS/macOS app capabilities (`herdr` AI Chat, in-app Browser, Files, App Lock).
- [ ] **P0-4 (`docs/guide.md`)**: **Containers, Docker & cloud sandboxes** — `--foreground`, `--shell '<cmd>'` / `TUNN_SHELL`, `TUNN_DATA` (persistent `host_ed25519`), `TUNN_SSH`, and `--peer-relay=false` / `TUNN_PEER_RELAY=false`.

### P1 — Power Workflows & Agent/Mesh Integration
- [ ] **P1-1 (`docs/guide.md`)**: **Coding agents & `herdr`** — `ssh tunn.sh skill | sh`, `~/.claude/skills/tunn` symlink, TUI node notes for agent routing, bounding agent reach with node-only keys + isolated nodes, and `herdr` vs `tmux`/`zellij` (OSC 8 links, structured tabs, Claude Code / Codex / OpenCode / Pi chat view).
- [ ] **P1-2 (`docs/guide.md`)**: **Multi-node workflows & restricted networks** — node-to-node `ssh`/`rsync`, `TUNN_SSH_443=auto|always|off` when port `:22` is blocked, `--json` diagnostics, TUI `/` filter, and expanded troubleshooting (`tunn web` 502s, `:443` fallback).
- [ ] **P1-3 (`README.md`)**: Sync `README.md` **What You Get** and **Documentation** links once `docs/guide.md` covers `app.tunn.sh`, Remote-SSH IDEs, `tunn web`, containers, and coding agents.

---

## Iteration Log

| Iter | Date | Scope | Status | Summary / Evaluation |
| --- | --- | --- | --- | --- |
| 0 | 2026-12-04 | Initial Explore & Prioritize | Done | Audited `README.md` & `docs/guide.md` against Go codebase. |
| 1 | 2026-12-04 | `README.md` Overhaul & IA Bridge | Done | Updated `README.md` (`11aded4`) with highlights, relay-first + resume architecture, and `docs/guide.md` links. User feedback: stop polishing prose ("雕花") and focus on uncovering real, undocumented features & use cases. |
| 1.5 | 2026-12-04 | Deep Feature & Use-Case Audit | Done | Audited `cmd/`, `internal/`, `web/`, `flutter/`, `docs/dev/`; uncovered `app.tunn.sh`, `tunn web` full workflow, VS Code Remote-SSH/`-A`/`-D`/`-L`, container `TUNN_DATA`/`--shell`/`--foreground`, `herdr` agent chat, `TUNN_SSH_443`. Refocused M1. |
| 2 | 2026-12-04 | Dev/IDE & `tunn web` Integration | Done | Added concrete `scp`/`rsync`/`sftp`, `-L`/`-D` (with IPv4→IPv6 `localhost`, loopback-only, no-`-R` rules), `ssh -A`, and VS Code Remote-SSH / Cursor / Zed to `docs/guide.md` §3; added dedicated §4 for `tunn web on/off` (`<node>.tunn:<port>`, WebSockets, host-key trust, auto-PAC + Clash/Mihomo/Surge); added `*.tunn` troubleshooting row and synced `README.md` links. Next: Iteration 3 (Containers/Sandboxes, Coding Agents & `herdr`, Multi-Node/`:443`). |
