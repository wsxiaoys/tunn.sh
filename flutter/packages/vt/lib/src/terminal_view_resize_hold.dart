part of 'terminal_view.dart';

extension _VtResizeHoldWiring on VtTerminalViewState {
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
}
