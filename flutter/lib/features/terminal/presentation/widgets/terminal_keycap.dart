import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';

/// The terminal keycap's height: every key in the key bar, and the `[N]` tab
/// button wherever it appears.
const terminalKeyHeight = 36.0;

/// The terminal keycap's corner radius.
const terminalKeyRadius = 8.0;

/// The minimum width of a word or icon keycap (Esc, `^C`, `[N]`).
const terminalKeyMinWidth = 44.0;

/// The keycap fill: the palette's key surface, or a soft accent wash over the
/// active key surface when [selected] (an armed modifier).
Color terminalKeycapColor(
  AppPalette palette,
  Brightness brightness, {
  bool selected = false,
}) => selected
    ? Color.alphaBlend(
        palette.accentFor(brightness).withValues(alpha: 0.12),
        palette.keyActiveFor(brightness),
      )
    : palette.keyBackgroundFor(brightness);

/// The one keycap look every key shares: the key surface with a hairline edge
/// and a one-point bottom lip. An armed modifier (or the muxer key in scroll
/// mode) swaps to an accent edge, lip and label over a soft accent wash.
BoxDecoration terminalKeycapDecoration(
  AppPalette palette,
  Brightness brightness, {
  bool selected = false,
}) {
  final accent = palette.accentFor(brightness);
  return BoxDecoration(
    color: terminalKeycapColor(palette, brightness, selected: selected),
    borderRadius: BorderRadius.circular(terminalKeyRadius),
    border: Border.all(
      color: selected ? accent : palette.hairlineFor(brightness),
    ),
    boxShadow: [
      BoxShadow(
        color: selected ? accent : palette.keyEdgeFor(brightness),
        offset: const Offset(0, 1),
      ),
    ],
  );
}
