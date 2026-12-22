part of 'terminal_page.dart';

extension _TerminalPagePanelRouting on _TerminalPageState {
  /// Focuses the terminal only in Direct keyboard mode; in Input line mode (or
  /// while a blocked agent owns the quick-reply keypad) the soft keyboard stays
  /// hidden so the terminal is fully visible.
  void _focusTerminalIfDirect() {
    if (!mounted || _exitingForLastTabClosed) {
      return;
    }
    final active = widget.workspace.activeSession;
    if (!_effectiveInputLineMode(active) &&
        !(active?.isActiveTabBlocked ?? false)) {
      _focusNode.requestFocus();
    }
  }

  /// Hides the soft keyboard without touching the terminal's read-only focus.
  void _dismissKeyboard() {
    FocusManager.instance.primaryFocus?.unfocus();
  }

  Future<void> _handleTerminalUrlTap(String rawUrl) {
    _tapResolutionGeneration += 1;
    return handleTerminalUrlTap(
      context: context,
      rawUrl: rawUrl,
      nodeName: widget.workspace.activeSession?.host.name ?? '',
      onOpenBrowserUrl: widget.deps.onOpenBrowserUrl,
      onOpenDevPreview: widget.deps.devPreviewBridgeFactory == null
          ? null
          : _openDevPreview,
    );
  }

  void _invalidateTapResolution() {
    _tapResolutionGeneration += 1;
  }

  void _handleAutoResizeToggle() {
    final next = !widget.themeController.terminalAutoResize;
    widget.workspace.setAutoResize(next);
    unawaited(widget.themeController.setTerminalAutoResize(next));
  }

  Future<void> _openRecoverySheet(
    TerminalSessionController session,
    TerminalRecoveryMode mode,
  ) async {
    _tapResolutionGeneration += 1;
    await showTerminalRecoverySheet(
      context: context,
      session: session,
      mode: mode,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
    );
    _focusTerminalIfDirect();
  }

  Future<void> _openTabSelector(TerminalSessionController session) async {
    _tapResolutionGeneration += 1;
    final linkDown = session.tunnelRoute?.linkDown ?? false;
    if (!linkDown && (session.isCtrlDegraded || session.isUsingSnapshotTabs)) {
      await _openRecoverySheet(session, TerminalRecoveryMode.ctrlDegraded);
      return;
    }
    await showTerminalTabSelector(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      lastUsedHarness: widget.themeController.terminalLastHarness,
      onHarnessSelected: (harness) {
        unawaited(widget.themeController.setTerminalLastHarness(harness));
      },
      recentFolders: widget.themeController.terminalRecentFoldersFor(
        session.host.id,
      ),
      onDirectorySelected: (dir) {
        unawaited(
          widget.themeController.recordTerminalRecentFolder(
            session.host.id,
            dir,
          ),
        );
      },
    );
    if (!mounted || _exitingForLastTabClosed) {
      return;
    }
    _focusTerminalIfDirect();
  }

  Future<void> _openNewTabSheet(TerminalSessionController session) async {
    _tapResolutionGeneration += 1;
    await showTerminalNewTabFlow(
      context: context,
      session: session,
      themeController: widget.themeController,
    );
    if (!mounted || _exitingForLastTabClosed) {
      return;
    }
    _focusTerminalIfDirect();
  }

  Future<void> _openNewTabInDirectory(
    TerminalSessionController session,
    String directory,
  ) async {
    await showTerminalNewTabSheet(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      initialDirectory: directory,
      lastUsedHarness: widget.themeController.terminalLastHarness,
      onHarnessSelected: (harness) {
        unawaited(widget.themeController.setTerminalLastHarness(harness));
      },
      recentFolders: widget.themeController.terminalRecentFoldersFor(
        session.host.id,
      ),
      onDirectorySelected: (dir) {
        unawaited(
          widget.themeController.recordTerminalRecentFolder(
            session.host.id,
            dir,
          ),
        );
      },
    );
    _focusTerminalIfDirect();
  }

  bool _sendViewerCommentsPrompt(
    TerminalSessionController session,
    String prompt,
    int commentCount, {
    bool clearDraft = true,
  }) {
    if (!mounted || prompt.trim().isEmpty) {
      return false;
    }
    _handleComposeSend(session, prompt, clearDraft: clearDraft);
    showTunnToast(
      context,
      'Sent $commentCount comment${commentCount == 1 ? '' : 's'} to agent',
    );
    return true;
  }

  void _openTuiCommentSelection(String selectedText) {
    final quote = selectedText.trim();
    if (quote.isEmpty) {
      return;
    }
    _tuiCommentsController.openDraft(
      TerminalInlineCommentDraft(
        kind: TerminalInlineCommentKind.quote,
        targetLabel: compactTerminalInlineDraftLabel(quote),
        anchor: 'Terminal output',
        snippet: quote,
      ),
    );
  }

