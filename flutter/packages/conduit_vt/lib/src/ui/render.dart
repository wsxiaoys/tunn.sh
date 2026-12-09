import 'dart:async' show Timer;
import 'dart:math' show max, min;
import 'dart:ui';

import 'package:flutter/rendering.dart';
import 'package:flutter/widgets.dart';
import 'package:conduit_vt/src/core/buffer/buffer.dart';
import 'package:conduit_vt/src/core/buffer/cell_offset.dart';
import 'package:conduit_vt/src/core/buffer/line.dart';
import 'package:conduit_vt/src/core/buffer/range.dart';
import 'package:conduit_vt/src/core/buffer/range_line.dart';
import 'package:conduit_vt/src/core/buffer/segment.dart';
import 'package:conduit_vt/src/core/mouse/button.dart';
import 'package:conduit_vt/src/core/mouse/button_state.dart';
import 'package:conduit_vt/src/terminal.dart';
import 'package:conduit_vt/src/ui/cell_overlay.dart';
import 'package:conduit_vt/src/ui/controller.dart';
import 'package:conduit_vt/src/ui/cursor_type.dart';
import 'package:conduit_vt/src/ui/painter.dart';
import 'package:conduit_vt/src/ui/resize_hold_controller.dart';
import 'package:conduit_vt/src/ui/selection_mode.dart';
import 'package:conduit_vt/src/ui/terminal_size.dart';
import 'package:conduit_vt/src/ui/terminal_text_style.dart';
import 'package:conduit_vt/src/ui/terminal_theme.dart';

typedef EditableRectCallback = void Function(Rect rect, Rect caretRect);

enum _ResizeHoldPhase {
  idle,
  awaitingSend,
  awaitingRemoteRedraw,
}

class RenderTerminal extends RenderBox with RelayoutWhenSystemFontsChangeMixin {
  RenderTerminal({
    required Terminal terminal,
    required TerminalController controller,
    required ViewportOffset offset,
    required EdgeInsets padding,
    required bool autoResize,
    bool lockMainBufferHeight = false,
    double devicePixelRatio = 1.0,
    required TerminalStyle textStyle,
    required TextScaler textScaler,
    required TerminalTheme theme,
    required List<TerminalCellOverlay> overlays,
    required FocusNode focusNode,
    required TerminalCursorType cursorType,
    required bool alwaysShowCursor,
    EditableRectCallback? onEditableRect,
    String? composingText,
    TerminalResizeHoldController? resizeHoldController,
  })  : _terminal = terminal,
        _controller = controller,
        _offset = offset,
        _padding = padding,
        _autoResize = autoResize,
        _lockMainBufferHeight = lockMainBufferHeight,
        _devicePixelRatio = devicePixelRatio,
        _overlays = overlays,
        _focusNode = focusNode,
        _cursorType = cursorType,
        _alwaysShowCursor = alwaysShowCursor,
        _onEditableRect = onEditableRect,
        _composingText = composingText,
        _resizeHoldController = resizeHoldController,
        _lastBuffer = terminal.buffer,
        _lastScrollbackResetRevision = terminal.buffer.scrollbackResetRevision,
        _painter = TerminalPainter(
          theme: theme,
          textStyle: textStyle,
          textScaler: textScaler,
        );

  Terminal _terminal;
  set terminal(Terminal terminal) {
    if (_terminal == terminal) return;
    _clearResizeHoldState();
    if (attached) _terminal.removeListener(_onTerminalChange);
    _terminal = terminal;
    _lastBuffer = _terminal.buffer;
    _lastScrollbackResetRevision = _terminal.buffer.scrollbackResetRevision;
    _stickToBottom = true;
    _viewportSize = null;
    _lastEmittedResize = null;
    if (attached) _terminal.addListener(_onTerminalChange);
    markNeedsLayout();
  }

  TerminalController _controller;
  set controller(TerminalController controller) {
    if (_controller == controller) return;
    if (attached) _controller.removeListener(_onControllerUpdate);
    _controller = controller;
    if (attached) _controller.addListener(_onControllerUpdate);
    markNeedsLayout();
  }

  ViewportOffset _offset;
  set offset(ViewportOffset value) {
    if (value == _offset) return;
    if (attached) _offset.removeListener(_onScroll);
    _offset = value;
    if (attached) _offset.addListener(_onScroll);
    markNeedsLayout();
  }

  EdgeInsets _padding;
  set padding(EdgeInsets value) {
    if (value == _padding) return;
    _padding = value;
    markNeedsLayout();
  }

  bool _autoResize;
  set autoResize(bool value) {
    if (value == _autoResize) return;
    _autoResize = value;
    markNeedsLayout();
  }

  bool _lockMainBufferHeight;
  set lockMainBufferHeight(bool value) {
    if (value == _lockMainBufferHeight) return;
    _lockMainBufferHeight = value;
    markNeedsLayout();
  }

  double _devicePixelRatio;
  set devicePixelRatio(double value) {
    if (value == _devicePixelRatio) return;
    _devicePixelRatio = value;
    markNeedsLayout();
  }

  set textStyle(TerminalStyle value) {
    if (value == _painter.textStyle) return;
    _handleTextMetricsChange(() {
      _painter.textStyle = value;
    });
  }

