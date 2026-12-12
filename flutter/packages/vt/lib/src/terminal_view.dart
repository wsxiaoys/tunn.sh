import 'dart:async' show Timer, scheduleMicrotask;
import 'dart:convert' show utf8;
import 'dart:math' as math;
import 'dart:ui' show Picture, PictureRecorder;

import 'package:flutter/foundation.dart';
import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/scheduler.dart';
import 'package:flutter/services.dart';
import 'package:ghostty_dart/ghostty_dart.dart';
import 'package:vt/src/contrast.dart';
import 'package:vt/src/image_layer.dart';
import 'package:vt/src/input.dart';
import 'package:vt/src/local_echo.dart';
import 'package:vt/src/resize_hold_controller.dart';
import 'package:vt/src/terminal_painter.dart';
import 'package:vt/src/terminal_text_style.dart';
import 'package:vt/src/terminal_theme.dart';
import 'package:vt/src/text_input.dart';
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

/// A vertical scroll gesture or pointer-scroll event observed while the
/// terminal is displaying the alternate screen buffer.
@immutable
final class VtAlternateScrollEvent {
  const VtAlternateScrollEvent({required this.rows, required this.cell});

  /// Signed whole cell rows of scroll travel. Positive moves toward older
  /// content (wheel up / arrow up); negative moves toward newer content
  /// (wheel down / arrow down).
  final int rows;

  /// 0-based viewport cell offset under the pointer when the scroll occurred.
  final VtCellOffset cell;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is VtAlternateScrollEvent &&
          other.rows == rows &&
          other.cell == cell;

  @override
  int get hashCode => Object.hash(rows, cell);

  @override
  String toString() => 'VtAlternateScrollEvent(rows: $rows, cell: $cell)';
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

/// Builds or customizes the [ContextMenuButtonItem] list shown in the
/// selection toolbar. Receives the default items (`Copy`, `Select All`),
/// the formatted [selectedText], and a [clearSelection] callback that hides
/// the toolbar and clears the terminal selection.
typedef VtSelectionContextMenuItemsBuilder =
    List<ContextMenuButtonItem> Function(
      List<ContextMenuButtonItem> defaultItems,
      String selectedText,
      VoidCallback clearSelection,
    );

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
    this.localEcho,
    this.theme = _kDefaultTheme,
    this.textStyle = const TerminalStyle(),
    this.textScaler,
    this.padding,
    this.backgroundOpacity = 1.0,
    this.minimumContrastRatio = kDefaultMinimumContrastRatio,
    this.focusNode,
    this.autofocus = false,
    this.readOnly = false,
    this.keyboardType = TextInputType.text,
    this.keyboardAppearance = Brightness.dark,
    this.deleteDetection = false,
    this.hardwareKeyboardOnly = false,
    this.autoResize = true,
    this.lockMainBufferHeight = false,
    this.keyboardInset = 0.0,
    this.alwaysShowCursor = false,
    this.mouseCursor = SystemMouseCursors.text,
    this.scrollController,
    this.scrollPhysics,
    this.scrollToBottomSignal,
    this.repaint,
    this.resizeHoldController,
    this.synchronizedOutputTimeout = const Duration(milliseconds: 1000),
    this.optionAsAlt = OptionAsAlt.none,
    this.selectionMode = VtSelectionMode.line,
    this.onResize,
    this.onInput,
    this.onTextInput,
    this.onSoftKey,
    this.onKeyEvent,
    this.onTapTerminal,
    this.onTapUrl,
    this.onTapFilePath,
    this.onTapUp,
    this.onAlternateScroll,
    this.tapTargetResolver,
    this.selectionContextMenuItemsBuilder,
  });

  /// The underlying `ghostty_dart` terminal rendered by this widget.
  final VtTerminal terminal;

  /// Optional external [VtViewport]. When omitted, the widget creates and owns
  /// its own [VtViewport] for [terminal].
  final VtViewport? viewport;

  /// Optional Kitty graphics image layer passed through to [TerminalPainter].
  final TerminalImageLayer? imageLayer;

  /// Optional speculative local echo engine whose [LocalEchoEngine.overlay]
  /// is rendered over the active line until confirmed by server output.
  final LocalEchoEngine? localEcho;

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

  /// Minimum WCAG contrast ratio enforced by [TerminalPainter] for text on a
  /// program's own background (or under reverse video). Pass `1.0` to disable
  /// contrast adjustment.
  final double minimumContrastRatio;

  /// Optional focus node for keyboard input.
  final FocusNode? focusNode;

  /// Whether this widget requests focus automatically when mounted.
  final bool autofocus;

  /// When true, key input and paste are suppressed and taps never request
  /// focus.
  final bool readOnly;

  /// Soft keyboard input type requested when this view opens a [TextInput]
  /// connection.
  final TextInputType keyboardType;

  /// Brightness of the soft keyboard requested when this view opens a
  /// [TextInput] connection.
  final Brightness keyboardAppearance;

  /// When true, seeds the IME editing buffer with sentinel spaces so soft
  /// keyboard backspace presses on an empty buffer can be detected.
  final bool deleteDetection;

  /// When true, disables the [TextInputClient] soft-keyboard bridge and uses a
  /// plain [Focus] node for hardware keyboard events only.
  final bool hardwareKeyboardOnly;

  /// When true, layout size changes resize [terminal] to match the available
  /// cell grid.
  final bool autoResize;

  /// When true, height-only viewport shrinks while on the main buffer and an
  /// inset is present ([keyboardInset] > 0, i.e. soft-keyboard shrinks)
  /// clip/scroll the viewport locally without shrinking [VtTerminal.rows] or
  /// emitting a transient [onResize]. Non-inset orientation or chrome-driven
  /// pane height changes, width changes, height growth, and alternate-screen
  /// buffers still resize immediately. `false` by default.
  final bool lockMainBufferHeight;

  /// Logical pixel height currently occluded by a soft keyboard (read above
  /// the Scaffold). Added back to the layout height when computing grid rows
  /// so keyboard-driven pane height changes do not reach the remote PTY while
  /// local clipping and scrolling still use the actual pane height.
  final double keyboardInset;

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

  /// Optional transport-agnostic handle that coordinates remote PTY resize
  /// dispatch and immediate hold release with the terminal viewport.
  final TerminalResizeHoldController? resizeHoldController;

  /// Safety timeout after which a DEC Mode 2026 (`?2026h`) synchronized-output
  /// render hold is automatically released if no matching `?2026l` arrives.
  final Duration synchronizedOutputTimeout;

  /// macOS/iOS Option-as-Alt policy forwarded to [VtKeyboard] and
  /// [VtKeyEventMapper].
  final OptionAsAlt optionAsAlt;

  /// Initial selection mode ([VtSelectionMode.line] or
  /// [VtSelectionMode.block]).
  final VtSelectionMode selectionMode;

  /// Invoked whenever the widget resizes the terminal or the effective
  /// physical pixel dimensions change (e.g. a `devicePixelRatio` change),
  /// carrying the grid dimensions and whole-window physical pixel dimensions.
  final void Function(int columns, int rows, int pixelWidth, int pixelHeight)?
  onResize;

  /// Called with encoded terminal bytes whenever a key event produces output.
  final ValueChanged<Uint8List>? onInput;

  /// Optional interceptor for soft-keyboard text insertion (for example, to
  /// turn a typed character into a latched Ctrl/Alt chord). Return `true` to
  /// consume the text and prevent default UTF-8 emission.
  final bool Function(String text)? onTextInput;

  /// Optional interceptor for soft-keyboard special keys ([VtKey.backspace],
  /// [VtKey.enter]) so callers can apply latched on-screen modifiers. Return
  /// `true` to consume the key and prevent default encoding.
  final bool Function(VtKey key)? onSoftKey;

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

  /// Invoked when a vertical drag or pointer scroll produces one or more whole
  /// cell rows of travel while the terminal is on the alternate screen buffer.
  final void Function(VtAlternateScrollEvent event)? onAlternateScroll;

  /// Optional custom tap-target resolver. When `null`, [VtTerminalView] falls
  /// back to reading OSC 8 `hyperlinkUri` from [terminal].
  final VtTapTargetResolver? tapTargetResolver;

  /// Optional customizer for the selection toolbar button items shown when
  /// text is selected.
  final VtSelectionContextMenuItemsBuilder? selectionContextMenuItemsBuilder;

  @override
  State<VtTerminalView> createState() => VtTerminalViewState();
}

/// Public state for [VtTerminalView], exposing viewport scrolling, selection,
/// clipboard copy, and paste controls.
class VtTerminalViewState extends State<VtTerminalView> {
  static const _bottomEpsilon = 0.5;
  static const _doubleTapInterval = Duration(milliseconds: 500);
  static const _doubleTapDistance = 24.0;
  static const _autoScrollInterval = Duration(milliseconds: 16);
  static const _handleVisualSize = 18.0;
  static const _handleTouchSize = 72.0;
  static const _magnifierSize = Size(110, 56);
  static const _magnifierGap = 28.0;
  static const _toolbarDelay = Duration(milliseconds: 150);

  final _scrollableKey = GlobalKey<ScrollableState>();
  final _viewportKey = GlobalKey();
  final _textInputKey = GlobalKey<VtTextInputState>();
  final _contextMenuController = ContextMenuController();
  final _selectionHandlesController = OverlayPortalController();
  final _selectionRevision = ValueNotifier<int>(0);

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
  Offset? _longPressLocalPosition;
  bool _draggingHandle = false;
  bool _handleDragIsStart = true;
  Offset? _handleDragPosition;
  Offset _handleDragOffset = Offset.zero;
  Offset? _magnifierFocalPoint;
  Timer? _selectionToolbarTimer;
  Timer? _autoScrollTimer;
  bool _renderHoldActive = false;
  bool _pendingSyncReleaseRefresh = false;
  void Function(bool held)? _previousOnRenderHold;
  void Function(bool held)? _installedOnRenderHold;
  final Set<int> _activePointers = <int>{};
  int? _altScrollPointer;
  double _altScrollPixelRemainder = 0.0;
  Offset? _altScrollStart;
  bool _altScrollAxisDecided = false;

