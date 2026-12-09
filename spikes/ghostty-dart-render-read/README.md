# `ghostty-dart-render-read` Spike

This spike probes `ghostty_dart`'s `RenderState` read path (`lib/src/render/render_state.dart` and `lib/src/render/render_row.dart`) to verify how `flutter/packages/vt` should read visible viewport frames, incremental dirty rows, wide characters, colours, cursor state, and resize geometry.

## What this probe proves

1. **Visible-viewport frame reads with wide characters**: `RenderState.allRows` exposes every visible viewport row with per-cell text (`RenderRow.textAt`) and widths (`RenderRow.widthAt`), representing CJK wide characters as `(CellWidth.wide, CellWidth.spacerTail)` pairs (`1, 2`).
2. **Incremental dirty tracking**: after `RenderState.markClean()`, `RenderState.dirty` becomes `RenderDirtyState.clean` and `RenderState.dirtyRows` is empty; writing a single line transitions to `RenderDirtyState.partial` with only the affected row indices (`[2, 3]`).
3. **Viewport-relative scrollback & alt screen**: `RenderState.allRows` / `RenderState.dirtyRows` always return the visible viewport (`rows` rows, `viewportY` starting at `0`); scrollback history is accessed by scrolling the viewport (`VtTerminal.scrollViewport`), and alternate screen switches update the viewport in place.
4. **Cursor and pixel geometry**: `RenderState.cursor` returns a `RenderCursor` (style, visibility, blinking, viewport position), and `VtTerminal.resize(..., cellWidthPx:, cellHeightPx:)` updates `VtTerminal.widthPx`/`VtTerminal.heightPx` (also enabling Kitty image placements).

## Three key constraints for `vt`

1. **`allRows` / `dirtyRows` are viewport-only**: `RenderState.allRows` and `RenderState.dirtyRows` expose only the visible viewport (plus any configured overscan), not scrollback history. Accessing scrollback requires `VtTerminal.scrollViewport(...)` (out of scope for the initial `vt` read-path card).
2. **Single-use, iteration-scoped `RenderRow` handles**: `RenderState.allRows` and `RenderState.dirtyRows` reuse a single `RenderRow` instance across iterations. Reading a `RenderRow` after `moveNext()`, starting another iteration, or calling `RenderState.update` throws `StateError`. All row data must be copied out into plain Dart structures **inside** the iteration.
3. **`null` means default colour**: `RenderRow.foregroundRgbAt` / `RenderRow.backgroundRgbAt` (and `RenderColors.resolve` on `DefaultColor`) return `null` for cells using the terminal default colour. Consumers must fall back to `RenderColors.foreground` / `RenderColors.background`.

## Observed output (`dart run bin/read_path_probe2.dart`)

```text
--- B2. rows read INSIDE iteration (single-use handles)
  {idx: 0, vy: 0, dirty: true, len: 80, text: hello green world, w: 0,0,0,0,0,0,0,0,0,0,0,0, fg0: null, bg0: null}
  {idx: 1, vy: 1, dirty: true, len: 80, text: CJK:中文字 mixed, w: 0,0,0,0,1,2,1,2,1,2,0,0, fg0: null, bg0: null}

--- D2. incremental dirty after markClean
  after markClean: dirty=RenderDirtyState.clean dirtyRows=0
  after 1 line: dirty=RenderDirtyState.partial dirtyRows=2 -> [2, 3]

--- I2. scrollback = viewport scroll, not scrollback rows
  scrollbar total=81 offset=57 length=24 atBottom=true
  at bottom: rows=24 first="scroll line 57" last=""
  after scroll -40: rows=24 first="scroll line 17" (viewportY=0) dirty=RenderDirtyState.full
  back to bottom: "scroll line 57"

--- F2. kitty image needs pixel geometry
  RenderState: gen=1 placements=1
  placement[0]=RenderImagePlacement(ImageProtocol.kitty #1, ImageLayer.aboveText z=0, cell (0, 23) 1x1, 2x2px)

--- J2. alt screen read inside iteration
  alt: first="" second=""
  back on main: first="scroll line 58"

--- K. cursor + modes + px
  cursor=RenderCursor(VtCursorStyle.block, visible: true, blinking: false, position: GridPoint.viewport(1, 23))
  cursorX=1 cursorY=23 visible=true
  size=80x24 px=720x432

probe v2 done
```
