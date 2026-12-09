import 'dart:math' as math;

import 'package:flutter/foundation.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';
import 'package:ghostty_dart/ghostty_dart.dart';
import 'package:vt/src/image_layer.dart';
import 'package:vt/src/input.dart';
import 'package:vt/src/terminal_painter.dart';
import 'package:vt/src/terminal_text_style.dart';
import 'package:vt/src/terminal_theme.dart';
import 'package:vt/src/viewport_model.dart';

/// How text selection spans across multiple rows.
enum VtSelectionMode {
  /// Linear selection that flows from the end of one row to the start of the
  /// next.
  line,

  /// Rectangular (block) selection bounded by the start and end columns.
  block,
}

/// 0-based column and row offset inside the visible terminal viewport.
@immutable
final class VtCellOffset {
  const VtCellOffset(this.x, this.y);

  /// 0-based column index.
  final int x;

  /// 0-based viewport row index.
  final int y;

  /// Converts this offset into a `ghostty_dart` viewport [GridPoint].
  GridPoint toGridPoint() => GridPoint.viewport(x, y);

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is VtCellOffset && other.x == x && other.y == y;

  @override
  int get hashCode => Object.hash(x, y);

  @override
  String toString() => 'VtCellOffset($x, $y)';
}

/// A tappable target resolved at a viewport cell.
@immutable
sealed class VtTapTarget {
  const VtTapTarget();
}

/// An `http://` or `https://` URL target resolved at a tapped cell.
final class VtUrlTapTarget extends VtTapTarget {
  const VtUrlTapTarget(this.url);

  final String url;

  @override
  bool operator ==(Object other) =>
      identical(this, other) || other is VtUrlTapTarget && other.url == url;

  @override
  int get hashCode => url.hashCode;

  @override
  String toString() => 'VtUrlTapTarget($url)';
}

/// A file or directory path target resolved at a tapped cell (from an OSC 8
/// `file://` hyperlink or a custom resolver).
final class VtFilePathTapTarget extends VtTapTarget {
  const VtFilePathTapTarget({
    required this.rawPath,
    required this.fromOsc8,
    this.line,
    this.column,
  });

  final String rawPath;
  final bool fromOsc8;
  final int? line;
  final int? column;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is VtFilePathTapTarget &&
          other.rawPath == rawPath &&
          other.fromOsc8 == fromOsc8 &&
          other.line == line &&
          other.column == column;

  @override
  int get hashCode => Object.hash(rawPath, fromOsc8, line, column);

  @override
  String toString() =>
      'VtFilePathTapTarget(rawPath: $rawPath, fromOsc8: $fromOsc8, '
      'line: $line, column: $column)';
}

/// Resolves a [VtTapTarget] at [cell] inside [terminal], or returns `null` if
/// no tappable target sits under that cell.
typedef VtTapTargetResolver =
    VtTapTarget? Function(VtTerminal terminal, VtCellOffset cell);

const _kDefaultTheme = TerminalTheme(
  cursor: Color(0xFFFFFFFF),
  foreground: Color(0xFFE0E0E0),
  background: Color(0xFF101010),
);

/// Interactive terminal surface widget backed by `ghostty_dart`'s [VtTerminal]
/// and [VtViewport].
///
/// Renders frames through [TerminalPainter], drives scrollback through a
/// [ScrollController] + [VtViewport.scrollViewport], encodes keyboard events
/// through [VtKeyboard] / [VtKeyEventMapper], and drives engine-backed text
/// selection through [SelectionGesture] and [VtTerminalSelection].
class VtTerminalView extends StatefulWidget {
  const VtTerminalView(
    this.terminal, {
    super.key,
    this.viewport,
    this.imageLayer,
    this.theme = _kDefaultTheme,
    this.textStyle = const TerminalStyle(),
    this.textScaler,
    this.padding,
    this.backgroundOpacity = 1.0,
    this.focusNode,
    this.autofocus = false,
    this.readOnly = false,
    this.autoResize = true,
    this.alwaysShowCursor = false,
    this.mouseCursor = SystemMouseCursors.text,
    this.scrollController,
    this.scrollPhysics,
    this.scrollToBottomSignal,
    this.repaint,
    this.optionAsAlt = OptionAsAlt.none,
    this.selectionMode = VtSelectionMode.line,
    this.onInput,
    this.onKeyEvent,
    this.onTapTerminal,
    this.onTapUrl,
    this.onTapFilePath,
    this.onTapUp,
    this.tapTargetResolver,
  });

  /// The underlying `ghostty_dart` terminal rendered by this widget.
  final VtTerminal terminal;

  /// Optional external [VtViewport]. When omitted, the widget creates and owns
  /// its own [VtViewport] for [terminal].
  final VtViewport? viewport;

  /// Optional Kitty graphics image layer passed through to [TerminalPainter].
  final TerminalImageLayer? imageLayer;

  /// Palette-driven theme for cursor, selection, and fallback colours.
  final TerminalTheme theme;

