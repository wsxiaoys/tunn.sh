part of 'terminal_view.dart';

extension _VtSelectionPlumbing on VtTerminalViewState {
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

  void _scheduleSelectionToolbar() {
    _selectionToolbarTimer?.cancel();
    _selectionToolbarTimer = Timer(VtTerminalViewState._toolbarDelay, _showSelectionToolbar);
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
    return anchor.translate(0, VtTerminalViewState._handleVisualSize / 2 + 2);
  }

  static Rect _handleTouchRect(Offset anchor) {
    return Rect.fromCenter(
      center: _handleCenter(anchor),
      width: VtTerminalViewState._handleTouchSize,
      height: VtTerminalViewState._handleTouchSize,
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
              left: circle.dx - VtTerminalViewState._handleVisualSize / 2,
              top: circle.dy - VtTerminalViewState._handleVisualSize / 2,
              width: VtTerminalViewState._handleVisualSize,
              height: VtTerminalViewState._handleVisualSize,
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
    const size = VtTerminalViewState._magnifierSize;
    final screen = MediaQuery.sizeOf(context);
    final safe = MediaQuery.paddingOf(context);
    final minLeft = safe.left;
    final maxLeft = screen.width - safe.right - size.width;
    final minTop = safe.top;
    final maxTop = screen.height - safe.bottom - size.height;
    final left = (focalPoint.dx - size.width / 2)
        .clamp(minLeft, maxLeft < minLeft ? minLeft : maxLeft)
        .toDouble();
    final top = (focalPoint.dy - size.height - VtTerminalViewState._magnifierGap)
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
      VtTerminalViewState._autoScrollInterval,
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
}
