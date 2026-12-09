import 'dart:ui';

/// Colour theme used by [TerminalPainter] for cursor, selection, and fallback
/// default foreground/background colours.
class TerminalTheme {
  const TerminalTheme({
    required this.cursor,
    required this.foreground,
    required this.background,
    this.selection = const Color(0x66FFFFFF),
  });

  final Color cursor;
  final Color foreground;
  final Color background;
  final Color selection;

  @override
  bool operator ==(Object other) {
    if (identical(this, other)) return true;
    return other is TerminalTheme &&
        other.cursor == cursor &&
        other.foreground == foreground &&
        other.background == background &&
        other.selection == selection;
  }

  @override
  int get hashCode => Object.hash(cursor, foreground, background, selection);
}