  /// Typography configuration for [TerminalPainter].
  final TerminalStyle textStyle;

  /// Optional [TextScaler]; defaults to `MediaQuery.textScalerOf(context)`.
  final TextScaler? textScaler;

  /// Padding around the inner scrollable viewport.
  final EdgeInsets? padding;

  /// Opacity multiplier for [TerminalTheme.background].
  final double backgroundOpacity;

  /// Optional focus node for keyboard input.
  final FocusNode? focusNode;

  /// Whether this widget requests focus automatically when mounted.
  final bool autofocus;

  /// When true, key input and paste are suppressed and taps never request
  /// focus.
  final bool readOnly;

  /// When true, layout size changes resize [terminal] to match the available
  /// cell grid.
  final bool autoResize;

  /// When true, the cursor is painted as focused even while unfocused.
  final bool alwaysShowCursor;

  /// Mouse cursor shown while hovering over the terminal surface.
  final MouseCursor mouseCursor;

  /// Scroll controller driving the inner [Scrollable] viewport.
  final ScrollController? scrollController;

  /// Optional scroll physics for the inner [Scrollable] viewport.
  final ScrollPhysics? scrollPhysics;

  /// Snap-to-bottom signal. Whenever it notifies, the view jumps to the bottom
  /// and re-arms follow-bottom even if already at the bottom.
  final ValueListenable<int>? scrollToBottomSignal;

  /// Optional listenable notified whenever [terminal] receives new output so
  /// the widget pulls a fresh [VtFrame] and repaints.
  final Listenable? repaint;

  /// macOS/iOS Option-as-Alt policy forwarded to [VtKeyboard] and
  /// [VtKeyEventMapper].
  final OptionAsAlt optionAsAlt;

  /// Initial selection mode ([VtSelectionMode.line] or
  /// [VtSelectionMode.block]).
  final VtSelectionMode selectionMode;

  /// Called with encoded terminal bytes whenever a key event produces output.
  final ValueChanged<Uint8List>? onInput;

  /// Optional high-priority key event interceptor run before [VtKeyboard].
  final FocusOnKeyEventCallback? onKeyEvent;

  /// Invoked on every primary tap on the terminal surface.
  final VoidCallback? onTapTerminal;

  /// Invoked with an `http://` / `https://` URL resolved under the tapped cell.
  final ValueChanged<String>? onTapUrl;

  /// Invoked with a file path target resolved under the tapped cell.
  final ValueChanged<VtFilePathTapTarget>? onTapFilePath;

  /// Invoked on a primary tap with the raw [TapUpDetails] and tapped viewport
  /// [VtCellOffset].
  final void Function(TapUpDetails details, VtCellOffset cell)? onTapUp;

  /// Optional custom tap-target resolver. When `null`, [VtTerminalView] falls
  /// back to reading OSC 8 `hyperlinkUri` from [terminal].
  final VtTapTargetResolver? tapTargetResolver;

  @override
  State<VtTerminalView> createState() => VtTerminalViewState();
}

/// Public state for [VtTerminalView], exposing viewport scrolling, selection,
/// clipboard copy, and paste controls.
class VtTerminalViewState extends State<VtTerminalView> {
  static const _bottomEpsilon = 0.5;
  static const _doubleTapInterval = Duration(milliseconds: 500);
  static const _doubleTapDistance = 24.0;

  final _scrollableKey = GlobalKey<ScrollableState>();
  final _viewportKey = GlobalKey();
  final _contextMenuController = ContextMenuController();

  late FocusNode _focusNode;
  late ScrollController _scrollController;
  late VtViewport _viewport;
  late VtKeyboard _keyboard;
  late SelectionGesture _selectionGesture;
  late TerminalPainter _painter;
  late VtFrame _frame;
  late VtSelectionMode _selectionMode;

  bool _stickToBottom = true;
  bool _syncingScrollOffset = false;
  bool _selectionClearedByTapDown = false;
  bool _longPressActive = false;

  _VtViewportRenderBox? get _renderBox =>
      _viewportKey.currentContext?.findRenderObject() as _VtViewportRenderBox?;

  /// Current scrollbar state `(total, offset, length)` reported by the engine.
  ViewportScrollbar get scrollbar => _viewport.scrollbar;

  /// Whether the viewport is currently pinned to follow new output at the
  /// bottom.
  bool get isStickingToBottom => _stickToBottom;

  /// Current active selection in the terminal engine, or `null` if none.
  VtSelection? get selection => widget.terminal.selection;

  /// Whether the terminal currently has an active selection.
  bool get hasSelection => widget.terminal.selection != null;

  /// Current selection mode ([VtSelectionMode.line] or
  /// [VtSelectionMode.block]).
  VtSelectionMode get selectionMode => _selectionMode;

  /// Measured size of one narrow terminal cell in logical pixels.
  Size get cellSize => _painter.cellSize;