  set textScaler(TextScaler value) {
    if (value == _painter.textScaler) return;
    _handleTextMetricsChange(() {
      _painter.textScaler = value;
    });
  }

  set theme(TerminalTheme value) {
    if (value == _painter.theme) return;
    _painter.theme = value;
    markNeedsPaint();
  }

  List<TerminalCellOverlay> _overlays;
  set overlays(List<TerminalCellOverlay> value) {
    if (identical(value, _overlays)) return;
    _overlays = value;
    markNeedsPaint();
  }

  FocusNode _focusNode;
  set focusNode(FocusNode value) {
    if (value == _focusNode) return;
    if (attached) _focusNode.removeListener(_onFocusChange);
    _focusNode = value;
    if (attached) _focusNode.addListener(_onFocusChange);
    markNeedsPaint();
  }

  TerminalCursorType _cursorType;
  set cursorType(TerminalCursorType value) {
    if (value == _cursorType) return;
    _cursorType = value;
    markNeedsPaint();
  }

  bool _alwaysShowCursor;
  set alwaysShowCursor(bool value) {
    if (value == _alwaysShowCursor) return;
    _alwaysShowCursor = value;
    markNeedsPaint();
  }

  EditableRectCallback? _onEditableRect;
  set onEditableRect(EditableRectCallback? value) {
    if (value == _onEditableRect) return;
    _onEditableRect = value;
    markNeedsLayout();
  }

  String? _composingText;
  set composingText(String? value) {
    if (value == _composingText) return;
    _composingText = value;
    markNeedsPaint();
  }

  TerminalResizeHoldController? _resizeHoldController;
  set resizeHoldController(TerminalResizeHoldController? value) {
    if (identical(value, _resizeHoldController)) return;
    _resizeHoldController?.detach(this);
    _resizeHoldController = value;
    if (attached) {
      _attachResizeHoldController();
    }
  }

  static const _bottomEpsilon = 0.5;

  static const _awaitingSendCap = Duration(milliseconds: 500);
  static const _initialQuietTimeout = Duration(milliseconds: 280);
  static const _healthySettleGap = Duration(milliseconds: 60);
  static const _degradedSettleGap = Duration(milliseconds: 240);
  static const _hardCapTimeout = Duration(milliseconds: 1000);

  _ResizeHoldPhase _resizeHoldPhase = _ResizeHoldPhase.idle;
  Picture? _heldPicture;
  int _preResizeNonBlankRows = 0;
  bool _stickToBottomBeforeHold = true;
  bool _inPerformLayout = false;
  Timer? _holdFallbackTimer;
  Timer? _holdHardCapTimer;
  Timer? _holdQuietTimer;

  bool get _isHoldingResize => _resizeHoldPhase != _ResizeHoldPhase.idle;

  /// Whether this render object is currently presenting a retained pre-resize
  /// frame while waiting for the remote application's redraw to settle.
  bool get isHoldingResizeFrame => _heldPicture != null;

  void _attachResizeHoldController() {
    _resizeHoldController?.attach(
      this,
      onRemoteResizeSent: notifyRemoteResizeSent,
      onRelease: releaseResizeHold,
    );
  }

  /// Transitions an active hold from `awaitingSend` to `awaitingRemoteRedraw`,
  /// starting the initial quiet timeout and hard cap from the instant the
  /// remote PTY resize is actually dispatched.
  void notifyRemoteResizeSent() {
    if (!_isHoldingResize) {
      return;
    }
    _holdFallbackTimer?.cancel();
    _holdFallbackTimer = null;
    _resizeHoldPhase = _ResizeHoldPhase.awaitingRemoteRedraw;
    _armHoldHardCapTimer();
    _armHoldQuietTimer(_initialQuietTimeout);
  }

  /// Immediately releases any active resize presentation hold and repaints the
  /// live terminal buffer.
  void releaseResizeHold() {
    if (_resizeHoldPhase == _ResizeHoldPhase.idle && _heldPicture == null) {
      return;
    }
    final restoreBottom = _stickToBottomBeforeHold;
    _clearResizeHoldState();
    _lastBuffer = _terminal.buffer;
    _lastScrollbackResetRevision = _terminal.buffer.scrollbackResetRevision;
    if (restoreBottom || (hasSize && _maxScrollExtent <= _bottomEpsilon)) {
      _stickToBottom = true;
    } else {
      _stickToBottom = false;
    }
    if (attached && !_inPerformLayout) {
      markNeedsLayout();
      markNeedsPaint();
    }
  }

  void _enterAwaitingSendHold({
    required Picture picture,
    required int preResizeNonBlankRows,
  }) {
    _heldPicture?.dispose();
    _heldPicture = picture;
    _preResizeNonBlankRows = preResizeNonBlankRows;
    _stickToBottomBeforeHold = _stickToBottom;
    _resizeHoldPhase = _ResizeHoldPhase.awaitingSend;
    _holdQuietTimer?.cancel();
    _holdQuietTimer = null;
    _armHoldFallbackTimer();
  }

  void _extendAwaitingSendHold() {
    _holdQuietTimer?.cancel();
    _holdQuietTimer = null;
    _resizeHoldPhase = _ResizeHoldPhase.awaitingSend;
    _armHoldFallbackTimer();
  }

