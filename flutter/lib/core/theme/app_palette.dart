import 'package:flutter/material.dart';
import 'package:vt/vt.dart' show RgbColor, TerminalTheme, VtTerminal;

part 'app_palette_data.dart';
part 'app_palette_data_extra.dart';

RgbColor _colorToRgb(Color color) {
  final argb = color.toARGB32();
  return RgbColor((argb >> 16) & 0xFF, (argb >> 8) & 0xFF, argb & 0xFF);
}

/// Full 16-colour ANSI + UI terminal palette owned by the app.
///
/// Converts to [TerminalTheme] (for `VtTerminalView`) via [toVtTheme] and
/// applies its default foreground, background, cursor, and 16 ANSI colours to
/// a [VtTerminal] via [applyTo].
@immutable
class AppTerminalTheme {
  const AppTerminalTheme({
    required this.cursor,
    required this.selection,
    required this.foreground,
    required this.background,
    required this.black,
    required this.red,
    required this.green,
    required this.yellow,
    required this.blue,
    required this.magenta,
    required this.cyan,
    required this.white,
    required this.brightBlack,
    required this.brightRed,
    required this.brightGreen,
    required this.brightYellow,
    required this.brightBlue,
    required this.brightMagenta,
    required this.brightCyan,
    required this.brightWhite,
    required this.searchHitBackground,
    required this.searchHitBackgroundCurrent,
    required this.searchHitForeground,
  });

  final Color cursor;
  final Color selection;
  final Color foreground;
  final Color background;
  final Color black;
  final Color red;
  final Color green;
  final Color yellow;
  final Color blue;
  final Color magenta;
  final Color cyan;
  final Color white;
  final Color brightBlack;
  final Color brightRed;
  final Color brightGreen;
  final Color brightYellow;
  final Color brightBlue;
  final Color brightMagenta;
  final Color brightCyan;
  final Color brightWhite;
  final Color searchHitBackground;
  final Color searchHitBackgroundCurrent;
  final Color searchHitForeground;

  /// Converts to `vt`'s [TerminalTheme] for [VtTerminalView].
  TerminalTheme toVtTheme() => TerminalTheme(
    cursor: cursor,
    selection: selection,
    foreground: foreground,
    background: background,
  );

  /// The 16 ANSI colours in standard index order (0..15).
  List<RgbColor> get ansi16 => <RgbColor>[
    _colorToRgb(black),
    _colorToRgb(red),
    _colorToRgb(green),
    _colorToRgb(yellow),
    _colorToRgb(blue),
    _colorToRgb(magenta),
    _colorToRgb(cyan),
    _colorToRgb(white),
    _colorToRgb(brightBlack),
    _colorToRgb(brightRed),
    _colorToRgb(brightGreen),
    _colorToRgb(brightYellow),
    _colorToRgb(brightBlue),
    _colorToRgb(brightMagenta),
    _colorToRgb(brightCyan),
    _colorToRgb(brightWhite),
  ];

  /// Syncs the terminal's default foreground, background, cursor, and 16 ANSI
  /// palette slots so both rendered cells and OSC 10 / 11 / 12 queries match
  /// this theme.
  void applyTo(VtTerminal terminal) {
    if (terminal.isDisposed) return;
    final fg = _colorToRgb(foreground);
    final bg = _colorToRgb(background);
    final cur = _colorToRgb(cursor);
    if (terminal.colorForegroundDefault != fg) {
      terminal.colorForegroundDefault = fg;
    }
    if (terminal.colorBackgroundDefault != bg) {
      terminal.colorBackgroundDefault = bg;
    }
    if (terminal.colorCursorDefault != cur) {
      terminal.colorCursorDefault = cur;
    }
    final currentPalette = terminal.colorPaletteDefault;
    final ansi = ansi16;
    var paletteDiffers = false;
    for (var i = 0; i < 16; i++) {
      if (currentPalette[i] != ansi[i]) {
        paletteDiffers = true;
        break;
      }
    }
    if (paletteDiffers) {
      final updated = List<RgbColor>.of(currentPalette);
      for (var i = 0; i < 16; i++) {
        updated[i] = ansi[i];
      }
      terminal.colorPaletteDefault = updated;
    }
  }
}