  @override
  void initState() {
    super.initState();
    _focusNode = widget.focusNode ?? FocusNode();
    _focusNode.addListener(_handleFocusChanged);
    _scrollController = widget.scrollController ?? ScrollController();
    _viewport = widget.viewport ?? VtViewport(terminal: widget.terminal);
    _keyboard = VtKeyboard(widget.terminal, optionAsAlt: widget.optionAsAlt);
    _selectionGesture = SelectionGesture(
      widget.terminal,
      repeatInterval: _doubleTapInterval,
      repeatDistance: _doubleTapDistance,
    );
    _painter = TerminalPainter(
      theme: widget.theme,
      textStyle: widget.textStyle,
      imageLayer: widget.imageLayer,
    );
    _selectionMode = widget.selectionMode;
    _frame = _viewport.update();

    widget.scrollToBottomSignal?.addListener(_handleScrollToBottomSignal);
    widget.repaint?.addListener(refresh);
  }

  @override
  void didUpdateWidget(covariant VtTerminalView oldWidget) {
    super.didUpdateWidget(oldWidget);

    if (oldWidget.focusNode != widget.focusNode) {
      _focusNode.removeListener(_handleFocusChanged);
      if (oldWidget.focusNode == null) {
        _focusNode.dispose();
      }
      _focusNode = widget.focusNode ?? FocusNode();
      _focusNode.addListener(_handleFocusChanged);
    }

    if (oldWidget.scrollController != widget.scrollController) {
      if (oldWidget.scrollController == null) {
        _scrollController.dispose();
      }
      _scrollController = widget.scrollController ?? ScrollController();
    }

    if (oldWidget.scrollToBottomSignal != widget.scrollToBottomSignal) {
      oldWidget.scrollToBottomSignal?.removeListener(
        _handleScrollToBottomSignal,
      );
      widget.scrollToBottomSignal?.addListener(_handleScrollToBottomSignal);
    }

    if (oldWidget.repaint != widget.repaint) {
      oldWidget.repaint?.removeListener(refresh);
      widget.repaint?.addListener(refresh);
    }

    final terminalChanged = oldWidget.terminal != widget.terminal;
    if (terminalChanged || oldWidget.viewport != widget.viewport) {
      if (oldWidget.viewport == null) {
        _viewport.dispose();
      }
      _viewport = widget.viewport ?? VtViewport(terminal: widget.terminal);
    }

    if (terminalChanged || oldWidget.optionAsAlt != widget.optionAsAlt) {
      _keyboard.dispose();
      _keyboard = VtKeyboard(widget.terminal, optionAsAlt: widget.optionAsAlt);
    }

    if (terminalChanged) {
      _selectionGesture.dispose();
      _selectionGesture = SelectionGesture(
        widget.terminal,
        repeatInterval: _doubleTapInterval,
        repeatDistance: _doubleTapDistance,
      );
      _hideSelectionToolbar();
    }

    if (oldWidget.imageLayer != widget.imageLayer) {
      _painter.dispose();
      _painter = TerminalPainter(
        theme: widget.theme,
        textStyle: widget.textStyle,
        imageLayer: widget.imageLayer,
      );
    } else {
      _painter.theme = widget.theme;
      _painter.textStyle = widget.textStyle;
    }

    if (oldWidget.selectionMode != widget.selectionMode) {
      _selectionMode = widget.selectionMode;
    }

    _frame = _viewport.update();
  }

  @override
  void dispose() {
    _hideSelectionToolbar();
    widget.scrollToBottomSignal?.removeListener(_handleScrollToBottomSignal);
    widget.repaint?.removeListener(refresh);
    _focusNode.removeListener(_handleFocusChanged);
    if (widget.focusNode == null) {
      _focusNode.dispose();
    }
    if (widget.scrollController == null) {
      _scrollController.dispose();
    }
    if (widget.viewport == null) {
      _viewport.dispose();
    }
    _keyboard.dispose();
    _selectionGesture.dispose();
    _painter.dispose();
    super.dispose();
  }

  /// Pulls a fresh [VtFrame] from [VtViewport], maintains the follow-bottom
  /// pin when armed, and schedules a repaint.
  void refresh() {
    if (!mounted) return;
    if (_stickToBottom && !_viewport.scrollbar.isAtBottom) {
      _viewport.scrollToBottom();
    }
    _frame = _viewport.update();
    final box = _renderBox;
    if (box != null) {
      box.updateFrame(
        _frame,
        stickToBottom: _stickToBottom,
        markLayout: true,
      );
    } else {
      setState(() {});
    }
  }

  /// Jumps to the bottom of the scrollback buffer and re-arms follow-bottom so
  /// subsequent output tracks the bottom even when already at the bottom.
  void scrollToBottom() {
    _stickToBottom = true;
    _viewport.scrollToBottom();
    _frame = _viewport.update();

    final box = _renderBox;
    box?.updateFrame(_frame, stickToBottom: true, markLayout: true);

    final position = _scrollableKey.currentState?.position;
    if (position != null && position.hasContentDimensions) {
      _syncingScrollOffset = true;
      try {
        position.jumpTo(position.maxScrollExtent);
      } finally {
        _syncingScrollOffset = false;
      }
    }
    _stickToBottom = true;
  }

