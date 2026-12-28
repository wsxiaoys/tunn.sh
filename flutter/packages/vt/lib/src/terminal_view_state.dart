part of 'terminal_view.dart';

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

  _VtViewportRenderBox? get _renderBox =>
      _viewportKey.currentContext?.findRenderObject() as _VtViewportRenderBox?;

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

  /// Number of times a DEC Mode 2026 sync-hold picture has been captured.
  @visibleForTesting
  int get syncHoldCaptureCount => _renderBox?.syncHoldCaptureCount ?? 0;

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

  void _handleScrollToBottomSignal() {
    scrollToBottom();
  }

  void _handleFocusChanged() {
    _renderBox?.hasFocus = _effectiveHasFocus;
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
  void setSelection(GridPoint start, GridPoint end, {VtSelectionMode? mode}) {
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
    final formatter = TerminalFormatter(widget.terminal, unwrap: true);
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
        ? ((localPosition.dy + intraScrollY) / size.height).floor().clamp(
            0,
            rows - 1,
          )
        : 0;
    return VtCellOffset(x, y);
  }

  ({double x, double y}) _surfacePos(Offset localPosition) =>
      (x: localPosition.dx, y: localPosition.dy);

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
    final paddingVertical = widget.padding?.vertical ?? 0.0;
    final effectiveStableViewportHeight = widget.stableViewportHeight != null
        ? math.max(0.0, widget.stableViewportHeight! - paddingVertical)
        : null;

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
            stableViewportHeight: effectiveStableViewportHeight,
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
        onMoveCursorLeft: _handleMoveCursorLeft,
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
