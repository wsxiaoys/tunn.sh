import 'dart:ui';

import 'package:ghostty_dart/ghostty_dart.dart';

/// Converts a `ghostty_dart` [RgbColor] (`lib/src/core/color.dart`) into a
/// Flutter [Color].
Color _rgbToColor(RgbColor rgb) => Color.fromARGB(0xFF, rgb.r, rgb.g, rgb.b);

/// Plain-Dart per-cell visual attributes copied from `ghostty_dart`'s
/// [CellStyle] during [VtViewport.update].
///
/// Holds no engine handles. [VtCellAttributes.none] represents the default
/// style (no attributes set).
class VtCellAttributes {
  const VtCellAttributes({
    this.bold = false,
    this.italic = false,
    this.faint = false,
    this.inverse = false,
    this.invisible = false,
    this.strikethrough = false,
    this.underline = UnderlineStyle.none,
    this.underlineColor,
  });

  /// Default cell attributes (no flags, no underline, no underline colour).
  static const VtCellAttributes none = VtCellAttributes();

  /// Bold text (SGR 1).
  final bool bold;

  /// Italic text (SGR 3).
  final bool italic;

  /// Faint / dim text (SGR 2).
  final bool faint;

  /// Swapped foreground and background colours (SGR 7).
  final bool inverse;

  /// Hidden glyph (SGR 8); background is still painted.
  final bool invisible;

  /// Struck-through text (SGR 9).
  final bool strikethrough;

  /// Underline style (SGR 4 / 4:n); [UnderlineStyle.none] when not underlined.
  final UnderlineStyle underline;

  /// Resolved underline colour (SGR 58); `null` means use the foreground colour.
  final Color? underlineColor;

  /// Whether any underline style is active.
  bool get hasUnderline => underline != UnderlineStyle.none;

  @override
  bool operator ==(Object other) {
    if (identical(this, other)) return true;
    return other is VtCellAttributes &&
        other.bold == bold &&
        other.italic == italic &&
        other.faint == faint &&
        other.inverse == inverse &&
        other.invisible == invisible &&
        other.strikethrough == strikethrough &&
        other.underline == underline &&
        other.underlineColor == underlineColor;
  }

  @override
  int get hashCode => Object.hash(
    bold,
    italic,
    faint,
    inverse,
    invisible,
    strikethrough,
    underline,
    underlineColor,
  );

  @override
  String toString() {
    if (this == none) return 'VtCellAttributes.none';
    final parts = <String>[
      if (bold) 'bold',
      if (italic) 'italic',
      if (faint) 'faint',
      if (inverse) 'inverse',
      if (invisible) 'invisible',
      if (strikethrough) 'strikethrough',
      if (underline != UnderlineStyle.none) 'underline: ${underline.name}',
      if (underlineColor != null) 'underlineColor: $underlineColor',
    ];
    return 'VtCellAttributes(${parts.join(', ')})';
  }
}

/// One copied viewport row. Plain Dart — holds no engine handles.
class VtFrameRow {
  const VtFrameRow({
    required this.viewportY,
    required this.cells,
    required this.widths,
    required this.foregrounds,
    required this.backgrounds,
    required this.attributes,
    required this.isDirty,
  });

  /// 0-based row index in the visible viewport.
  final int viewportY;

  /// Per-column text (`''` for an empty cell or spacer).
  final List<String> cells;

  /// Per-column [CellWidth] (`narrow`, `wide`, `spacerTail`, `spacerHead`).
  final List<CellWidth> widths;

  /// Resolved per-column foreground colour; `null` means use the frame's
  /// [VtFrame.defaultForeground].
  final List<Color?> foregrounds;

  /// Resolved per-column background colour; `null` means use the frame's
  /// [VtFrame.defaultBackground].
  final List<Color?> backgrounds;

  /// Per-column text attributes copied from the engine's `CellStyle`.
  final List<VtCellAttributes> attributes;

  /// Whether this row changed since the last [VtViewport.clearDirty].
  final bool isDirty;
}

/// An immutable snapshot of one frame's visible viewport.
///
/// Every row and cell value is copied out of `ghostty_dart`'s
/// `RenderState.allRows` (`lib/src/render/render_state.dart`) during
/// [VtViewport.update], so a [VtFrame] remains valid across subsequent updates
/// and never retains a `RenderRow` handle.
class VtFrame {
  const VtFrame({
    required this.cols,
    required this.rows,
    required this.widthPx,
    required this.heightPx,
    required this.viewportRows,
    required this.cursor,
    required this.defaultForeground,
    required this.defaultBackground,
    required this.dirty,
    required this.dirtyRowIndices,
  });

  /// Viewport width in columns.
  final int cols;

  /// Viewport height in rows.
  final int rows;

  /// Viewport width in pixels (as reported by `VtTerminal.widthPx`).
  final double widthPx;

  /// Viewport height in pixels (as reported by `VtTerminal.heightPx`).
  final double heightPx;

  /// Visible viewport rows, index `0` == top viewport row.
  final List<VtFrameRow> viewportRows;

  /// Cursor state for this frame, or `null` if unavailable.
  final RenderCursor? cursor;

  /// Terminal default foreground colour (fallback when a cell's foreground is
  /// `null`).
  final Color defaultForeground;

  /// Terminal default background colour (fallback when a cell's background is
  /// `null`).
  final Color defaultBackground;

  /// Dirty level reported by `RenderState.dirty`.
  final RenderDirtyState dirty;

  /// `viewportY` of each dirty row in ascending order; empty when [dirty] is
  /// [RenderDirtyState.clean].
  final List<int> dirtyRowIndices;
}