  /// Updates the active selection mode ([VtSelectionMode.line] or
  /// [VtSelectionMode.block]).
  void setSelectionMode(VtSelectionMode mode) {
    _selectionMode = mode;
  }

  /// Installs a selection between [start] and [end] in the terminal engine.
  ///
  /// Uses [mode] if provided, otherwise [selectionMode].
  void setSelection(
    GridPoint start,
    GridPoint end, {
    VtSelectionMode? mode,
  }) {
    final effectiveMode = mode ?? _selectionMode;
    _selectionMode = effectiveMode;
    final sel = widget.terminal.selectRange(
      start,
      end,
      rectangle: effectiveMode == VtSelectionMode.block,
    );
    widget.terminal.selection = sel;
    _refreshAfterSelectionChange();
  }

  /// Clears any active selection in the terminal engine and hides the
  /// selection context menu.
  void clearSelection() {
    widget.terminal.selection = null;
    _hideSelectionToolbar();
    _refreshAfterSelectionChange();
  }

  /// Selects all non-blank content in the active screen (including scrollback)
  /// and refreshes the display.
  void selectAll() {
    final sel = widget.terminal.selectAll();
    widget.terminal.selection = sel;
    _refreshAfterSelectionChange();
    if (sel != null) {
      _showSelectionToolbar();
    }
  }

  /// Copies the current selection to the system [Clipboard], clears the
  /// selection, and returns the copied text (or `null` if nothing is
  /// selected).
  Future<String?> copySelection() async {
    final sel = widget.terminal.selection;
    if (sel == null) {
      _hideSelectionToolbar();
      return null;
    }
    final formatter = TerminalFormatter(
      widget.terminal,
      unwrap: true,
    );
    final String text;
    try {
      text = formatter.formatText(selection: sel);
    } finally {
      formatter.dispose();
    }
    await Clipboard.setData(ClipboardData(text: text));
    if (!mounted) {
      return text;
    }
    _hideSelectionToolbar();
    clearSelection();
    return text;
  }

  /// Pastes [text] through [VtKeyboard.paste].
  ///
  /// Returns [PasteResult.rejected] without writing when [VtTerminalView.readOnly]
  /// is true.
  PasteResult paste(
    String text, {
    bool allowUnsafe = false,
    PasteSource source = PasteSource.clipboard,
  }) {
    if (widget.readOnly) {
      return PasteResult.rejected;
    }
    scrollToBottom();
    return _keyboard.paste(text, allowUnsafe: allowUnsafe, source: source);
  }

  /// Reads plain text from the system [Clipboard] and pastes it through
  /// [paste]. Returns `null` if the clipboard has no text.
  Future<PasteResult?> pasteFromClipboard({bool allowUnsafe = false}) async {
    if (widget.readOnly) {
      return PasteResult.rejected;
    }
    final data = await Clipboard.getData(Clipboard.kTextPlain);
    if (!mounted) {
      return null;
    }
    final text = data?.text;
    if (text == null || text.isEmpty) {
      return null;
    }
    return paste(text, allowUnsafe: allowUnsafe);
  }

  /// Maps a viewport-local [Offset] into a clamped 0-based [VtCellOffset].
  VtCellOffset localPositionToCell(Offset localPosition) {
    final size = _painter.cellSize;
    final cols = math.max(1, _frame.cols);
    final rows = math.max(1, _frame.rows);
    final x = size.width > 0
        ? (localPosition.dx / size.width).floor().clamp(0, cols - 1)
        : 0;
    final y = size.height > 0
        ? (localPosition.dy / size.height).floor().clamp(0, rows - 1)
        : 0;
    return VtCellOffset(x, y);
  }

  void _handleScrollToBottomSignal() {
    scrollToBottom();
  }

  void _handleFocusChanged() {
    _renderBox?.hasFocus = _effectiveHasFocus;
  }

  bool get _effectiveHasFocus => widget.alwaysShowCursor || _focusNode.hasFocus;

  void _refreshAfterSelectionChange() {
    _frame = _viewport.update();
    final box = _renderBox;
    if (box != null) {
      box.updateFrame(
        _frame,
        stickToBottom: _stickToBottom,
        markLayout: false,
      );
    } else if (mounted) {
      setState(() {});
    }
  }

  SelectionGestureGeometry _selectionGeometry() {
    final cell = _painter.cellSize;
    final box = _renderBox;
    final screenHeight = box != null && box.hasSize && box.size.height >= 1
        ? box.size.height.round()
        : math.max(1, (_frame.rows * cell.height).round());
    return SelectionGestureGeometry(
      columns: math.max(1, _frame.cols),
      cellWidth: math.max(1, cell.width.round()),
      screenHeight: math.max(1, screenHeight),
    );
  }