  void _openTuiCommentsTray() {
    final active = widget.workspace.activeSession;
    if (active == null) {
      return;
    }
    final scopeKey = TerminalComposeDraftBinder.scopeKeyOf(active);
    if (_tuiCommentsController.openTray(scopeKey: scopeKey)) {
      _dismissKeyboard();
    }
  }

  void _sendQueuedTuiComments(
    TerminalSessionController session,
    String scopeKey, {
    List<TerminalInlineComment>? payload,
  }) {
    unawaited(
      _tuiCommentsController.sendQueued(
        scopeKey: scopeKey,
        payload: payload,
        onSend: (comments, summary) {
          final prompt = formatTerminalOutputCommentsPrompt(
            comments: comments,
            summary: summary,
          );
          return _sendViewerCommentsPrompt(session, prompt, comments.length);
        },
      ),
    );
  }

  Alignment _floatingTargetAlignment() {
    final floating = widget.workspace.floatingWindows;
    return terminalFloatingTargetAlignment(
      floating.edge,
      floating.verticalFraction,
    );
  }

  Future<void> _openFilesPanel(
    TerminalSessionController session, {
    String? initialDirectory,
  }) async {
    _tapResolutionGeneration += 1;
    String? openTabDir;
    await showTerminalFilesPanel(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      initialDirectory: initialDirectory,
      onOpenLink:
          widget.deps.onOpenBrowserUrl == null &&
              widget.deps.devPreviewBridgeFactory == null
          ? null
          : _handleTerminalUrlTap,
      onOpenNewTabInDirectory: (dir) => openTabDir = dir,
      onInsertPath: (quoted) => _insertQuotedPaths(session, quoted),
      onSendComments: (prompt, count) =>
          _sendViewerCommentsPrompt(session, prompt, count),
      onCommentsChanged: (itemId, comments) =>
          _syncFloatingItemComments(session.host.id, itemId, comments),
      onFloatItem: widget.workspace.floatingWindows.floatItem,
      floatTargetAlignment: _floatingTargetAlignment,
    );
    if (openTabDir != null && mounted) {
      await _openNewTabInDirectory(session, openTabDir!);
      return;
    }
    _focusTerminalIfDirect();
  }

  Future<void> _openFileViewer(
    TerminalSessionController session,
    String path, {
    TerminalFloatingItem? initialFloatingItem,
    bool expandFromFloat = false,
  }) async {
    _tapResolutionGeneration += 1;
    await showTerminalFileViewer(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      path: path,
      initialFloatingItem: initialFloatingItem,
      onOpenLink:
          widget.deps.onOpenBrowserUrl == null &&
              widget.deps.devPreviewBridgeFactory == null
          ? null
          : _handleTerminalUrlTap,
      onInsertPath: (quoted) => _insertQuotedPaths(session, quoted),
      onSendComments: (prompt, count) =>
          _sendViewerCommentsPrompt(session, prompt, count),
      onCommentsChanged: (comments) => _syncFloatingItemComments(
        session.host.id,
        TerminalFloatingItem.idFor(path),
        comments,
      ),
      onFloatItem: widget.workspace.floatingWindows.floatItem,
      floatTargetAlignment: _floatingTargetAlignment,
      expandFromFloat: expandFromFloat,
    );
    _focusTerminalIfDirect();
  }

  Future<void> _openDiffViewer(
    TerminalSessionController session,
    TerminalFloatingItem item, {
    bool expandFromFloat = false,
  }) async {
    _tapResolutionGeneration += 1;
    final repo = item.diffRepo ?? dirName(item.path);
    await showTerminalDiffViewer(
      context: context,
      session: session,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      path: item.path,
      repo: repo.isEmpty ? '/' : repo,
      staged: item.diffStaged,
      initialFloatingItem: item,
      onInsertPath: (quoted) => _insertQuotedPaths(session, quoted),
      onSendComments: (prompt, count) =>
          _sendViewerCommentsPrompt(session, prompt, count),
      onCommentsChanged: (comments) => _syncFloatingItemComments(
        session.host.id,
        TerminalFloatingItem.idForDiff(item.path, staged: item.diffStaged),
        comments,
      ),
      onFloatItem: widget.workspace.floatingWindows.floatItem,
      floatTargetAlignment: _floatingTargetAlignment,
      expandFromFloat: expandFromFloat,
    );
    _focusTerminalIfDirect();
  }

