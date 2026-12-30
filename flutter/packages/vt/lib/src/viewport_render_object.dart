part of 'terminal_view.dart';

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
    required this.stableViewportHeight,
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
  final double? stableViewportHeight;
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
      stableViewportHeight: stableViewportHeight,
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
      ..stableViewportHeight = stableViewportHeight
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
    required this._stableViewportHeight,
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
  static const _transientInsetEpsilon = 0.01;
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
    _synchronizedOutputActive = false;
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
    _lastStableViewportHeight = null;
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

  double? _stableViewportHeight;
  set stableViewportHeight(double? value) {
    if (_stableViewportHeight == value) return;
    _stableViewportHeight = value;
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
  int _syncHoldCaptureCount = 0;

  @visibleForTesting
  int get syncHoldCaptureCount => _syncHoldCaptureCount;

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
  double? _lastStableViewportHeight;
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

  double _effectiveTransientInset(double targetHeight) {
    final stableHeight = _stableViewportHeight;
    if (stableHeight == null) {
      return _keyboardInset;
    }
    final delta = stableHeight - targetHeight;
    return delta > _transientInsetEpsilon ? delta : 0.0;
  }

  bool _shouldLatchMainBufferRows({
    required double transientInset,
    required ({int cols, int rows})? current,
    required int rawCols,
  }) {
    if (!_lockMainBufferHeight ||
        _isUsingAltBuffer ||
        transientInset <= 0 ||
        current == null ||
        rawCols != current.cols) {
      return false;
    }
    final stableHeight = _stableViewportHeight;
    final lastStableHeight = _lastStableViewportHeight;
    if (stableHeight != null &&
        lastStableHeight != null &&
        stableHeight < lastStableHeight - _transientInsetEpsilon) {
      return false;
    }
    return true;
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
    final transientInset = (_lockMainBufferHeight && !_isUsingAltBuffer)
        ? _effectiveTransientInset(targetSize.height)
        : 0.0;
    final rawRows = math.max(
      1,
      ((targetSize.height + transientInset) / cell.height).floor(),
    );
    final current = ignoreLockHeight ? null : _viewportSize;
    final effectiveRows =
        _shouldLatchMainBufferRows(
          transientInset: transientInset,
          current: current,
          rawCols: rawCols,
        )
        ? math.max(rawRows, current!.rows)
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
    _painter.paint(canvas, _frame, hasFocus: _hasFocus, paintAll: true);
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

    if (hasSize &&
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
    final transientInset = (_lockMainBufferHeight && !_isUsingAltBuffer)
        ? _effectiveTransientInset(size.height)
        : 0.0;
    final rawRows = math.max(
      1,
      ((size.height + transientInset) / cell.height).floor(),
    );
    final current = _viewportSize;
    final effectiveRows =
        _shouldLatchMainBufferRows(
          transientInset: transientInset,
          current: current,
          rawCols: rawCols,
        )
        ? math.max(rawRows, current!.rows)
        : rawRows;

    final viewportSize = (cols: rawCols, rows: effectiveRows);
    if (_viewportSize != viewportSize) {
      _viewportSize = viewportSize;
    }
    _lastStableViewportHeight = _stableViewportHeight;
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
    if (_heldPicture == null &&
        _syncHeldPicture == null &&
        isHoldingSyncOutput &&
        hasSize &&
        !size.isEmpty) {
      _syncHeldPicture = _captureHeldPicture();
      _syncHoldCaptureCount++;
    }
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