  ({double x, double y}) _surfacePos(Offset localPosition) =>
      (x: localPosition.dx, y: localPosition.dy);

  void _handleTapDown(TapDownDetails details) {
    if (widget.terminal.selection != null) {
      clearSelection();
      _selectionClearedByTapDown = true;
    } else {
      _selectionClearedByTapDown = false;
    }
  }

  void _handleTapUp(TapUpDetails details) {
    final cell = localPositionToCell(details.localPosition);
    widget.onTapUp?.call(details, cell);
    widget.onTapTerminal?.call();

    if (widget.onTapUrl != null || widget.onTapFilePath != null) {
      final resolver = widget.tapTargetResolver ?? _defaultTapTargetResolver;
      final target = resolver(widget.terminal, cell);
      switch (target) {
        case VtUrlTapTarget(:final url):
          widget.onTapUrl?.call(url);
        case VtFilePathTapTarget():
          widget.onTapFilePath?.call(target);
        case null:
          break;
      }
    }

    if (_selectionClearedByTapDown) {
      _selectionClearedByTapDown = false;
      return;
    }

    if (!widget.readOnly) {
      _focusNode.requestFocus();
    }
  }

  void _handleDoubleTapDown(TapDownDetails details) {
    final cell = localPositionToCell(details.localPosition);
    final point = cell.toGridPoint();
    final pos = _surfacePos(details.localPosition);

    _selectionGesture.reset();
    _selectionGesture.press(point, position: pos, time: Duration.zero);
    _selectionGesture.release(point);
    final sel = _selectionGesture.press(
      point,
      position: pos,
      time: const Duration(milliseconds: 50),
    );
    _selectionGesture.release(point);

    widget.terminal.selection = sel;
    _refreshAfterSelectionChange();
    if (sel != null) {
      _showSelectionToolbar();
    } else {
      _hideSelectionToolbar();
    }
  }

  void _handleLongPressStart(LongPressStartDetails details) {
    final cell = localPositionToCell(details.localPosition);
    final point = cell.toGridPoint();
    final pos = _surfacePos(details.localPosition);

    _longPressActive = true;
    _hideSelectionToolbar();
    _selectionGesture.reset();
    _selectionGesture.press(point, position: pos, time: Duration.zero);

    final initial = widget.terminal.selectRange(
      point,
      point,
      rectangle: _selectionMode == VtSelectionMode.block,
    );
    widget.terminal.selection = initial;
    _refreshAfterSelectionChange();
  }

  void _handleLongPressMoveUpdate(LongPressMoveUpdateDetails details) {
    if (!_longPressActive) return;
    final cell = localPositionToCell(details.localPosition);
    final point = cell.toGridPoint();
    final pos = _surfacePos(details.localPosition);
    final sel = _selectionGesture.drag(
      point,
      geometry: _selectionGeometry(),
      position: pos,
      rectangle: _selectionMode == VtSelectionMode.block,
    );
    if (sel != null) {
      widget.terminal.selection = sel;
      _refreshAfterSelectionChange();
    }
  }

  void _handleLongPressEnd(LongPressEndDetails details) {
    if (!_longPressActive) return;
    _longPressActive = false;
    final cell = localPositionToCell(details.localPosition);
    _selectionGesture.release(cell.toGridPoint());
    if (hasSelection) {
      _showSelectionToolbar();
    }
  }

  void _handleLongPressCancel() {
    if (!_longPressActive) return;
    _longPressActive = false;
    _selectionGesture.reset();
  }

  KeyEventResult _handleKeyEvent(FocusNode node, KeyEvent event) {
    final overrideResult = widget.onKeyEvent?.call(node, event);
    if (overrideResult != null && overrideResult != KeyEventResult.ignored) {
      return overrideResult;
    }

    if (widget.readOnly) {
      return KeyEventResult.ignored;
    }

    final mapper = VtKeyEventMapper(
      keyboard: HardwareKeyboard.instance,
      platform: defaultTargetPlatform,
      optionAsAlt: widget.optionAsAlt,
    );
    final vtEvent = mapper.map(event);
    final bytes = _keyboard.encode(vtEvent);
    if (bytes.isEmpty) {
      return KeyEventResult.ignored;
    }

    scrollToBottom();
    widget.onInput?.call(bytes);
    return KeyEventResult.handled;
  }

  bool _handleScrollNotification(ScrollNotification notification) {
    final metrics = notification.metrics;
    final atBottom = metrics.pixels >= metrics.maxScrollExtent - _bottomEpsilon;

    if (notification is UserScrollNotification) {
      if (notification.direction == ScrollDirection.forward) {
        _stickToBottom = false;
      } else if (notification.direction == ScrollDirection.reverse &&
          atBottom) {
        _stickToBottom = true;
      }
      return false;
    }

    if (notification is ScrollUpdateNotification) {
      final delta = notification.scrollDelta ?? 0.0;
      if (atBottom && delta >= 0) {
        _stickToBottom = true;
      } else if (delta < 0) {
        _stickToBottom = false;
      }
      return false;
    }

    if (notification is ScrollEndNotification) {
      if (atBottom) {
        _stickToBottom = true;
      }
      return false;
    }

    return false;
  }