  Future<void> _restoreFloatingItem(
    TerminalSessionController session,
    TerminalFloatingItem item,
  ) async {
    final found = widget.workspace.floatingWindows.findItem(
      session.host.id,
      item.id,
    );
    if (found == null || !mounted) {
      return;
    }
    widget.workspace.floatingWindows.setTucked(true);
    if (found.isDevPreview) {
      final tabId = found.browserTabId;
      final wasDead =
          tabId != null &&
          tabId.isNotEmpty &&
          (widget.deps.devPreviewViewPool?.takeViewDead(tabId) ?? false);
      final matchesCurrent =
          !wasDead &&
          _devPreviewSessionNotifier != null &&
          _devPreviewBridge != null &&
          _devPreviewNodeId == session.host.id &&
          (tabId != null
              ? _devPreviewBridge!.tabId == tabId
              : _devPreviewFloatingItemId == found.id);
      if (matchesCurrent) {
        unawaited(_pushDevPreviewRoute(expandFromFloat: true));
      } else if (found.previewUrl != null && found.previewUrl!.isNotEmpty) {
        _openDevPreview(
          found.previewUrl!,
          floatingItemId: found.id,
          browserTabId: tabId,
          forceReload: wasDead,
          expandFromFloat: true,
        );
      }
      return;
    }
    if (found.isDiff) {
      await _openDiffViewer(session, found, expandFromFloat: true);
      return;
    }
    await _openFileViewer(
      session,
      found.path,
      initialFloatingItem: found,
      expandFromFloat: true,
    );
  }

  Future<void> _openFloatingSwitcher(TerminalSessionController session) async {
    _tapResolutionGeneration += 1;
    final selected = await showTerminalFloatingSwitcher(
      context: context,
      controller: widget.workspace.floatingWindows,
      nodeId: session.host.id,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
    );
    if (selected != null && mounted) {
      await _restoreFloatingItem(session, selected);
      return;
    }
    if (mounted &&
        _devPreviewSession != null &&
        !_devPreviewRouteOpen &&
        _devPreviewNodeId == session.host.id &&
        _activeFloatedPreview(session.host.id) == null) {
      _closeDevPreview(removeFloatingItem: false);
    }
    _focusTerminalIfDirect();
  }

  void _cancelPendingComposeEnter() {
    _composeEnterTimer?.cancel();
    _composeEnterTimer = null;
    _composeEnterSession = null;
    _composeEnterScopeKey = null;
  }

  void _flushPendingComposeEnterIfMatching(
    TerminalSessionController session,
    String scopeKey,
  ) {
    final wasActive = _composeEnterTimer?.isActive ?? false;
    final pendingSession = _composeEnterSession;
    final pendingScopeKey = _composeEnterScopeKey;
    _cancelPendingComposeEnter();
    if (!wasActive) {
      return;
    }
    if (mounted &&
        identical(pendingSession, session) &&
        pendingScopeKey == scopeKey &&
        identical(widget.workspace.activeSession, session) &&
        TerminalComposeDraftBinder.scopeKeyOf(session) == scopeKey &&
        session.isConnected) {
      session.sendKey(VtKey.enter);
    }
  }

  void _handleComposeSend(
    TerminalSessionController session,
    String line, {
    bool clearDraft = true,
    bool bracketedMultiline = false,
  }) {
    final scopeKey = TerminalComposeDraftBinder.scopeKeyOf(session);
    if (clearDraft) {
      _draftBinder.deleteCurrentImmediately(scopeKey);
    }
    // If a previous send on this same session/tab still has a pending Enter,
    // flush it before sending the next line so rapid back-to-back sends never
    // concatenate onto a single line.
    _flushPendingComposeEnterIfMatching(session, scopeKey);
    _snapTerminalToBottom();
    // Send the line, then deliver Enter as a SEPARATE write a short moment
    // later. Some remote TUIs (e.g. Claude Code and other Ink/readline apps)
    // classify a single terminal read that contains a long line ending in CR
    // as a *paste* and insert the trailing CR as a literal newline instead of
    // submitting — so a wrapping compose line silently fails to send.
    // Delivering Enter in its own read makes it an isolated keypress that
    // submits regardless of line length.
    if (bracketedMultiline && (line.contains('\n') || line.contains('\r'))) {
      session.paste(line);
    } else {
      session.sendText(line);
    }
    _composeEnterSession = session;
    _composeEnterScopeKey = scopeKey;
    _composeEnterTimer = Timer(const Duration(milliseconds: 120), () {
      _composeEnterTimer = null;
      _composeEnterSession = null;
      _composeEnterScopeKey = null;
      if (!mounted) return;
      if (!identical(widget.workspace.activeSession, session)) return;
      if (TerminalComposeDraftBinder.scopeKeyOf(session) != scopeKey) return;
      if (!session.isConnected) return;
      session.sendKey(VtKey.enter);
      session.notifyBlockedReplySent();
    });
  }

  void _handleComposeInsert(TerminalSessionController session, String text) {
    _draftBinder.deleteCurrentImmediately(
      TerminalComposeDraftBinder.scopeKeyOf(session),
    );
    _snapTerminalToBottom();
    // Insert without Enter: raw text, no trailing CR, so it can be completed
    // before submitting (Web mobile's button). Use bracketed paste when the
    // draft contains internal newlines (e.g. a small multi-line paste).
    if (text.contains('\n') || text.contains('\r')) {
      session.paste(text);
    } else {
      session.sendText(text);
    }
  }
}
