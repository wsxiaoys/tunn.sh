import 'dart:async';

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/scheduler.dart';
import 'package:flutter/services.dart';
import 'package:conduit_vt/src/core/buffer/cell_offset.dart';
import 'package:conduit_vt/src/core/input/keys.dart';
import 'package:conduit_vt/src/terminal.dart';
import 'package:conduit_vt/src/ui/cell_overlay.dart';
import 'package:conduit_vt/src/ui/controller.dart';
import 'package:conduit_vt/src/ui/cursor_type.dart';
import 'package:conduit_vt/src/ui/custom_text_edit.dart';
import 'package:conduit_vt/src/ui/gesture/gesture_handler.dart';
import 'package:conduit_vt/src/ui/input_map.dart';
import 'package:conduit_vt/src/ui/keyboard_listener.dart';
import 'package:conduit_vt/src/ui/keyboard_visibility.dart';
import 'package:conduit_vt/src/ui/render.dart';
import 'package:conduit_vt/src/ui/resize_hold_controller.dart';
import 'package:conduit_vt/src/ui/scroll_handler.dart';
import 'package:conduit_vt/src/ui/shortcut/actions.dart';
import 'package:conduit_vt/src/ui/shortcut/shortcuts.dart';
import 'package:conduit_vt/src/ui/terminal_text_style.dart';
import 'package:conduit_vt/src/ui/terminal_theme.dart';
import 'package:conduit_vt/src/ui/themes.dart';

class TerminalView extends StatefulWidget {
  const TerminalView(
    this.terminal, {
    super.key,
    this.controller,
    this.theme = TerminalThemes.defaultTheme,
    this.textStyle = const TerminalStyle(),
    this.textScaler,
    this.padding,
    this.scrollController,
    this.autoResize = true,
    this.lockMainBufferHeight = false,
    this.backgroundOpacity = 1,
    this.overlays = const <TerminalCellOverlay>[],
    this.focusNode,
    this.autofocus = false,
    this.onTapUp,
    this.onSecondaryTapDown,
    this.onSecondaryTapUp,
    this.mouseCursor = SystemMouseCursors.text,
    this.keyboardType = TextInputType.emailAddress,
    this.keyboardAppearance = Brightness.dark,
    this.cursorType = TerminalCursorType.block,
    this.alwaysShowCursor = false,
    this.deleteDetection = false,
    this.shortcuts,
    this.onKeyEvent,
    this.readOnly = false,
    this.hardwareKeyboardOnly = false,
    this.simulateScroll = true,
    this.reservesTap,
    this.resizeHoldController,
  });

  /// The underlying terminal that this widget renders.
  final Terminal terminal;

  final TerminalController? controller;

  /// The theme to use for this terminal.
  final TerminalTheme theme;

  /// The style to use for painting characters.
  final TerminalStyle textStyle;

  final TextScaler? textScaler;

  /// Padding around the inner [Scrollable] widget.
  final EdgeInsets? padding;

  /// Scroll controller for the inner [Scrollable] widget.
  final ScrollController? scrollController;

  /// Should this widget automatically notify the underlying terminal when its
  /// size changes. [true] by default.
  final bool autoResize;

  /// When true, height-only viewport shrinks while on the main buffer (such as
  /// mobile soft keyboard pop-ups or expanding compose bars) clip/scroll the
  /// viewport locally without shrinking [Terminal.viewHeight] or triggering a
  /// remote PTY `SIGWINCH`. Width changes and alt-screen buffers still resize
  /// immediately. [false] by default.
  final bool lockMainBufferHeight;

  /// Opacity of the terminal background. Set to 0 to make the terminal
  /// background transparent.
  final double backgroundOpacity;

  /// Transient cells painted over the terminal buffer without mutating it.
  final List<TerminalCellOverlay> overlays;

  /// An optional focus node to use as the focus node for this widget.
  final FocusNode? focusNode;