  void _armHoldFallbackTimer() {
    _holdFallbackTimer?.cancel();
    _holdFallbackTimer = Timer(_awaitingSendCap, releaseResizeHold);
  }

  void _armHoldHardCapTimer() {
    _holdHardCapTimer?.cancel();
    _holdHardCapTimer = Timer(_hardCapTimeout, releaseResizeHold);
  }

  void _armHoldQuietTimer(Duration delay) {
    _holdQuietTimer?.cancel();
    _holdQuietTimer = Timer(delay, _onHoldQuietTimerFired);
  }

  void _onHoldQuietTimerFired() {
    _holdQuietTimer = null;
    if (_resizeHoldPhase != _ResizeHoldPhase.awaitingRemoteRedraw) {
      return;
    }
    if (_terminal.hasPendingVisualBatch) {
      _armHoldQuietTimer(_degradedSettleGap);
      return;
    }
    releaseResizeHold();
  }

  void _cancelResizeHoldTimers() {
    _holdFallbackTimer?.cancel();
    _holdFallbackTimer = null;
    _holdHardCapTimer?.cancel();
    _holdHardCapTimer = null;
    _holdQuietTimer?.cancel();
    _holdQuietTimer = null;
  }

  void _clearResizeHoldState() {
    _cancelResizeHoldTimers();
    _heldPicture?.dispose();
    _heldPicture = null;
    _resizeHoldPhase = _ResizeHoldPhase.idle;
    _preResizeNonBlankRows = 0;
  }

  bool _wouldGridChangeForSize(
    Size targetSize, {
    bool ignoreLockHeight = false,
  }) {
    if (targetSize <= _painter.cellSize) {
      return false;
    }
    final rawWidth = targetSize.width ~/ _painter.cellSize.width;
    final viewportHeight = targetSize.height - _padding.vertical;
    final rawHeight = viewportHeight ~/ _painter.cellSize.height;
    final current = ignoreLockHeight ? null : _viewportSize;
    final effectiveHeight =
        (_lockMainBufferHeight &&
                !_terminal.isUsingAltBuffer &&
                current != null &&
                rawWidth == current.width)
            ? max(rawHeight, current.height)
            : rawHeight;
    final nextCols = max(rawWidth, 1);
    final nextRows = max(effectiveHeight, 1);
    return nextCols != _terminal.viewWidth || nextRows != _terminal.viewHeight;
  }

  void _handleTextMetricsChange(VoidCallback mutate) {
    Picture? candidatePicture;
    var candidateNonBlank = 0;
    final canBeginHold = _resizeHoldPhase == _ResizeHoldPhase.idle &&
        _autoResize &&
        hasSize &&
        _viewportSize != null &&
        (_terminal.onResize != null || _resizeHoldController != null);
    if (canBeginHold) {
      candidateNonBlank =
          _countVisibleNonBlankRows(useCurrentScrollOffset: true);
      if (candidateNonBlank > 0) {
        candidatePicture = _captureHeldPicture();
      }
    }

    mutate();

    if (candidatePicture != null) {
      if (_wouldGridChangeForSize(size, ignoreLockHeight: true)) {
        _enterAwaitingSendHold(
          picture: candidatePicture,
          preResizeNonBlankRows: candidateNonBlank,
        );
      } else {
        candidatePicture.dispose();
      }
    } else if (_isHoldingResize &&
        _wouldGridChangeForSize(size, ignoreLockHeight: true)) {
      _extendAwaitingSendHold();
    }

    _viewportSize = null;
    markNeedsLayout();
  }

  Picture? _captureHeldPicture() {
    if (!hasSize || size.isEmpty || !_offset.hasPixels) {
      return null;
    }
    final recorder = PictureRecorder();
    final canvas = Canvas(recorder, Offset.zero & size);
    _paintCanvas(canvas, Offset.zero);
    return recorder.endRecording();
  }

  bool _isViewportDegraded() {
    if (_terminal.hasPendingVisualBatch) {
      return true;
    }
    if (!_terminal.cursorVisibleMode) {
      return true;
    }
    final minHealthyRows =
        min(_preResizeNonBlankRows, max(2, _preResizeNonBlankRows ~/ 2));
    return _countVisibleNonBlankRows() < minHealthyRows;
  }

  int _countVisibleNonBlankRows({bool useCurrentScrollOffset = false}) {
    final lines = _terminal.buffer.lines;
    if (lines.length == 0) {
      return 0;
    }
    final charHeight = _painter.cellSize.height;
    if (charHeight <= 0 || !hasSize) {
      return 0;
    }
    final int firstLine;
    final int lastLine;
    if (!useCurrentScrollOffset &&
        (_stickToBottomBeforeHold || lines.length <= _terminal.viewHeight)) {
      firstLine = max(0, lines.length - _terminal.viewHeight);
      lastLine = lines.length - 1;
    } else if (_offset.hasPixels) {
      final maxOffset = max(0.0, lines.length * charHeight - _viewportHeight);
      final scroll = useCurrentScrollOffset
          ? _scrollOffset
          : _scrollOffset.clamp(0.0, maxOffset);
      final firstLineOffset = scroll - _padding.top;
      final lastLineOffset = scroll + size.height + _padding.bottom;
      firstLine = (firstLineOffset ~/ charHeight).clamp(0, lines.length - 1);
      lastLine = (lastLineOffset ~/ charHeight).clamp(0, lines.length - 1);
    } else {
      firstLine = max(0, lines.length - _terminal.viewHeight);
      lastLine = lines.length - 1;
    }
    final cols = _terminal.viewWidth;
    var count = 0;
    for (var i = firstLine; i <= lastLine; i++) {
      if (_lineHasVisibleContent(lines[i], cols)) {
        count++;
      }
    }
    return count;
  }

