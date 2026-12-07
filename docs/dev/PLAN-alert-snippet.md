# PLAN — Alert Screen-Tail Snippet (`blocked` / `error`)

**Status:** Draft (awaiting UI mock review)  
**One-liner:** Attach a bounded, plain-text terminal screen-tail `snippet` to E2EE `blocked` / `error` push alerts and Inbox entries — captured read-only on alert transition with zero steady-state polling overhead and zero PTY resize.

---

## 1. Why

When a coding agent pauses for permission (`blocked:permission`), asks a multi-choice question (`blocked:question`), or exits with an error (`error`), OSC 7501 status often carries only a generic tab title or a short one-line `msg` without the actual command, numbered choices (`1 / 2 / 3`), or error tail. Users on mobile have to wake the app and wait for SSH + muxer reattach just to learn what the agent is asking.

---

## 2. Constraints

- **Never resize live terminals / PTYs:** Read-only screen capture only (no `SIGWINCH` disruption to desktop agents). Prefer each muxer's native `--unwrap` / `--trim` flags so 80-column soft wraps do not jaggedly re-wrap on narrow phone screens.
- **Zero steady-state polling overhead:** Capture runs strictly inside `internal/node/alert.go` when `collectAlerts` emits a new `blocked` / `error` transition (already capped at `maxAlertsPerTick = 3`). Short per-alert timeout (`800ms`) with silent degradation to `""` on timeout, error, or unsupported muxer — never delays or drops a push.
- **Strict E2EE + APNs byte budget:** Stay inside the existing E2EE `AlertEnvelope` ciphertext. Cap `snippet` at **300 UTF-8 bytes** and **5 lines**, keeping worst-case single-recipient APNs payload ~2.5 KiB (well below APNs's 4 KiB hard limit) and keeping `AlertEnvelope` well within `MaxAlertEnvelopeBytes` (8 KiB).

---

## 3. Design

### 3.1 Muxer Read-Only Capture (`internal/muxer`)
Add optional interface `ScreenCapturer`:
```go
type ScreenCapturer interface {
    CaptureScreen(ctx context.Context, q Query, id string) (string, error)
}
```
Per-muxer implementations:
- **`rex`**: Reuse `rexHub` `com.superlogical.terminal.format` RPC with `{"format":"text","trim":true,"unwrap":true}` (reading only the trailing 16 KiB window via `blob_read` when scrollback exceeds budget).
- **`hc`**: Reuse `hcHub` OpenRPC `terminal.read` (`{"terminal": id, "lines": 0}`) — zero subprocess spawn; `hc` guarantees read-only visible screen capture in `blocked`/`error` states.
- **`herdr`**: `herdr pane read <pane_id> --source recent-unwrapped --format text --lines 20` (resolving `id` via `herdrLookupUnit`).
- **`tuios`**: `tuios capture-pane [-s <session>] -w <id> --trim --unwrap`.
- **`zellij`**: Resolve `tab_id` via `list-panes --json` to the winning alertable (or focused) non-plugin pane, then `zellij [-s <session>] action dump-screen -p <pane_id>`.

### 3.2 Plain-Text Sanitization Pipeline (`internal/muxer/screen_snippet.go`)
1. Strip any residual ANSI CSI/OSC escape sequences and C0/DEL/C1 control bytes (preserving `\n`).
2. Trim trailing whitespace on each line; drop blank lines; drop pure box-drawing / rule separator lines (`─━═-_=╭╮╰╯│┃┌┐└┘├┤┬┴┼…`) and common bottom TUI footer chrome/shortcut bars.
3. Take the last **5** meaningful lines from the tail (preserving top-to-bottom order).
4. Truncate UTF-8-safely by rune to **300 bytes** (`proto.MaxAlertSnippetBytes`).

### 3.3 Cross-Stack Protocol & Client Integration
- **Go (`internal/proto`)**: Add optional `Snippet string `json:"snippet,omitempty"`` on `AlertPayload` (leaving `proto.Agent` and periodic `TypeAgents` untouched). `SanitizeAlertPayload` enforces multi-line sanitization (preserving `\n`, max 5 lines, max 300 UTF-8 bytes).
- **Golden vectors (`testdata/envelopes/vectors.json`)**: Preserve existing 3 alert vectors unchanged; add new valid alert vectors carrying `snippet` (with and without `msg`) verified across Go, Swift, and Dart.
- **Swift NSE (`flutter/ios/Shared/PushAlert.swift` + `NotificationService.swift`)**:
  - Decode optional `snippet` on `PushAlertPayload` and persist it in `DeliveredPushAlert` (`sh.tunn.push.inbox`).
  - Lock screen `body` rendering:
    - No `snippet` → unchanged (`msg ?? title ?? workspace ?? ""`).
    - With `snippet` and empty `msg` → `snippet` directly (uses all 4–5 iOS lock-screen lines).
    - With `snippet` and non-empty `msg` → `snippet` if it already contains `msg`, else `"\(msg)\n\(snippet)"`.
- **Dart (`DeliveredPushAlert`, `InboxEntry`, `InboxPage`)**:
  - Carry optional `snippet` through `DeliveredPushAlert.fromWire`, `InboxEntry` JSON persistence, `reconcileInboxWithRoom` (preserving existing `snippet`), and `ingestDeliveredPushAlerts` (backfilling `snippet` if a live snapshot created the same canonical entry ID first).
  - Render a full-width recessed monospace excerpt shelf (`AtkynsonMonoNerdFontMono`, `11pt`, subtle 2.5px status left bar) beneath the main row in `_InboxEntryRow` (max 5 lines for live alerts, dimmed + max 2 lines for resolved items; cards without `snippet` stay visually identical).
  - Optional: surface a dimmed `Last snapshot` preview card inside `TerminalSwitchingOverlay` while reconnecting after tapping an alert.

---

## 4. Verification Plan
- Go unit tests: cleaning pipeline across real TUI screen fixtures (Claude Code permission 1/2/3, multi-choice, Codex/Pi/OpenCode status bars & box rules, CJK/wide-char UTF-8 truncation), all 5 muxer capturers, `alert.go` timeout & silent fallback, and `envelopes_golden_test.go`.
- Swift `RunnerTests`: updated `AlertEnvelopeTests` + `PushKeychainStoreTests` for `snippet` persistence and `openAlert` body formatting.
- Flutter tests: `DeliveredPushAlert`, `InboxEntry` reconciliation/backfill/persistence, `InboxPage` widget tests, and final before/after screenshots.
- Cross-stack `qaharness` QA + independent review subagent loop before marking PR ready.
