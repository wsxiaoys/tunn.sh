# 004 — fork-cost (read-only analysis)

**Question:** Given our fork (`flutter/packages/conduit_vt`) and upstream
`xterm` 4.0.0, when we count the local delta and the import surface, then what
is the **upper bound** on the "re-paste" work if we switch the terminal core?

This only decides *when* the switch is worth it: if our local delta is large,
even validated 001–003 can make the switch cost weeks, not days. **Read-only —
no code built.**

## Method

- Upstream `xterm` **4.0.0** source pulled from pub
  (`https://pub.dev/api/archives/xterm-4.0.0.tar.gz`) into scratch.
- `diff -r` of `conduit_vt/lib` against upstream `lib`, once raw and once
  whitespace-insensitive (`-w`) and once with the package rename normalized
  (`package:xterm/` → `package:conduit_vt/`, so the rename itself is not
  counted).
- Base version confirmed by comparing the fork against every upstream version
  (3.4.1, 3.5.0, 3.6.1-pre, 4.0.0): **4.0.0** yields the fewest differing files
  (44) and the fewest "only in" entries (4), so the fork is 4.0.0-based.
- `ghostty_dart_xterm` **0.1.1** source pulled from pub for its own
  `COMPATIBILITY.md`.

## Numbers

| Metric | Value |
|---|---:|
| `package:conduit_vt` import sites in `flutter/lib` | **14** |
| `package:conduit_vt` import sites in `flutter/test` | **16** |
| Total import sites | **30** |
| Fork `lib` Dart files / lines | **81 / 15,742** |
| Upstream `xterm` 4.0.0 `lib` Dart files / lines | **77 / 13,205** |
| New files in the fork (not in upstream) | **4** |
| Shared files that differ (rename-normalized) | **44 of 77** |
| Local lines, whitespace-insensitive (fork-only) | **2,573** |
| Upstream lines the fork lacks, ws-insensitive | 275 |
| Raw (incl. formatting noise, mostly one re-indented file) | 2,991 / 693 |

The 4 new files, totalling **239 lines**:

- `lib/conduit_vt.dart` (3) — the fork's entrypoint (`library conduit_vt`).
- `lib/src/core/hyperlinks.dart` (61) — OSC 8 hyperlink store.
- `lib/src/ui/cell_overlay.dart` (25) — `TerminalCellOverlay` for predictive echo.
- `lib/src/ui/contrast.dart` (150) — contrast helper for the overlay painter path.

## Local increments that have to be re-pasted (the list)

Grouped by file, whitespace-insensitive fork-only line counts:

- `src/terminal.dart` **+560** — OSC 10/11 `foregroundColor`/`backgroundColor`,
  the DEC 2026 synchronized-output safety net (`syncOutputTimeout`, 256 KiB
  guard), bare-screen-clear coalescing (`clearCoalesceTimeout` + the clear/sync
  regexes), OSC 8 hyperlink storage (`TerminalHyperlinks`, `linkAt`).
- `src/terminal_view.dart` **+656** — `lockMainBufferHeight` (hold the main
  buffer across soft-keyboard/compose height shrinks without a remote
  `SIGWINCH`), `overlays` (`List<TerminalCellOverlay>`), `reservesTap`
  (app-owned taps), the selection-handle/magnifier machinery and the context
  menu.
- `src/core/escape/parser.dart` **+389** — `reset()`, CAN/SUB handling, `ESC ESC`
  rollback, `ESC c` full reset (RIS → `handler.fullReset()`).
- `src/ui/render.dart` **+367**, `src/ui/painter.dart` **+155** — overlay
  painting, locked-height viewport, style equality for locked keyboard height.
- `src/core/buffer/buffer.dart` **+122**, `src/utils/debugger.dart` **+65**,
  `src/core/escape/handler.dart` **+34**, `src/core/buffer/line.dart` **+32**,
  `src/ui/gesture/gesture_handler.dart` **+26**, `src/core/tabs.dart` **+26**,
  `src/ui/controller.dart` **+23**, `src/ui/terminal_text_style.dart` **+21**,
  `src/core/escape/emitter.dart` **+18**, plus ~15 smaller files.
- `deleteDetection` lives in `src/ui/custom_text_edit.dart` + `terminal_view.dart`
  (a shared file, part of the view delta above).

## The adapter's own compatibility surface (`ghostty_dart_xterm` 0.1.1)

57 Dart files / 8,975 lines; `COMPATIBILITY.md` reports **893 ✅ / 64 ⚠️ / 35 ❌ /
135 🚫** of 1,127 xterm members. Two of the ❌/🚫 bands land exactly on our local
deltas:

- **`zmodem.dart` is fully unsupported (35 ❌).** Our fork keeps `lib/zmodem.dart`
  and depends on `zmodem: ^0.0.6`.
- **The entire `EscapeParser` / `EscapeHandler` layer is 🚫 won't support** —
  "parsing lives in libghostty-vt, so there is no handler to implement or
  subclass". Our fork's escape-layer deltas (+389 parser, +34 handler, +18
  emitter) have **no home** in the adapter; they would have to be reimplemented
  against libghostty-vt semantics or dropped.
- Adapter "additions beyond xterm: 3" — so essentially *none* of our additive
  public API (`lockMainBufferHeight`, `overlays`, `reservesTap`,
  `syncOutputTimeout`, `clearCoalesceTimeout`, `TerminalHyperlinks`, …) exists
  there; all of it is a re-add.

## Effort upper bound

Not a "change the import" migration. The upper bound is:

- **~2,573 whitespace-insensitive local lines across 44 shared files, plus 4 new
  files**, to re-apply on top of a fork of `ghostty_dart_xterm`.
- **A hard sub-problem with no landing zone:** ~441 lines of escape
  parser/handler/emitter deltas sit in a layer the adapter deliberately does not
  expose; they must be re-expressed against libghostty-vt's own parser or
  abandoned.
- **A second gap:** zmodem is dropped entirely; either keep the Dart zmodem path
  outside the adapter or accept its loss.
- Additive public API on `TerminalView`/`Terminal` must be re-added by hand.

Every 001–003 capability is validated, but 004 says the switch is a **re-fork of
the adapter and a re-paste of ~2.6k local lines with two structural gaps
(escape layer, zmodem)** — weeks of work, not days. That is the "how much" the
verdict needed.

## Verdict: VALIDATED (as an analysis)

The re-paste cost is quantified: 30 import sites, 44 differing files, ~2,573
local lines + 4 new files, with two structural gaps (escape layer 🚫, zmodem ❌)
that make a straight "swap the import" migration impossible.

### What worked
- Clean, reproducible comparison against the real 4.0.0 sources; base version
  identified; the adapter's own compatibility matrix pins the two gaps.

### What didn't
- n/a (read-only).

### Recommendation for the real build
- Treat the switch as **fork `ghostty_dart_xterm` and re-apply local deltas**,
  not a dependency bump. Budget weeks, and decide up front what happens to the
  escape-layer deltas and zmodem (both have no adapter support).
