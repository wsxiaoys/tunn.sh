part of 'app_shell.dart';

extension _AppShellRoutes on _AppShellState {
  Future<void> _openWebHub({bool focusAddress = false}) async {
    if (_webHubSheetOpen || !mounted) return;
    _webHubSheetOpen = true;
    try {
      await showBrowserHubSheet(
        context,
        workspace: _browserWorkspace,
        onOpenBrowser: () => unawaited(_openBrowser()),
        onOpenDiagnostics: () => unawaited(_openNetworkDiagnostics()),
        focusAddress: focusAddress,
      );
    } finally {
      _webHubSheetOpen = false;
    }
  }

  Future<void> _openNodeWeb(RoomNode node) async {
    final port = await showBrowserPortSheet(
      context,
      node: node,
      ports: defaultBrowserPorts,
    );
    if (!mounted || port == null) {
      return;
    }
    unawaited(
      _browserWorkspace.openUrl('${node.name}.tunn:$port', inNewTab: true),
    );
    unawaited(_openBrowser());
  }

  Future<void> _openTerminalForShare(RoomNode node) async {
    if (!mounted) {
      return;
    }
    if (_terminalPageOpen && _terminalRoute != null) {
      final route = _terminalRoute!;
      Navigator.of(context).popUntil(
        (candidate) => identical(candidate, route) || candidate.isFirst,
      );
      _navigationCoordinator.runPreparingTerminal(() {
        _navigationCoordinator.prepareTerminalSession(node);
      });
      _syncLiveNodeAgents();
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
      _syncBlockedTargets();
      return;
    }
    Navigator.of(context).popUntil((route) => route.isFirst);
    unawaited(_openTerminal(node));
  }

  Future<bool> _closeRoomAgentTab(RoomNode node, RoomAgent agent) async {
    if (!node.online || agent.tab.isEmpty) {
      return false;
    }
    final host = widget.roomController.hostFor(node);
    return widget.workspaceController.closeAgentTab(
      host,
      agent.tab,
      snapshotAgents: node.agents,
    );
  }

  Future<void> _openTerminal(
    RoomNode node, {
    String? initialTabId,
    bool expectBlocked = false,
    String? previewSnippet,
    String? previewTimestamp,
    AgentState? previewAlertState,
  }) async {
    if (_terminalPageOpen) return;
    widget.deps.onTerminalOpenObserved?.call((
      node: node,
      initialTabId: initialTabId,
      expectBlocked: expectBlocked,
      previewSnippet: previewSnippet,
      previewTimestamp: previewTimestamp,
      previewAlertState: previewAlertState,
    ));
    _terminalPageOpen = true;
    _navigationCoordinator.runPreparingTerminal(() {
      _navigationCoordinator.prepareTerminalSession(
        node,
        initialTabId: initialTabId,
        expectBlocked: expectBlocked,
        previewSnippet: previewSnippet,
        previewTimestamp: previewTimestamp,
        previewAlertState: previewAlertState,
      );
    });
    _dismissWatchedTargetAlert();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _syncBlockedTargets();
    await _pushTerminalRoute();
  }

  void _handleLastTabCloseRolledBack(TerminalSessionController session) {
    if (!mounted ||
        !widget.workspaceController.sessions.contains(session) ||
        session.lastTabClosed) {
      return;
    }
    final failureMessage = session.tabActionFailure;
    if (_terminalPageOpen ||
        _browserPageOpen ||
        _roomInfoPageOpen ||
        _networkDiagnosticsPageOpen ||
        _dialRecorderPageOpen ||
        _demoPageOpen) {
      return;
    }
    unawaited(
      _reopenTerminalAfterLastTabRollback(
        session,
        failureMessage: failureMessage,
      ),
    );
  }