  /// True if this widget will be selected as the initial focus when no other
  /// node in its scope is currently focused.
  final bool autofocus;

  /// Callback for when the user taps on the terminal.
  final void Function(TapUpDetails, CellOffset)? onTapUp;

  /// Function called when the user taps on the terminal with a secondary
  /// button.
  final void Function(TapDownDetails, CellOffset)? onSecondaryTapDown;

  /// Function called when the user stops holding down a secondary button.
  final void Function(TapUpDetails, CellOffset)? onSecondaryTapUp;

  /// The mouse cursor for mouse pointers that are hovering over the terminal.
  /// [SystemMouseCursors.text] by default.
  final MouseCursor mouseCursor;

  /// The type of information for which to optimize the text input control.
  /// [TextInputType.emailAddress] by default.
  final TextInputType keyboardType;

  /// The appearance of the keyboard. [Brightness.dark] by default.
  ///
  /// This setting is only honored on iOS devices.
  final Brightness keyboardAppearance;

  /// The type of cursor to use. [TerminalCursorType.block] by default.
  final TerminalCursorType cursorType;

  /// Whether to always show the cursor. This is useful for debugging.
  /// [false] by default.
  final bool alwaysShowCursor;

  /// Workaround to detect delete key for platforms and IMEs that does not
  /// emit hardware delete event. Prefered on mobile platforms. [false] by
  /// default.
  final bool deleteDetection;

  /// Shortcuts for this terminal. This has higher priority than input handler
  /// of the terminal If not provided, [defaultTerminalShortcuts] will be used.
  final Map<ShortcutActivator, Intent>? shortcuts;

  /// Keyboard event handler of the terminal. This has higher priority than
  /// [shortcuts] and input handler of the terminal.
  final FocusOnKeyEventCallback? onKeyEvent;

  /// True if no input should send to the terminal.
  final bool readOnly;

  /// True if only hardware keyboard events should be used as input. This will
  /// also prevent any on-screen keyboard to be shown.
  final bool hardwareKeyboardOnly;

  /// If true, when the terminal is in alternate buffer (for example running
  /// vim, man, etc), if the application does not declare that it can handle
  /// scrolling, the terminal will simulate scrolling by sending up/down arrow
  /// keys to the application. This is standard behavior for most terminal
  /// emulators. True by default.
  final bool simulateScroll;

  /// Decides, at tap-down, whether a primary tap on [cell] belongs to the app
  /// rather than the remote program (e.g. the cell is a hyperlink the app
  /// opens itself). A reserved tap is never forwarded as a mouse report —
  /// neither its press nor its release — even while the program has mouse
  /// reporting on; [onTapUp] still runs. Null forwards every tap as before.
  final bool Function(CellOffset cell)? reservesTap;

  /// Optional transport-agnostic handle that coordinates remote PTY resize
  /// dispatch and immediate hold release with [RenderTerminal].
  final TerminalResizeHoldController? resizeHoldController;

  @override
  State<TerminalView> createState() => TerminalViewState();
}

class TerminalViewState extends State<TerminalView> {
  late FocusNode _focusNode;

  late final ShortcutManager _shortcutManager;

  final _customTextEditKey = GlobalKey<CustomTextEditState>();

  final _scrollableKey = GlobalKey<ScrollableState>();

  final _viewportKey = GlobalKey();

  String? _composingText;

  late TerminalController _controller;

  late ScrollController _scrollController;

  final _contextMenuController = ContextMenuController();

  Timer? _selectionToolbarTimer;

  bool _selectionClearedByTapDown = false;

  final _selectionHandlesController = OverlayPortalController();

  final _selectionRevision = ValueNotifier<int>(0);

  bool _draggingHandle = false;

  Offset? _magnifierFocalPoint;

  /// The finger position of the in-flight handle drag, used to keep extending
  /// the selection while edge auto-scroll runs.
  Offset? _handleDragPosition;

