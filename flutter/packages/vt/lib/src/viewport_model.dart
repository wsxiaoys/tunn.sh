import 'dart:typed_data';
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
    this.overline = false,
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

  /// Overlined text (SGR 53).
  final bool overline;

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
        other.overline == overline &&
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
    overline,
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
      if (overline) 'overline',
      if (underline != UnderlineStyle.none) 'underline: ${underline.name}',
      if (underlineColor != null) 'underlineColor: $underlineColor',
    ];
    return 'VtCellAttributes(${parts.join(', ')})';
  }
}

/// Converts a [CellWidth] into its terminal column span (`2` for wide, `1` for
/// narrow, `0` for spacer cells).
int _cellColumnWidth(CellWidth width) => switch (width) {
  CellWidth.wide => 2,
  CellWidth.narrow => 1,
  CellWidth.spacerTail || CellWidth.spacerHead || CellWidth.unknown => 0,
};

/// Builds a row's UTF-16 text from its per-column [cells] and [widths],
/// matching `conduit_vt`'s `BufferLine.getText` rules: trailing blank cells are
/// trimmed, wide characters are emitted once (skipping their trailing spacer
/// cell), and erased/never-written interior cells become U+0020 spaces.
String _buildRowText(List<String> cells, List<CellWidth> widths) {
  final cols = cells.length;
  var lastNonBlank = -1;
  for (var i = 0; i < cols; i++) {
    if (cells[i].isNotEmpty) {
      lastNonBlank = i;
    }
  }
  if (lastNonBlank < 0) return '';

  final buffer = StringBuffer();
  for (var i = 0; i <= lastNonBlank; i++) {
    final cell = cells[i];
    final cellWidth = _cellColumnWidth(widths[i]);
    if (cell.isNotEmpty && i + cellWidth <= cols) {
      buffer.write(cell);
    } else if (i > 0 && widths[i - 1] == CellWidth.wide) {
      // Second cell of a wide (double-width) character: already emitted.
    } else {
      // Erased or never-written interior cell: preserve on-screen spacing.
      buffer.writeCharCode(0x20);
    }
  }
  return buffer.toString();
}

/// One copied viewport row. Plain Dart — holds no engine handles.
///
/// **Row-coordinate contract:** [VtFrame] snapshots are **viewport-only**.
/// Every [VtFrameRow] is indexed by its visible viewport coordinate
/// ([viewportY], where `0` is the top row of the visible viewport), *not* a
/// scrollback/buffer row index. There is no scrollback row list on [VtFrame]:
/// rows outside the visible viewport must first be scrolled into view via
/// [VtViewport.scrollViewport] or [VtViewport.scrollToBottom], followed by a
/// fresh [VtViewport.update], before they can be read.
class VtFrameRow {
  const VtFrameRow({
    required this.viewportY,
    required this.cells,
    required this.widths,
    required this.foregrounds,
    required this.backgrounds,
    required this.attributes,
    required this.isDirty,
    this.selectionStart,
    this.selectionEnd,
    this.isWrapped = false,
    this.isWrapContinuation = false,
    this._text,
    this._hyperlinks,
  });

  /// 0-based row index in the visible viewport (`0` == top visible row).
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

  /// First selected column (inclusive) in this row, or `null` when no cell in
  /// this row is selected.
  final int? selectionStart;

  /// Last selected column (inclusive) in this row, or `null` when no cell in
  /// this row is selected.
  final int? selectionEnd;

  /// Whether this row is a soft-wrap continuation of the row above (its text
  /// is the tail of a line that reached the right margin).
  ///
  /// Matches `conduit_vt`'s `BufferLine.isWrapped` parity semantic and is
  /// backed by the engine's `GridRow.isWrapContinuation` bit: `false` on the
  /// first row of a soft-wrapped pair, `true` on every continuation row.
  ///
  /// Note: the engine's own `GridRow.isWrapped` flag marks the *other* side of
  /// a soft wrap (the row that wraps onto the next row) and is deliberately
  /// **not** what this field returns.
  ///
  /// Defaults to `false`.
  final bool isWrapped;