  bool _lineHasVisibleContent(BufferLine line, int cols) {
    final limit = min(cols, line.length);
    for (var i = 0; i < limit; i++) {
      final cp = line.getCodePoint(i);
      if (cp != 0 && cp != 0x20) {
        return true;
      }
    }
    return false;
  }

  TerminalSize? _viewportSize;

  (int, int, int, int)? _lastEmittedResize;

  final TerminalPainter _painter;

  Buffer _lastBuffer;

  int _lastScrollbackResetRevision;

  var _stickToBottom = true;

  /// Whether layout keeps the viewport pinned to `_maxScrollExtent`.
  /// Driven by user scroll notifications in `TerminalView` rather than derived
  /// from `_scrollOffset` inside `_onScroll`, so an iOS bounce or ballistic
  /// animation cannot clear the follow pin.
  bool get stickToBottom => _stickToBottom;
  set stickToBottom(bool value) {
    if (_stickToBottom == value) return;
    _stickToBottom = value;
    if (_stickToBottom) {
      markNeedsLayout();
    }
  }

  void _onScroll() {
    markNeedsLayout();
    _notifyEditableRect();
  }

  void _onFocusChange() {
    markNeedsPaint();
  }

  void _onTerminalChange() {
    if (_resizeHoldPhase == _ResizeHoldPhase.awaitingRemoteRedraw) {
      _armHoldQuietTimer(
        _isViewportDegraded() ? _degradedSettleGap : _healthySettleGap,
      );
    }
    markNeedsLayout();
    // This render object is a repaint boundary, so a layout that resolves to
    // the same size (e.g. switching between two same-size alt-screen buffers)
    // would otherwise reuse the cached layer and never repaint. The visible
    // cell contents changed, so always repaint.
    markNeedsPaint();
    _notifyEditableRect();
  }

  void _onControllerUpdate() {
    markNeedsLayout();
    // Selection highlight is a visual change; repaint even if layout is stable.
    markNeedsPaint();
  }

  @override
  final isRepaintBoundary = true;

  @override
  void attach(PipelineOwner owner) {
    super.attach(owner);
    _attachResizeHoldController();
    _offset.addListener(_onScroll);
    _terminal.addListener(_onTerminalChange);
    _controller.addListener(_onControllerUpdate);
    _focusNode.addListener(_onFocusChange);
  }

  @override
  void detach() {
    _clearResizeHoldState();
    _resizeHoldController?.detach(this);
    super.detach();
    _offset.removeListener(_onScroll);
    _terminal.removeListener(_onTerminalChange);
    _controller.removeListener(_onControllerUpdate);
    _focusNode.removeListener(_onFocusChange);
  }

  @override
  void dispose() {
    _clearResizeHoldState();
    _resizeHoldController?.detach(this);
    super.dispose();
  }

  @override
  bool hitTestSelf(Offset position) {
    return true;
  }

  @override
  void systemFontsDidChange() {
    _painter.clearFontCache();
    _viewportSize = null;
    super.systemFontsDidChange();
  }

  @override
  void performLayout() {
    _inPerformLayout = true;
    try {
      _performLayoutBody();
    } finally {
      _inPerformLayout = false;
    }
  }