  /// Which endpoint the in-flight handle drag owns.
  bool _handleDragIsStart = true;

  /// Added to the finger position of the in-flight handle drag so the finger,
  /// which grabs the handle circle below the selected line, maps onto the
  /// center of the line the handle stands for instead of the line beneath it.
  Offset _handleDragOffset = Offset.zero;

  /// Diameter of the visible handle circle.
  static const _handleVisualSize = 18.0;

  /// Side of the square touch target around each handle.
  static const _handleTouchSize = 72.0;

  /// Size of the drag magnifier loupe.
  static const _magnifierSize = Size(110, 56);

  /// Gap between the magnified line and the bottom of the loupe.
  static const _magnifierGap = 28.0;

  /// Delay before the selection toolbar reappears after a change settles.
  static const _toolbarDelay = Duration(milliseconds: 150);

  /// Drives edge auto-scroll while a handle is held near the viewport edge.
  Timer? _autoScrollTimer;

  /// Interval between edge auto-scroll steps.
  static const _autoScrollInterval = Duration(milliseconds: 16);

  static const _bottomEpsilon = 0.5;

  RenderTerminal get renderTerminal =>
      _viewportKey.currentContext!.findRenderObject() as RenderTerminal;

  @override
  void initState() {
    _focusNode = widget.focusNode ?? FocusNode();
    _controller = widget.controller ?? TerminalController();
    _controller.addListener(_handleSelectionChanged);
    _scrollController = widget.scrollController ?? ScrollController();
    _scrollController.addListener(_handleScrollChanged);
    _shortcutManager = ShortcutManager(
      shortcuts: widget.shortcuts ?? defaultTerminalShortcuts,
    );
    super.initState();
  }

  @override
  void didUpdateWidget(TerminalView oldWidget) {
    if (oldWidget.focusNode != widget.focusNode) {
      if (oldWidget.focusNode == null) {
        _focusNode.dispose();
      }
      _focusNode = widget.focusNode ?? FocusNode();
    }
    if (oldWidget.controller != widget.controller) {
      _controller.removeListener(_handleSelectionChanged);
      if (oldWidget.controller == null) {
        _controller.dispose();
      }
      _controller = widget.controller ?? TerminalController();
      _controller.addListener(_handleSelectionChanged);
    }
    if (oldWidget.scrollController != widget.scrollController) {
      _scrollController.removeListener(_handleScrollChanged);
      if (oldWidget.scrollController == null) {
        _scrollController.dispose();
      }
      _scrollController = widget.scrollController ?? ScrollController();
      _scrollController.addListener(_handleScrollChanged);
    }
    _shortcutManager.shortcuts = widget.shortcuts ?? defaultTerminalShortcuts;
    super.didUpdateWidget(oldWidget);
  }