  /// The engine's own `GridRow.isWrapContinuation` flag, exposed under the
  /// engine's name.
  ///
  /// Always equal to [isWrapped] on rows produced by [VtViewport.update]
  /// ([isWrapped] is the app-parity name for the same bit). Defaults to
  /// `false`.
  final bool isWrapContinuation;

  final String? _text;
  final List<bool>? _hyperlinks;

  /// Exact UTF-16 text of this row, wide-character aware.
  ///
  /// Follows `conduit_vt`'s `BufferLine.getText` rules: trailing blank cells
  /// are omitted, each wide character is emitted once (its trailing spacer
  /// cell is skipped rather than turning into a space), and erased or
  /// never-written interior cells emit U+0020 spaces to preserve on-screen
  /// spacing. Because [cells] already holds each cell's full grapheme,
  /// surrogate pairs and combining marks are preserved intact.
  String get text => _text ?? _buildRowText(cells, widths);

  /// Base Unicode code point at column [x], or `0` for an empty or spacer cell
  /// (matches `conduit_vt`'s `BufferLine.getCodePoint`).
  ///
  /// Throws a [RangeError] if [x] is out of bounds (`0 <= x < cells.length`).
  int codePointAt(int x) {
    RangeError.checkValidIndex(x, cells, 'x');
    final cell = cells[x];
    return cell.isEmpty ? 0 : cell.runes.first;
  }

  /// [CellWidth] at column [x].
  ///
  /// Throws a [RangeError] if [x] is out of bounds (`0 <= x < widths.length`).
  CellWidth widthAt(int x) {
    RangeError.checkValidIndex(x, widths, 'x');
    return widths[x];
  }

  /// Whether column [x] belongs to an OSC 8 hyperlink.
  ///
  /// Throws a [RangeError] if [x] is out of bounds (`0 <= x < cells.length`).
  bool hasHyperlinkAt(int x) {
    RangeError.checkValidIndex(x, cells, 'x');
    final hyperlinks = _hyperlinks;
    if (hyperlinks == null || x >= hyperlinks.length) return false;
    return hyperlinks[x];
  }

  /// Whether column [x] is inside this row's selection span.
  bool isSelectedAt(int x) {
    final start = selectionStart;
    final end = selectionEnd;
    return start != null && end != null && x >= start && x <= end;
  }
}

/// Plain-Dart immutable copy of one image placement read from
/// `RenderState.imagePlacements` during [VtViewport.update].
///
/// Mirrors `ghostty_dart`'s [RenderImagePlacement] and holds no engine handles.
class VtImagePlacement {
  const VtImagePlacement({
    required this.protocol,
    required this.imageId,
    required this.imageGeneration,
    required this.layer,
    required this.z,
    required this.viewportCol,
    required this.viewportRow,
    required this.gridCols,
    required this.gridRows,
    required this.cellOffsetX,
    required this.cellOffsetY,
    required this.pixelWidth,
    required this.pixelHeight,
    required this.sourceX,
    required this.sourceY,
    required this.sourceWidth,
    required this.sourceHeight,
    this.kittyPlacementId,
    this.kittyKind,
  });

  /// Copies all fields from an engine [RenderImagePlacement].
  factory VtImagePlacement.fromRender(RenderImagePlacement p) =>
      VtImagePlacement(
        protocol: p.protocol,
        imageId: p.imageId,
        imageGeneration: p.imageGeneration,
        layer: p.layer,
        z: p.z,
        viewportCol: p.viewportCol,
        viewportRow: p.viewportRow,
        gridCols: p.gridCols,
        gridRows: p.gridRows,
        cellOffsetX: p.cellOffsetX,
        cellOffsetY: p.cellOffsetY,
        pixelWidth: p.pixelWidth,
        pixelHeight: p.pixelHeight,
        sourceX: p.sourceX,
        sourceY: p.sourceY,
        sourceWidth: p.sourceWidth,
        sourceHeight: p.sourceHeight,
        kittyPlacementId: p.kittyPlacementId,
        kittyKind: p.kittyKind,
      );

  /// The protocol the image came from; skip [ImageProtocol.unknown].
  final ImageProtocol protocol;

  /// The image id, unique within [protocol].
  final int imageId;

  /// Changes whenever the image's pixels change (including animation frames).
  final int imageGeneration;

  /// The layer to draw in.
  final ImageLayer layer;