  Future<void> _reopenTerminalAfterLastTabRollback(
    TerminalSessionController session, {
    String? failureMessage,
  }) async {
    if (!mounted ||
        _terminalPageOpen ||
        !widget.workspaceController.sessions.contains(session) ||
        session.lastTabClosed) {
      return;
    }
    _terminalPageOpen = true;
    _navigationCoordinator.runPreparingTerminal(() {
      widget.workspaceController.activate(session);
      session.requestSnapToBottom();
    });
    _dismissWatchedTargetAlert();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _syncBlockedTargets();
    if (failureMessage != null && failureMessage.isNotEmpty) {
      final messenger = ScaffoldMessenger.maybeOf(context);
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted) {
          return;
        }
        showTunnToastForMessenger(messenger, failureMessage);
      });
    }
    await _pushTerminalRoute();
  }

  Future<void> _pushTerminalRoute() async {
    _syncTerminalBackTooltip();
    final route = MaterialPageRoute<void>(
      builder: (_) => TerminalPage(
        workspace: widget.workspaceController,
        themeController: widget.themeController,
        sftpRepository: widget.sftpRepository,
        deps: TerminalPageDeps(
          draftStore: _composeDraftStore,
          backTooltip: _terminalBackTooltip.value,
          backTooltipListenable: _terminalBackTooltip,
          onOpenBrowserUrl: _openTerminalUrl,
          onRestoreFloatedBrowser: _restoreFloatedBrowserItem,
          onRegisterCommentSender: (sender) => _terminalCommentSender = sender,
          blockedTargets: _blockedTargets,
          onSelectBlockedTarget: _onSelectBlockedTarget,
          screenshotEvents:
              (widget.deps.screenshotSignal ?? _defaultScreenshotSignal)
                  .onScreenshot,
        ),
      ),
    );
    _terminalRoute = route;
    await Navigator.of(context).push(route);
    _terminalPageOpen = false;
    if (identical(_terminalRoute, route)) {
      _terminalRoute = null;
    }
    _navigationCoordinator.handleTerminalClosed(
      inboxUnreadCount: mounted ? _inboxCoordinator.badgeCount : null,
    );
  }

  /// Opens [url] in the unified room Browser from a tap on a terminal-printed
  /// link. Loopback links pass `initialCommentMode: true` and register their
  /// origin so `Rewrite Host to localhost` defaults to ON (for `http://`).
  /// If a floated browser window on the active node already matches the target
  /// URL or same `scheme://host:port` origin, reuses and restores that tab
  /// instead of spawning a duplicate.
  void _openTerminalUrl(String url, {bool initialCommentMode = false}) {
    unawaited(
      _openTerminalBrowserUrl(url, initialCommentMode: initialCommentMode),
    );
  }

  static bool _sameBrowserOrigin(String a, String b) {
    final ua = Uri.tryParse(a);
    final ub = Uri.tryParse(b);
    if (ua == null || ub == null || ua.host.isEmpty || ub.host.isEmpty) {
      return false;
    }
    return ua.scheme.toLowerCase() == ub.scheme.toLowerCase() &&
        ua.host.toLowerCase() == ub.host.toLowerCase() &&
        ua.port == ub.port;
  }

  static bool _inlineCommentsEqual(
    List<TerminalInlineComment> a,
    List<TerminalInlineComment> b,
  ) {
    if (a.length != b.length) {
      return false;
    }
    for (var i = 0; i < a.length; i++) {
      if (a[i].id != b[i].id ||
          a[i].kind != b[i].kind ||
          a[i].targetLabel != b[i].targetLabel ||
          a[i].anchor != b[i].anchor ||
          a[i].comment != b[i].comment ||
          !listEquals(a[i].screenshotBytes, b[i].screenshotBytes)) {
        return false;
      }
    }
    return true;
  }

  static bool _sameBrowserTargetUrl(String a, String b) {
    final ua = Uri.tryParse(a);
    final ub = Uri.tryParse(b);
    if (ua == null || ub == null) {
      return a.trim() == b.trim();
    }
    final pathA = ua.path.isEmpty ? '/' : ua.path;
    final pathB = ub.path.isEmpty ? '/' : ub.path;
    return _sameBrowserOrigin(a, b) &&
        pathA == pathB &&
        ua.query == ub.query &&
        ua.fragment == ub.fragment;
  }

  TerminalFloatingItem? _findMatchingFloatedBrowserItem(
    String nodeId,
    String resolvedUrl,
  ) {
    final items = widget.workspaceController.floatingWindows.itemsForNode(
      nodeId,
    );
    TerminalFloatingItem? originMatch;
    for (final item in items) {
      if (!item.isBrowser) continue;
      final tabId = item.browserTabId;
      final liveTab = (tabId != null && tabId.isNotEmpty)
          ? _browserWorkspace.floatingTabById(tabId)
          : null;
      final candidateUrl = (liveTab != null && liveTab.url.isNotEmpty)
          ? liveTab.url
          : (item.previewUrl ?? item.path);
      if (candidateUrl.isEmpty) continue;
      if (_sameBrowserTargetUrl(candidateUrl, resolvedUrl)) {
        return item;
      }
      if (originMatch == null && _sameBrowserOrigin(candidateUrl, resolvedUrl)) {
        originMatch = item;
      }
    }
    return originMatch;
  }

  Future<void> _openTerminalBrowserUrl(
    String url, {
    bool initialCommentMode = false,
  }) async {
    if (_browserPageOpen) return;
    final workspace = _browserWorkspace;
    final resolvedUrl = normalizeBrowserUrl(
      url,
      knownNodes: workspace.libraryState.knownNodeNames,
    );
    if (resolvedUrl.isEmpty) return;
    if (initialCommentMode) {
      workspace.registerDevPreviewOrigin(resolvedUrl);
    }
    final nodeId = widget.workspaceController.activeSession?.host.id;
    if (nodeId == null) {
      workspace.newTab(url: resolvedUrl);
      await _openBrowser();
      return;
    }
    final matched = _findMatchingFloatedBrowserItem(nodeId, resolvedUrl);
    if (matched != null) {
      final matchedTabId = matched.browserTabId;
      BrowserTab? targetTab = (matchedTabId != null && matchedTabId.isNotEmpty)
          ? workspace.floatingTabById(matchedTabId)
          : null;
      if (targetTab != null) {
        workspace.switchFloatingTab(nodeId, targetTab.id);
        if (targetTab.comments.isEmpty && matched.comments.isNotEmpty) {
          targetTab.setComments(matched.comments);
        }
        if (!_sameBrowserTargetUrl(targetTab.url, resolvedUrl)) {
          unawaited(targetTab.navigate(resolvedUrl));
        }
      } else {
        targetTab = workspace.openFloatingTab(
          nodeId: nodeId,
          url: resolvedUrl,
          commentModeEnabled: matched.commentModeEnabled,
          initialComments: matched.comments,
        );
      }
      await _openBrowser(
        floatNodeId: nodeId,
        restoringItem: matched,
        initialTab: targetTab,
        expandFromFloat: true,
      );
      await _cleanupUnfloatedBrowserTabs(workspace, nodeId);
      return;
    }
    final openedTab = workspace.openFloatingTab(
      nodeId: nodeId,
      url: resolvedUrl,
      commentModeEnabled: initialCommentMode,
    );
    await _openBrowser(
      floatNodeId: nodeId,
      initialTab: openedTab,
    );
    await _cleanupUnfloatedBrowserTabs(workspace, nodeId);
  }

  Future<void> _restoreFloatedBrowserItem(TerminalFloatingItem item) async {
    if (_browserPageOpen || !mounted) return;
    final workspace = _browserWorkspace;
    final tabId = item.browserTabId;
    BrowserTab? targetTab = (tabId != null && tabId.isNotEmpty)
        ? workspace.floatingTabById(tabId)
        : null;
    if (targetTab != null) {
      if (targetTab.comments.isEmpty && item.comments.isNotEmpty) {
        targetTab.setComments(item.comments);
      }
      workspace.switchFloatingTab(item.nodeId, targetTab.id);
    } else if (item.previewUrl != null && item.previewUrl!.isNotEmpty) {
      targetTab = workspace.openFloatingTab(
        nodeId: item.nodeId,
        url: item.previewUrl!,
        commentModeEnabled: item.commentModeEnabled,
        initialComments: item.comments,
      );
    } else {
      return;
    }
    await _openBrowser(
      floatNodeId: item.nodeId,
      restoringItem: item,
      initialTab: targetTab,
      expandFromFloat: true,
    );
    await _cleanupUnfloatedBrowserTabs(workspace, item.nodeId);
  }

  Future<void> _cleanupUnfloatedBrowserTabs(
    BrowserWorkspaceController workspace,
    String nodeId,
  ) async {
    if (workspace.isDisposed) return;
    final keepTabIds = widget.workspaceController.floatingWindows
        .floatedBrowserTabIds();
    await workspace.closeUnfloatedTabsForNode(nodeId, keepTabIds: keepTabIds);
  }

  TerminalSessionController? _terminalSessionForNode(String nodeId) {
    final active = widget.workspaceController.activeSession;
    if (active != null && active.host.id == nodeId) {
      return active;
    }
    for (final session in widget.workspaceController.sessions) {
      if (session.host.id == nodeId) {
        return session;
      }
    }
    return active;
  }

  String _browserScreenshotFileName() {
    final now = widget.deps.clock();
    String two(int value) => value.toString().padLeft(2, '0');
    final stamp =
        '${now.year}${two(now.month)}${two(now.day)}-'
        '${two(now.hour)}${two(now.minute)}${two(now.second)}';
    return 'screenshot-$stamp.png';
  }

  void _deliverBrowserCommentsToTerminal(
    TerminalSessionController session,
    String prompt,
    int commentCount,
  ) {
    final sender = _terminalCommentSender;
    if (sender != null && sender(session, prompt, commentCount)) {
      return;
    }
    session.sendText(prompt);
    Timer(const Duration(milliseconds: 120), () {
      if (!mounted || !session.isConnected) {
        return;
      }
      session.sendKey(VtKey.enter);
      session.notifyBlockedReplySent();
    });
    if (mounted) {
      showTunnToast(
        context,
        'Sent $commentCount comment${commentCount == 1 ? '' : 's'} to agent',
      );
    }
  }

  /// Opens the in-app demo: the ordinary terminal screen running the bundled,
  /// fully local session (and its bundled files tree). It shares nothing with
  /// the room's live sessions or its store, so a reviewer can exercise the
  /// client with no room, key or node.
  Future<void> _openDemo() async {
    if (_demoPageOpen) return;
    _demoPageOpen = true;
    _alertController.dismiss();
    _watchCoordinator.sync();
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => DemoTerminalPage(
          themeController: widget.themeController,
          terminalRepository: DemoSshTerminalRepository(
            fallback: widget.terminalRepository,
          ),
          sftpRepository: const DemoSftpRepository(),
          target: demoRoomTarget,
        ),
      ),
    );
    _demoPageOpen = false;
    if (mounted) {
      _watchCoordinator.sync();
    }
  }

  /// Opens the room-wide Browser on its active tab, starting the room's SOCKS5
  /// proxy lazily. The tabs belong to the shell, so popping the page keeps
  /// every tab (and its `WKWebView`) alive.
  ///
  /// When [floatNodeId] is provided (opened from a terminal session), the
  /// route supports minimizing the active tab into [floatNodeId]'s
  /// [TerminalFloatingController] ("浮窗回终端").
  Future<void> _openBrowser({
    String? floatNodeId,
    TerminalFloatingItem? restoringItem,
    BrowserTab? initialTab,
    bool expandFromFloat = false,
  }) async {
    if (_browserPageOpen) return;
    _browserPageOpen = true;
    _activeFloatingBrowserNodeId = floatNodeId;
    unawaited(_browserWorkspace.ensureProxy());

    final BrowserWorkspaceController? scopedWorkspace = floatNodeId == null
        ? null
        : _browserWorkspace.scopedForFloatingNode(floatNodeId);

    final pageWorkspace = scopedWorkspace ?? _browserWorkspace;

    var floating = false;
    var poppedAsFloat = false;
    late final Route<void> route;

    Future<void> handleFloatToTerminal() async {
      if (floatNodeId == null || floating || !mounted || !route.isCurrent) {
        return;
      }
      final activeTab = pageWorkspace.activeTab;
      if (activeTab == null || activeTab.url.isEmpty) {
        return;
      }
      floating = true;
      try {
        Uint8List? snapshot;
        try {
          snapshot = await activeTab.takeSnapshot();
        } catch (_) {
          snapshot = null;
        }
        if (!mounted || !route.isCurrent || _browserWorkspace.isDisposed) {
          return;
        }
        final latestTab = pageWorkspace.activeTab ?? activeTab;
        final tabUrl = latestTab.url;
        if (tabUrl.isEmpty) {
          return;
        }
        final displayUrl = formatBrowserDisplayUrl(tabUrl);
        final title = latestTab.title.trim().isNotEmpty
            ? latestTab.title.trim()
            : (browserHostOf(tabUrl) ?? displayUrl);
        final nextId = TerminalFloatingItem.idForBrowser(latestTab.id);
        final existing =
            widget.workspaceController.floatingWindows.findItem(
              floatNodeId,
              nextId,
            ) ??
            (restoringItem != null && latestTab.id == initialTab?.id
                ? widget.workspaceController.floatingWindows.findItem(
                      floatNodeId,
                      restoringItem.id,
                    ) ??
                    restoringItem
                : null);
        if (restoringItem != null &&
            restoringItem.id != nextId &&
            latestTab.id == initialTab?.id) {
          widget.workspaceController.floatingWindows.removeItem(
            floatNodeId,
            restoringItem.id,
            notifyEviction: false,
          );
        }
        final floatingItem = TerminalFloatingItem(
          id: nextId,
          nodeId: floatNodeId,
          path: tabUrl,
          previewUrl: tabUrl,
          browserTabId: latestTab.id,
          title: title,
          subtitle: displayUrl,
          kind: TerminalFloatingItemKind.browser,
          commentModeEnabled: latestTab.commentModeEnabled,
          cachedImageBytes: snapshot ?? existing?.cachedImageBytes,
          comments: latestTab.comments,
          floatedAt: DateTime.now(),
        );
        widget.workspaceController.floatingWindows.floatItem(floatingItem);
        poppedAsFloat = true;
        if (route.isCurrent && mounted) {
          if (route is TerminalFloatablePageRoute<void>) {
            route.markPopAsFloat();
          }
          Navigator.of(context).pop();
        }
      } finally {
        floating = false;
      }
    }

    Future<bool> handleSendComments(
      BrowserTab tab,
      List<TerminalInlineComment> comments, {
      String? summary,
    }) async {
      if (floatNodeId == null || _sendingBrowserComments || comments.isEmpty) {
        return false;
      }
      final session = _terminalSessionForNode(floatNodeId);
      if (session == null) {
        return false;
      }
      _sendingBrowserComments = true;
      try {
        final screenshotComments = comments
            .where(
              (item) =>
                  item.screenshotBytes != null &&
                  item.screenshotBytes!.isNotEmpty,
            )
            .toList();
        final uploadedPaths = <String, String>{};
        if (screenshotComments.isNotEmpty) {
          final uploadFiles = <SftpUploadFile>[
            for (final item in screenshotComments)
              SftpUploadFile(
                source: () => Stream<List<int>>.value(item.screenshotBytes!),
                name: _browserScreenshotFileName(),
                size: item.screenshotBytes!.length,
              ),
          ];
          final uploader = TerminalUploadController(
            host: session.host,
            repository: widget.sftpRepository,
            openSftp: session.openSftp,
          );
          try {
            uploader.prepare(uploadFiles);
            await uploader.uploadAll();
            for (var i = 0; i < screenshotComments.length; i++) {
              final uploaded = uploader.items[i];
              final remotePath = uploaded.remotePath;
              if (uploaded.done &&
                  remotePath != null &&
                  remotePath.isNotEmpty) {
                uploadedPaths[screenshotComments[i].id] = remotePath;
              }
            }
            if (uploader.phase == TerminalUploadPhase.failed ||
                uploadedPaths.length != screenshotComments.length) {
              if (mounted) {
                showTunnToast(
                  context,
                  uploader.error ?? 'Failed to upload annotated screenshot',
                );
              }
              return false;
            }
          } finally {
            uploader.dispose();
          }
        }
        if (!mounted) {
          return false;
        }
        final prompt = formatWebPageCommentsPrompt(
          url: tab.url,
          comments: comments,
          uploadedScreenshotPaths: uploadedPaths,
          summary: summary,
        );
        tab.setComments(const <TerminalInlineComment>[]);
        await handleFloatToTerminal();
        if (!mounted) {
          return false;
        }
        _deliverBrowserCommentsToTerminal(session, prompt, comments.length);
        return true;
      } finally {
        _sendingBrowserComments = false;
      }
    }

    Widget buildBrowserPage(BuildContext _) => BrowserPage(
      workspace: pageWorkspace,
      disposeWorkspace: scopedWorkspace != null,
      roomController: widget.roomController,
      palette: widget.themeController.palette,
      onExitToHub: _navigationCoordinator.exitBrowserToHub,
      onLastTabClosed: floatNodeId == null
          ? null
          : () {
              if (!mounted || !route.isActive) return;
              if (route.isCurrent) {
                unawaited(Navigator.of(context).maybePop());
              } else {
                var passedBrowserRoute = false;
                Navigator.of(context).popUntil((candidate) {
                  if (passedBrowserRoute) return true;
                  if (identical(candidate, route)) {
                    passedBrowserRoute = true;
                    return false;
                  }
                  return candidate.isFirst;
                });
              }
            },
      onOpenDiagnostics: () => unawaited(_openNetworkDiagnostics()),
      onFloatToTerminal: floatNodeId == null
          ? null
          : () => unawaited(handleFloatToTerminal()),
      onSendComments: floatNodeId == null ? null : handleSendComments,
    );

    route = floatNodeId != null
        ? TerminalFloatablePageRoute<void>(
            builder: buildBrowserPage,
            expandFromFloat: expandFromFloat,
            floatTargetAlignment: () {
              final fw = widget.workspaceController.floatingWindows;
              return terminalFloatingTargetAlignment(
                fw.edge,
                fw.verticalFraction,
              );
            },
          )
        : MaterialPageRoute<void>(builder: buildBrowserPage);

    _browserRoute = route;
    try {
      await Navigator.of(context).push(route);
    } finally {
      if (identical(_browserRoute, route)) {
        _browserRoute = null;
      }
      _browserPageOpen = false;
      if (_activeFloatingBrowserNodeId == floatNodeId) {
        _activeFloatingBrowserNodeId = null;
      }
    }

    if (mounted && !_browserWorkspace.isDisposed && floatNodeId != null) {
      if (restoringItem != null && !poppedAsFloat) {
        final trackedTabId = initialTab?.id ?? restoringItem.browserTabId;
        final liveTab = (trackedTabId != null && trackedTabId.isNotEmpty)
            ? _browserWorkspace.floatingTabById(trackedTabId)
            : null;
        if (liveTab != null && restoringItem.browserTabId != liveTab.id) {
          final tabUrl = liveTab.url;
          if (tabUrl.isNotEmpty) {
            final displayUrl = formatBrowserDisplayUrl(tabUrl);
            final title = liveTab.title.trim().isNotEmpty
                ? liveTab.title.trim()
                : (browserHostOf(tabUrl) ?? displayUrl);
            final nextId = TerminalFloatingItem.idForBrowser(liveTab.id);
            final existing = widget.workspaceController.floatingWindows
                .findItem(floatNodeId, restoringItem.id);
            final base = existing ?? restoringItem;
            final updated = base.copyWith(
              id: nextId,
              path: tabUrl,
              previewUrl: tabUrl,
              browserTabId: liveTab.id,
              title: title,
              subtitle: displayUrl,
              commentModeEnabled: liveTab.commentModeEnabled,
              comments: liveTab.comments,
            );
            if (!widget.workspaceController.floatingWindows.updateItemInPlace(
              floatNodeId,
              restoringItem.id,
              updated,
              notifyEviction: false,
            )) {
              widget.workspaceController.floatingWindows.floatItem(updated);
            }
          }
        } else if (liveTab == null) {
          widget.workspaceController.floatingWindows.removeItem(
            floatNodeId,
            restoringItem.id,
            notifyEviction: false,
          );
        }
      }
      // Sync every live floated browser card on this node in-place (preserving
      // dock order and tuck state) and prune any card whose tab was closed
      // while BrowserPage was open.
      final currentFloats = widget.workspaceController.floatingWindows
          .itemsForNode(floatNodeId);
      for (final item in currentFloats) {
        if (!item.isBrowser) continue;
        final tabId = item.browserTabId;
        final liveTab = (tabId != null && tabId.isNotEmpty)
            ? _browserWorkspace.floatingTabById(tabId)
            : null;
        if (liveTab == null) {
          widget.workspaceController.floatingWindows.removeItem(
            floatNodeId,
            item.id,
            notifyEviction: false,
          );
          continue;
        }
        final tabUrl = liveTab.url;
        if (tabUrl.isEmpty) continue;
        final displayUrl = formatBrowserDisplayUrl(tabUrl);
        final title = liveTab.title.trim().isNotEmpty
            ? liveTab.title.trim()
            : (browserHostOf(tabUrl) ?? displayUrl);
        final needsUpdate =
            item.path != tabUrl ||
            item.previewUrl != tabUrl ||
            item.title != title ||
            item.subtitle != displayUrl ||
            item.commentModeEnabled != liveTab.commentModeEnabled ||
            !_inlineCommentsEqual(item.comments, liveTab.comments);
        if (needsUpdate) {
          widget.workspaceController.floatingWindows.updateItemInPlace(
            floatNodeId,
            item.id,
            item.copyWith(
              path: tabUrl,
              previewUrl: tabUrl,
              title: title,
              subtitle: displayUrl,
              commentModeEnabled: liveTab.commentModeEnabled,
              comments: liveTab.comments,
            ),
            notifyEviction: false,
          );
        }
      }
    }

    if (mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  Future<void> _openNetwork() async {
    if (!mounted) return;
    await showWorkspaceNetworkSheet(
      context,
      workspace: _browserWorkspace,
      onOpenDiagnostics: () => unawaited(_openNetworkDiagnostics()),
    );
  }

  /// Opens the global Network diagnostics page from the Network sheet: the
  /// device-global netcheck runs on open, and each online node is pinged only
  /// on demand.
  Future<void> _openNetworkDiagnostics() async {
    if (_networkDiagnosticsPageOpen || !mounted) return;
    _networkDiagnosticsPageOpen = true;
    try {
      await Navigator.of(context, rootNavigator: true).push(
        MaterialPageRoute<void>(
          builder: (_) => NetworkDiagnosticsPage(
            roomController: widget.roomController,
            palette: widget.themeController.palette,
            netcheckProbe:
                widget.deps.netcheckProbe ?? const _UnavailableNetcheckProbe(),
            pingProbe: widget.deps.pingProbe ?? const _UnavailablePingProbe(),
            debugLogStore: _debugLogStore,
            dialProbe: widget.deps.dialLibrary != null
                ? TunnDialProbe(NativeTunnDial(widget.deps.dialLibrary!))
                : null,
            onSubmitDialRecorderFeedback: _submitDialRecorderFeedback,
            relayHostKey: _effectiveRelayHostKey,
          ),
        ),
      );
    } finally {
      _networkDiagnosticsPageOpen = false;
      if (mounted) {
        _dismissWatchedTargetAlert();
        _inboxCoordinator.maybeAutoReadViewedTab();
      }
    }
  }

  Future<void> _openAppearance() async {
    final liveActivity = widget.deps.liveActivityController;
    final showLiveActivity = liveActivity != null && liveActivity.isSupported;
    if (showLiveActivity) {
      unawaited(liveActivity.refreshStatus());
    }
    await showThemeSheet(
      context: context,
      controller: widget.themeController,
      extraSection: showLiveActivity
          ? LiveActivitySection(controller: liveActivity)
          : null,
    );
  }

  /// Opens the Members page from the room header card.
  Future<void> _openRoomInfo() async {
    if (_roomInfoPageOpen) return;
    _roomInfoPageOpen = true;
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => RoomInfoPage(
          roomController: widget.roomController,
          palette: widget.themeController.palette,
          managementController: _managementController,
          onRoomClosed: () => unawaited(_handleRoomClosed()),
        ),
      ),
    );
    _roomInfoPageOpen = false;
    if (mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  /// Opens the Dial recorder diagnostic page (typically via deep link).
  Future<void> _openDialRecorder({NetworkDiagnosticDeepLink? launch}) async {
    if (_dialRecorderPageOpen || !mounted) return;
    _dialRecorderPageOpen = true;
    try {
      await Navigator.of(context).push(
        MaterialPageRoute<void>(
          builder: (_) => DialRecorderPage(
            roomController: widget.roomController,
            palette: widget.themeController.palette,
            netcheckProbe:
                widget.deps.netcheckProbe ?? const _UnavailableNetcheckProbe(),
            pingProbe: widget.deps.pingProbe ?? const _UnavailablePingProbe(),
            dialProbe: widget.deps.dialLibrary != null
                ? TunnDialProbe(NativeTunnDial(widget.deps.dialLibrary!))
                : null,
            debugLogStore: _debugLogStore,
            onSubmitFeedback: _submitDialRecorderFeedback,
            relayHostKey: _effectiveRelayHostKey,
            autoStart: launch?.autoStart ?? false,
            initialHoldDuration: launch?.holdDuration,
            initialLoop: launch?.loop,
            initialAutoShareFeedback: launch?.autoShareFeedback,
          ),
        ),
      );
    } finally {
      _dialRecorderPageOpen = false;
      if (mounted) {
        _dismissWatchedTargetAlert();
        _inboxCoordinator.maybeAutoReadViewedTab();
      }
    }
  }

  Future<void> _submitDialRecorderFeedback(
    DialRecorderFeedbackPayload payload,
  ) {
    return submitDialRecorderFeedback(
      payload: payload,
      feedbackService: widget.deps.feedbackService ?? _defaultFeedbackService,
      screenshotSignal:
          widget.deps.screenshotSignal ?? _defaultScreenshotSignal,
    );
  }

  /// Tears down all room-scoped live resources when leaving a room: stops the
  /// room's SOCKS5 proxy, clears compose drafts and inbox filter state, closes
  /// all live terminal sessions and browser tabs,
  /// and drops the live node map.
  ///
  /// Invoked on every path that leaves a room — Room menu disconnect,
  /// error-page re-enroll, pairing-link room switch, and any transition to
  /// [RoomStatus.needsSetup] such as key regeneration or relay denial.
  ///
  /// Synchronous and idempotent: it does NOT call
  /// [RoomController.disconnect], so the `-> needsSetup` observer in
  /// `_onRoomControllerChanged` cannot re-enter `disconnect()`. Callers that
  /// leave a room await `disconnect()` separately after this helper returns.
  void _teardownRoomWorkspace() {
    _lastLiveNodeAgentsMap = const <String, List<RoomAgent>>{};
    _socksSyncCoordinator.stopProxy();
    _composeDraftStore.clear().ignore();
    _navigationCoordinator.suppressTerminalCloseRedirect();
    _navigationCoordinator.resetInboxFilter();
    _navigationCoordinator.resetRoomSection();
    unawaited(widget.workspaceController.closeAll());
    unawaited(_browserWorkspace.closeAllTabs(includeFloating: true));
  }

  Future<void> _createRoom(RoomManagementService service) async {
    await service.createRoom();
    await widget.roomController.connect();
  }

  Future<void> _handleRoomClosed() async {
    if (mounted && _roomInfoPageOpen) {
      Navigator.of(context).pop();
    }
    _managementController?.clearRoomState();
    await _disconnect();
  }

  /// Disconnects from the room: tears down the active room's workspace (SOCKS5
  /// proxy, compose drafts, terminal sessions, browser tabs) and returns to
  /// onboarding at once (via [RoomController.disconnect], which persists the
  /// disconnected state), while every live terminal session and browser tab is
  /// torn down in the background so a slow SSH close never freezes the UI.
  Future<void> _disconnect() async {
    _teardownRoomWorkspace();
    if (mounted) {
      Navigator.of(context).popUntil((route) => route.isFirst);
    }
    await widget.roomController.disconnect();
  }
}
