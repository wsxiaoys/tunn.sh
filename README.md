# PR #702 — before/after render evidence (terminal swap `conduit_vt` → `vt`)

These images are **Linux-rendered headless widget output** (no macOS host was available), used as the
before/after visual pair for PR #702. mzh verifies the real device behaviour on iOS afterwards.

## Files

| file | what |
|---|---|
| `render_before_conduit_vt.png` | `master` (conduit_vt) — the app's terminal surface rendering the sample session |
| `render_after_vt.png` | this branch (`vt`) — same surface, same session, rendered by `VtTerminalView` |
| `render_side_by_side.png` | the two above side by side, labelled |

## How they were produced

A throwaway widget test (not committed) on each tree:

- the app's terminal surface: `TerminalView(terminal, ...)` on `master`, `VtTerminalView(terminal, ...)`
  on `vt`, with `theme: AppPalette.tunn.terminalThemeFor(Brightness.dark)` (and `applyTo(terminal)` on
  `vt`) and `TerminalStyle(fontFamily: 'AtkynsonMonoNerdFontMono', fontSize: 13)`;
- identical 390×520 box, identical ANSI sample (`ls -la` output with SGR colour), DPR 2.0
  (`boundary.toImageSync(pixelRatio: 2.0)` → PNG);
- the content is written **after** the view has sized the engine, so both trees settle on the same
  47×32 cell grid and the frame is deterministic.

## Result

Identical 780×1040 output. Pixel diff over the full frame: **60 of 811,200 device pixels (0.007 %)**, all
inside a 2×30 px strip at the left edge of the trailing cursor cell — i.e. the closed-box rendering is
unchanged by the swap.