  /// Z-index within [layer]; lower values are drawn first.
  final int z;

  /// Column of the top-left cell (0 is leftmost viewport column; may be < 0).
  final int viewportCol;

  /// Row of the top-left cell (0 is top viewport row; may be < 0).
  final int viewportRow;

  /// Number of cell columns the placement covers.
  final int gridCols;

  /// Number of cell rows the placement covers.
  final int gridRows;

  /// Horizontal pixel offset from the left edge of the top-left cell.
  final int cellOffsetX;

  /// Vertical pixel offset from the top edge of the top-left cell.
  final int cellOffsetY;

  /// Destination width in pixels.
  final int pixelWidth;

  /// Destination height in pixels.
  final int pixelHeight;

  /// Left edge of the source rectangle in image pixels.
  final int sourceX;

  /// Top edge of the source rectangle in image pixels.
  final int sourceY;

  /// Width of the source rectangle in image pixels.
  final int sourceWidth;

  /// Height of the source rectangle in image pixels.
  final int sourceHeight;

  /// Kitty-only placement id (0 if none), or `null` for other protocols.
  final int? kittyPlacementId;

  /// Kitty-only placement kind, or `null` for other protocols.
  final KittyPlacementKind? kittyKind;

  @override
  bool operator ==(Object other) {
    if (identical(this, other)) return true;
    return other is VtImagePlacement &&
        other.protocol == protocol &&
        other.imageId == imageId &&
        other.imageGeneration == imageGeneration &&
        other.layer == layer &&
        other.z == z &&
        other.viewportCol == viewportCol &&
        other.viewportRow == viewportRow &&
        other.gridCols == gridCols &&
        other.gridRows == gridRows &&
        other.cellOffsetX == cellOffsetX &&
        other.cellOffsetY == cellOffsetY &&
        other.pixelWidth == pixelWidth &&
        other.pixelHeight == pixelHeight &&
        other.sourceX == sourceX &&
        other.sourceY == sourceY &&
        other.sourceWidth == sourceWidth &&
        other.sourceHeight == sourceHeight &&
        other.kittyPlacementId == kittyPlacementId &&
        other.kittyKind == kittyKind;
  }

  @override
  int get hashCode => Object.hashAll([
    protocol,
    imageId,
    imageGeneration,
    layer,
    z,
    viewportCol,
    viewportRow,
    gridCols,
    gridRows,
    cellOffsetX,
    cellOffsetY,
    pixelWidth,
    pixelHeight,
    sourceX,
    sourceY,
    sourceWidth,
    sourceHeight,
    kittyPlacementId,
    kittyKind,
  ]);

  @override
  String toString() =>
      'VtImagePlacement($protocol #$imageId, $layer z=$z, '
      'cell ($viewportCol, $viewportRow) ${gridCols}x$gridRows, '
      '${pixelWidth}x${pixelHeight}px)';
}

/// Plain-Dart copy of an image's decoded pixel buffer returned by
/// [VtViewport.imagePixels].
///
/// Holds no engine handles.
class VtImagePixels {
  const VtImagePixels({
    required this.bytes,
    required this.width,
    required this.height,
    required this.format,
    this.generation = 0,
  });

  /// Uncompressed pixel bytes in [format], row by row from top-left.
  final Uint8List bytes;

  /// Image width in pixels.
  final int width;

  /// Image height in pixels.
  final int height;

  /// Pixel format of [bytes].
  final KittyImageFormat format;

  /// Engine image generation at the time [bytes] were read.
  final int generation;
}