enum AppPalette {
  tunn,
  catppuccin,
  tokyoNight,
  dracula,
  nord,
  gruvbox,
  solarized,
  oneDark,
  rosePine,
  everforest,
  monokai,
  ayuDark,
  kanagawa,
  nightOwl,
  palenight,
  synthwave,
  githubDark,
  horizon,
  iceberg,
  sonokai,
  zenburn,
  carbonfox,
  poimandres,
}

/// To add a palette: add a value to [AppPalette], then add its `PaletteSpec`
/// case to `_paletteSpecFor` in `app_palette_data.dart`. The analyzer will
/// flag the missing case.
/// Only the values here are authored per palette; lighter shades and the
/// `*For(Brightness)` helpers in [AppPaletteDetails] are derived from them.
@immutable
class PaletteSpec {
  const PaletteSpec({
    required this.label,
    required this.caption,
    required this.accent,
    required this.accentSecondary,
    required this.canvas,
    required this.panel,
    required this.panelElevated,
    required this.hairline,
    required this.border,
    required this.foreground,
    required this.mutedForeground,
    required this.subtleForeground,
    required this.success,
    required this.warning,
    required this.danger,
    required this.canvasLight,
    required this.foregroundLight,
    required this.terminalDark,
    required this.terminalLight,
    this.accentLight,
    this.accentContrast,
    this.accentContrastLight,
    this.panelLight,
    this.panelElevatedLight,
    this.hairlineLight,
    this.borderLight,
    this.mutedForegroundLight,
    this.subtleForegroundLight,
    this.dangerLight,
    this.warningLight,
    this.keyBackground,
    this.keyEdge,
    this.keyActive,
    this.keyBackgroundLight,
    this.keyEdgeLight,
    this.keyActiveLight,
  });

  final String label;
  final String caption;
  final Color accent;
  final Color accentSecondary;
  final Color canvas;
  final Color panel;
  final Color panelElevated;
  final Color hairline;
  final Color border;
  final Color foreground;
  final Color mutedForeground;
  final Color subtleForeground;
  final Color success;
  final Color warning;
  final Color danger;
  final Color canvasLight;
  final Color foregroundLight;
  final AppTerminalTheme terminalDark;
  final AppTerminalTheme terminalLight;

  /// Optional light-mode / brightness-aware overrides. When null the derived
  /// value in [AppPaletteDetails] is used, so palettes that do not author them
  /// keep their existing appearance.
  final Color? accentLight;
  final Color? accentContrast;
  final Color? accentContrastLight;
  final Color? panelLight;
  final Color? panelElevatedLight;
  final Color? hairlineLight;
  final Color? borderLight;
  final Color? mutedForegroundLight;
  final Color? subtleForegroundLight;
  final Color? dangerLight;
  final Color? warningLight;

  /// Terminal key-bar tokens (Web `KeyBar`: `--key-bg` / `--key-edge` /
  /// `--key-active`). Null falls back to panel/border/canvas shades.
  final Color? keyBackground;
  final Color? keyEdge;
  final Color? keyActive;
  final Color? keyBackgroundLight;
  final Color? keyEdgeLight;
  final Color? keyActiveLight;
}

extension AppPaletteDetails on AppPalette {
  String get label => _spec.label;
  String get caption => _spec.caption;

  Color get seed => accent;

  Color get accent => _spec.accent;
  Color get accentSecondary => _spec.accentSecondary;
  Color get canvas => _spec.canvas;
  Color get panel => _spec.panel;
  Color get panelElevated => _spec.panelElevated;
  Color get hairline => _spec.hairline;
  Color get border => _spec.border;
  Color get foreground => _spec.foreground;
  Color get mutedForeground => _spec.mutedForeground;
  Color get subtleForeground => _spec.subtleForeground;
  Color get success => _spec.success;
  Color get warning => _spec.warning;
  Color get danger => _spec.danger;

  /// Brightness-aware tokens. `tunn` authors a darker light-mode accent so text
  /// and fills stay legible on the light canvas; palettes that do not author
  /// light overrides reuse their dark values (the previous behaviour).
  Color get accentLight => _spec.accentLight ?? accent;
  Color get dangerLight => _spec.dangerLight ?? danger;
  Color get warningLight => _spec.warningLight ?? warning;