  void _handleViewportScrollPixels(double pixels) {
    if (_syncingScrollOffset) return;
    final lineHeight = _painter.cellSize.height;
    if (lineHeight <= 0) return;

    final bar = _viewport.scrollbar;
    final maxRow = math.max(0, bar.total - bar.length);
    final targetRow = (pixels / lineHeight).round().clamp(0, maxRow);

    if (targetRow != bar.offset) {
      if (targetRow >= maxRow && _stickToBottom) {
        _viewport.scrollToBottom();
      } else {
        _viewport.scrollViewport(ViewportScroll.delta(targetRow - bar.offset));
      }
      _frame = _viewport.update();
      _renderBox?.updateFrame(
        _frame,
        stickToBottom: _stickToBottom,
        markLayout: false,
      );
      _hideSelectionToolbar();
    }
  }

  void _handleViewportResize(
    int cols,
    int rows,
    int cellWidthPx,
    int cellHeightPx,
  ) {
    widget.terminal.resize(
      cols,
      rows,
      cellWidthPx: cellWidthPx,
      cellHeightPx: cellHeightPx,
    );
    _frame = _viewport.update();
    _renderBox?.frame = _frame;
  }

  Rect? _globalSelectionRect() {
    final box = _renderBox;
    if (box == null || !box.hasSize) return null;

    int? minCol;
    int? maxCol;
    int? minRow;
    int? maxRow;

    for (final row in _frame.viewportRows) {
      final start = row.selectionStart;
      final end = row.selectionEnd;
      if (start == null || end == null) continue;
      minCol = minCol == null ? start : math.min(minCol, start);
      maxCol = maxCol == null ? end : math.max(maxCol, end);
      minRow = minRow == null ? row.viewportY : math.min(minRow, row.viewportY);
      maxRow = maxRow == null ? row.viewportY : math.max(maxRow, row.viewportY);
    }

    if (minCol == null || maxCol == null || minRow == null || maxRow == null) {
      return null;
    }

    final cell = _painter.cellSize;
    final localRect = Rect.fromLTRB(
      minCol * cell.width,
      minRow * cell.height,
      (maxCol + 1) * cell.width,
      (maxRow + 1) * cell.height,
    );
    return box.localToGlobal(localRect.topLeft) & localRect.size;
  }

  void _showSelectionToolbar() {
    if (!mounted || !hasSelection) return;
    if (Overlay.maybeOf(context) == null) return;

    final box = _renderBox;
    final selectionRect = _globalSelectionRect();
    if (box == null || !box.hasSize || selectionRect == null) return;

    final viewport = box.localToGlobal(Offset.zero) & box.size;
    if (!selectionRect.overlaps(viewport)) return;
    final rect = selectionRect.intersect(viewport);

    _contextMenuController.show(
      context: context,
      contextMenuBuilder: (context) {
        return _VtSelectionToolbar(
          anchor: rect.topCenter,
          theme: widget.theme,
          onCopy: copySelection,
          onSelectAll: selectAll,
        );
      },
    );
  }

  void _hideSelectionToolbar() {
    if (_contextMenuController.isShown) {
      _contextMenuController.remove();
    }
  }

  ViewportScrollbar _readScrollbar() => _viewport.scrollbar;

  @override
  Widget build(BuildContext context) {
    final textScaler =
        widget.textScaler ??
        MediaQuery.maybeTextScalerOf(context) ??
        TextScaler.noScaling;
    _painter.textScaler = textScaler;

    Widget child = NotificationListener<ScrollNotification>(
      onNotification: _handleScrollNotification,
      child: Scrollable(
        key: _scrollableKey,
        controller: _scrollController,
        physics: widget.scrollPhysics,
        viewportBuilder: (context, offset) {
          return _VtViewportRenderWidget(
            key: _viewportKey,
            painter: _painter,
            frame: _frame,
            offset: offset,
            hasFocus: _effectiveHasFocus,
            autoResize: widget.autoResize,
            stickToBottom: _stickToBottom,
            scrollbarProvider: _readScrollbar,
            onScrollPixelsChanged: _handleViewportScrollPixels,
            onResize: _handleViewportResize,
          );
        },
      ),
    );

    child = Focus(
      focusNode: _focusNode,
      autofocus: widget.autofocus,
      onKeyEvent: _handleKeyEvent,
      child: child,
    );

    child = GestureDetector(
      behavior: HitTestBehavior.translucent,
      onTapDown: _handleTapDown,
      onTapUp: _handleTapUp,
      onDoubleTapDown: _handleDoubleTapDown,
      onDoubleTap: () {},
      onLongPressStart: _handleLongPressStart,
      onLongPressMoveUpdate: _handleLongPressMoveUpdate,
      onLongPressEnd: _handleLongPressEnd,
      onLongPressCancel: _handleLongPressCancel,
      child: child,
    );

    child = MouseRegion(cursor: widget.mouseCursor, child: child);

    return Container(
      color: widget.theme.background.withValues(
        alpha: widget.theme.background.a * widget.backgroundOpacity,
      ),
      padding: widget.padding,
      child: child,
    );
  }
}