/// An immutable snapshot of one frame's visible viewport.
///
/// Every row, cell value, and image placement is copied out of `ghostty_dart`'s
/// `RenderState` (`lib/src/render/render_state.dart`) during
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
    this.imagePlacements = const <VtImagePlacement>[],
    this.imagePlacementsGeneration = 0,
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

  /// Image placements visible in this frame, copied from
  /// `RenderState.imagePlacements`.
  final List<VtImagePlacement> imagePlacements;

  /// Generation counter from `RenderState.imagePlacementsGeneration`; changes
  /// whenever [imagePlacements] changes.
  final int imagePlacementsGeneration;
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

  static final bool _hasKittyGraphics = libghosttyVtBuildInfo.supports(
    VtFeature.kittyGraphics,
  );

  final VtTerminal _terminal;
  final RenderState _state;
  final bool _ownsState;
  int? _lastImagePlacementsGeneration;
  List<VtImagePlacement> _lastImagePlacements = const <VtImagePlacement>[];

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
  ///
  /// **Row-coordinate contract:** the returned [VtFrame.viewportRows] contains
  /// only visible viewport rows (`viewportY == 0` at the top of the viewport),
  /// not scrollback buffer rows. To read rows outside the current viewport,
  /// scroll them into view with [scrollViewport] or [scrollToBottom] and call
  /// [update] again.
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
      final hyperlinks = List<bool>.filled(length, false);

      for (var x = 0; x < length; x++) {
        cells[x] = row.textAt(x);
        widths[x] = row.widthAt(x);
        hyperlinks[x] = row.hasHyperlinkAt(x);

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
            style.overline ||
            style.underline != UnderlineStyle.none ||
            ulRgb != null) {
          attributes[x] = VtCellAttributes(
            bold: style.bold,
            italic: style.italic,
            faint: style.faint,
            inverse: style.inverse,
            invisible: style.invisible,
            strikethrough: style.strikethrough,
            overline: style.overline,
            underline: style.underline,
            underlineColor: ulRgb != null ? _rgbToColor(ulRgb) : null,
          );
        }
      }

      // Borrowed GridRef: coerce immediately to plain GridRow value; never
      // retain the GridRef handle across mutations.
      final gridRow = _terminal
          .gridRef(GridPoint.viewport(0, row.viewportY))
          ?.row;
      final isWrapContinuation = gridRow?.isWrapContinuation ?? false;

      viewportRows.add(
        VtFrameRow(
          viewportY: row.viewportY,
          cells: List<String>.unmodifiable(cells),
          widths: List<CellWidth>.unmodifiable(widths),
          foregrounds: List<Color?>.unmodifiable(foregrounds),
          backgrounds: List<Color?>.unmodifiable(backgrounds),
          attributes: List<VtCellAttributes>.unmodifiable(attributes),
          isDirty: row.isDirty,
          selectionStart: row.selectionStart,
          selectionEnd: row.selectionEnd,
          isWrapped: isWrapContinuation,
          isWrapContinuation: isWrapContinuation,
          text: _buildRowText(cells, widths),
          hyperlinks: List<bool>.unmodifiable(hyperlinks),
        ),
      );
    }

    final dirtyRowIndices = dirty == RenderDirtyState.clean
        ? const <int>[]
        : List<int>.unmodifiable([
            for (final row in _state.dirtyRows) row.viewportY,
          ]);

    final int imagePlacementsGeneration;
    final List<VtImagePlacement> imagePlacements;
    if (_hasKittyGraphics) {
      imagePlacementsGeneration = _state.imagePlacementsGeneration;
      if (_lastImagePlacementsGeneration != imagePlacementsGeneration) {
        final rawPlacements = _state.imagePlacements();
        _lastImagePlacements = rawPlacements.isEmpty
            ? const <VtImagePlacement>[]
            : List<VtImagePlacement>.unmodifiable([
                for (final p in rawPlacements) VtImagePlacement.fromRender(p),
              ]);
        _lastImagePlacementsGeneration = imagePlacementsGeneration;
      }
      imagePlacements = _lastImagePlacements;
    } else {
      imagePlacementsGeneration = 0;
      imagePlacements = const <VtImagePlacement>[];
    }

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
      imagePlacements: imagePlacements,
      imagePlacementsGeneration: imagePlacementsGeneration,
    );
  }

  /// Copies the decoded pixels of Kitty image [imageId] from the terminal's
  /// active screen storage, or returns `null` if Kitty graphics is unavailable,
  /// the image does not exist, or its pixels have not arrived yet.
  VtImagePixels? imagePixels(int imageId) {
    if (!_hasKittyGraphics) return null;
    final info = _terminal.kittyImage(imageId);
    if (info == null || !info.hasPixels) return null;
    final bytes = _terminal.kittyImagePixels(imageId);
    if (bytes == null) return null;
    return VtImagePixels(
      bytes: bytes,
      width: info.width,
      height: info.height,
      format: info.format,
      generation: info.generation,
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