  Color accentFor(Brightness b) => b == Brightness.dark ? accent : accentLight;
  Color dangerFor(Brightness b) => b == Brightness.dark ? danger : dangerLight;
  Color warningFor(Brightness b) =>
      b == Brightness.dark ? warning : warningLight;

  /// Foreground drawn on top of [accent] fills (buttons, FAB, selection).
  Color onAccentFor(Brightness b) => b == Brightness.dark
      ? (_spec.accentContrast ?? canvas)
      : (_spec.accentContrastLight ?? Colors.white);

  /// Terminal key-bar tokens, aligned with the web `KeyBar`.
  Color get keyBackground => _spec.keyBackground ?? panelElevated;
  Color get keyEdge => _spec.keyEdge ?? canvas;
  Color get keyActive => _spec.keyActive ?? panelElevated;

  Color keyBackgroundFor(Brightness b) => b == Brightness.dark
      ? keyBackground
      : (_spec.keyBackgroundLight ?? panelElevatedFor(b));
  Color keyEdgeFor(Brightness b) => b == Brightness.dark
      ? keyEdge
      : (_spec.keyEdgeLight ?? borderFor(b));
  Color keyActiveFor(Brightness b) => b == Brightness.dark
      ? keyActive
      : (_spec.keyActiveLight ?? hairlineFor(b));

  Color get accentSoft => accent.withValues(alpha: 0.16);
  Color get accentGlow => accent.withValues(alpha: 0.08);
  Color get accentOnDark => Color.lerp(accent, Colors.black, 0.55)!;

  Color get canvasLight => _spec.canvasLight;
  Color get panelLight =>
      _spec.panelLight ?? Color.lerp(canvasLight, Colors.white, 0.55)!;
  Color get panelElevatedLight => _spec.panelElevatedLight ?? Colors.white;
  Color get hairlineLight =>
      _spec.hairlineLight ?? Color.lerp(canvasLight, accent, 0.06)!;
  Color get borderLight =>
      _spec.borderLight ?? Color.lerp(canvasLight, accent, 0.16)!;
  Color get foregroundLight => _spec.foregroundLight;
  Color get mutedForegroundLight =>
      _spec.mutedForegroundLight ??
      Color.lerp(foregroundLight, canvasLight, 0.35)!;
  Color get subtleForegroundLight =>
      _spec.subtleForegroundLight ??
      Color.lerp(foregroundLight, canvasLight, 0.55)!;

  Color canvasFor(Brightness b) => b == Brightness.dark ? canvas : canvasLight;
  Color panelFor(Brightness b) => b == Brightness.dark ? panel : panelLight;
  Color panelElevatedFor(Brightness b) =>
      b == Brightness.dark ? panelElevated : panelElevatedLight;
  Color hairlineFor(Brightness b) =>
      b == Brightness.dark ? hairline : hairlineLight;
  Color borderFor(Brightness b) => b == Brightness.dark ? border : borderLight;
  Color foregroundFor(Brightness b) =>
      b == Brightness.dark ? foreground : foregroundLight;
  Color mutedForegroundFor(Brightness b) =>
      b == Brightness.dark ? mutedForeground : mutedForegroundLight;
  Color subtleForegroundFor(Brightness b) =>
      b == Brightness.dark ? subtleForeground : subtleForegroundLight;

  Color terminalBackgroundFor(Brightness b) => canvasFor(b);
  Color terminalPanelFor(Brightness b) => panelFor(b);
  Color terminalForegroundFor(Brightness b) => foregroundFor(b);
  Color terminalMutedForegroundFor(Brightness b) => mutedForegroundFor(b);
  Color terminalBorderFor(Brightness b) => hairlineFor(b);

  AppTerminalTheme terminalThemeFor(Brightness brightness) =>
      brightness == Brightness.dark ? terminalTheme : lightTerminalTheme;

  AppTerminalTheme get terminalTheme => _spec.terminalDark;
  AppTerminalTheme get lightTerminalTheme => _spec.terminalLight;

  PaletteSpec get _spec => _paletteSpecFor(this);
}
