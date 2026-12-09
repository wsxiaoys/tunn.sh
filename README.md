# PR #702 — before/after render evidence (terminal swap `conduit_vt` → `vt`)

These images are **Linux-rendered headless widget output** (no macOS host was available), used as the
before/after visual pair for PR #702. mzh verifies the real device behaviour on iOS afterwards.

## Files

### The swap itself (conduit_vt → vt)

| file | what |
|---|---|
| `render_before_conduit_vt.png` | `master` (conduit_vt) — the app's terminal surface rendering the sample session |
| `render_after_vt.png` | this branch (`vt`) — same surface, same session, rendered by `VtTerminalView` |
| `render_side_by_side.png` | the two above side by side, labelled |

### WCAG contrast legibility on a program's own background (the follow-up port)

The `vt` port of the contrast nudge `conduit_vt` already had: unreadable ink is moved to WCAG AA against
the cell's own background, and a neutral program panel made for the other theme is flipped to this one.
Each image is a `VtTerminalView` widget-test render with `minimumContrastRatio: 1` (before — adjustment
off, the raw frame) and `minimumContrastRatio: 4.5` (after).

| file | what |
|---|---|
| `contrast_dark_on_dark_light_theme_before.png` | light theme, dark ink on a fixed dark panel — before |
| `contrast_dark_on_dark_light_theme_after.png` | same, after — panels flipped light, blue panel's ink lightened |
| `contrast_light_on_light_dark_theme_before.png` | dark theme, light ink on a fixed light panel — before |
| `contrast_light_on_light_dark_theme_after.png` | same, after — panel flipped dark, own-bg ink lightened |

Measured on the after-render device pixels (dark-on-dark on the light theme): the neutral `#282c34`
panels become `rgb(210,216,226)` (flipped) and their `#1f1f1f` ink reads; the blue `#285ab4` panel (not
flippable — it is coloured) keeps its background and its ink moves `#1f1f1f → #d8d8d8`. On the dark theme
the light `rgb(227,230,233)` panels flip to `rgb(31,33,35)` and a dark own-background panel's ink moves
`#1f1f1f → #9f9f9f`.

## How they were produced

### The swap pair

A throwaway widget test (not committed) on each tree:

- the app's terminal surface: `TerminalView(terminal, ...)` on `master`, `VtTerminalView(terminal, ...)`
  on `vt`, with `theme: AppPalette.tunn.terminalThemeFor(Brightness.dark)` (and `applyTo(terminal)` on
  `vt`) and `TerminalStyle(fontFamily: 'AtkynsonMonoNerdFontMono', fontSize: 13)`;
- identical 390×520 box, identical ANSI sample (`ls -la` output with SGR colour), DPR 2.0
  (`boundary.toImageSync(pixelRatio: 2.0)` → PNG);
- the content is written **after** the view has sized the engine, so both trees settle on the same
  47×32 cell grid and the frame is deterministic.

### The contrast pair

A throwaway widget test (not committed) rendering `VtTerminalView` — the same `RepaintBoundary.toImage`
harness family as `flutter/packages/vt/test/terminal_view_test.dart` (the one that writes
`flutter/packages/vt/doc/vt_terminal_view_frame.png`) — at `minimumContrastRatio: 1` and `4.5`.

## Result

Identical 780×1040 output. Pixel diff over the full frame: **60 of 811,200 device pixels (0.007 %)**, all
inside a 2×30 px strip at the left edge of the trailing cursor cell — i.e. the closed-box rendering is
unchanged by the swap.