/// Owns one `RenderState` over a [VtTerminal] and produces an immutable
/// [VtFrame] on each [update].
///
/// `RenderRow` (`lib/src/render/render_row.dart`) is iteration-scoped and
/// reused across rows; [update] copies every field into plain Dart lists inside
/// a single pass over `RenderState.allRows` so no native row handle escapes.
///
/// History is reached by scrolling the engine into the visible viewport via
/// [scrollViewport] or [scrollToBottom], then calling [update]. A scroll takes
/// effect only on the next [update] call; any [VtFrame] returned before a
/// scroll remains a valid immutable snapshot of the pre-scroll viewport.
class VtViewport {
  VtViewport({required this._terminal, RenderState? state})
    : _state = state ?? RenderState(),
      _ownsState = state == null;

  final VtTerminal _terminal;
  final RenderState _state;
  final bool _ownsState;

  /// Current terminal width in columns.
  int get cols => _terminal.cols;

  /// Current terminal height in rows.
  int get rows => _terminal.rows;

  /// Current terminal width in pixels.
  double get widthPx => _terminal.widthPx.toDouble();

  /// Current terminal height in pixels.
  double get heightPx => _terminal.heightPx.toDouble();

  /// Current viewport scrollbar state (`total`, `offset`, `length`,
  /// `isAtBottom`) from the underlying terminal.
  ViewportScrollbar get scrollbar => _terminal.scrollbar;

  /// Scrolls the terminal viewport to [target].
  ///
  /// The scrolled rows are reflected by the next [update] call; any [VtFrame]
  /// returned before this call remains a valid snapshot of the pre-scroll
  /// viewport.
  void scrollViewport(ViewportScroll target) {
    _terminal.scrollViewport(target);
  }

  /// Scrolls the terminal viewport to the bottom (active area).
  ///
  /// Equivalent to `scrollViewport(const ViewportScroll.bottom())`.
  void scrollToBottom() {
    scrollViewport(const ViewportScroll.bottom());
  }

  /// Updates the underlying `RenderState` from the terminal and returns an
  /// immutable [VtFrame] snapshot of the visible viewport.
  VtFrame update() {
    _state.update(_terminal);

    final colors = _state.colors;
    final defaultForeground = _rgbToColor(colors.foreground);
    final defaultBackground = _rgbToColor(colors.background);
    final dirty = _state.dirty;
    final cursor = _state.cursor;

    final viewportRows = <VtFrameRow>[];
    for (final row in _state.allRows) {
      final length = row.length;
      final cells = List<String>.filled(length, '');
      final widths = List<CellWidth>.filled(length, CellWidth.narrow);
      final foregrounds = List<Color?>.filled(length, null);
      final backgrounds = List<Color?>.filled(length, null);
      final attributes = List<VtCellAttributes>.filled(
        length,
        VtCellAttributes.none,
      );

      for (var x = 0; x < length; x++) {
        cells[x] = row.textAt(x);
        widths[x] = row.widthAt(x);

        final style = row.styleAt(x);
        final fgRgb = colors.resolve(style.foreground);
        if (fgRgb != null) {
          foregrounds[x] = _rgbToColor(fgRgb);
        }

        final bgRgb = colors.resolve(row.backgroundAt(x));
        if (bgRgb != null) {
          backgrounds[x] = _rgbToColor(bgRgb);
        }

        final ulRgb = colors.resolve(style.underlineColor);
        if (style.bold ||
            style.italic ||
            style.faint ||
            style.inverse ||
            style.invisible ||
            style.strikethrough ||
            style.underline != UnderlineStyle.none ||
            ulRgb != null) {
          attributes[x] = VtCellAttributes(
            bold: style.bold,
            italic: style.italic,
            faint: style.faint,
            inverse: style.inverse,
            invisible: style.invisible,
            strikethrough: style.strikethrough,
            underline: style.underline,
            underlineColor: ulRgb != null ? _rgbToColor(ulRgb) : null,
          );
        }
      }

      viewportRows.add(
        VtFrameRow(
          viewportY: row.viewportY,
          cells: List<String>.unmodifiable(cells),
          widths: List<CellWidth>.unmodifiable(widths),
          foregrounds: List<Color?>.unmodifiable(foregrounds),
          backgrounds: List<Color?>.unmodifiable(backgrounds),
          attributes: List<VtCellAttributes>.unmodifiable(attributes),
          isDirty: row.isDirty,
        ),
      );
    }

    final dirtyRowIndices = dirty == RenderDirtyState.clean
        ? const <int>[]
        : List<int>.unmodifiable([
            for (final row in _state.dirtyRows) row.viewportY,
          ]);

    return VtFrame(
      cols: _state.cols,
      rows: _state.rows,
      widthPx: _terminal.widthPx.toDouble(),
      heightPx: _terminal.heightPx.toDouble(),
      viewportRows: List<VtFrameRow>.unmodifiable(viewportRows),
      cursor: cursor,
      defaultForeground: defaultForeground,
      defaultBackground: defaultBackground,
      dirty: dirty,
      dirtyRowIndices: dirtyRowIndices,
    );
  }

  /// Marks the underlying `RenderState` clean (`RenderState.markClean`).
  void clearDirty() {
    _state.markClean();
  }

  /// Disposes the `RenderState` owned by this viewport (does NOT dispose the
  /// [VtTerminal]). If an external `RenderState` was supplied to the
  /// constructor, the caller retains ownership of it.
  void dispose() {
    if (_ownsState) {
      _state.dispose();
    }
  }
}