  bool get _isUsingAltBuffer =>
      !widget.terminal.isDisposed &&
      widget.terminal.activeScreen == TerminalScreen.alternate;

  _VtViewportRenderBox? get _renderBox =>
      _viewportKey.currentContext?.findRenderObject() as _VtViewportRenderBox?;

  /// Current scrollbar state `(total, offset, length)` reported by the engine.
  ViewportScrollbar get scrollbar => _viewport.scrollbar;

  /// Whether a soft-keyboard [TextInputConnection] is currently attached.
  bool get hasInputConnection =>
      _textInputKey.currentState?.hasInputConnection ?? false;

  /// Requests focus and opens/shows the soft keyboard connection.
  void requestKeyboard() => _textInputKey.currentState?.requestKeyboard();

  /// Closes the active soft keyboard connection if attached.
  void closeKeyboard() => _textInputKey.currentState?.closeKeyboard();

  /// Whether the viewport is currently pinned to follow new output at the
  /// bottom.
  bool get isStickingToBottom => _stickToBottom;

  /// Whether the viewport is currently presenting a retained pre-resize frame
  /// while waiting for the remote application's redraw to settle.
  bool get isHoldingResizeFrame => _renderBox?.isHoldingResizeFrame ?? false;

  /// Whether the viewport is currently presenting a held frame because DEC
  /// Mode 2026 (Synchronized Output) is active.
  bool get isHoldingSyncOutput =>
      _renderBox?.isHoldingSyncOutput ?? _renderHoldActive;

  /// Current active selection in the terminal engine, or `null` if none.
  VtSelection? get selection => widget.terminal.selection;

  /// Whether the terminal currently has an active selection.
  bool get hasSelection => widget.terminal.selection != null;

  /// Current selection mode ([VtSelectionMode.line] or
  /// [VtSelectionMode.block]).
  VtSelectionMode get selectionMode => _selectionMode;

  /// Measured size of one narrow terminal cell in logical pixels.
  Size get cellSize => _painter.cellSize;

  /// Global anchor offset for the start selection handle (bottom-left of the
  /// start cell), or `null` when there is no active selection or the viewport
  /// is not laid out.
  Offset? get selectionStartHandleOffset =>
      _selectionHandleOffset(isStart: true);

  /// Global anchor offset for the end selection handle (bottom-right of the
  /// end cell), or `null` when there is no active selection or the viewport
  /// is not laid out.
  Offset? get selectionEndHandleOffset =>
      _selectionHandleOffset(isStart: false);

  /// Bounding rectangle of the visible portion of the active selection in
  /// global coordinates, or `null` when no selected cells are visible.
  Rect? get globalSelectionRect => _globalSelectionRect();

  @override
  void initState() {
    super.initState();
    _focusNode = widget.focusNode ?? FocusNode();
    _focusNode.addListener(_handleFocusChanged);
    _scrollController = widget.scrollController ?? ScrollController();
    _scrollController.addListener(_handleScrollChanged);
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
      minimumContrastRatio: widget.minimumContrastRatio,
    );
    _selectionMode = widget.selectionMode;
    _frame = _viewport.update();

