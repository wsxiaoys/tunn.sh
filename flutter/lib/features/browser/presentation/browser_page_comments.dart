part of 'browser_page.dart';

extension _BrowserPageComments on _BrowserPageState {
  bool get _commentsAvailable =>
      widget.onSendComments != null || widget.enableCommentMode;

  void _hydrateCommentsForTab(BrowserTab tab) {
    if (!_hydratedCommentTabIds.add(tab.id)) {
      return;
    }
    if (tab.comments.isNotEmpty) {
      _commentsController.reset(
        initialComments: tab.comments,
        scopeKey: tab.id,
        notify: false,
      );
    }
  }

  void _syncActiveTabCommentState() {
    final active = widget.workspace.activeTab;
    final previous = _commentTab;
    if (!identical(active, previous)) {
      if (_elementPickerActive) {
        _disableElementPicker(targetTab: _elementPickerTab ?? previous);
      }
      _commentsController.dismissTransientUi();
      _commentTab = active;
      _commentTabUrl = active?.url ?? '';
      if (active != null) {
        _hydrateCommentsForTab(active);
      }
      return;
    }
    if (active == null) {
      return;
    }
    _hydrateCommentsForTab(active);
    if (_commentTabUrl != active.url) {
      _commentTabUrl = active.url;
      if (_elementPickerActive) {
        _disableElementPicker(targetTab: active);
      }
    }
    if (!active.commentModeEnabled) {
      if (_elementPickerActive) {
        _disableElementPicker(targetTab: active);
      }
      if (_commentsController.activeDraft != null ||
          _commentsController.trayOpen) {
        _commentsController.dismissTransientUi();
      }
    }
  }

  void _persistCommentsForTab(BrowserTab tab) {
    tab.setComments(_commentsController.commentsForScope(tab.id));
  }

  void _toggleCommentModeForActiveTab() {
    final active = widget.workspace.activeTab;
    if (active == null) {
      return;
    }
    final next = !active.commentModeEnabled;
    if (!next) {
      if (_elementPickerActive) {
        _disableElementPicker(targetTab: active);
      }
      _commentsController.dismissTransientUi();
    } else {
      _hydrateCommentsForTab(active);
    }
    active.setCommentModeEnabled(next);
  }

  void _disableElementPicker({BrowserTab? targetTab, bool notify = true}) {
    _elementPickerTimer?.cancel();
    _elementPickerTimer = null;
    _pollingPickedElement = false;
    final tab = targetTab ?? _elementPickerTab ?? widget.workspace.activeTab;
    _elementPickerTab = null;
    final wasActive = _elementPickerActive;
    _elementPickerActive = false;
    if (wasActive && tab != null) {
      unawaited(
        tab.driver
            .evaluateJavaScript(browserDisableElementPickerJs)
            .catchError((Object _) => null),
      );
    }
    if (notify && wasActive && mounted) {
      _updateState(() {});
    }
  }

  void _startElementPickerPolling(BrowserTab tab) {
    _elementPickerTimer?.cancel();
    _elementPickerTimer = Timer.periodic(
      const Duration(milliseconds: 180),
      (_) => unawaited(_pollPickedElement(tab)),
    );
  }

  Future<void> _pollPickedElement(BrowserTab tab) async {
    if (!_elementPickerActive ||
        _pollingPickedElement ||
        !mounted ||
        !identical(widget.workspace.activeTab, tab)) {
      return;
    }
    _pollingPickedElement = true;
    try {
      final raw = await tab.driver.evaluateJavaScript(
        browserConsumePickedElementJs,
      );
      final picked = parseBrowserSelectionJson(
        raw,
        defaultKind: TerminalInlineCommentKind.element,
      );
      if (!mounted ||
          !_elementPickerActive ||
          !identical(widget.workspace.activeTab, tab) ||
          picked == null) {
        return;
      }
      _disableElementPicker(targetTab: tab);
      _commentsController.openDraft(
        TerminalInlineCommentDraft(
          kind: TerminalInlineCommentKind.element,
          targetLabel: picked.selectedText,
          anchor: picked.selector,
        ),
      );
      _syncChrome();
    } catch (_) {
      // Ignore transient JS evaluation errors while polling.
    } finally {
      _pollingPickedElement = false;
    }
  }

  void _toggleElementPicker() {
    final active = widget.workspace.activeTab;
    if (active == null || !active.hasPage || !active.commentModeEnabled) {
      return;
    }
    if (_elementPickerActive) {
      _disableElementPicker(targetTab: active);
      return;
    }
    _commentsController.dismissTransientUi();
    _updateState(() {
      _elementPickerActive = true;
      _elementPickerTab = active;
    });
    unawaited(
      active.driver
          .evaluateJavaScript(browserEnableElementPickerJs)
          .catchError((Object _) => null),
    );
    _startElementPickerPolling(active);
  }