  @override
  void dispose() {
    _selectionToolbarTimer?.cancel();
    _stopHandleAutoScroll();
    _hideSelectionToolbar();
    _selectionRevision.dispose();
    _controller.removeListener(_handleSelectionChanged);
    _scrollController.removeListener(_handleScrollChanged);
    if (widget.focusNode == null) {
      _focusNode.dispose();
    }
    if (widget.controller == null) {
      _controller.dispose();
    }
    if (widget.scrollController == null) {
      _scrollController.dispose();
    }
    _shortcutManager.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final devicePixelRatio =
        MediaQuery.maybeDevicePixelRatioOf(context) ??
        View.of(context).devicePixelRatio;

    Widget child = NotificationListener<ScrollNotification>(
      onNotification: _handleScrollNotification,
      child: Scrollable(
        key: _scrollableKey,
        controller: _scrollController,
        viewportBuilder: (context, offset) {
          return _TerminalView(
            key: _viewportKey,
            terminal: widget.terminal,
            controller: _controller,
            offset: offset,
            padding: MediaQuery.of(context).padding,
            autoResize: widget.autoResize,
            lockMainBufferHeight: widget.lockMainBufferHeight,
            devicePixelRatio: devicePixelRatio,
            textStyle: widget.textStyle,
            textScaler: widget.textScaler ?? MediaQuery.textScalerOf(context),
            theme: widget.theme,
            overlays: widget.overlays,
            focusNode: _focusNode,
            cursorType: widget.cursorType,
            alwaysShowCursor: widget.alwaysShowCursor,
            onEditableRect: _onEditableRect,
            composingText: _composingText,
            resizeHoldController: widget.resizeHoldController,
          );
        },
      ),
    );

    child = TerminalScrollGestureHandler(
      terminal: widget.terminal,
      simulateScroll: widget.simulateScroll,
      getCellOffset: (offset) => renderTerminal.getCellOffset(offset),
      getLineHeight: () => renderTerminal.lineHeight,
      child: child,
    );

    if (!widget.hardwareKeyboardOnly) {
      child = CustomTextEdit(
        key: _customTextEditKey,
        focusNode: _focusNode,
        autofocus: widget.autofocus,
        inputType: widget.keyboardType,
        keyboardAppearance: widget.keyboardAppearance,
        deleteDetection: widget.deleteDetection,
        onInsert: _onInsert,
        onDelete: () {
          releaseResizeHold();
          scrollToBottom();
          widget.terminal.keyInput(TerminalKey.backspace);
        },
        onComposing: _onComposing,
        onAction: (action) {
          releaseResizeHold();
          scrollToBottom();
          // Android sends TextInputAction.newline when the user presses the virtual keyboard's enter key.
          if (action == TextInputAction.done ||
              action == TextInputAction.newline) {
            widget.terminal.keyInput(TerminalKey.enter);
          }
        },
        onKeyEvent: _handleKeyEvent,
        readOnly: widget.readOnly,
        child: child,
      );
    } else if (!widget.readOnly) {
      // Only listen for key input from a hardware keyboard.
      child = CustomKeyboardListener(
        child: child,
        focusNode: _focusNode,
        autofocus: widget.autofocus,
        onInsert: _onInsert,
        onComposing: _onComposing,
        onKeyEvent: _handleKeyEvent,
      );
    }

    child = TerminalActions(
      terminal: widget.terminal,
      controller: _controller,
      onPaste: releaseResizeHold,
      child: child,
    );

    child = KeyboardVisibilty(onKeyboardShow: _onKeyboardShow, child: child);

    child = TerminalGestureHandler(
      terminalView: this,
      terminalController: _controller,
      onSingleTapUp: _onTapUp,
      onTapDown: _onTapDown,
      reservesTap: widget.reservesTap,
      onSecondaryTapDown:
          widget.onSecondaryTapDown != null ? _onSecondaryTapDown : null,
      onSecondaryTapUp:
          widget.onSecondaryTapUp != null ? _onSecondaryTapUp : null,
      readOnly: widget.readOnly,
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

    return OverlayPortal(
      controller: _selectionHandlesController,
      overlayChildBuilder: _buildSelectionHandles,
      child: child,
    );
  }

  void requestKeyboard() {
    _customTextEditKey.currentState?.requestKeyboard();
  }

  void closeKeyboard() {
    _customTextEditKey.currentState?.closeKeyboard();
  }

  Rect get cursorRect {
    return renderTerminal.cursorOffset & renderTerminal.cellSize;
  }

  Rect get globalCursorRect {
    return renderTerminal.localToGlobal(renderTerminal.cursorOffset) &
        renderTerminal.cellSize;
  }

  void _onTapUp(TapUpDetails details) {
    final offset = renderTerminal.getCellOffset(details.localPosition);
    widget.onTapUp?.call(details, offset);

    if (_selectionClearedByTapDown) {
      _selectionClearedByTapDown = false;
      return;
    }

    if (!widget.hardwareKeyboardOnly) {
      _customTextEditKey.currentState?.requestKeyboard();
    } else {
      _focusNode.requestFocus();
    }
  }

  void _onTapDown(_) {
    if (_controller.selection != null) {
      _controller.clearSelection();
      _selectionClearedByTapDown = true;
    } else {
      _selectionClearedByTapDown = false;
    }
  }

  void _handleSelectionChanged() {
    if (_controller.selection == null) {
      _selectionToolbarTimer?.cancel();
      _hideSelectionToolbar();
      _draggingHandle = false;
      _handleDragPosition = null;
      _handleDragOffset = Offset.zero;
      _stopHandleAutoScroll();
      _magnifierFocalPoint = null;
      if (_selectionHandlesController.isShowing) {
        _selectionHandlesController.hide();
      }
      _bumpSelectionRevision();
      return;
    }

    if (!_selectionHandlesController.isShowing) {
      _selectionHandlesController.show();
    }
    _bumpSelectionRevision();
    _hideSelectionToolbar();
    _scheduleSelectionToolbar();
  }

  /// Keeps the handles glued to the scrolled text and hides the toolbar until
  /// the scroll settles, since the toolbar is anchored at fixed coordinates.
  void _handleScrollChanged() {
    if (_controller.selection == null) {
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
    if (_draggingHandle) {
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

  /// The terminal's on-screen rect in global coordinates.
  Rect _terminalGlobalRect(RenderBox render) {
    return render.localToGlobal(Offset.zero) & render.size;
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
      builder: (context, _, __) {
        if (_viewportKey.currentContext == null ||
            _controller.selection == null) {
          return const SizedBox.shrink();
        }

        final render = renderTerminal;
        final start = render.selectionStartHandleOffset;
        final end = render.selectionEndHandleOffset;
        if (start == null || end == null) {
          return const SizedBox.shrink();
        }

        final viewport = _terminalGlobalRect(render);
        final lineHeight = render.lineHeight;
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
            side: BorderSide(color: widget.theme.cursor, width: 1),
          ),
        ),
      ),
    );
  }

  void _onHandlePanStart(Offset globalPosition, {required bool isStart}) {
    final render = renderTerminal;
    final anchor = isStart
        ? render.selectionStartHandleOffset
        : render.selectionEndHandleOffset;
    final cell = render.cellSize;
    if (anchor != null) {
      // The cell the handle stands for: the base cell for the start handle,
      // the cell left of the exclusive extent for the end handle.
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
    _updateHandleAutoScroll();
    _bumpSelectionRevision();
  }

  /// Clamps a global point vertically into the terminal viewport, so the drag
  /// only ever targets visible text; edge auto-scroll reaches the rest.
  Offset _clampToTerminal(Offset globalPosition) {
    final rect = _terminalGlobalRect(renderTerminal);
    if (rect.height <= 1) {
      return globalPosition;
    }
    return Offset(
      globalPosition.dx,
      globalPosition.dy.clamp(rect.top, rect.bottom - 1).toDouble(),
    );
  }

  /// Moves the dragged endpoint to the cell the handle points at, i.e. the
  /// finger shifted by the offset recorded when the drag started.
  void _applyHandleDrag(Offset finger, {required bool isStart}) {
    final target = _clampToTerminal(finger + _handleDragOffset);
    _magnifierFocalPoint = target;
    if (isStart) {
      renderTerminal.updateSelectionStart(target);
    } else {
      renderTerminal.updateSelectionEnd(target);
    }
  }

  /// Starts or stops edge auto-scroll based on where the finger currently is.
  void _updateHandleAutoScroll() {
    if (_autoScrollStep() == 0) {
      _stopHandleAutoScroll();
      return;
    }
    _autoScrollTimer ??= Timer.periodic(
      _autoScrollInterval,
      (_) => _onHandleAutoScrollTick(),
    );
  }

  void _stopHandleAutoScroll() {
    _autoScrollTimer?.cancel();
    _autoScrollTimer = null;
  }

  /// Scrolls the viewport by one step and re-extends the selection to the
  /// finger, so a drag can cross more than one screen.
  void _onHandleAutoScrollTick() {
    final position = _scrollableKey.currentState?.position;
    final finger = _handleDragPosition;
    final step = _autoScrollStep();
    if (position == null || finger == null || step == 0) {
      _stopHandleAutoScroll();
      return;
    }
    final target = (position.pixels + step).clamp(
      position.minScrollExtent,
      position.maxScrollExtent,
    );
    if (target == position.pixels) {
      _stopHandleAutoScroll();
      return;
    }
    position.jumpTo(target);
    _applyHandleDrag(finger, isStart: _handleDragIsStart);
    _bumpSelectionRevision();
  }

  /// The scroll delta for the current drag target. Negative scrolls up,
  /// positive scrolls down, zero means the target is away from both edges.
  double _autoScrollStep() {
    final finger = _handleDragPosition;
    if (finger == null || _viewportKey.currentContext == null) {
      return 0;
    }
    final render = renderTerminal;
    final threshold = render.lineHeight * 2;
    final height = render.size.height;
    if (threshold <= 0 || height <= threshold) {
      return 0;
    }
    final local = render.globalToLocal(finger + _handleDragOffset);
    if (local.dy < threshold) {
      final intensity = ((threshold - local.dy) / threshold).clamp(0.0, 1.0);
      return -render.lineHeight * (0.5 + 0.5 * intensity);
    }
    if (local.dy > height - threshold) {
      final intensity =
          ((local.dy - (height - threshold)) / threshold).clamp(0.0, 1.0);
      return render.lineHeight * (0.5 + 0.5 * intensity);
    }
    return 0;
  }

  void _onHandlePanEnd() {
    _resetHandleDrag();
    _scheduleSelectionToolbar();
  }

  /// A handle drag interrupted by the system (a competing gesture, multi-touch
  /// or a cancelled pointer) must not leave the drag state stuck on.
  void _onHandlePanCancel() {
    _resetHandleDrag();
    if (_controller.selection != null) {
      _scheduleSelectionToolbar();
    }
  }

  void _resetHandleDrag() {
    _draggingHandle = false;
    _magnifierFocalPoint = null;
    _handleDragPosition = null;
    _handleDragOffset = Offset.zero;
    _stopHandleAutoScroll();
    _bumpSelectionRevision();
  }

  void _showSelectionToolbar() {
    if (!mounted ||
        _draggingHandle ||
        _controller.selection == null ||
        _viewportKey.currentContext == null) {
      return;
    }

    final selectionRect = renderTerminal.globalSelectionRect;
    if (selectionRect == null) {
      return;
    }
    // Anchor to the visible part of the selection; skip it entirely when the
    // selection has been scrolled out of view.
    final viewport = _terminalGlobalRect(renderTerminal);
    if (!selectionRect.overlaps(viewport)) {
      return;
    }
    final rect = selectionRect.intersect(viewport);

    final anchors = TextSelectionToolbarAnchors(
      primaryAnchor: rect.topCenter,
      secondaryAnchor: rect.bottomCenter,
    );

    _contextMenuController.show(
      context: context,
      contextMenuBuilder: (context) {
        return AdaptiveTextSelectionToolbar.buttonItems(
          anchors: anchors,
          buttonItems: [
            ContextMenuButtonItem(
              type: ContextMenuButtonType.copy,
              onPressed: _copySelection,
            ),
            ContextMenuButtonItem(
              type: ContextMenuButtonType.selectAll,
              onPressed: _selectAll,
            ),
          ],
        );
      },
    );
  }

  void _hideSelectionToolbar() {
    if (_contextMenuController.isShown) {
      _contextMenuController.remove();
    }
  }

  void _copySelection() {
    final selection = _controller.selection;
    if (selection != null) {
      final text = widget.terminal.buffer.getText(selection);
      Clipboard.setData(ClipboardData(text: text));
    }
    _hideSelectionToolbar();
    _controller.clearSelection();
  }

  void _selectAll() {
    final buffer = widget.terminal.buffer;
    _controller.setSelection(
      buffer.createAnchor(0, buffer.height - widget.terminal.viewHeight),
      buffer.createAnchor(widget.terminal.viewWidth, buffer.height - 1),
    );
  }

  void _onSecondaryTapDown(TapDownDetails details) {
    final offset = renderTerminal.getCellOffset(details.localPosition);
    widget.onSecondaryTapDown?.call(details, offset);
  }

  void _onSecondaryTapUp(TapUpDetails details) {
    final offset = renderTerminal.getCellOffset(details.localPosition);
    widget.onSecondaryTapUp?.call(details, offset);
  }

  bool get hasInputConnection {
    return _customTextEditKey.currentState?.hasInputConnection == true;
  }

  void _onInsert(String text) {
    releaseResizeHold();
    final key = charToTerminalKey(text.trim());

    // On mobile platforms there is no guarantee that virtual keyboard will
    // generate hardware key events. So we need first try to send the key
    // as a hardware key event. If it fails, then we send it as a text input.
    final consumed = key == null ? false : widget.terminal.keyInput(key);

    if (!consumed) {
      widget.terminal.textInput(text);
    }

    scrollToBottom();
  }

  void _onComposing(String? text) {
    setState(() => _composingText = text);
  }

  KeyEventResult _handleKeyEvent(FocusNode focusNode, KeyEvent event) {
    final resultOverride = widget.onKeyEvent?.call(focusNode, event);
    if (resultOverride != null && resultOverride != KeyEventResult.ignored) {
      return resultOverride;
    }

    // ignore: invalid_use_of_protected_member
    final shortcutResult = _shortcutManager.handleKeypress(
      focusNode.context!,
      event,
    );

    if (shortcutResult != KeyEventResult.ignored) {
      return shortcutResult;
    }

    if (event is KeyUpEvent) {
      return KeyEventResult.ignored;
    }

    final key = keyToTerminalKey(event.logicalKey);

    if (key == null) {
      return KeyEventResult.ignored;
    }

    final handled = widget.terminal.keyInput(
      key,
      ctrl: HardwareKeyboard.instance.isControlPressed,
      alt: HardwareKeyboard.instance.isAltPressed,
      shift: HardwareKeyboard.instance.isShiftPressed,
    );

    if (handled) {
      releaseResizeHold();
      scrollToBottom();
    }

    return handled ? KeyEventResult.handled : KeyEventResult.ignored;
  }

  void _onKeyboardShow() {
    if (_focusNode.hasFocus) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        scrollToBottom();
      });
    }
  }

  void _onEditableRect(Rect rect, Rect caretRect) {
    _customTextEditKey.currentState?.setEditableRect(rect, caretRect);
  }

  bool _handleScrollNotification(ScrollNotification notification) {
    if (_viewportKey.currentContext == null) {
      return false;
    }
    final render = renderTerminal;
    final metrics = notification.metrics;
    final atBottom = metrics.pixels >= metrics.maxScrollExtent - _bottomEpsilon;

    if (notification is UserScrollNotification) {
      if (notification.direction != ScrollDirection.idle) {
        render.releaseResizeHold();
      }
      if (notification.direction == ScrollDirection.forward) {
        render.stickToBottom = false;
      } else if (notification.direction == ScrollDirection.reverse && atBottom) {
        render.stickToBottom = true;
      }
      return false;
    }

    if (notification is ScrollUpdateNotification) {
      final delta = notification.scrollDelta ?? 0.0;
      final isBallistic = notification.dragDetails == null &&
          (_scrollableKey.currentState?.position.isScrollingNotifier.value ??
              false);
      if (!isBallistic && delta != 0) {
        render.releaseResizeHold();
      }
      if (atBottom && delta >= 0) {
        render.stickToBottom = true;
      } else if (delta < 0) {
        if (!isBallistic) {
          render.stickToBottom = false;
        }
      }
      return false;
    }

    if (notification is ScrollEndNotification) {
      if (atBottom) {
        render.stickToBottom = true;
      }
      return false;
    }

    return false;
  }

  /// Signals that the remote PTY resize has been dispatched over the transport.
  void notifyRemoteResizeSent() {
    if (_viewportKey.currentContext != null) {
      renderTerminal.notifyRemoteResizeSent();
    }
  }

  /// Immediately releases any active resize presentation hold.
  void releaseResizeHold() {
    if (_viewportKey.currentContext != null) {
      renderTerminal.releaseResizeHold();
    }
  }

  /// Jumps to the bottom of the scrollback buffer and arms follow-bottom so
  /// subsequent output continues tracking the bottom even when already at
  /// `maxScrollExtent` (e.g. `0 == 0` after a buffer reset).
  void scrollToBottom() {
    if (_viewportKey.currentContext != null) {
      renderTerminal.releaseResizeHold();
      renderTerminal.stickToBottom = true;
    }
    final position = _scrollableKey.currentState?.position;
    if (position != null && position.hasContentDimensions) {
      position.jumpTo(position.maxScrollExtent);
    }
    if (_viewportKey.currentContext != null) {
      renderTerminal.stickToBottom = true;
    }
  }
}