    widget.scrollToBottomSignal?.addListener(_handleScrollToBottomSignal);
    widget.repaint?.addListener(refresh);
    _attachRenderHoldCallback(widget.terminal);
  }

  void _attachRenderHoldCallback(VtTerminal terminal) {
    if (terminal.isDisposed) return;
    _renderHoldActive = terminal.isModeEnabled(TerminalMode.synchronizedOutput);
    _pendingSyncReleaseRefresh = false;
    final previous = terminal.onRenderHold;
    _previousOnRenderHold = previous;
    void handler(bool held) {
      final wasHeld = _renderHoldActive;
      _renderHoldActive = held;
      _renderBox?.setSynchronizedOutputActive(held);
      if (wasHeld && !held) {
        _pendingSyncReleaseRefresh = true;
        scheduleMicrotask(() {
          if (!mounted || !_pendingSyncReleaseRefresh) return;
          _pendingSyncReleaseRefresh = false;
          refresh();
        });
      }
      previous?.call(held);
    }

    _installedOnRenderHold = handler;
    terminal.onRenderHold = handler;
  }

  void _handleSyncHoldTimeout() {
    if (!mounted) return;
    refresh();
  }

  void _detachRenderHoldCallback(VtTerminal terminal) {
    final installed = _installedOnRenderHold;
    final previous = _previousOnRenderHold;
    _installedOnRenderHold = null;
    _previousOnRenderHold = null;
    _renderHoldActive = false;
    if (installed != null && !terminal.isDisposed) {
      if (identical(terminal.onRenderHold, installed)) {
        terminal.onRenderHold = previous;
      }
    }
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
      _scrollController.removeListener(_handleScrollChanged);
      if (oldWidget.scrollController == null) {
        _scrollController.dispose();
      }
      _scrollController = widget.scrollController ?? ScrollController();
      _scrollController.addListener(_handleScrollChanged);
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
      _detachRenderHoldCallback(oldWidget.terminal);
      _attachRenderHoldCallback(widget.terminal);
      _stickToBottom = true;
      _longPressActive = false;
      _longPressLocalPosition = null;
      _activePointers.clear();
      _abandonAltScroll();
      _resetHandleDrag(notify: false);
      _selectionToolbarTimer?.cancel();
      SchedulerBinding.instance.addPostFrameCallback((_) {
        if (!mounted) return;
        _hideSelectionToolbar();
        if (_selectionHandlesController.isShowing) {
          _selectionHandlesController.hide();
        }
        _bumpSelectionRevision();
      });
      _selectionGesture.dispose();
      _selectionGesture = SelectionGesture(
        widget.terminal,
        repeatInterval: _doubleTapInterval,
        repeatDistance: _doubleTapDistance,
      );
    }

    if (oldWidget.imageLayer != widget.imageLayer) {
      _painter.dispose();
      _painter = TerminalPainter(
        theme: widget.theme,
        textStyle: widget.textStyle,
        imageLayer: widget.imageLayer,
        minimumContrastRatio: widget.minimumContrastRatio,
      );
    } else {
      _painter.theme = widget.theme;
      _painter.minimumContrastRatio = widget.minimumContrastRatio;
      if (oldWidget.textStyle != widget.textStyle) {
        final box = _renderBox;
        if (box != null) {
          box.handleTextMetricsChange(() {
            _painter.textStyle = widget.textStyle;
          });
        } else {
          _painter.textStyle = widget.textStyle;
        }
      }
    }

    if (oldWidget.selectionMode != widget.selectionMode) {
      _selectionMode = widget.selectionMode;
    }

    if (terminalChanged || !isHoldingSyncOutput) {
      _frame = _viewport.update();
    }
  }

  @override
  void dispose() {
    _selectionToolbarTimer?.cancel();
    _stopAutoScroll();
    _hideSelectionToolbar();
    _selectionRevision.dispose();
    _detachRenderHoldCallback(widget.terminal);
    widget.scrollToBottomSignal?.removeListener(_handleScrollToBottomSignal);
    widget.repaint?.removeListener(refresh);
    _focusNode.removeListener(_handleFocusChanged);
    _scrollController.removeListener(_handleScrollChanged);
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
    if (isHoldingSyncOutput) {
      return;
    }
    _pendingSyncReleaseRefresh = false;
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
        fromTerminalOutput: true,
        localEchoOverlay: widget.localEcho?.overlay,
      );
    } else {
      setState(() {});
    }
  }

  /// Signals that the remote PTY resize has been dispatched over the transport.
  void notifyRemoteResizeSent() {
    _renderBox?.notifyRemoteResizeSent();
  }

  /// Immediately releases any active resize presentation hold.
  void releaseResizeHold() {
    _renderBox?.releaseResizeHold();
  }

  /// Jumps to the bottom of the scrollback buffer and re-arms follow-bottom so
  /// subsequent output tracks the bottom even when already at the bottom.
  void scrollToBottom() {
    _renderBox?.releaseResizeHold();
    _stickToBottom = true;
    _viewport.scrollToBottom();
    _frame = _viewport.update();

    final box = _renderBox;
    box?.updateFrame(
      _frame,
      stickToBottom: true,
      markLayout: true,
      localEchoOverlay: widget.localEcho?.overlay,
    );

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
    box?.stickToBottom = true;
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
    _onSelectionChanged();
  }

  /// Selects the word under [localPosition], or the single cell under it when
  /// [localPosition] falls on whitespace or past the end of a line.
  void selectWord(Offset localPosition) {
    final cell = localPositionToCell(localPosition);
    final point = cell.toGridPoint();
    final word = widget.terminal.selectWord(point);
    final sel =
        word ??
        widget.terminal.selectRange(
          point,
          point,
          rectangle: _selectionMode == VtSelectionMode.block,
        );
    widget.terminal.selection = sel;
    _refreshAfterSelectionChange();
    _onSelectionChanged();
  }

  /// Clears any active selection in the terminal engine and hides the
  /// selection handles and context menu.
  void clearSelection() {
    widget.terminal.selection = null;
    _refreshAfterSelectionChange();
    _onSelectionChanged();
  }

  /// Selects all non-blank content in the active screen (including scrollback)
  /// and refreshes the display.
  void selectAll() {
    final sel = widget.terminal.selectAll();
    widget.terminal.selection = sel;
    _refreshAfterSelectionChange();
    _onSelectionChanged();
  }

  /// Formats the currently selected text using [TerminalFormatter], or returns
  /// `null` if nothing is selected.
  String? selectedText() {
    final sel = widget.terminal.selection;
    if (sel == null) {
      return null;
    }
    final formatter = TerminalFormatter(
      widget.terminal,
      unwrap: true,
    );
    try {
      return formatter.formatText(selection: sel);
    } finally {
      formatter.dispose();
    }
  }

  /// Copies the current selection to the system [Clipboard], clears the
  /// selection, and returns the copied text (or `null` if nothing is
  /// selected).
  Future<String?> copySelection() async {
    final text = selectedText();
    if (text == null) {
      _hideSelectionToolbar();
      return null;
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
    widget.localEcho?.recordNonEchoInput(isEnter: false);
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
    final intraScrollY = _renderBox?.intraScrollY ?? 0.0;
    final x = size.width > 0
        ? (localPosition.dx / size.width).floor().clamp(0, cols - 1)
        : 0;
    final y = size.height > 0
        ? ((localPosition.dy + intraScrollY) / size.height)
              .floor()
              .clamp(0, rows - 1)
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
        localEchoOverlay: widget.localEcho?.overlay,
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
      if (!widget.hardwareKeyboardOnly) {
        _textInputKey.currentState?.requestKeyboard();
      } else {
        _focusNode.requestFocus();
      }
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
    _onSelectionChanged();
  }

  void _handleLongPressStart(LongPressStartDetails details) {
    final cell = localPositionToCell(details.localPosition);
    final point = cell.toGridPoint();
    final pos = _surfacePos(details.localPosition);

    _stopAutoScroll();
    _longPressActive = true;
    _longPressLocalPosition = details.localPosition;
    _abandonAltScroll();
    _selectionToolbarTimer?.cancel();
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
    _onSelectionChanged(scheduleToolbar: false);
  }

  void _handleLongPressMoveUpdate(LongPressMoveUpdateDetails details) {
    if (!_longPressActive) return;
    _longPressLocalPosition = details.localPosition;
    _applyLongPressDrag(details.localPosition);
    _updateAutoScroll();
  }

  void _handleLongPressEnd(LongPressEndDetails details) {
    if (!_longPressActive) return;
    _longPressActive = false;
    _longPressLocalPosition = null;
    _stopAutoScroll();
    final cell = localPositionToCell(details.localPosition);
    _selectionGesture.release(cell.toGridPoint());
    if (hasSelection) {
      _scheduleSelectionToolbar();
    }
  }

  void _handleLongPressCancel() {
    _stopAutoScroll();
    _longPressLocalPosition = null;
    if (!_longPressActive) return;
    _longPressActive = false;
    _selectionGesture.reset();
    if (hasSelection) {
      _scheduleSelectionToolbar();
    }
  }

  void _applyLongPressDrag(Offset localPosition) {
    final cell = localPositionToCell(localPosition);
    final point = cell.toGridPoint();
    final pos = _surfacePos(localPosition);
    final sel = _selectionGesture.drag(
      point,
      geometry: _selectionGeometry(),
      position: pos,
      rectangle: _selectionMode == VtSelectionMode.block,
    );
    if (sel != null) {
      widget.terminal.selection = sel;
      _refreshAfterSelectionChange();
      _bumpSelectionRevision();
    }
  }

  void _onSelectionChanged({bool scheduleToolbar = true}) {
    if (!hasSelection) {
      _selectionToolbarTimer?.cancel();
      _hideSelectionToolbar();
      _resetHandleDrag();
      if (_selectionHandlesController.isShowing) {
        _selectionHandlesController.hide();
      }
      _bumpSelectionRevision();
      return;
    }

    if (mounted &&
        Overlay.maybeOf(context) != null &&
        !_selectionHandlesController.isShowing) {
      _selectionHandlesController.show();
    }
    _bumpSelectionRevision();
    _hideSelectionToolbar();
    if (scheduleToolbar && !_draggingHandle && !_longPressActive) {
      _scheduleSelectionToolbar();
    }
  }

  /// Keeps the handles glued to the scrolled text and hides the toolbar until
  /// the scroll settles, since the toolbar is anchored at fixed coordinates.
  void _handleScrollChanged() {
    if (!hasSelection) {
      return;
    }
    if (SchedulerBinding.instance.schedulerPhase ==
        SchedulerPhase.persistentCallbacks) {
      // A layout pass corrected the offset; react once the frame is done.
      SchedulerBinding.instance.addPostFrameCallback((_) {
        if (mounted) {
          _handleScrollChanged();
        }
      });
      return;
    }
    _bumpSelectionRevision();
    if (_draggingHandle || _longPressActive) {
      return;
    }
    _hideSelectionToolbar();
    _scheduleSelectionToolbar();
  }

  void _scheduleSelectionToolbar() {
    _selectionToolbarTimer?.cancel();
    _selectionToolbarTimer = Timer(_toolbarDelay, _showSelectionToolbar);
  }

  void _bumpSelectionRevision() {
    _selectionRevision.value++;
  }

  Offset? _selectionHandleOffset({required bool isStart}) {
    final sel = widget.terminal.selection;
    final box = _renderBox;
    if (sel == null || box == null || !box.hasSize) {
      return null;
    }
    final point = (isStart ? sel.start : sel.end).pointIn(PointSpace.screen);
    if (point == null) {
      return null;
    }
    final cell = _painter.cellSize;
    final bar = _viewport.scrollbar;
    final cols = math.max(1, _frame.cols);
    final column = isStart
        ? point.x.clamp(0, cols)
        : (point.x + 1).clamp(0, cols);
    final viewportRow = point.y - bar.offset;
    final local = Offset(
      column * cell.width,
      (viewportRow + 1) * cell.height - box.intraScrollY,
    );
    return box.localToGlobal(local);
  }

  /// Whether the line a handle anchor belongs to is inside the terminal
  /// viewport. Handle anchors sit on the bottom edge of their line.
  bool _isHandleLineVisible(Offset anchor, Rect viewport, double lineHeight) {
    final lineCenter = anchor.dy - lineHeight / 2;
    return lineCenter >= viewport.top && lineCenter <= viewport.bottom;
  }

  Widget _buildSelectionHandles(BuildContext context) {
    return ValueListenableBuilder<int>(
      valueListenable: _selectionRevision,
      builder: (context, _, _) {
        final box = _renderBox;
        if (box == null || !box.hasSize || !hasSelection) {
          return const SizedBox.shrink();
        }

        final start = selectionStartHandleOffset;
        final end = selectionEndHandleOffset;
        if (start == null || end == null) {
          return const SizedBox.shrink();
        }

        final viewport = box.localToGlobal(Offset.zero) & box.size;
        final lineHeight = _painter.cellSize.height;
        final draggingStart = _draggingHandle && _handleDragIsStart;
        final draggingEnd = _draggingHandle && !_handleDragIsStart;
        final showStart =
            draggingStart || _isHandleLineVisible(start, viewport, lineHeight);
        final showEnd =
            draggingEnd || _isHandleLineVisible(end, viewport, lineHeight);

        var startRect = _handleTouchRect(start);
        var endRect = _handleTouchRect(end);
        if (showStart && showEnd && startRect.overlaps(endRect)) {
          (startRect, endRect) = _splitTouchRects(startRect, endRect);
        }

        return Stack(
          children: [
            if (showStart) _buildHandle(start, startRect, isStart: true),
            if (showEnd) _buildHandle(end, endRect, isStart: false),
            if (_draggingHandle && _magnifierFocalPoint != null)
              _buildMagnifier(context, _magnifierFocalPoint!),
          ],
        );
      },
    );
  }

  /// The center of the visible handle circle for a handle anchored at
  /// [anchor], just below the anchor's line.
  static Offset _handleCenter(Offset anchor) {
    return anchor.translate(0, _handleVisualSize / 2 + 2);
  }

  static Rect _handleTouchRect(Offset anchor) {
    return Rect.fromCenter(
      center: _handleCenter(anchor),
      width: _handleTouchSize,
      height: _handleTouchSize,
    );
  }

  /// Trims two overlapping handle touch targets at the midpoint between their
  /// centers, along the axis the centers are furthest apart on, so a touch
  /// always grabs the handle it is closer to.
  static (Rect, Rect) _splitTouchRects(Rect a, Rect b) {
    final delta = b.center - a.center;
    if (delta.dx.abs() >= delta.dy.abs()) {
      final mid = (a.center.dx + b.center.dx) / 2;
      if (a.center.dx <= b.center.dx) {
        return (
          Rect.fromLTRB(a.left, a.top, mid, a.bottom),
          Rect.fromLTRB(mid, b.top, b.right, b.bottom),
        );
      }
      return (
        Rect.fromLTRB(mid, a.top, a.right, a.bottom),
        Rect.fromLTRB(b.left, b.top, mid, b.bottom),
      );
    }
    final mid = (a.center.dy + b.center.dy) / 2;
    if (a.center.dy <= b.center.dy) {
      return (
        Rect.fromLTRB(a.left, a.top, a.right, mid),
        Rect.fromLTRB(b.left, mid, b.right, b.bottom),
      );
    }
    return (
      Rect.fromLTRB(a.left, mid, a.right, a.bottom),
      Rect.fromLTRB(b.left, b.top, b.right, mid),
    );
  }

  Widget _buildHandle(
    Offset anchor,
    Rect touchRect, {
    required bool isStart,
  }) {
    // The circle stays at the handle's own spot even when its touch rect was
    // trimmed against the other handle.
    final circle = _handleCenter(anchor) - touchRect.topLeft;
    return Positioned.fromRect(
      // Keyed so the Stack keeps each handle's element (and its in-flight
      // drag recognizer) when the other handle is hidden or shown.
      key: ValueKey(
        isStart ? 'selection-handle-start' : 'selection-handle-end',
      ),
      rect: touchRect,
      child: GestureDetector(
        behavior: HitTestBehavior.opaque,
        dragStartBehavior: DragStartBehavior.down,
        // Drag setup runs on pointer down so the loupe shows on touch; a touch
        // that never becomes a drag (a tap, a lost arena) ends in onPanCancel,
        // an interrupted drag in onPanEnd.
        onPanDown: (details) =>
            _onHandlePanStart(details.globalPosition, isStart: isStart),
        onPanUpdate: (details) =>
            _onHandlePanUpdate(details.globalPosition, isStart: isStart),
        onPanEnd: (_) => _onHandlePanEnd(),
        onPanCancel: _onHandlePanCancel,
        child: Stack(
          clipBehavior: Clip.none,
          children: [
            Positioned(
              left: circle.dx - _handleVisualSize / 2,
              top: circle.dy - _handleVisualSize / 2,
              width: _handleVisualSize,
              height: _handleVisualSize,
              child: DecoratedBox(
                decoration: BoxDecoration(
                  color: widget.theme.cursor,
                  shape: BoxShape.circle,
                  boxShadow: const [
                    BoxShadow(color: Color(0x55000000), blurRadius: 2),
                  ],
                ),
              ),
            ),
          ],
        ),
      ),
    );
  }

  Widget _buildMagnifier(BuildContext context, Offset focalPoint) {
    const size = _magnifierSize;
    final screen = MediaQuery.sizeOf(context);
    final safe = MediaQuery.paddingOf(context);
    final minLeft = safe.left;
    final maxLeft = screen.width - safe.right - size.width;
    final minTop = safe.top;
    final maxTop = screen.height - safe.bottom - size.height;
    final left = (focalPoint.dx - size.width / 2)
        .clamp(minLeft, maxLeft < minLeft ? minLeft : maxLeft)
        .toDouble();
    final top = (focalPoint.dy - size.height - _magnifierGap)
        .clamp(minTop, maxTop < minTop ? minTop : maxTop)
        .toDouble();
    // Keep magnifying the focal point even when the loupe was clamped away
    // from its natural spot above it.
    final loupeCenter = Offset(left + size.width / 2, top + size.height / 2);
    return Positioned(
      key: const ValueKey('selection-magnifier'),
      left: left,
      top: top,
      child: RawMagnifier(
        size: size,
        magnificationScale: 1.6,
        focalPointOffset: focalPoint - loupeCenter,
        decoration: MagnifierDecoration(
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(8),
            side: BorderSide(color: widget.theme.cursor),
          ),
        ),
      ),
    );
  }

  void _onHandlePanStart(Offset globalPosition, {required bool isStart}) {
    final anchor = isStart
        ? selectionStartHandleOffset
        : selectionEndHandleOffset;
    final cell = _painter.cellSize;
    if (anchor != null) {
      // The cell the handle stands for: the start cell for the start handle,
      // the cell left of the end handle's right edge for the end handle.
      final target = anchor.translate(
        isStart ? cell.width / 2 : -cell.width / 2,
        -cell.height / 2,
      );
      _handleDragOffset = target - globalPosition;
    } else {
      _handleDragOffset = Offset.zero;
    }
    _draggingHandle = true;
    _handleDragIsStart = isStart;
    _handleDragPosition = globalPosition;
    _magnifierFocalPoint = _clampToTerminal(globalPosition + _handleDragOffset);
    _hideSelectionToolbar();
    _selectionToolbarTimer?.cancel();
    _bumpSelectionRevision();
  }

  void _onHandlePanUpdate(Offset globalPosition, {required bool isStart}) {
    _handleDragPosition = globalPosition;
    _handleDragIsStart = isStart;
    _applyHandleDrag(globalPosition, isStart: isStart);
    _updateAutoScroll();
    _bumpSelectionRevision();
  }

  void _onHandlePanEnd() {
    _resetHandleDrag();
    if (hasSelection) {
      _scheduleSelectionToolbar();
    }
  }

  /// A handle drag interrupted by the system (a competing gesture, multi-touch
  /// or a cancelled pointer) must not leave the drag state stuck on.
  void _onHandlePanCancel() {
    _resetHandleDrag();
    if (hasSelection) {
      _scheduleSelectionToolbar();
    }
  }

  void _resetHandleDrag({bool notify = true}) {
    _draggingHandle = false;
    _magnifierFocalPoint = null;
    _handleDragPosition = null;
    _handleDragOffset = Offset.zero;
    _stopAutoScroll();
    if (notify) {
      _bumpSelectionRevision();
    }
  }

  /// Clamps a global point vertically into the terminal viewport, so the drag
  /// only ever targets visible text; edge auto-scroll reaches the rest.
  Offset _clampToTerminal(Offset globalPosition) {
    final box = _renderBox;
    if (box == null || !box.hasSize || box.size.height <= 1) {
      return globalPosition;
    }
    final rect = box.localToGlobal(Offset.zero) & box.size;
    return Offset(
      globalPosition.dx,
      globalPosition.dy.clamp(rect.top, rect.bottom - 1).toDouble(),
    );
  }

  /// Moves the dragged endpoint to the cell the handle points at, i.e. the
  /// finger shifted by the offset recorded when the drag started.
  void _applyHandleDrag(Offset finger, {required bool isStart}) {
    final box = _renderBox;
    final current = widget.terminal.selection;
    if (box == null || !box.hasSize || current == null) {
      return;
    }
    final target = _clampToTerminal(finger + _handleDragOffset);
    _magnifierFocalPoint = target;

    final fixedRef = isStart ? current.end : current.start;
    final fixedPoint = fixedRef.pointIn(PointSpace.screen);
    if (fixedPoint == null) {
      return;
    }
    final localTarget = box.globalToLocal(target);
    final movingPoint = localPositionToCell(localTarget).toGridPoint();

    final next = widget.terminal.selectRange(
      isStart ? movingPoint : fixedPoint,
      isStart ? fixedPoint : movingPoint,
      rectangle: _selectionMode == VtSelectionMode.block,
    );
    if (next != null) {
      widget.terminal.selection = next;
      _refreshAfterSelectionChange();
    }
  }

  void _updateAutoScroll() {
    if (_autoScrollStep() == 0) {
      _stopAutoScroll();
      return;
    }
    _autoScrollTimer ??= Timer.periodic(
      _autoScrollInterval,
      (_) => _onAutoScrollTick(),
    );
  }

  void _stopAutoScroll() {
    _autoScrollTimer?.cancel();
    _autoScrollTimer = null;
  }

  void _onAutoScrollTick() {
    if (!mounted || (!_longPressActive && !_draggingHandle)) {
      _stopAutoScroll();
      return;
    }
    final position = _scrollableKey.currentState?.position;
    final step = _autoScrollStep();
    if (position == null ||
        !position.hasPixels ||
        !position.hasContentDimensions ||
        step == 0) {
      _stopAutoScroll();
      return;
    }
    final target = (position.pixels + step).clamp(
      position.minScrollExtent,
      position.maxScrollExtent,
    );
    if (target == position.pixels) {
      _stopAutoScroll();
      return;
    }
    position.jumpTo(target);
    if (_draggingHandle && _handleDragPosition != null) {
      _applyHandleDrag(_handleDragPosition!, isStart: _handleDragIsStart);
      _bumpSelectionRevision();
    } else if (_longPressActive && _longPressLocalPosition != null) {
      _applyLongPressDrag(_longPressLocalPosition!);
    }
  }

  double _autoScrollStep() {
    final box = _renderBox;
    if (box == null || !box.hasSize) {
      return 0;
    }
    final Offset? local;
    if (_draggingHandle && _handleDragPosition != null) {
      local = box.globalToLocal(_handleDragPosition! + _handleDragOffset);
    } else if (_longPressActive) {
      local = _longPressLocalPosition;
    } else {
      local = null;
    }
    if (local == null) {
      return 0;
    }
    final lineHeight = _painter.cellSize.height;
    final threshold = lineHeight * 2;
    final height = box.size.height;
    if (threshold <= 0 || height <= threshold) {
      return 0;
    }
    if (local.dy < threshold) {
      final intensity = ((threshold - local.dy) / threshold).clamp(0.0, 1.0);
      return -lineHeight * (0.5 + 0.5 * intensity);
    }
    if (local.dy > height - threshold) {
      final intensity =
          ((local.dy - (height - threshold)) / threshold).clamp(0.0, 1.0);
      return lineHeight * (0.5 + 0.5 * intensity);
    }
    return 0;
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

    releaseResizeHold();
    scrollToBottom();
    widget.onInput?.call(bytes);
    return KeyEventResult.handled;
  }

  void _emitSoftKey(VtKey key) {
    releaseResizeHold();
    scrollToBottom();
    if (widget.onSoftKey?.call(key) ?? false) {
      return;
    }
    final bytes = _keyboard.encode(VtKeyEvent(key: key));
    if (bytes.isNotEmpty) {
      widget.onInput?.call(bytes);
    }
  }

  void _handleTextInsert(String text) {
    if (widget.readOnly || text.isEmpty) {
      return;
    }
    if (text == '\n' || text == '\r') {
      _emitSoftKey(VtKey.enter);
      return;
    }
    releaseResizeHold();
    scrollToBottom();
    if (widget.onTextInput?.call(text) ?? false) {
      return;
    }
    widget.onInput?.call(Uint8List.fromList(utf8.encode(text)));
  }

  void _handleTextDelete() {
    if (widget.readOnly) {
      return;
    }
    _emitSoftKey(VtKey.backspace);
  }

  void _handleTextAction(TextInputAction action) {
    if (widget.readOnly) {
      return;
    }
    if (action == TextInputAction.done ||
        action == TextInputAction.newline ||
        action == TextInputAction.send) {
      _emitSoftKey(VtKey.enter);
    }
  }

  bool _handleScrollNotification(ScrollNotification notification) {
    final metrics = notification.metrics;
    final atBottom = metrics.pixels >= metrics.maxScrollExtent - _bottomEpsilon;

    if (notification is UserScrollNotification) {
      if (notification.direction != ScrollDirection.idle) {
        _renderBox?.releaseResizeHold();
      }
      if (notification.direction == ScrollDirection.forward) {
        _stickToBottom = false;
      } else if (notification.direction == ScrollDirection.reverse &&
          atBottom) {
        _stickToBottom = true;
      }
      _renderBox?.stickToBottom = _stickToBottom;
      return false;
    }

    if (notification is ScrollUpdateNotification) {
      final delta = notification.scrollDelta ?? 0.0;
      final isBallistic =
          notification.dragDetails == null &&
          (_scrollableKey.currentState?.position.isScrollingNotifier.value ??
              false);
      if (!isBallistic && delta != 0) {
        _renderBox?.releaseResizeHold();
      }
      if (atBottom && delta >= 0) {
        _stickToBottom = true;
      } else if (delta < 0 && !isBallistic) {
        _stickToBottom = false;
      }
      _renderBox?.stickToBottom = _stickToBottom;
      return false;
    }

    if (notification is ScrollEndNotification) {
      if (atBottom) {
        _stickToBottom = true;
        _renderBox?.stickToBottom = true;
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
        localEchoOverlay: widget.localEcho?.overlay,
      );
    }
  }

  void _handleViewportResize(
    int cols,
    int rows,
    int cellWidthPx,
    int cellHeightPx,
    int pixelWidth,
    int pixelHeight,
  ) {
    widget.terminal.resize(
      cols,
      rows,
      cellWidthPx: cellWidthPx,
      cellHeightPx: cellHeightPx,
    );
    _frame = _viewport.update();
    _renderBox?.frame = _frame;
    widget.onResize?.call(cols, rows, pixelWidth, pixelHeight);
  }

  void _handleStickToBottomChanged(bool stickToBottom) {
    _stickToBottom = stickToBottom;
    if (!mounted) return;
    if (stickToBottom && !_viewport.scrollbar.isAtBottom) {
      _viewport.scrollToBottom();
      _frame = _viewport.update();
      _renderBox?.frame = _frame;
    }
  }

  void _handleHoldReleased(bool stickToBottom) {
    _stickToBottom = stickToBottom;
    if (!mounted) return;
    if (stickToBottom) {
      if (!_viewport.scrollbar.isAtBottom) {
        _viewport.scrollToBottom();
      }
      _frame = _viewport.update();
      _renderBox?.frame = _frame;
    } else if (_scrollController.hasClients) {
      _handleViewportScrollPixels(_scrollController.offset);
    }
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
    final intraScrollY = box.intraScrollY;
    final localRect = Rect.fromLTRB(
      minCol * cell.width,
      minRow * cell.height - intraScrollY,
      (maxCol + 1) * cell.width,
      (maxRow + 1) * cell.height - intraScrollY,
    );
    return box.localToGlobal(localRect.topLeft) & localRect.size;
  }

  void _showSelectionToolbar() {
    if (!mounted ||
        _draggingHandle ||
        _longPressActive ||
        !hasSelection ||
        Overlay.maybeOf(context) == null) {
      return;
    }

    final box = _renderBox;
    final selectionRect = _globalSelectionRect();
    if (box == null || !box.hasSize || selectionRect == null) return;

    final viewport = box.localToGlobal(Offset.zero) & box.size;
    if (!selectionRect.overlaps(viewport)) return;
    final rect = selectionRect.intersect(viewport);

    final anchors = TextSelectionToolbarAnchors(
      primaryAnchor: rect.topCenter,
      secondaryAnchor: rect.bottomCenter,
    );

    _contextMenuController.show(
      context: context,
      contextMenuBuilder: (context) {
        final defaultItems = <ContextMenuButtonItem>[
          ContextMenuButtonItem(
            type: ContextMenuButtonType.copy,
            onPressed: copySelection,
          ),
          ContextMenuButtonItem(
            type: ContextMenuButtonType.selectAll,
            onPressed: selectAll,
          ),
        ];
        final builder = widget.selectionContextMenuItemsBuilder;
        final List<ContextMenuButtonItem> buttonItems;
        if (builder != null) {
          final text = selectedText() ?? '';
          buttonItems = builder(defaultItems, text, () {
            _hideSelectionToolbar();
            clearSelection();
          });
        } else {
          buttonItems = defaultItems;
        }
        return AdaptiveTextSelectionToolbar.buttonItems(
          anchors: anchors,
          buttonItems: buttonItems,
        );
      },
    );
  }

  void _hideSelectionToolbar() {
    if (_contextMenuController.isShown) {
      _contextMenuController.remove();
    }
  }

  /// Drops the in-flight alternate-screen scroll: a second pointer (pinch), a
  /// long-press or selection-handle drag, or a gesture whose travel turned out
  /// horizontal. The gesture's remaining travel is then not reported as rows,
  /// and its accumulated sub-row pixel remainder does not leak into the next
  /// gesture.
  void _abandonAltScroll() {
    _altScrollPointer = null;
    _altScrollPixelRemainder = 0.0;
    _altScrollStart = null;
    _altScrollAxisDecided = false;
  }

  void _handlePointerDown(PointerDownEvent event) {
    _activePointers.add(event.pointer);
    if (_activePointers.length == 1) {
      _altScrollPointer = event.pointer;
      _altScrollPixelRemainder = 0.0;
      _altScrollStart = event.localPosition;
      _altScrollAxisDecided = false;
    } else {
      // Multi-touch (e.g. pinch-to-zoom): abandon alternate-screen scroll.
      _abandonAltScroll();
    }
  }

  void _handlePointerMove(PointerMoveEvent event) {
    if (event.pointer != _altScrollPointer) {
      return;
    }
    if (_longPressActive || _draggingHandle) {
      _abandonAltScroll();
      return;
    }
    // Lock the axis once the travel passes the touch slop: a drag that is
    // mostly horizontal belongs to the pane (a horizontal pan, a selection),
    // not to the remote program's scroll.
    //
    // While the axis is still undecided the travel is only accumulated, never
    // reported: the cell height (~16 logical px at the default font size) is
    // smaller than kTouchSlop (18), so a mostly-horizontal drag can put more
    // than a full row of travel on the wire before its travel crosses the slop
    // — the row would be sent and only then abandoned. Accumulating instead
    // keeps every pixel: a vertical lock falls through and flushes the lot in
    // one go, a horizontal lock throws it away in _abandonAltScroll().
    if (!_altScrollAxisDecided) {
      final start = _altScrollStart;
      final travel = start == null ? Offset.zero : event.localPosition - start;
      if (travel.distance < kTouchSlop) {
        if (widget.onAlternateScroll != null && _isUsingAltBuffer) {
          _altScrollPixelRemainder += event.delta.dy;
        }
        return;
      }
      _altScrollAxisDecided = true;
      if (travel.dx.abs() > travel.dy.abs()) {
        _abandonAltScroll();
        return;
      }
    }
    _emitAlternateScrollDelta(event.delta.dy, event.localPosition);
  }

  void _handlePointerUp(PointerUpEvent event) {
    _activePointers.remove(event.pointer);
    if (event.pointer == _altScrollPointer) {
      _abandonAltScroll();
    }
  }

  void _handlePointerCancel(PointerCancelEvent event) {
    _handleLongPressCancel();
    _activePointers.remove(event.pointer);
    if (event.pointer == _altScrollPointer) {
      _abandonAltScroll();
    }
  }

  void _handlePointerSignal(PointerSignalEvent event) {
    if (event is! PointerScrollEvent) {
      return;
    }
    _emitAlternateScrollDelta(-event.scrollDelta.dy, event.localPosition);
  }

  void _emitAlternateScrollDelta(double deltaY, Offset localPosition) {
    final callback = widget.onAlternateScroll;
    // A zero delta still has to get through when pixels are pending: the move
    // that locks the axis can be a pure-horizontal one (`delta.dy == 0`), and
    // the travel it accumulated below the slop would otherwise be dropped at
    // pointer up.
    if (callback == null ||
        !_isUsingAltBuffer ||
        (deltaY == 0.0 && _altScrollPixelRemainder == 0.0)) {
      return;
    }
    final cellHeight = _painter.cellSize.height;
    if (cellHeight <= 0) {
      return;
    }
    _altScrollPixelRemainder += deltaY;
    final rows = (_altScrollPixelRemainder / cellHeight).truncate();
    if (rows == 0) {
      return;
    }
    _altScrollPixelRemainder -= rows * cellHeight;
    callback(
      VtAlternateScrollEvent(
        rows: rows,
        cell: localPositionToCell(localPosition),
      ),
    );
  }

  ViewportScrollbar _readScrollbar() => _viewport.scrollbar;

  @override
  Widget build(BuildContext context) {
    final textScaler =
        widget.textScaler ??
        MediaQuery.maybeTextScalerOf(context) ??
        TextScaler.noScaling;
    if (_painter.textScaler != textScaler) {
      final box = _renderBox;
      if (box != null) {
        box.handleTextMetricsChange(() {
          _painter.textScaler = textScaler;
        });
      } else {
        _painter.textScaler = textScaler;
      }
    }

    final devicePixelRatio =
        MediaQuery.maybeDevicePixelRatioOf(context) ??
        View.of(context).devicePixelRatio;

    Widget child = NotificationListener<ScrollNotification>(
      onNotification: _handleScrollNotification,
      child: Scrollable(
        key: _scrollableKey,
        controller: _scrollController,
        physics: widget.scrollPhysics,
        viewportBuilder: (context, offset) {
          return _VtViewportRenderWidget(
            key: _viewportKey,
            terminal: widget.terminal,
            painter: _painter,
            frame: _frame,
            localEchoOverlay: widget.localEcho?.overlay,
            offset: offset,
            hasFocus: _effectiveHasFocus,
            autoResize: widget.autoResize,
            lockMainBufferHeight: widget.lockMainBufferHeight,
            keyboardInset: widget.keyboardInset,
            devicePixelRatio: devicePixelRatio,
            stickToBottom: _stickToBottom,
            hasOnResize: widget.onResize != null,
            synchronizedOutputActive: _renderHoldActive,
            synchronizedOutputTimeout: widget.synchronizedOutputTimeout,
            resizeHoldController: widget.resizeHoldController,
            scrollbarProvider: _readScrollbar,
            onScrollPixelsChanged: _handleViewportScrollPixels,
            onViewportResize: _handleViewportResize,
            onHoldReleased: _handleHoldReleased,
            onSyncHoldTimeout: _handleSyncHoldTimeout,
            onStickToBottomChanged: _handleStickToBottomChanged,
          );
        },
      ),
    );

    if (!widget.hardwareKeyboardOnly) {
      child = VtTextInput(
        key: _textInputKey,
        focusNode: _focusNode,
        autofocus: widget.autofocus,
        readOnly: widget.readOnly,
        inputType: widget.keyboardType,
        keyboardAppearance: widget.keyboardAppearance,
        deleteDetection: widget.deleteDetection,
        onInsert: _handleTextInsert,
        onDelete: _handleTextDelete,
        onAction: _handleTextAction,
        onKeyEvent: _handleKeyEvent,
        child: child,
      );
    } else {
      child = Focus(
        focusNode: _focusNode,
        autofocus: widget.autofocus,
        onKeyEvent: _handleKeyEvent,
        child: child,
      );
    }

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

    child = Listener(
      behavior: HitTestBehavior.translucent,
      onPointerDown: _handlePointerDown,
      onPointerMove: _handlePointerMove,
      onPointerUp: _handlePointerUp,
      onPointerCancel: _handlePointerCancel,
      onPointerSignal: _handlePointerSignal,
      child: child,
    );

    child = MouseRegion(cursor: widget.mouseCursor, child: child);

    child = Container(
      color: widget.theme.background.withValues(
        alpha: widget.theme.background.a * widget.backgroundOpacity,
      ),
      padding: widget.padding,
      child: child,
    );

    if (Overlay.maybeOf(context) == null) {
      return child;
    }

    return OverlayPortal(
      controller: _selectionHandlesController,
      overlayChildBuilder: _buildSelectionHandles,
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

enum _ResizeHoldPhase { idle, awaitingSend, awaitingRemoteRedraw }

class _VtViewportRenderWidget extends LeafRenderObjectWidget {
  const _VtViewportRenderWidget({
    super.key,
    required this.terminal,
    required this.painter,
    required this.frame,
    required this.localEchoOverlay,
    required this.offset,
    required this.hasFocus,
    required this.autoResize,
    required this.lockMainBufferHeight,
    required this.keyboardInset,
    required this.devicePixelRatio,
    required this.stickToBottom,
    required this.hasOnResize,
    required this.synchronizedOutputActive,
    required this.synchronizedOutputTimeout,
    required this.resizeHoldController,
    required this.scrollbarProvider,
    required this.onScrollPixelsChanged,
    required this.onViewportResize,
    required this.onHoldReleased,
    required this.onSyncHoldTimeout,
    required this.onStickToBottomChanged,
  });

  final VtTerminal terminal;
  final TerminalPainter painter;
  final VtFrame frame;
  final LocalEchoOverlay? localEchoOverlay;
  final ViewportOffset offset;
  final bool hasFocus;
  final bool autoResize;
  final bool lockMainBufferHeight;
  final double keyboardInset;
  final double devicePixelRatio;
  final bool stickToBottom;
  final bool hasOnResize;
  final bool synchronizedOutputActive;
  final Duration synchronizedOutputTimeout;
  final TerminalResizeHoldController? resizeHoldController;
  final ViewportScrollbar Function() scrollbarProvider;
  final ValueChanged<double> onScrollPixelsChanged;
  final void Function(
    int cols,
    int rows,
    int cellWidthPx,
    int cellHeightPx,
    int pixelWidth,
    int pixelHeight,
  )
  onViewportResize;
  final ValueChanged<bool> onHoldReleased;
  final VoidCallback onSyncHoldTimeout;
  final ValueChanged<bool> onStickToBottomChanged;

  @override
  _VtViewportRenderBox createRenderObject(BuildContext context) {
    return _VtViewportRenderBox(
      terminal: terminal,
      painter: painter,
      frame: frame,
      localEchoOverlay: localEchoOverlay,
      offset: offset,
      hasFocus: hasFocus,
      autoResize: autoResize,
      lockMainBufferHeight: lockMainBufferHeight,
      keyboardInset: keyboardInset,
      devicePixelRatio: devicePixelRatio,
      stickToBottom: stickToBottom,
      hasOnResize: hasOnResize,
      synchronizedOutputActive: synchronizedOutputActive,
      synchronizedOutputTimeout: synchronizedOutputTimeout,
      resizeHoldController: resizeHoldController,
      scrollbarProvider: scrollbarProvider,
      onScrollPixelsChanged: onScrollPixelsChanged,
      onViewportResize: onViewportResize,
      onHoldReleased: onHoldReleased,
      onSyncHoldTimeout: onSyncHoldTimeout,
      onStickToBottomChanged: onStickToBottomChanged,
    );
  }

  @override
  void updateRenderObject(
    BuildContext context,
    _VtViewportRenderBox renderObject,
  ) {
    renderObject
      ..terminal = terminal
      ..painter = painter
      ..frame = frame
      ..localEchoOverlay = localEchoOverlay
      ..offset = offset
      ..hasFocus = hasFocus
      ..autoResize = autoResize
      ..lockMainBufferHeight = lockMainBufferHeight
      ..keyboardInset = keyboardInset
      ..devicePixelRatio = devicePixelRatio
      ..stickToBottom = stickToBottom
      ..hasOnResize = hasOnResize
      ..synchronizedOutputTimeout = synchronizedOutputTimeout
      ..setSynchronizedOutputActive(synchronizedOutputActive)
      ..resizeHoldController = resizeHoldController
      ..scrollbarProvider = scrollbarProvider
      ..onScrollPixelsChanged = onScrollPixelsChanged
      ..onViewportResize = onViewportResize
      ..onHoldReleased = onHoldReleased
      ..onSyncHoldTimeout = onSyncHoldTimeout
      ..onStickToBottomChanged = onStickToBottomChanged;
  }
}

class _VtViewportRenderBox extends RenderBox {
  _VtViewportRenderBox({
    required this._terminal,
    required this._painter,
    required this._frame,
    required this._localEchoOverlay,
    required this._offset,
    required this._hasFocus,
    required this._autoResize,
    required this._lockMainBufferHeight,
    required this._keyboardInset,
    required this._devicePixelRatio,
    required this._stickToBottom,
    required this._hasOnResize,
    required this._synchronizedOutputActive,
    required this._synchronizedOutputTimeout,
    required this._resizeHoldController,
    required this.scrollbarProvider,
    required this.onScrollPixelsChanged,
    required this.onViewportResize,
    required this.onHoldReleased,
    required this.onSyncHoldTimeout,
    required this.onStickToBottomChanged,
  }) : _lastCellSize = _painter.cellSize,
       _lastScreen = _terminal.isDisposed
           ? TerminalScreen.primary
           : _terminal.activeScreen;

  static const _bottomEpsilon = 0.5;
  static const _awaitingSendCap = Duration(milliseconds: 500);
  static const _initialQuietTimeout = Duration(milliseconds: 280);
  static const _healthySettleGap = Duration(milliseconds: 60);
  static const _degradedSettleGap = Duration(milliseconds: 240);
  static const _hardCapTimeout = Duration(milliseconds: 1000);

  VtTerminal _terminal;
  set terminal(VtTerminal value) {
    if (identical(_terminal, value)) return;
    _clearResizeHoldState();
    _clearSyncHoldState();
    _syncHoldTimedOut = false;
    _terminal = value;
    _stickToBottom = true;
    _lastScreen = value.isDisposed
        ? TerminalScreen.primary
        : value.activeScreen;
    _lastCols = null;
    _lastTotalRows = 0;
    _lastScrollbackRows = 0;
    _lastNonSyncContentHeight = null;
    _viewportSize = null;
    _lastEmittedResize = null;
    markNeedsLayout();
  }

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
    if (isHoldingSyncOutput) return;
    _frame = value;
    markNeedsPaint();
  }

  LocalEchoOverlay? _localEchoOverlay;
  set localEchoOverlay(LocalEchoOverlay? value) {
    if (_localEchoOverlay == value) return;
    _localEchoOverlay = value;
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
    if (value) {
      _lastEmittedResize = null;
    } else if (_viewportSize != null) {
      final cell = _painter.cellSize;
      final cols = _terminal.cols;
      final rows = _viewportSize!.rows;
      final pixelWidth = (cols * cell.width * _devicePixelRatio).round();
      final pixelHeight = (rows * cell.height * _devicePixelRatio).round();
      _lastEmittedResize = (cols, rows, pixelWidth, pixelHeight);
    }
    markNeedsLayout();
  }

  bool _lockMainBufferHeight;
  set lockMainBufferHeight(bool value) {
    if (_lockMainBufferHeight == value) return;
    _lockMainBufferHeight = value;
    markNeedsLayout();
  }

  double _keyboardInset;
  set keyboardInset(double value) {
    if (_keyboardInset == value) return;
    _keyboardInset = value;
    markNeedsLayout();
  }

  double _devicePixelRatio;
  set devicePixelRatio(double value) {
    if (_devicePixelRatio == value) return;
    _devicePixelRatio = value;
    markNeedsLayout();
  }

  bool _stickToBottom;
  set stickToBottom(bool value) {
    if (_stickToBottom == value) return;
    _stickToBottom = value;
    if (_stickToBottom) {
      markNeedsLayout();
    }
  }

  bool _hasOnResize;
  set hasOnResize(bool value) {
    _hasOnResize = value;
  }

  Duration _synchronizedOutputTimeout;
  set synchronizedOutputTimeout(Duration value) {
    _synchronizedOutputTimeout = value;
  }

  bool _synchronizedOutputActive;
  bool _syncHoldTimedOut = false;
  Picture? _syncHeldPicture;
  Timer? _syncHoldSafetyTimer;

  bool get isHoldingSyncOutput =>
      _synchronizedOutputActive && !_syncHoldTimedOut;

  void setSynchronizedOutputActive(bool held) {
    if (held) {
      if (_synchronizedOutputActive) return;
      _synchronizedOutputActive = true;
      _syncHoldTimedOut = false;
      _beginSyncHold();
    } else {
      final wasActive = _synchronizedOutputActive;
      _synchronizedOutputActive = false;
      _syncHoldTimedOut = false;
      _clearSyncHoldState();
      if (!wasActive) return;
    }
    if (_resizeHoldPhase == _ResizeHoldPhase.awaitingRemoteRedraw) {
      if (held) {
        _armHoldQuietTimer(_degradedSettleGap);
      } else if (_holdQuietTimer == null) {
        _armHoldQuietTimer(
          _isViewportDegraded() ? _degradedSettleGap : _healthySettleGap,
        );
      }
    }
    if (!held && attached && !_inPerformLayout) {
      markNeedsLayout();
      markNeedsPaint();
    }
  }

  void _beginSyncHold() {
    if (_syncHeldPicture == null && hasSize && !size.isEmpty) {
      _syncHeldPicture = _captureHeldPicture();
    }
    _syncHoldSafetyTimer?.cancel();
    _syncHoldSafetyTimer = Timer(
      _synchronizedOutputTimeout,
      _onSyncHoldSafetyTimeout,
    );
  }

  void _onSyncHoldSafetyTimeout() {
    _syncHoldSafetyTimer = null;
    if (!_synchronizedOutputActive) return;
    _syncHoldTimedOut = true;
    _syncHeldPicture?.dispose();
    _syncHeldPicture = null;
    onSyncHoldTimeout();
    if (attached && !_inPerformLayout) {
      markNeedsLayout();
      markNeedsPaint();
    }
  }

  void _clearSyncHoldState() {
    _syncHoldSafetyTimer?.cancel();
    _syncHoldSafetyTimer = null;
    _syncHeldPicture?.dispose();
    _syncHeldPicture = null;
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

  ViewportScrollbar Function() scrollbarProvider;
  ValueChanged<double> onScrollPixelsChanged;
  void Function(
    int cols,
    int rows,
    int cellWidthPx,
    int cellHeightPx,
    int pixelWidth,
    int pixelHeight,
  )
  onViewportResize;
  ValueChanged<bool> onHoldReleased;
  VoidCallback onSyncHoldTimeout;
  ValueChanged<bool> onStickToBottomChanged;

  ({int cols, int rows})? _viewportSize;
  (int, int, int, int)? _lastEmittedResize;
  TerminalScreen _lastScreen;
  int? _lastCols;
  int _lastTotalRows = 0;
  int _lastScrollbackRows = 0;
  double? _lastNonSyncContentHeight;

  _ResizeHoldPhase _resizeHoldPhase = _ResizeHoldPhase.idle;
  Picture? _heldPicture;
  int _preResizeNonBlankRows = 0;
  bool _stickToBottomBeforeHold = true;
  bool _inPerformLayout = false;
  Timer? _holdFallbackTimer;
  Timer? _holdHardCapTimer;
  Timer? _holdQuietTimer;
  double _lastIntraScrollY = 0.0;

  bool get _hasResizeObserver => _hasOnResize || _resizeHoldController != null;

  bool get _isHoldingResize => _resizeHoldPhase != _ResizeHoldPhase.idle;

  bool get isHoldingResizeFrame => _heldPicture != null;

  bool get _isUsingAltBuffer =>
      !_terminal.isDisposed &&
      _terminal.activeScreen == TerminalScreen.alternate;

  bool get _isSynchronizedOutputActive =>
      !_syncHoldTimedOut &&
      (_synchronizedOutputActive ||
          (!_terminal.isDisposed &&
              _terminal.isModeEnabled(TerminalMode.synchronizedOutput)));

  void _attachResizeHoldController() {
    _resizeHoldController?.attach(
      this,
      onRemoteResizeSent: notifyRemoteResizeSent,
      onRelease: releaseResizeHold,
    );
  }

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

  void releaseResizeHold() {
    if (_resizeHoldPhase == _ResizeHoldPhase.idle && _heldPicture == null) {
      return;
    }
    final restoreBottom = _stickToBottomBeforeHold;
    _clearResizeHoldState();
    final bar = scrollbarProvider();
    if (!_terminal.isDisposed) {
      _lastScreen = _terminal.activeScreen;
      _lastCols = _terminal.cols;
      _lastTotalRows = bar.total;
      _lastScrollbackRows = math.max(0, bar.total - bar.length);
    }
    final rawMaxExtent = _computeMaxScrollExtent(bar, _painter.cellSize.height);
    final nextStickToBottom =
        restoreBottom || (hasSize && rawMaxExtent <= _bottomEpsilon);
    _stickToBottom = nextStickToBottom;
    onHoldReleased(nextStickToBottom);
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
    if (_isSynchronizedOutputActive) {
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
    final cell = _painter.cellSize;
    if (cell.width <= 0 ||
        cell.height <= 0 ||
        targetSize.width <= 0 ||
        targetSize.height <= 0) {
      return false;
    }
    final rawCols = math.max(1, (targetSize.width / cell.width).floor());
    final keyboardGridInset = (_lockMainBufferHeight && !_isUsingAltBuffer)
        ? _keyboardInset
        : 0.0;
    final rawRows = math.max(
      1,
      ((targetSize.height + keyboardGridInset) / cell.height).floor(),
    );
    final current = ignoreLockHeight ? null : _viewportSize;
    final effectiveRows =
        (_lockMainBufferHeight &&
            !_isUsingAltBuffer &&
            _keyboardInset > 0 &&
            current != null &&
            rawCols == current.cols)
        ? math.max(rawRows, current.rows)
        : rawRows;
    final effectiveCols = _autoResize ? rawCols : _terminal.cols;
    return effectiveCols != _terminal.cols || effectiveRows != _terminal.rows;
  }

  void handleTextMetricsChange(VoidCallback mutate) {
    final oldCellSize = _painter.cellSize;
    Picture? candidatePicture;
    var candidateNonBlank = 0;
    final canBeginHold =
        _resizeHoldPhase == _ResizeHoldPhase.idle &&
        _autoResize &&
        hasSize &&
        _viewportSize != null &&
        _hasResizeObserver;
    if (canBeginHold) {
      candidateNonBlank = _countVisibleNonBlankRows();
      if (candidateNonBlank > 0) {
        candidatePicture = _captureHeldPicture();
      }
    }

    mutate();
    final newCellSize = _painter.cellSize;
    _lastCellSize = newCellSize;
    if (newCellSize == oldCellSize) {
      candidatePicture?.dispose();
      return;
    }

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
    if (!hasSize || size.isEmpty) {
      return null;
    }
    final intraScrollY = _intraScrollY(_painter.cellSize.height);
    final lockedOverflow =
        _lockMainBufferHeight &&
        !_isUsingAltBuffer &&
        hasSize &&
        size.height < _frame.rows * _painter.cellSize.height;
    final recorder = PictureRecorder();
    final canvas = Canvas(recorder, Offset.zero & size);
    if (intraScrollY > 0 || lockedOverflow) {
      canvas.clipRect(Offset.zero & size);
      canvas.translate(0.0, -intraScrollY);
    }
    _painter.paint(
      canvas,
      _frame,
      hasFocus: _hasFocus,
      paintAll: true,
    );
    return recorder.endRecording();
  }

  bool _isViewportDegraded() {
    if (_isSynchronizedOutputActive) {
      return true;
    }
    if (!_terminal.isDisposed &&
        !_terminal.isModeEnabled(TerminalMode.cursorVisible)) {
      return true;
    }
    final minHealthyRows = math.min(
      _preResizeNonBlankRows,
      math.max(2, _preResizeNonBlankRows ~/ 2),
    );
    return _countVisibleNonBlankRows() < minHealthyRows;
  }

  int _countVisibleNonBlankRows() {
    var count = 0;
    for (final row in _frame.viewportRows) {
      if (_rowHasVisibleContent(row)) {
        count++;
      }
    }
    return count;
  }

  bool _rowHasVisibleContent(VtFrameRow row) {
    for (final cell in row.cells) {
      if (cell.isNotEmpty && cell != ' ' && cell != '\x00') {
        return true;
      }
    }
    return false;
  }

  void _setStickToBottom(bool value) {
    if (_stickToBottom == value) return;
    _stickToBottom = value;
    onStickToBottomChanged(value);
  }

  void _syncTerminalBufferState(ViewportScrollbar bar) {
    if (_terminal.isDisposed) return;
    final currentScreen = _terminal.activeScreen;
    final currentCols = _terminal.cols;
    final scrollbackRows = math.max(0, bar.total - bar.length);

    final screenChanged = currentScreen != _lastScreen;
    final scrollbackReset =
        !screenChanged &&
        _lastCols != null &&
        currentCols == _lastCols &&
        bar.total < _lastTotalRows &&
        scrollbackRows < _lastScrollbackRows;

    if (screenChanged) {
      _lastScreen = currentScreen;
      _lastCols = currentCols;
      _lastTotalRows = bar.total;
      _lastScrollbackRows = scrollbackRows;
      if (!_isHoldingResize) {
        _setStickToBottom(true);
      }
      return;
    }

    if (!_isSynchronizedOutputActive) {
      _lastCols = currentCols;
      _lastTotalRows = bar.total;
      _lastScrollbackRows = scrollbackRows;
      if (scrollbackReset && !_isHoldingResize) {
        _setStickToBottom(true);
      }
    }
  }

  void updateFrame(
    VtFrame newFrame, {
    required bool stickToBottom,
    required bool markLayout,
    bool fromTerminalOutput = false,
    LocalEchoOverlay? localEchoOverlay,
  }) {
    if (isHoldingSyncOutput) {
      return;
    }
    _frame = newFrame;
    _localEchoOverlay = localEchoOverlay;
    _stickToBottom = stickToBottom;
    if (fromTerminalOutput) {
      _syncTerminalBufferState(scrollbarProvider());
      if (_resizeHoldPhase == _ResizeHoldPhase.awaitingRemoteRedraw) {
        _armHoldQuietTimer(
          _isViewportDegraded() ? _degradedSettleGap : _healthySettleGap,
        );
      }
    }
    if (markLayout) {
      markNeedsLayout();
    }
    markNeedsPaint();
  }

  @override
  void attach(PipelineOwner owner) {
    super.attach(owner);
    _attachResizeHoldController();
    _offset.addListener(_handleOffsetChanged);
    if (_synchronizedOutputActive &&
        !_syncHoldTimedOut &&
        _syncHoldSafetyTimer == null) {
      _beginSyncHold();
    }
  }

  @override
  void detach() {
    _clearResizeHoldState();
    _clearSyncHoldState();
    _resizeHoldController?.detach(this);
    _offset.removeListener(_handleOffsetChanged);
    super.detach();
  }

  @override
  void dispose() {
    _clearResizeHoldState();
    _clearSyncHoldState();
    _resizeHoldController?.detach(this);
    super.dispose();
  }

  void _handleOffsetChanged() {
    onScrollPixelsChanged(_offset.pixels);
    markNeedsLayout();
    final nextIntra = _intraScrollY(_painter.cellSize.height);
    if (nextIntra != _lastIntraScrollY) {
      _lastIntraScrollY = nextIntra;
      markNeedsPaint();
    }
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
    final cell = _painter.cellSize;
    _lastCellSize = cell;

    if (_autoResize &&
        hasSize &&
        _viewportSize != null &&
        _hasResizeObserver &&
        _wouldGridChangeForSize(nextSize)) {
      if (_resizeHoldPhase == _ResizeHoldPhase.idle) {
        final nonBlank = _countVisibleNonBlankRows();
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

    final bar = scrollbarProvider();
    _syncTerminalBufferState(bar);

    final lineHeight = cell.height;
    final rawMaxScrollExtent = _computeMaxScrollExtent(bar, lineHeight);
    final isSyncOutput = _isSynchronizedOutputActive;
    double effectiveMaxScrollExtent = rawMaxScrollExtent;
    if (isSyncOutput && _lastNonSyncContentHeight != null) {
      final retainedMax = math.max(
        0.0,
        _lastNonSyncContentHeight! - size.height,
      );
      effectiveMaxScrollExtent = math.max(
        effectiveMaxScrollExtent,
        retainedMax,
      );
    } else if (!isSyncOutput) {
      _lastNonSyncContentHeight = rawMaxScrollExtent + size.height;
    }
    if (_isHoldingResize && !_stickToBottomBeforeHold && _offset.hasPixels) {
      effectiveMaxScrollExtent = math.max(
        effectiveMaxScrollExtent,
        _offset.pixels,
      );
    }

    if (_stickToBottom && _offset.hasPixels) {
      final delta = effectiveMaxScrollExtent - _offset.pixels;
      if (delta.abs() > _bottomEpsilon) {
        _offset.correctBy(delta);
      }
    }

    _offset.applyViewportDimension(size.height);
    var clampedByDimensions = false;
    if (!_offset.applyContentDimensions(0.0, effectiveMaxScrollExtent)) {
      _offset.applyContentDimensions(0.0, effectiveMaxScrollExtent);
      clampedByDimensions = true;
    }

    if (!_isHoldingResize &&
        !_stickToBottom &&
        _offset.hasPixels &&
        _offset.pixels >= effectiveMaxScrollExtent - _bottomEpsilon &&
        (effectiveMaxScrollExtent <= _bottomEpsilon || clampedByDimensions)) {
      _setStickToBottom(true);
    }

    if (_stickToBottom && _offset.hasPixels) {
      final delta = effectiveMaxScrollExtent - _offset.pixels;
      if (delta.abs() > _bottomEpsilon) {
        _offset.correctBy(delta);
        _offset.applyContentDimensions(0.0, effectiveMaxScrollExtent);
      }
    }

    if (_stickToBottom && !scrollbarProvider().isAtBottom) {
      onStickToBottomChanged(true);
    }
  }

  void _updateViewportSize() {
    final cell = _painter.cellSize;
    if (cell.width <= 0 ||
        cell.height <= 0 ||
        size.width <= 0 ||
        size.height <= 0) {
      return;
    }

    final rawCols = math.max(1, (size.width / cell.width).floor());
    final keyboardGridInset = (_lockMainBufferHeight && !_isUsingAltBuffer)
        ? _keyboardInset
        : 0.0;
    final rawRows = math.max(
      1,
      ((size.height + keyboardGridInset) / cell.height).floor(),
    );
    final current = _viewportSize;
    final effectiveRows =
        (_lockMainBufferHeight &&
            !_isUsingAltBuffer &&
            _keyboardInset > 0 &&
            current != null &&
            rawCols == current.cols)
        ? math.max(rawRows, current.rows)
        : rawRows;

    final viewportSize = (cols: rawCols, rows: effectiveRows);
    if (_viewportSize != viewportSize) {
      _viewportSize = viewportSize;
    }
    _resizeTerminalIfNeeded();
  }

  void _resizeTerminalIfNeeded() {
    if (_viewportSize == null || _isSynchronizedOutputActive) {
      return;
    }
    final cell = _painter.cellSize;
    final cols = _autoResize ? _viewportSize!.cols : _terminal.cols;
    final rows = _viewportSize!.rows;
    final pixelWidth = (cols * cell.width * _devicePixelRatio).round();
    final pixelHeight = (rows * cell.height * _devicePixelRatio).round();
    final next = (cols, rows, pixelWidth, pixelHeight);
    if (_lastEmittedResize == next) {
      return;
    }
    _lastEmittedResize = next;
    final cellWidthPx = math.max(1, (cell.width * _devicePixelRatio).round());
    final cellHeightPx = math.max(1, (cell.height * _devicePixelRatio).round());
    onViewportResize(
      cols,
      rows,
      cellWidthPx,
      cellHeightPx,
      pixelWidth,
      pixelHeight,
    );
  }

  double _effectiveTerminalHeight({
    required int scrollbackRows,
    required double lineHeight,
  }) {
    final rows = _terminal.rows;
    if (rows <= 0) {
      return scrollbackRows * lineHeight;
    }
    var lastContentRow = _terminal.cursorY.clamp(0, rows - 1);
    for (var i = _frame.viewportRows.length - 1; i >= 0; i--) {
      final row = _frame.viewportRows[i];
      if (row.viewportY <= lastContentRow) break;
      if (_rowHasVisibleContent(row)) {
        lastContentRow = row.viewportY;
        break;
      }
    }
    return (scrollbackRows + lastContentRow + 1) * lineHeight;
  }

  double _computeMaxScrollExtent(ViewportScrollbar bar, double lineHeight) {
    if (!_lockMainBufferHeight ||
        _isUsingAltBuffer ||
        lineHeight <= 0 ||
        !hasSize ||
        size.height >= _terminal.rows * lineHeight) {
      return math.max(0, bar.total - bar.length) * lineHeight;
    }
    final scrollbackRows = math.max(0, bar.total - bar.length);
    final effectiveHeight = _effectiveTerminalHeight(
      scrollbackRows: scrollbackRows,
      lineHeight: lineHeight,
    );
    return math.max(effectiveHeight - size.height, 0.0);
  }

  double get intraScrollY => _intraScrollY(_painter.cellSize.height);

  double _intraScrollY(double lineHeight) {
    if (!_lockMainBufferHeight ||
        _isUsingAltBuffer ||
        lineHeight <= 0 ||
        !hasSize ||
        size.height >= _terminal.rows * lineHeight ||
        !_offset.hasPixels) {
      return 0.0;
    }
    final bar = scrollbarProvider();
    final maxScrollbackPx = math.max(0, bar.total - bar.length) * lineHeight;
    return math.max(0.0, _offset.pixels - maxScrollbackPx);
  }

  @override
  bool hitTestSelf(Offset position) => true;

  @override
  void paint(PaintingContext context, Offset offset) {
    final intraScrollY = _intraScrollY(_painter.cellSize.height);
    _lastIntraScrollY = intraScrollY;
    final held = _heldPicture ?? _syncHeldPicture;
    if (held != null) {
      final canvas = context.canvas;
      canvas.save();
      canvas.clipRect(offset & size);
      if (offset != Offset.zero) {
        canvas.translate(offset.dx, offset.dy);
      }
      canvas.drawPicture(held);
      canvas.restore();
      return;
    }
    final isAtBottom = scrollbarProvider().isAtBottom;
    final lockedOverflow =
        _lockMainBufferHeight &&
        !_isUsingAltBuffer &&
        hasSize &&
        size.height < _frame.rows * _painter.cellSize.height;
    if (intraScrollY > 0 || lockedOverflow) {
      final canvas = context.canvas;
      canvas.save();
      canvas.clipRect(offset & size);
      canvas.translate(offset.dx, offset.dy - intraScrollY);
      _painter.paint(
        canvas,
        _frame,
        hasFocus: _hasFocus,
        paintAll: true,
        localEcho: _localEchoOverlay,
        isAtBottom: isAtBottom,
      );
      canvas.restore();
      return;
    }
    _painter.paint(
      context.canvas,
      _frame,
      offset: offset,
      hasFocus: _hasFocus,
      paintAll: true,
      localEcho: _localEchoOverlay,
      isAtBottom: isAtBottom,
    );
  }
}