  Future<void> _openDefaultPageComment() async {
    final active = widget.workspace.activeTab;
    if (active == null || !active.hasPage) {
      return;
    }
    if (_elementPickerActive) {
      _disableElementPicker(targetTab: active);
    }
    BrowserPageSelection? selection;
    try {
      final raw = await active.driver.evaluateJavaScript(
        browserReadSelectionJs,
      );
      selection = parseBrowserSelectionJson(
        raw,
        defaultKind: TerminalInlineCommentKind.text,
      );
    } catch (_) {
      selection = null;
    }
    if (!mounted || !identical(widget.workspace.activeTab, active)) {
      return;
    }
    if (selection != null && selection.selectedText.isNotEmpty) {
      _commentsController.openDraft(
        TerminalInlineCommentDraft(
          kind: selection.kind,
          targetLabel: selection.selectedText,
          anchor: selection.selector,
        ),
      );
      _syncChrome();
      return;
    }
    final uri = Uri.tryParse(active.url);
    final pathLabel = (uri != null && uri.path.isNotEmpty) ? uri.path : '/';
    _commentsController.openDraft(
      TerminalInlineCommentDraft(
        kind: TerminalInlineCommentKind.text,
        targetLabel: pathLabel,
        anchor: active.url,
      ),
    );
    _syncChrome();
  }

  Future<void> _handleCaptureCommentScreenshot() async {
    final active = widget.workspace.activeTab;
    if (active == null || !active.hasPage || !mounted) {
      return;
    }
    if (_elementPickerActive) {
      _disableElementPicker(targetTab: active);
    }
    Uint8List? rawBytes;
    try {
      rawBytes = widget.onCaptureScreenshot != null
          ? await widget.onCaptureScreenshot!(active)
          : await active.takeSnapshot();
    } catch (_) {
      rawBytes = null;
    }
    if (!mounted ||
        widget.workspace.isDisposed ||
        widget.workspace.tabById(active.id) == null) {
      return;
    }
    if (rawBytes == null || rawBytes.isEmpty) {
      _showSnackBar('Could not capture page screenshot');
      return;
    }
    final result = await showTerminalImageMarkupPage(
      context: context,
      imageBytes: rawBytes,
      palette: widget.palette,
      confirmLabel: 'Add to comments',
    );
    final pngBytes = result?.pngBytes;
    if (!mounted ||
        widget.workspace.isDisposed ||
        widget.workspace.tabById(active.id) == null ||
        pngBytes == null ||
        pngBytes.isEmpty) {
      return;
    }
    final uri = Uri.tryParse(active.url);
    final anchor = (uri != null && uri.path.isNotEmpty) ? uri.path : active.url;
    _commentsController.addComment(
      TerminalInlineComment(
        id: 'shot-${DateTime.now().microsecondsSinceEpoch}',
        kind: TerminalInlineCommentKind.screenshot,
        targetLabel: 'Annotated screenshot',
        anchor: anchor,
        comment: 'Annotated viewport screenshot',
        screenshotBytes: pngBytes,
      ),
      scopeKey: active.id,
    );
    _persistCommentsForTab(active);
  }

  void _openCommentsTray() {
    final active = widget.workspace.activeTab;
    if (active == null) {
      return;
    }
    if (_commentsController.commentsForScope(active.id).isEmpty) {
      return;
    }
    if (_elementPickerActive) {
      _disableElementPicker(targetTab: active);
    }
    _commentsController.openTray(scopeKey: active.id);
    _syncChrome();
  }

  void _editComment(TerminalInlineComment comment) {
    if (_elementPickerActive) {
      _disableElementPicker();
    }
    _commentsController.editComment(comment);
    _syncChrome();
  }

  void _removeComment(String id) {
    final active = widget.workspace.activeTab;
    if (active == null) {
      return;
    }
    _commentsController.removeComment(id, scopeKey: active.id);
    _persistCommentsForTab(active);
  }

  void _clearAllComments() {
    final active = widget.workspace.activeTab;
    if (active == null) {
      return;
    }
    _commentsController.clearAll(scopeKey: active.id);
    _persistCommentsForTab(active);
  }

  void _commitCommentDraft({bool sendImmediately = false}) {
    final active = widget.workspace.activeTab;
    if (active == null) {
      return;
    }
    final result = _commentsController.commitDraft(
      scopeKey: active.id,
      sendImmediately: sendImmediately,
    );
    if (result.mutatedQueue) {
      _persistCommentsForTab(active);
    }
    final toSend = result.queuedPayloadToSend;
    if (toSend != null) {
      unawaited(_dispatchSendComments(active, toSend));
    }
    _syncChrome();
  }

  void _sendQueuedComments() {
    final active = widget.workspace.activeTab;
    if (active == null || _commentsController.sending) {
      return;
    }
    final comments = _commentsController.commentsForScope(active.id);
    if (comments.isEmpty) {
      return;
    }
    unawaited(_dispatchSendComments(active, comments));
  }

  Future<void> _dispatchSendComments(
    BrowserTab tab,
    List<TerminalInlineComment> payload,
  ) async {
    final callback = widget.onSendComments;
    if (callback == null) {
      return;
    }
    final sent = await _commentsController.sendQueued(
      scopeKey: tab.id,
      payload: payload,
      onSend: (items, summary) => callback(tab, items, summary: summary),
    );
    if (sent) {
      tab.setComments(const <TerminalInlineComment>[]);
    }
  }

  void _handleFloatToTerminal() {
    if (_elementPickerActive) {
      _disableElementPicker();
    }
    widget.onFloatToTerminal?.call();
  }
}