  void _performLayoutBody() {
    final nextSize = constraints.biggest;
    if (_autoResize &&
        hasSize &&
        _viewportSize != null &&
        (_terminal.onResize != null || _resizeHoldController != null) &&
        _wouldGridChangeForSize(nextSize)) {
      if (_resizeHoldPhase == _ResizeHoldPhase.idle) {
        final nonBlank = _countVisibleNonBlankRows(
          useCurrentScrollOffset: true,
        );
        if (nonBlank > 0) {
          final picture = _captureHeldPicture();
          if (picture != null) {
            _enterAwaitingSendHold(
              picture: picture,
              preResizeNonBlankRows: nonBlank,
            );
          }
        }
      } else {
        _extendAwaitingSendHold();
      }
    }

    size = nextSize;

    _updateViewportSize();

    // Switching active buffers (main <-> alt) or resetting/clearing scrollback
    // invalidates any prior scrollback reading position. Re-arm follow-bottom
    // so subsequent redraw output stays anchored to the live bottom instead of
    // leaving `_offset.pixels` stranded at 0.0. Suppress while holding a
    // pre-resize frame so a transient clear cannot yank a scrolled-up user.
    final currentBuffer = _terminal.buffer;
    final resetRevision = currentBuffer.scrollbackResetRevision;
    if (!identical(currentBuffer, _lastBuffer) ||
        resetRevision != _lastScrollbackResetRevision) {
      _lastBuffer = currentBuffer;
      _lastScrollbackResetRevision = resetRevision;
      if (!_isHoldingResize) {
        _stickToBottom = true;
      }
    }

    // Apply stick-to-bottom BEFORE `applyContentDimensions`, matching Flutter's
    // `ScrollPosition` contract. Updating `pixels` after `applyContentDimensions`
    // leaves `_lastMetrics.pixels` stale, which causes
    // `RangeMaintainingScrollPhysics` to skip boundary clamping when
    // `_maxScrollExtent` shrinks (e.g. viewport grows or buffer clears) and
    // launches an iOS `BouncingScrollPhysics` ballistic animation that later
    // calls `setPixels` and clears `_stickToBottom`.
    if (_stickToBottom && _offset.hasPixels) {
      final delta = _maxScrollExtent - _scrollOffset;
      if (delta != 0) {
        _offset.correctBy(delta);
      }
    }

    final clampedByDimensions = _updateScrollOffset();

    // If shrinking content or a growing viewport collapses `_maxScrollExtent`
    // to 0 or clamps the scroll position onto the bottom edge (silently via
    // `correctPixels` with no ScrollNotification), re-arm follow-bottom so the
    // viewport doesn't stay unpinned at the bottom (or stranded at 0.0).
    // Suppressed while holding so a transient erase/clear cannot yank a
    // scrolled-up user to the bottom.
    if (!_isHoldingResize &&
        !_stickToBottom &&
        _offset.hasPixels &&
        _scrollOffset >= _maxScrollExtent - _bottomEpsilon &&
        (_maxScrollExtent <= _bottomEpsilon || clampedByDimensions)) {
      _stickToBottom = true;
    }

    // Fallback when a custom ViewportOffset had no pixels until
    // `applyContentDimensions` initialized them.
    if (_stickToBottom && _offset.hasPixels) {
      final delta = _maxScrollExtent - _scrollOffset;
      if (delta != 0) {
        _offset.correctBy(delta);
        _updateScrollOffset();
      }
    }
  }

  /// Total height of the terminal in pixels. Includes scrollback buffer.
  double get _terminalHeight =>
      _terminal.buffer.lines.length * _painter.cellSize.height;

  /// The distance from the top of the terminal to the top of the viewport.
  // double get _scrollOffset => _offset.pixels;
  double get _scrollOffset {
    // return _offset.pixels ~/ _painter.cellSize.height * _painter.cellSize.height;
    return _offset.pixels;
  }

  /// The height of a terminal line in pixels. This includes the line spacing.
  /// Height of the entire terminal is expected to be a multiple of this value.
  double get lineHeight => _painter.cellSize.height;

  /// Get the top-left corner of the cell at [cellOffset] in pixels.
  Offset getOffset(CellOffset cellOffset) {
    final row = cellOffset.y;
    final col = cellOffset.x;
    final x = col * _painter.cellSize.width;
    final y = row * _painter.cellSize.height;
    return Offset(x + _padding.left, y + _padding.top - _scrollOffset);
  }

  /// Get the [CellOffset] of the cell that [offset] is in.
  CellOffset getCellOffset(Offset offset) {
    final x = offset.dx - _padding.left;
    final y = offset.dy - _padding.top + _scrollOffset;
    final row = y ~/ _painter.cellSize.height;
    final col = x ~/ _painter.cellSize.width;
    return CellOffset(
      col.clamp(0, _terminal.viewWidth - 1),
      row.clamp(0, _terminal.buffer.lines.length - 1),
    );
  }

  /// Selects entire words in the terminal that contains [from] and [to].
  ///
  /// A point outside any word (whitespace, a blank line, past the end of the
  /// text) selects the single cell under it instead, so a long press always
  /// starts a selection.
  void selectWord(Offset from, [Offset? to]) {
    final fromOffset = getCellOffset(from);
    final fromBoundary = _wordOrCellAt(fromOffset);
    if (to == null) {
      _controller.setSelection(
        _terminal.buffer.createAnchorFromOffset(fromBoundary.begin),
        _terminal.buffer.createAnchorFromOffset(fromBoundary.end),
        mode: SelectionMode.line,
      );
    } else {
      final toOffset = getCellOffset(to);
      final toBoundary = _wordOrCellAt(toOffset);
      final range = fromBoundary.merge(toBoundary);
      _controller.setSelection(
        _terminal.buffer.createAnchorFromOffset(range.begin),
        _terminal.buffer.createAnchorFromOffset(range.end),
        mode: SelectionMode.line,
      );
    }
  }

  /// The word containing [cell], or the single cell itself when [cell] is not
  /// part of a word.
  BufferRangeLine _wordOrCellAt(CellOffset cell) {
    final word = _terminal.buffer.getWordBoundary(cell);
    if (word != null) {
      return word;
    }
    final x = cell.x.clamp(0, max(_terminal.viewWidth - 1, 0)).toInt();
    return BufferRangeLine(
      CellOffset(x, cell.y),
      CellOffset(x + 1, cell.y),
    );
  }

