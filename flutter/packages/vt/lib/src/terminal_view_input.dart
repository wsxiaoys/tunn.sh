part of 'terminal_view.dart';

extension _VtInputPlumbing on VtTerminalViewState {
  bool get _isUsingAltBuffer =>
      !widget.terminal.isDisposed &&
      widget.terminal.activeScreen == TerminalScreen.alternate;

  bool get _effectiveHasFocus => widget.alwaysShowCursor || _focusNode.hasFocus;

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

  void _handleMoveCursorLeft() {
    if (widget.readOnly) {
      return;
    }
    _emitSoftKey(VtKey.arrowLeft);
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
    final atBottom = metrics.pixels >= metrics.maxScrollExtent - VtTerminalViewState._bottomEpsilon;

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
}