VtTapTarget? _defaultTapTargetResolver(VtTerminal terminal, VtCellOffset cell) {
  final ref = terminal.gridRef(cell.toGridPoint());
  final hyperlink = ref?.hyperlinkUri;
  if (hyperlink == null || hyperlink.isEmpty) {
    return null;
  }
  final uri = Uri.tryParse(hyperlink);
  if (uri == null) {
    return null;
  }
  if (uri.scheme == 'http' || uri.scheme == 'https') {
    return VtUrlTapTarget(hyperlink);
  }
  if (uri.scheme == 'file') {
    final rawUriPath = uri.host == '~' ? '~${uri.path}' : uri.path;
    final decoded = _decodePercentEncodedPath(rawUriPath);
    if (decoded.isEmpty) {
      return null;
    }
    return VtFilePathTapTarget(rawPath: decoded, fromOsc8: true);
  }
  return null;
}

String _decodePercentEncodedPath(String path) {
  if (!path.contains('%')) {
    return path;
  }
  return path
      .split('/')
      .map((segment) {
        if (!segment.contains('%')) return segment;
        try {
          return Uri.decodeComponent(segment);
        } on ArgumentError {
          return segment;
        }
      })
      .join('/');
}

class _VtViewportRenderWidget extends LeafRenderObjectWidget {
  const _VtViewportRenderWidget({
    super.key,
    required this.painter,
    required this.frame,
    required this.offset,
    required this.hasFocus,
    required this.autoResize,
    required this.stickToBottom,
    required this.scrollbarProvider,
    required this.onScrollPixelsChanged,
    required this.onResize,
  });

  final TerminalPainter painter;
  final VtFrame frame;
  final ViewportOffset offset;
  final bool hasFocus;
  final bool autoResize;
  final bool stickToBottom;
  final ViewportScrollbar Function() scrollbarProvider;
  final ValueChanged<double> onScrollPixelsChanged;
  final void Function(int cols, int rows, int cellWidthPx, int cellHeightPx)
  onResize;

  @override
  _VtViewportRenderBox createRenderObject(BuildContext context) {
    return _VtViewportRenderBox(
      painter: painter,
      frame: frame,
      offset: offset,
      hasFocus: hasFocus,
      autoResize: autoResize,
      stickToBottom: stickToBottom,
      scrollbarProvider: scrollbarProvider,
      onScrollPixelsChanged: onScrollPixelsChanged,
      onResize: onResize,
    );
  }

  @override
  void updateRenderObject(
    BuildContext context,
    _VtViewportRenderBox renderObject,
  ) {
    renderObject
      ..painter = painter
      ..frame = frame
      ..offset = offset
      ..hasFocus = hasFocus
      ..autoResize = autoResize
      ..stickToBottom = stickToBottom
      ..scrollbarProvider = scrollbarProvider
      ..onScrollPixelsChanged = onScrollPixelsChanged
      ..onResize = onResize;
  }
}

class _VtViewportRenderBox extends RenderBox {
  _VtViewportRenderBox({
    required this._painter,
    required this._frame,
    required this._offset,
    required this._hasFocus,
    required this._autoResize,
    required this._stickToBottom,
    required this.scrollbarProvider,
    required this.onScrollPixelsChanged,
    required this.onResize,
  }) : _lastCellSize = _painter.cellSize;

  TerminalPainter _painter;
  Size _lastCellSize;

  set painter(TerminalPainter value) {
    final nextCellSize = value.cellSize;
    final cellSizeChanged = nextCellSize != _lastCellSize;
    if (identical(_painter, value)) {
      if (cellSizeChanged) {
        _lastCellSize = nextCellSize;
        markNeedsLayout();
      }
      markNeedsPaint();
      return;
    }
    _painter = value;
    _lastCellSize = nextCellSize;
    markNeedsLayout();
  }

  VtFrame _frame;
  set frame(VtFrame value) {
    if (identical(_frame, value)) return;
    _frame = value;
    markNeedsPaint();
  }

  ViewportOffset _offset;
  set offset(ViewportOffset value) {
    if (identical(_offset, value)) return;
    if (attached) {
      _offset.removeListener(_handleOffsetChanged);
    }
    _offset = value;
    if (attached) {
      _offset.addListener(_handleOffsetChanged);
    }
    markNeedsLayout();
  }

  bool _hasFocus;
  set hasFocus(bool value) {
    if (_hasFocus == value) return;
    _hasFocus = value;
    markNeedsPaint();
  }

  bool _autoResize;
  set autoResize(bool value) {
    if (_autoResize == value) return;
    _autoResize = value;
    markNeedsLayout();
  }