  /// Selects characters in the terminal that starts from [from] to [to]. At
  /// least one cell is selected even if [from] and [to] are same.
  void selectCharacters(Offset from, [Offset? to]) {
    final fromPosition = getCellOffset(from);
    if (to == null) {
      _controller.setSelection(
        _terminal.buffer.createAnchorFromOffset(fromPosition),
        _terminal.buffer.createAnchorFromOffset(fromPosition),
      );
    } else {
      var toPosition = getCellOffset(to);
      if (toPosition.x >= fromPosition.x) {
        toPosition = CellOffset(toPosition.x + 1, toPosition.y);
      }
      _controller.setSelection(
        _terminal.buffer.createAnchorFromOffset(fromPosition),
        _terminal.buffer.createAnchorFromOffset(toPosition),
      );
    }
  }

  /// Send a mouse event at [offset] with [button] being currently in [buttonState].
  bool mouseEvent(
    TerminalMouseButton button,
    TerminalMouseButtonState buttonState,
    Offset offset,
  ) {
    final position = getCellOffset(offset);
    final handled = _terminal.mouseInput(button, buttonState, position);
    if (handled) {
      releaseResizeHold();
    }
    return handled;
  }

  void _notifyEditableRect() {
    final cursor = localToGlobal(cursorOffset);

    final rect = Rect.fromLTRB(
      cursor.dx,
      cursor.dy,
      size.width,
      cursor.dy + _painter.cellSize.height,
    );

    final caretRect = cursor & _painter.cellSize;

    _onEditableRect?.call(rect, caretRect);
  }

  /// Update the viewport size in cells based on the current widget size in
  /// pixels.
  ///
  /// When [_lockMainBufferHeight] is enabled and the terminal is on the main
  /// buffer, height-only viewport shrinks (e.g. mobile soft keyboard pop-up or
  /// multi-line compose bar expansion) keep the terminal's row count anchored
  /// to the taller full-screen height instead of emitting transient `SIGWINCH`
  /// resizes. Width changes, height growth, and alternate-screen TUIs always
  /// sync immediately to the actual visible grid.
  void _updateViewportSize() {
    if (size <= _painter.cellSize) {
      return;
    }

    final rawWidth = size.width ~/ _painter.cellSize.width;
    final rawHeight = _viewportHeight ~/ _painter.cellSize.height;
    final current = _viewportSize;
    final effectiveHeight =
        (_lockMainBufferHeight &&
                !_terminal.isUsingAltBuffer &&
                current != null &&
                rawWidth == current.width)
            ? max(rawHeight, current.height)
            : rawHeight;

    final viewportSize = TerminalSize(rawWidth, effectiveHeight);

    if (_viewportSize != viewportSize) {
      _viewportSize = viewportSize;
    }
    _resizeTerminalIfNeeded();
  }

  /// Notify the underlying terminal that the viewport size or physical pixel
  /// dimensions have changed.
  void _resizeTerminalIfNeeded() {
    if (!_autoResize || _viewportSize == null) {
      return;
    }
    final cols = _viewportSize!.width;
    final rows = _viewportSize!.height;
    final pixelWidth =
        (cols * _painter.cellSize.width * _devicePixelRatio).round();
    final pixelHeight =
        (rows * _painter.cellSize.height * _devicePixelRatio).round();
    final next = (cols, rows, pixelWidth, pixelHeight);
    if (_lastEmittedResize == next) {
      return;
    }
    _lastEmittedResize = next;
    _terminal.resize(cols, rows, pixelWidth, pixelHeight);
  }

  /// Update the scroll offset based on the current terminal state. This should
  /// be called in [performLayout] after the viewport size has been updated.
  ///
  /// Returns `true` when [ViewportOffset.applyContentDimensions] returned
  /// `false` (indicating it corrected out-of-range pixels and deferred
  /// `applyNewDimensions()` / `_lastMetrics` updates), after re-invoking it
  /// once to settle metrics.
  bool _updateScrollOffset() {
    final maxExtent = _maxScrollExtent;
    _offset.applyViewportDimension(_viewportHeight);
    if (!_offset.applyContentDimensions(0, maxExtent)) {
      _offset.applyContentDimensions(0, maxExtent);
      return true;
    }
    return false;
  }

  bool get _isComposingText {
    return _composingText != null && _composingText!.isNotEmpty;
  }

  bool get _shouldShowCursor {
    return _terminal.cursorVisibleMode || _alwaysShowCursor || _isComposingText;
  }

  double get _viewportHeight {
    return size.height - _padding.vertical;
  }

  double get _effectiveTerminalHeight {
    final fullHeight = _terminalHeight;
    if (!_lockMainBufferHeight ||
        _terminal.isUsingAltBuffer ||
        _viewportHeight >= _terminal.viewHeight * _painter.cellSize.height) {
      return fullHeight;
    }
    final lines = _terminal.buffer.lines;
    if (lines.length == 0) {
      return fullHeight;
    }
    final cols = _terminal.viewWidth;
    final minScan = max(0, lines.length - _terminal.viewHeight);
    var lastContentRow = _terminal.buffer.absoluteCursorY.clamp(
      0,
      lines.length - 1,
    );
    for (var i = lines.length - 1; i > lastContentRow && i >= minScan; i--) {
      if (lines[i].getTrimmedLength(cols) > 0) {
        lastContentRow = i;
        break;
      }
    }
    return (lastContentRow + 1) * _painter.cellSize.height;
  }

