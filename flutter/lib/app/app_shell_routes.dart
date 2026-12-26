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
          devPreviewHost: DevPreviewHost.override(
            _browserWorkspace,
            onBookmarkPreview: _toggleBookmarkPreview,
          ),
          devPreviewBridgeFactory: createTerminalDevPreviewNativeBridgeFactory(
            workspace: _browserWorkspace,
            socksProxy: widget.deps.socksProxy,
            ensureProxy: _socksSyncCoordinator.ensureProxy,
            endpointListenable: _socksSyncCoordinator.endpointListenable,
          ),
          devPreviewViewPool: _browserWorkspace.devPreviewViews,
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

  /// Opens [url] in a transient tab in the room Browser from a tap on a
  /// terminal-printed link: pushes [BrowserPage] on top of the Terminal so Back
  /// returns straight to the terminal, and closes all transient tabs when
  /// leaving [BrowserPage] so temporary terminal links are not left behind in
  /// the Browser tab list or persisted to storage.
  void _openTerminalUrl(String url) {
    unawaited(_openTransientBrowserUrl(url));
  }

  Future<void> _openTransientBrowserUrl(String url) async {
    if (_browserPageOpen) return;
    final workspace = _browserWorkspace;
    final previousActiveTab = workspace.activeTab;
    _transientPreviousActiveTabId =
        (previousActiveTab != null && !previousActiveTab.transient)
        ? previousActiveTab.id
        : null;
    final openedTab = workspace.newTab(url: url, transient: true);
    final nodeId = widget.workspaceController.activeSession?.host.id;
    await _openBrowser(
      floatNodeId: nodeId,
      initialTab: openedTab,
    );
    await _cleanupTransientBrowserTabs(workspace);
  }

  Future<void> _restoreFloatedBrowserItem(TerminalFloatingItem item) async {
    if (_browserPageOpen || !mounted) return;
    final workspace = _browserWorkspace;
    final previousActiveTab = workspace.activeTab;
    _transientPreviousActiveTabId =
        (previousActiveTab != null && !previousActiveTab.transient)
        ? previousActiveTab.id
        : null;
    final tabId = item.browserTabId;
    BrowserTab? targetTab = (tabId != null && tabId.isNotEmpty)
        ? workspace.tabById(tabId)
        : null;
    if (targetTab != null) {
      workspace.switchTab(targetTab.id);
    } else if (item.previewUrl != null && item.previewUrl!.isNotEmpty) {
      targetTab = workspace.newTab(url: item.previewUrl!, transient: true);
    } else {
      return;
    }
    await _openBrowser(
      floatNodeId: item.nodeId,
      restoringItem: item,
      initialTab: targetTab,
      expandFromFloat: true,
    );
    await _cleanupTransientBrowserTabs(workspace);
  }

  Future<void> _cleanupTransientBrowserTabs(
    BrowserWorkspaceController workspace,
  ) async {
    if (workspace.isDisposed) return;
    final keepTabIds = widget.workspaceController.floatingWindows
        .floatedBrowserTabIds();
    final wasOnTransient = workspace.activeTab?.transient ?? false;
    final previousActiveTabId = _transientPreviousActiveTabId;
    _transientPreviousActiveTabId = null;
    await workspace.closeTransientTabs(keepTabIds: keepTabIds);
    if (workspace.isDisposed) return;
    if (wasOnTransient && previousActiveTabId != null) {
      workspace.switchTab(previousActiveTabId);
    }
  }

  void _toggleBookmarkPreview(String url, {String? title}) {
    unawaited(
      _browserWorkspace.toggleBookmark(
        url: url,
        title: title ?? _formatCompactHost(url),
      ),
    );
  }

  String _formatCompactHost(String url) {
    final display = formatBrowserDisplayUrl(url);
    return display
        .replaceFirst('.tunn:', ':')
        .replaceFirst(RegExp(r'\.tunn$'), '');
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
    unawaited(_browserWorkspace.ensureProxy());

    var floating = false;
    var poppedAsFloat = false;
    late final Route<void> route;

    Future<void> handleFloatToTerminal() async {
      if (floatNodeId == null || floating || !mounted || !route.isCurrent) {
        return;
      }
      final activeTab = _browserWorkspace.activeTab;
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
        final latestTab = _browserWorkspace.activeTab ?? activeTab;
        final tabUrl = latestTab.url;
        if (tabUrl.isEmpty) {
          return;
        }
        final displayUrl = formatBrowserDisplayUrl(tabUrl);
        final title = latestTab.title.trim().isNotEmpty
            ? latestTab.title.trim()
            : (browserHostOf(tabUrl) ?? displayUrl);
        final nextId = TerminalFloatingItem.idForBrowser(latestTab.id);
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
          cachedImageBytes: snapshot,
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

    Widget buildBrowserPage(BuildContext _) => BrowserPage(
      workspace: _browserWorkspace,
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
    await Navigator.of(context).push(route);
    if (identical(_browserRoute, route)) {
      _browserRoute = null;
    }
    _browserPageOpen = false;

    if (mounted &&
        !_browserWorkspace.isDisposed &&
        floatNodeId != null &&
        restoringItem != null &&
        !poppedAsFloat) {
      final trackedTabId = initialTab?.id ?? restoringItem.browserTabId;
      final liveTab = (trackedTabId != null && trackedTabId.isNotEmpty)
          ? _browserWorkspace.tabById(trackedTabId)
          : null;
      if (liveTab != null) {
        if (liveTab.url.isNotEmpty) {
          final tabUrl = liveTab.url;
          final displayUrl = formatBrowserDisplayUrl(tabUrl);
          final title = liveTab.title.trim().isNotEmpty
              ? liveTab.title.trim()
              : (browserHostOf(tabUrl) ?? displayUrl);
          final nextId = TerminalFloatingItem.idForBrowser(liveTab.id);
          final existing = widget.workspaceController.floatingWindows.findItem(
            floatNodeId,
            restoringItem.id,
          );
          if (restoringItem.id != nextId) {
            widget.workspaceController.floatingWindows.removeItem(
              floatNodeId,
              restoringItem.id,
              notifyEviction: false,
            );
          }
          final base = existing ?? restoringItem;
          widget.workspaceController.floatingWindows.floatItem(
            base.copyWith(
              id: nextId,
              path: tabUrl,
              previewUrl: tabUrl,
              browserTabId: liveTab.id,
              title: title,
              subtitle: displayUrl,
            ),
          );
        }
      } else {
        widget.workspaceController.floatingWindows.removeItem(
          floatNodeId,
          restoringItem.id,
          notifyEviction: false,
        );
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
  /// all live terminal sessions and browser tabs (including ephemeral ones),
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
    unawaited(_browserWorkspace.closeAllTabs(includeEphemeral: true));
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