  bool _stickToBottom;
  set stickToBottom(bool value) {
    if (_stickToBottom == value) return;
    _stickToBottom = value;
    markNeedsLayout();
  }

  ViewportScrollbar Function() scrollbarProvider;
  ValueChanged<double> onScrollPixelsChanged;
  void Function(int cols, int rows, int cellWidthPx, int cellHeightPx) onResize;

  void updateFrame(
    VtFrame newFrame, {
    required bool stickToBottom,
    required bool markLayout,
  }) {
    _frame = newFrame;
    _stickToBottom = stickToBottom;
    if (markLayout) {
      markNeedsLayout();
    }
    markNeedsPaint();
  }

  @override
  void attach(PipelineOwner owner) {
    super.attach(owner);
    _offset.addListener(_handleOffsetChanged);
  }

  @override
  void detach() {
    _offset.removeListener(_handleOffsetChanged);
    super.detach();
  }

  void _handleOffsetChanged() {
    onScrollPixelsChanged(_offset.pixels);
  }

  @override
  bool get sizedByParent => true;

  @override
  Size computeDryLayout(BoxConstraints constraints) => constraints.biggest;

  @override
  void performLayout() {
    final cell = _painter.cellSize;
    _lastCellSize = cell;
    if (_autoResize &&
        cell.width > 0 &&
        cell.height > 0 &&
        size.width > 0 &&
        size.height > 0) {
      final newCols = math.max(1, (size.width / cell.width).floor());
      final newRows = math.max(1, (size.height / cell.height).floor());
      if (newCols != _frame.cols || newRows != _frame.rows) {
        onResize(
          newCols,
          newRows,
          math.max(1, cell.width.round()),
          math.max(1, cell.height.round()),
        );
      }
    }

    final bar = scrollbarProvider();
    final lineHeight = cell.height;
    final maxScrollExtent = math.max(0, bar.total - bar.length) * lineHeight;

    _offset.applyViewportDimension(size.height);
    _offset.applyContentDimensions(0.0, maxScrollExtent);
    if (_stickToBottom && (_offset.pixels - maxScrollExtent).abs() > 0.5) {
      _offset.correctBy(maxScrollExtent - _offset.pixels);
    }
  }

  @override
  bool hitTestSelf(Offset position) => true;

  @override
  void paint(PaintingContext context, Offset offset) {
    _painter.paint(
      context.canvas,
      _frame,
      offset: offset,
      hasFocus: _hasFocus,
      paintAll: true,
    );
  }
}

class _VtSelectionToolbar extends StatelessWidget {
  const _VtSelectionToolbar({
    required this.anchor,
    required this.theme,
    required this.onCopy,
    required this.onSelectAll,
  });

  final Offset anchor;
  final TerminalTheme theme;
  final VoidCallback onCopy;
  final VoidCallback onSelectAll;

  @override
  Widget build(BuildContext context) {
    return CustomSingleChildLayout(
      delegate: _ToolbarLayoutDelegate(anchor),
      child: DecoratedBox(
        decoration: BoxDecoration(
          color: theme.background,
          borderRadius: BorderRadius.circular(8),
          border: Border.all(
            color: theme.foreground.withValues(alpha: 0.25),
          ),
          boxShadow: const [
            BoxShadow(
              color: Color(0x55000000),
              blurRadius: 8,
              offset: Offset(0, 2),
            ),
          ],
        ),
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            _ToolbarButton(
              label: 'Copy',
              color: theme.foreground,
              onTap: onCopy,
            ),
            _ToolbarButton(
              label: 'Select All',
              color: theme.foreground,
              onTap: onSelectAll,
            ),
          ],
        ),
      ),
    );
  }
}

class _ToolbarButton extends StatelessWidget {
  const _ToolbarButton({
    required this.label,
    required this.color,
    required this.onTap,
  });

  final String label;
  final Color color;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    return GestureDetector(
      behavior: HitTestBehavior.opaque,
      onTap: onTap,
      child: Padding(
        padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 8),
        child: Text(
          label,
          style: TextStyle(color: color, fontSize: 13),
        ),
      ),
    );
  }
}

class _ToolbarLayoutDelegate extends SingleChildLayoutDelegate {
  const _ToolbarLayoutDelegate(this.anchor);

  final Offset anchor;

  @override
  BoxConstraints getConstraintsForChild(BoxConstraints constraints) =>
      constraints.loosen();

  @override
  Offset getPositionForChild(Size size, Size childSize) {
    final maxX = math.max(0.0, size.width - childSize.width);
    final maxY = math.max(0.0, size.height - childSize.height);
    final dx = (anchor.dx - childSize.width / 2).clamp(0.0, maxX).toDouble();
    final dy = (anchor.dy - childSize.height - 8).clamp(0.0, maxY).toDouble();
    return Offset(dx, dy);
  }

  @override
  bool shouldRelayout(_ToolbarLayoutDelegate oldDelegate) =>
      oldDelegate.anchor != anchor;
}