  double get _maxScrollExtent {
    return max(_effectiveTerminalHeight - _viewportHeight, 0.0);
  }

  double get _lineOffset {
    return -_scrollOffset + _padding.top;
  }

  /// The offset of the cursor from the top left corner of this render object.
  Offset get cursorOffset {
    return getOffset(
      CellOffset(_terminal.buffer.cursorX, _terminal.buffer.absoluteCursorY),
    );
  }

  Size get cellSize {
    return _painter.cellSize;
  }

  Rect? get globalSelectionRect {
    final selection = _controller.selection;
    if (selection == null) {
      return null;
    }

    final cellSize = _painter.cellSize;
    final lineCount = _terminal.buffer.lines.length;

    double? left, top, right, bottom;
    for (final segment in selection.toSegments()) {
      if (segment.line >= lineCount) {
        break;
      }

      final start = segment.start ?? 0;
      final end = segment.end ?? _terminal.viewWidth;
      final segmentLeft = start * cellSize.width;
      final segmentRight = end * cellSize.width;
      final segmentTop = segment.line * cellSize.height + _lineOffset;
      final segmentBottom = segmentTop + cellSize.height;

      left = left == null ? segmentLeft : min(left, segmentLeft);
      right = right == null ? segmentRight : max(right, segmentRight);
      top = top == null ? segmentTop : min(top, segmentTop);
      bottom = bottom == null ? segmentBottom : max(bottom, segmentBottom);
    }

    if (left == null) {
      return null;
    }

    final topLeft = localToGlobal(Offset(left, top!));
    final bottomRight = localToGlobal(Offset(right!, bottom!));
    return Rect.fromPoints(topLeft, bottomRight);
  }

  Offset? get selectionStartHandleOffset {
    final base = _controller.selectionBaseOffset;
    if (base == null) {
      return null;
    }
    return _handleOffsetFor(base);
  }

  Offset? get selectionEndHandleOffset {
    final extent = _controller.selectionExtentOffset;
    if (extent == null) {
      return null;
    }
    return _handleOffsetFor(extent);
  }

  /// The handle anchor sits just below the anchor cell's line, so it clears the
  /// selection highlight.
  Offset _handleOffsetFor(CellOffset cell) {
    final line = cell.y.clamp(0, _terminal.buffer.lines.length - 1);
    final column = cell.x.clamp(0, _terminal.viewWidth);
    final local = getOffset(CellOffset(column, line));
    return localToGlobal(local.translate(0, _painter.cellSize.height));
  }

  /// Extends the long-press word pick at [from] to the cell under [to].
  ///
  /// The word at [from] stays one endpoint — word snapping only decides the
  /// initial pick — while the opposite endpoint tracks the finger's cell at
  /// character granularity, so the range always follows the finger. This is the
  /// path a touch drag takes right after a long press selects a word. A press
  /// outside any word anchors on the single cell under it.
  void extendWordSelection(Offset from, Offset to) {
    final boundary = _wordOrCellAt(getCellOffset(from));
    final cell = getCellOffset(to);
    final CellOffset base;
    final CellOffset extent;
    if (cell.isBefore(boundary.begin)) {
      base = cell;
      extent = boundary.end;
    } else if (cell.isAfter(boundary.end)) {
      base = boundary.begin;
      extent = CellOffset(cell.x + 1, cell.y);
    } else {
      base = boundary.begin;
      extent = boundary.end;
    }
    _controller.setSelection(
      _terminal.buffer.createAnchorFromOffset(base),
      _terminal.buffer.createAnchorFromOffset(extent),
    );
  }

  /// Extends the selection's base endpoint to the cell under [globalPosition],
  /// keeping the extent fixed. The drag is always honored — even when it moves
  /// the endpoint past the opposite one — so the range tracks the finger.
  void updateSelectionStart(Offset globalPosition) {
    final extent = _controller.selectionExtentOffset;
    if (extent == null) {
      return;
    }
    final cell = getCellOffset(globalToLocal(globalPosition));
    _controller.setSelection(
      _terminal.buffer.createAnchorFromOffset(cell),
      _terminal.buffer.createAnchorFromOffset(extent),
    );
  }

  /// Extends the selection's extent endpoint to the cell under
  /// [globalPosition], keeping the base fixed. The extent anchor is exclusive,
  /// so the cell to its right is selected.
  void updateSelectionEnd(Offset globalPosition) {
    final base = _controller.selectionBaseOffset;
    if (base == null) {
      return;
    }
    final raw = getCellOffset(globalToLocal(globalPosition));
    final cell = CellOffset(raw.x + 1, raw.y);
    _controller.setSelection(
      _terminal.buffer.createAnchorFromOffset(base),
      _terminal.buffer.createAnchorFromOffset(cell),
    );
  }

  @override
  void paint(PaintingContext context, Offset offset) {
    final held = _heldPicture;
    if (held != null) {
      final canvas = context.canvas;
      canvas.save();
      canvas.clipRect(offset & size);
      if (offset != Offset.zero) {
        canvas.translate(offset.dx, offset.dy);
      }
      canvas.drawPicture(held);
      canvas.restore();
      context.setWillChangeHint();
      return;
    }
    _paint(context, offset);
    context.setWillChangeHint();
  }