class _TerminalView extends LeafRenderObjectWidget {
  const _TerminalView({
    super.key,
    required this.terminal,
    required this.controller,
    required this.offset,
    required this.padding,
    required this.autoResize,
    required this.lockMainBufferHeight,
    required this.devicePixelRatio,
    required this.textStyle,
    required this.textScaler,
    required this.theme,
    required this.overlays,
    required this.focusNode,
    required this.cursorType,
    required this.alwaysShowCursor,
    this.onEditableRect,
    this.composingText,
    this.resizeHoldController,
  });

  final Terminal terminal;

  final TerminalController controller;

  final ViewportOffset offset;

  final EdgeInsets padding;

  final bool autoResize;

  final bool lockMainBufferHeight;

  final double devicePixelRatio;

  final TerminalStyle textStyle;

  final TextScaler textScaler;

  final TerminalTheme theme;

  final List<TerminalCellOverlay> overlays;

  final FocusNode focusNode;

  final TerminalCursorType cursorType;

  final bool alwaysShowCursor;

  final EditableRectCallback? onEditableRect;

  final String? composingText;

  final TerminalResizeHoldController? resizeHoldController;

  @override
  RenderTerminal createRenderObject(BuildContext context) {
    return RenderTerminal(
      terminal: terminal,
      controller: controller,
      offset: offset,
      padding: padding,
      autoResize: autoResize,
      lockMainBufferHeight: lockMainBufferHeight,
      devicePixelRatio: devicePixelRatio,
      textStyle: textStyle,
      textScaler: textScaler,
      theme: theme,
      overlays: overlays,
      focusNode: focusNode,
      cursorType: cursorType,
      alwaysShowCursor: alwaysShowCursor,
      onEditableRect: onEditableRect,
      composingText: composingText,
      resizeHoldController: resizeHoldController,
    );
  }

  @override
  void updateRenderObject(BuildContext context, RenderTerminal renderObject) {
    renderObject
      ..terminal = terminal
      ..controller = controller
      ..offset = offset
      ..padding = padding
      ..autoResize = autoResize
      ..lockMainBufferHeight = lockMainBufferHeight
      ..devicePixelRatio = devicePixelRatio
      ..textStyle = textStyle
      ..textScaler = textScaler
      ..theme = theme
      ..overlays = overlays
      ..focusNode = focusNode
      ..cursorType = cursorType
      ..alwaysShowCursor = alwaysShowCursor
      ..onEditableRect = onEditableRect
      ..composingText = composingText
      ..resizeHoldController = resizeHoldController;
  }
}