  void _paint(PaintingContext context, Offset offset) {
    _paintCanvas(context.canvas, offset);
  }

  void _paintCanvas(Canvas canvas, Offset offset) {
    final lines = _terminal.buffer.lines;
    final charHeight = _painter.cellSize.height;

    final firstLineOffset = _scrollOffset - _padding.top;
    final lastLineOffset = _scrollOffset + size.height + _padding.bottom;

    final firstLine = firstLineOffset ~/ charHeight;
    final lastLine = lastLineOffset ~/ charHeight;

    final effectFirstLine = firstLine.clamp(0, lines.length - 1);
    final effectLastLine = lastLine.clamp(0, lines.length - 1);

    for (var i = effectFirstLine; i <= effectLastLine; i++) {
      _painter.paintLine(
        canvas,
        offset.translate(0, (i * charHeight + _lineOffset).truncateToDouble()),
        lines[i],
      );
    }

    _paintOverlays(canvas, offset, effectFirstLine, effectLastLine);

    if (_terminal.buffer.absoluteCursorY >= effectFirstLine &&
        _terminal.buffer.absoluteCursorY <= effectLastLine) {
      if (_isComposingText) {
        _paintComposingText(canvas, offset + cursorOffset);
      }

      if (_shouldShowCursor) {
        _painter.paintCursor(
          canvas,
          offset + cursorOffset,
          cursorType: _cursorType,
          hasFocus: _focusNode.hasFocus,
        );
      }
    }

    _paintHighlights(
      canvas,
      _controller.highlights,
      effectFirstLine,
      effectLastLine,
    );

    if (_controller.selection != null) {
      _paintSelection(
        canvas,
        _controller.selection!,
        effectFirstLine,
        effectLastLine,
      );
    }
  }

  void _paintOverlays(
    Canvas canvas,
    Offset paintOffset,
    int firstLine,
    int lastLine,
  ) {
    if (_overlays.isEmpty) return;

    for (final overlay in _overlays) {
      if (overlay.row < firstLine || overlay.row > lastLine) continue;
      if (overlay.column < 0 || overlay.column >= _terminal.viewWidth) {
        continue;
      }

      final offset = paintOffset.translate(
        overlay.column * _painter.cellSize.width,
        overlay.row * _painter.cellSize.height + _lineOffset,
      );
      _painter.paintOverlayText(
        canvas,
        offset,
        text: overlay.text,
        foreground: overlay.foreground,
        background: overlay.background,
        opacity: overlay.opacity,
        erase: overlay.erase,
      );
    }
  }

  /// Paints the text that is currently being composed in IME to [canvas] at
  /// [offset]. [offset] is usually the cursor position.
  void _paintComposingText(Canvas canvas, Offset offset) {
    final composingText = _composingText;
    if (composingText == null) {
      return;
    }

    final style = _painter.textStyle.toTextStyle(
      color: _painter.resolveForegroundColor(_terminal.cursor.foreground),
      backgroundColor: _painter.theme.background,
      underline: true,
    );

    final builder = ParagraphBuilder(style.getParagraphStyle());
    builder.addPlaceholder(
      offset.dx,
      _painter.cellSize.height,
      PlaceholderAlignment.middle,
    );
    builder.pushStyle(style.getTextStyle(textScaler: _painter.textScaler));
    builder.addText(composingText);

    final paragraph = builder.build();
    paragraph.layout(ParagraphConstraints(width: size.width));

    canvas.drawParagraph(paragraph, Offset(0, offset.dy));
  }

  void _paintSelection(
    Canvas canvas,
    BufferRange selection,
    int firstLine,
    int lastLine,
  ) {
    for (final segment in selection.toSegments()) {
      if (segment.line >= _terminal.buffer.lines.length) {
        break;
      }

      if (segment.line < firstLine) {
        continue;
      }

      if (segment.line > lastLine) {
        break;
      }

      _paintSegment(canvas, segment, _painter.theme.selection);
    }
  }

  void _paintHighlights(
    Canvas canvas,
    List<TerminalHighlight> highlights,
    int firstLine,
    int lastLine,
  ) {
    for (var highlight in _controller.highlights) {
      final range = highlight.range?.normalized;

      if (range == null ||
          range.begin.y > lastLine ||
          range.end.y < firstLine) {
        continue;
      }

      for (var segment in range.toSegments()) {
        if (segment.line < firstLine) {
          continue;
        }

        if (segment.line > lastLine) {
          break;
        }

        _paintSegment(canvas, segment, highlight.color);
      }
    }
  }

  @pragma('vm:prefer-inline')
  void _paintSegment(Canvas canvas, BufferSegment segment, Color color) {
    final start = segment.start ?? 0;
    final end = segment.end ?? _terminal.viewWidth;

    final startOffset = Offset(
      start * _painter.cellSize.width,
      segment.line * _painter.cellSize.height + _lineOffset,
    );

    _painter.paintHighlight(canvas, startOffset, end - start, color);
  }
}
