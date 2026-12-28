part of 'app_shell.dart';

extension _AppShellRoutes on _AppShellState {
  /// Opens the room Web hub ([RoomWebHubView]) as a right-hand drawer on the
  /// wide iPad shell, which has no Room tab to host the inline Web section.
  Future<void> _openWebHubDrawer({bool focusAddress = false}) async {
    if (_webHubDrawerOpen || !mounted) return;
    _webHubDrawerOpen = true;
    _closeOverlaySidebar();
    try {
      await showTunnAdaptiveSheet<void>(
        context: context,
        widePresentation: AdaptiveWidePresentation.rightDrawer,
        showDragHandle: true,
        barrierLabel: 'Web',
        builder: (drawerContext) {
          final theme = Theme.of(drawerContext);
          return SafeArea(
            key: const ValueKey('wide-web-hub-drawer'),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: [
                Padding(
                  padding: const EdgeInsets.fromLTRB(
                    TunnSpace.lg,
                    TunnSpace.sm,
                    TunnSpace.sm,
                    TunnSpace.sm,
                  ),
                  child: Row(
                    children: [
                      Icon(
                        Icons.public_rounded,
                        size: 18,
                        color: theme.colorScheme.onSurfaceVariant,
                      ),
                      const SizedBox(width: TunnSpace.sm),
                      Expanded(
                        child: Text(
                          'Web',
                          style: theme.textTheme.titleMedium?.copyWith(
                            fontWeight: FontWeight.w700,
                          ),
                        ),
                      ),
                      IconButton(
                        key: const ValueKey('wide-web-hub-drawer-close'),
                        tooltip: 'Close',
                        icon: const Icon(Icons.close_rounded, size: 20),
                        onPressed: () => Navigator.of(drawerContext).pop(),
                      ),
                    ],
                  ),
                ),
                Divider(
                  height: 1,
                  thickness: 1,
                  color: theme.dividerColor.withValues(alpha: 0.45),
                ),
                Expanded(
                  child: SingleChildScrollView(
                    padding: const EdgeInsets.all(TunnSpace.lg),
                    child: RoomWebHubView(
                      workspace: _browserWorkspace,
                      focusAddress: focusAddress,
                      onOpenBrowser: () {
                        Navigator.of(drawerContext).pop();
                        unawaited(_openBrowser());
                      },
                    ),
                  ),
                ),
              ],
            ),
          );
        },
      );
    } finally {
      _webHubDrawerOpen = false;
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
    if (_embedsTerminal) {
      Navigator.of(context).popUntil((route) => route.isFirst);
      unawaited(_openTerminal(node));
      return;
    }
    final terminalRoute = _routeState.routeFor(AppShellPage.terminal);
    if (_routeState.isPageOpen(AppShellPage.terminal) &&
        terminalRoute != null) {
      Navigator.of(context).popUntil(
        (candidate) => identical(candidate, terminalRoute) || candidate.isFirst,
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
    final host = _roomController.hostFor(node);
    return _workspaceController.closeAgentTab(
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
    if (_embedsTerminal) {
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
      _closeOverlaySidebar();
      _syncLiveNodeAgents();
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
      _syncBlockedTargets();
      return;
    }
    final ran = await _routeState.runPage(AppShellPage.terminal, () async {
      widget.deps.onTerminalOpenObserved?.call((
        node: node,
        initialTabId: initialTabId,
        expectBlocked: expectBlocked,
        previewSnippet: previewSnippet,
        previewTimestamp: previewTimestamp,
        previewAlertState: previewAlertState,
      ));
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
    });
    if (ran) {
      _handleTerminalRouteClosed();
    }
  }

  void _handleLastTabCloseRolledBack(TerminalSessionController session) {
    if (!mounted ||
        !_workspaceController.sessions.contains(session) ||
        session.lastTabClosed) {
      return;
    }
    final failureMessage = session.tabActionFailure;
    if (!_routeState.isRootVisible) {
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
        !_workspaceController.sessions.contains(session) ||
        session.lastTabClosed) {
      return;
    }
    if (_embedsTerminal) {
      _navigationCoordinator.runPreparingTerminal(() {
        _workspaceController.activate(session);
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
      return;
    }
    final ran = await _routeState.runPage(AppShellPage.terminal, () async {
      _navigationCoordinator.runPreparingTerminal(() {
        _workspaceController.activate(session);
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
    });
    if (ran) {
      _handleTerminalRouteClosed();
    }
  }

  /// Runs after the compact Terminal route closes. A route the shell removed
  /// only to re-embed its session on the wide layout is not a user close.
  void _handleTerminalRouteClosed() {
    final detachedForLayout = _terminalRouteDetachedForLayout;
    _terminalRouteDetachedForLayout = false;
    if (detachedForLayout) return;
    _navigationCoordinator.handleTerminalClosed(
      inboxUnreadCount: mounted ? _inboxCoordinator.badgeCount : null,
    );
  }

  Widget _buildTerminalPage({
    Key? key,
    bool embedded = false,
    VoidCallback? onCloseEmbedded,
    Widget? embeddedWorkspaceNav,
    VoidCallback? onRevealTabInSidebar,
    VoidCallback? onOpenNodeWeb,
  }) {
    return TerminalPage(
      key: key,
      workspace: _workspaceController,
      themeController: _themeController,
      sftpRepository: _sftpRepository,
      embedded: embedded,
      onCloseEmbedded: onCloseEmbedded,
      embeddedWorkspaceNav: embeddedWorkspaceNav,
      onRevealTabInSidebar: onRevealTabInSidebar,
      onOpenNodeWeb: onOpenNodeWeb,
      deps: TerminalPageDeps(
        draftStore: _composeDraftStore,
        backTooltip: _terminalBackTooltip.value,
        backTooltipListenable: _terminalBackTooltip,
        onOpenBrowserUrl: _openTerminalUrl,
        onRestoreFloatedBrowser: _restoreFloatedBrowserItem,
        onRegisterCommentSender: (sender) =>
            _floatingBrowserCoordinator.commentSender = sender,
        blockedTargets: _blockedTargets,
        onSelectBlockedTarget: _onSelectBlockedTarget,
        screenshotEvents: widget.deps.screenshotSignal.onScreenshot,
      ),
    );
  }

  void _closeEmbeddedTerminal() {
    final session = _workspaceController.activeSession;
    if (session != null) {
      unawaited(_workspaceController.close(session));
    }
    _navigationCoordinator.handleTerminalClosed();
  }

  Future<void> _openQuickSwitcher() async {
    if (_quickSwitcherOpen || !mounted) return;
    final room = _roomController.room;
    if (room == null) return;
    _quickSwitcherOpen = true;
    try {
      await showWideQuickSwitcher(
        context: context,
        room: room,
        palette: _themeController.palette,
        onSelect: (node, {String? initialTabId}) {
          if (_embedsTerminal) {
            Navigator.of(context).popUntil((route) => route.isFirst);
          }
          unawaited(_openTerminal(node, initialTabId: initialTabId));
        },
      );
    } finally {
      _quickSwitcherOpen = false;
    }
  }

  void _handleShortcutNewTab() {
    if (_newTabSheetOpen) return;
    final isShellCurrent = ModalRoute.of(context)?.isCurrent ?? true;
    if (!isShellCurrent) return;
    final session = _workspaceController.activeSession;
    if (session == null || session.lastTabClosed || !mounted) return;
    if (!session.hasMuxer && session.tabs.isEmpty) return;
    _newTabSheetOpen = true;
    unawaited(_openNewTabSheet(session));
  }

  /// The sidebar `+` on [node]: opens the new-tab flow on that node's session
  /// rather than the active one. A node that is not active is opened (and
  /// focused) first; until its session is connected with a muxer the request
  /// is queued ([_queueNewTabOnSession]).
  void _handleSidebarNewTabForNode(RoomNode node) {
    if (!mounted) return;
    final hostId = _roomController.hostFor(node).id;
    bool isNodeSession(TerminalSessionController? session) =>
        session != null && !session.lastTabClosed && session.host.id == hostId;
    final workspace = _workspaceController;
    if (isNodeSession(workspace.activeSession)) {
      _queueNewTabOnSession(workspace.activeSession!, deferOpen: false);
      return;
    }
    unawaited(_openTerminal(node));
    final session = workspace.activeSession;
    if (!isNodeSession(session)) return;
    _queueNewTabOnSession(session!, deferOpen: true);
  }

  /// Opens the new-tab flow on [session] once it is the connected active
  /// session with a muxer: right away when it already is (after the next
  /// frame when [deferOpen], so a just-focused terminal mounts first),
  /// otherwise when it gets there. Focus moving to another session, the
  /// session closing, or [_AppShellState._queuedNewTabTimeout] cancels the
  /// wait; a session that connects without a muxer just stays open.
  void _queueNewTabOnSession(
    TerminalSessionController session, {
    required bool deferOpen,
  }) {
    _cancelQueuedNewTab();
    if (session.isConnected) {
      if (!session.hasMuxer) return;
      if (deferOpen) {
        _openQueuedNewTabAfterFrame(session);
      } else {
        _handleShortcutNewTab();
      }
      return;
    }
    _queuedNewTabSession = session;
    session.addListener(_onQueuedNewTabChanged);
    _workspaceController.addListener(_onQueuedNewTabChanged);
    _queuedNewTabTimer = Timer(
      _AppShellState._queuedNewTabTimeout,
      _cancelQueuedNewTab,
    );
  }

  void _onQueuedNewTabChanged() {
    final session = _queuedNewTabSession;
    if (session == null) return;
    if (!mounted ||
        session.lastTabClosed ||
        !identical(_workspaceController.activeSession, session)) {
      _cancelQueuedNewTab();
      return;
    }
    if (!session.isConnected || !session.hasMuxer) return;
    _cancelQueuedNewTab();
    _openQueuedNewTabAfterFrame(session);
  }

  void _openQueuedNewTabAfterFrame(TerminalSessionController session) {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted || !identical(_workspaceController.activeSession, session)) {
        return;
      }
      _handleShortcutNewTab();
    });
    WidgetsBinding.instance.ensureVisualUpdate();
  }

  void _cancelQueuedNewTab() {
    _queuedNewTabTimer?.cancel();
    _queuedNewTabTimer = null;
    final session = _queuedNewTabSession;
    if (session == null) return;
    _queuedNewTabSession = null;
    session.removeListener(_onQueuedNewTabChanged);
    _workspaceController.removeListener(_onQueuedNewTabChanged);
  }

  Future<void> _openNewTabSheet(TerminalSessionController session) async {
    try {
      await showTerminalNewTabFlow(
        context: context,
        session: session,
        themeController: _themeController,
      );
    } finally {
      _newTabSheetOpen = false;
    }
  }

  void _handleShortcutCloseTab() {
    final isShellCurrent = ModalRoute.of(context)?.isCurrent ?? true;
    if (!isShellCurrent) {
      Navigator.of(context).maybePop();
      return;
    }
    final session = _workspaceController.activeSession;
    if (session == null || session.lastTabClosed) return;
    final activeTab = session.activeTab;
    if (session.hasMuxer &&
        session.tabs.isNotEmpty &&
        activeTab != null &&
        !TerminalSessionController.isPendingTabId(activeTab.id)) {
      // Match the phone tab-selector behavior: close directly (no extra
      // confirmation), but surface a failed RPC as a toast instead of
      // dropping it silently.
      unawaited(_closeActiveTabFromShortcut(session, activeTab.id));
      return;
    }
    if (_embedsTerminal) {
      _closeEmbeddedTerminal();
    } else {
      unawaited(_workspaceController.close(session));
      if (_routeState.isPageOpen(AppShellPage.terminal) &&
          mounted &&
          Navigator.of(context).canPop()) {
        Navigator.of(context).pop();
      }
    }
  }

  Future<void> _closeActiveTabFromShortcut(
    TerminalSessionController session,
    String tabId,
  ) async {
    final messenger = ScaffoldMessenger.maybeOf(context);
    session.clearTabActionFailure();
    final ok = await session.closeTab(tabId);
    if (!ok && mounted) {
      final message =
          session.tabActionFailure ??
          'Could not close tab: control channel unavailable';
      showTunnToastForMessenger(messenger, message);
    }
  }

  void _handleShortcutSelectTabIndex(int index) {
    final isShellCurrent = ModalRoute.of(context)?.isCurrent ?? true;
    if (!isShellCurrent) {
      return;
    }
    final session = _workspaceController.activeSession;
    if (session == null || index < 0 || index >= session.tabs.length) {
      return;
    }
    final tab = session.tabs[index];
    if (TerminalSessionController.isPendingTabId(tab.id)) {
      return;
    }
    unawaited(session.selectTab(tab.id));
  }

  Future<void> _pushTerminalRoute() async {
    _syncTerminalBackTooltip();
    final route = MaterialPageRoute<void>(builder: (_) => _buildTerminalPage());
    _routeState.attachRoute(AppShellPage.terminal, route);
    await Navigator.of(context).push(route);
  }

  void _scheduleLayoutReconcile() {
    _layoutReconcileTimer?.cancel();
    _layoutReconcileTimer = Timer(const Duration(milliseconds: 250), () {
      _layoutReconcileTimer = null;
      if (!mounted) return;
      _reconcileTerminalPresentation();
    });
  }

  void _reconcileTerminalPresentation() {
    if (!mounted) return;
    final active = _workspaceController.activeSession;
    if (!_embedsTerminal) {
      // Moving out of the embedded iPad workspace (Split View / Slide Over)
      // hands Fit Width back to the compact theme preference instead of
      // leaving it forced on by the embedded pane.
      _workspaceController.setAutoResize(_themeController.terminalAutoResize);
      if (active == null ||
          active.lastTabClosed ||
          _routeState.isPageOpen(AppShellPage.terminal)) {
        return;
      }
      final currentRoute = ModalRoute.of(context);
      if (currentRoute != null && !currentRoute.isCurrent) {
        // A modal/drawer route is above the shell; keep retrying so the
        // compact terminal route is pushed once it closes.
        _scheduleLayoutReconcile();
        return;
      }
      _presentActiveSessionAsRoute();
      return;
    }
    final route = _routeState.routeFor(AppShellPage.terminal);
    if (route != null && route.isActive) {
      _terminalRouteDetachedForLayout = true;
      Navigator.of(context).removeRoute(route);
      if (!mounted) return;
      // ignore: invalid_use_of_protected_member
      setState(() {
        // Close the page now so this rebuild embeds the session; the
        // route's pending runPage cleanup is idempotent.
        _routeState.exitPage(AppShellPage.terminal, route: route);
        _overlaySidebarOpen = false;
      });
      // Disposing the detached compact route blurs the session it owned. The
      // newly embedded page views the same session, so re-claim focus once
      // the removal has finished (matching the rotation re-claim).
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted || !_embedsTerminal) return;
        final current = _workspaceController.activeSession;
        if (current == null || current.lastTabClosed) return;
        current.notifyFocus(force: true);
      });
    }
  }

  void _presentActiveSessionAsRoute() {
    if (_routeState.isPageOpen(AppShellPage.terminal)) return;
    final session = _workspaceController.activeSession;
    if (session == null || session.lastTabClosed || !mounted) return;
    unawaited(_presentSessionAsRoute(session));
  }

  Future<void> _presentSessionAsRoute(TerminalSessionController session) async {
    final ran = await _routeState.runPage(AppShellPage.terminal, () async {
      _navigationCoordinator.runPreparingTerminal(() {
        _workspaceController.activate(session);
        session.requestSnapToBottom();
      });
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
      _syncBlockedTargets();
      await _pushTerminalRoute();
    });
    if (ran) {
      _handleTerminalRouteClosed();
    }
  }

  /// Opens [url] in the unified room Browser from a tap on a terminal-printed
  /// link. Loopback links pass `initialCommentMode: true` and register their
  /// origin so `Rewrite Host to localhost` defaults to ON (for `http://`).
  void _openTerminalUrl(String url, {bool initialCommentMode = false}) {
    unawaited(
      _openTerminalBrowserUrl(url, initialCommentMode: initialCommentMode),
    );
  }

  Future<void> _openTerminalBrowserUrl(
    String url, {
    bool initialCommentMode = false,
  }) async {
    if (_routeState.isPageOpen(AppShellPage.browser)) return;
    final launch = _floatingBrowserCoordinator.prepareOpenTerminalUrl(
      url,
      initialCommentMode: initialCommentMode,
    );
    if (launch == null) return;
    await _openBrowser(
      floatNodeId: launch.floatNodeId,
      expandFromFloat: launch.expandFromFloat,
    );
    if (launch.floatNodeId != null) {
      await _floatingBrowserCoordinator.cleanupUnfloatedTabs(
        launch.floatNodeId!,
      );
    }
  }

  Future<void> _restoreFloatedBrowserItem(TerminalFloatingItem item) async {
    if (_routeState.isPageOpen(AppShellPage.browser) || !mounted) return;
    final launch = _floatingBrowserCoordinator.prepareRestoreFloatedItem(item);
    if (launch == null || launch.floatNodeId == null) return;
    await _openBrowser(
      floatNodeId: launch.floatNodeId,
      expandFromFloat: launch.expandFromFloat,
    );
    await _floatingBrowserCoordinator.cleanupUnfloatedTabs(launch.floatNodeId!);
  }

  /// Opens the in-app demo: the ordinary terminal screen running the bundled,
  /// fully local session (and its bundled files tree). It shares nothing with
  /// the room's live sessions or its store, so a reviewer can exercise the
  /// client with no room, key or node.
  Future<void> _openDemo() async {
    final ran = await _routeState.runPage(AppShellPage.demo, () async {
      _alertController.dismiss();
      _watchCoordinator.sync();
      final demo = widget.deps.createDemoRepositories();
      await Navigator.of(context).push(
        MaterialPageRoute<void>(
          builder: (_) => DemoTerminalPage(
            themeController: _themeController,
            terminalRepository: demo.terminalRepository,
            sftpRepository: demo.sftpRepository,
            target: demo.target,
          ),
        ),
      );
    });
    if (ran && mounted) {
      _watchCoordinator.sync();
    }
  }

  /// Opens the room-wide Browser on its active tab, starting the room's SOCKS5
  /// proxy lazily. The tabs belong to the shell, so popping the page keeps
  /// every tab (and its `WKWebView`) alive.
  ///
  /// When [floatNodeId] is provided (opened from a terminal session), the
  /// route supports minimizing the active tab into [floatNodeId]'s
  /// [TerminalFloatingController].
  Future<void> _openBrowser({
    String? floatNodeId,
    bool expandFromFloat = false,
  }) async {
    final ran = await _routeState.runPage(
      AppShellPage.browser,
      floatingBrowserNodeId: floatNodeId,
      () async {
        unawaited(_browserWorkspace.ensureProxy());

        final BrowserWorkspaceController? scopedWorkspace = floatNodeId == null
            ? null
            : _browserWorkspace.scopedForFloatingNode(floatNodeId);
        final pageWorkspace = scopedWorkspace ?? _browserWorkspace;

        var floating = false;
        late final Route<void> route;

        Future<void> handleFloatToTerminal() async {
          if (floatNodeId == null || floating || !mounted || !route.isCurrent) {
            return;
          }
          floating = true;
          try {
            final floated = await _floatingBrowserCoordinator.floatActiveTab(
              nodeId: floatNodeId,
              pageWorkspace: pageWorkspace,
              canStillFloat: () => mounted && route.isCurrent,
            );
            if (floated && route.isCurrent && mounted) {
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
          workspace: pageWorkspace,
          disposeWorkspace: scopedWorkspace != null,
          palette: _themeController.palette,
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
          onFloatToTerminal: floatNodeId == null
              ? null
              : () => unawaited(handleFloatToTerminal()),
          onSendComments: floatNodeId == null
              ? null
              : (tab, comments, {summary}) =>
                    _floatingBrowserCoordinator.sendComments(
                      nodeId: floatNodeId,
                      tab: tab,
                      comments: comments,
                      summary: summary,
                      floatToTerminal: handleFloatToTerminal,
                    ),
        );

        route = floatNodeId != null
            ? TerminalFloatablePageRoute<void>(
                builder: buildBrowserPage,
                expandFromFloat: expandFromFloat,
                floatTargetAlignment: () {
                  final fw = _workspaceController.floatingWindows;
                  return terminalFloatingTargetAlignment(
                    fw.edge,
                    fw.verticalFraction,
                  );
                },
              )
            : MaterialPageRoute<void>(builder: buildBrowserPage);

        _routeState.attachRoute(AppShellPage.browser, route);
        await Navigator.of(context).push(route);
      },
    );

    if (ran && mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  Future<void> _openNetwork() async {
    if (!mounted) return;
    await showWorkspaceNetworkSheet(context, workspace: _browserWorkspace);
  }

  /// Opens the global Network diagnostics page from the Members page overflow
  /// menu: the device-global netcheck runs on open, and each online node is
  /// pinged only on demand.
  Future<void> _openNetworkDiagnostics() async {
    if (!mounted) return;
    final ran = await _routeState.runPage(
      AppShellPage.networkDiagnostics,
      () async {
        await Navigator.of(context, rootNavigator: true).push(
          MaterialPageRoute<void>(
            builder: (_) => NetworkDiagnosticsPage(
              roomController: _roomController,
              palette: _themeController.palette,
              netcheckProbe: widget.deps.netcheckProbe,
              pingProbe: widget.deps.pingProbe,
              debugLogStore: _debugLogStore,
              dialProbe: widget.deps.dialProbe,
              onSubmitDialRecorderFeedback: _submitDialRecorderFeedback,
              relayHostKey: _effectiveRelayHostKey,
            ),
          ),
        );
      },
    );
    if (ran && mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  Future<void> _openAppearance() async {
    if (_appearanceOpen || !mounted) return;
    _appearanceOpen = true;
    try {
      final liveActivity = widget.deps.liveActivityController;
      final showLiveActivity = liveActivity != null && liveActivity.isSupported;
      if (showLiveActivity) {
        unawaited(liveActivity.refreshStatus());
      }
      await showThemeSheet(
        context: context,
        controller: _themeController,
        extraSection: showLiveActivity
            ? LiveActivitySection(controller: liveActivity)
            : null,
      );
    } finally {
      _appearanceOpen = false;
    }
  }

  /// Opens the Members page from the room header card.
  Future<void> _openRoomInfo() async {
    final ran = await _routeState.runPage(AppShellPage.roomInfo, () async {
      await Navigator.of(context).push(
        MaterialPageRoute<void>(
          builder: (_) => RoomInfoPage(
            roomController: _roomController,
            palette: _themeController.palette,
            managementController: _managementController,
            onOpenDiagnostics: () => unawaited(_openNetworkDiagnostics()),
            onRoomClosed: () => unawaited(_handleRoomClosed()),
          ),
        ),
      );
    });
    if (ran && mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  /// Opens the Dial recorder diagnostic page (typically via deep link).
  Future<void> _openDialRecorder({NetworkDiagnosticDeepLink? launch}) async {
    if (!mounted) return;
    final ran = await _routeState.runPage(AppShellPage.dialRecorder, () async {
      await Navigator.of(context).push(
        MaterialPageRoute<void>(
          builder: (_) => DialRecorderPage(
            roomController: _roomController,
            palette: _themeController.palette,
            netcheckProbe: widget.deps.netcheckProbe,
            pingProbe: widget.deps.pingProbe,
            dialProbe: widget.deps.dialProbe,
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
    });
    if (ran && mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  Future<void> _submitDialRecorderFeedback(
    DialRecorderFeedbackPayload payload,
  ) {
    return submitDialRecorderFeedback(
      payload: payload,
      feedbackService: widget.deps.feedbackService,
      screenshotSignal: widget.deps.screenshotSignal,
    );
  }

  /// Tears down all room-scoped live resources when leaving a room: stops the
  /// room's SOCKS5 proxy and any active System VPN, clears compose drafts and
  /// inbox filter state, closes all live terminal sessions and browser tabs,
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
    _browserWorkspace.teardownRoom();
    _composeDraftStore.clear().ignore();
    _navigationCoordinator.suppressTerminalCloseRedirect();
    _navigationCoordinator.resetInboxFilter();
    _navigationCoordinator.resetRoomSection();
    _overlaySidebarOpen = false;
    _focusBeforeOverlay = null;
    _layoutReconcileTimer?.cancel();
    _layoutReconcileTimer = null;
    _cancelQueuedNewTab();
    unawaited(_workspaceController.closeAll());
  }

  Future<void> _createRoom(RoomManagementService service) async {
    await service.createRoom();
    await _roomController.connect();
  }

  Future<void> _handleRoomClosed() async {
    if (mounted && _routeState.isPageOpen(AppShellPage.roomInfo)) {
      Navigator.of(context).pop();
    }
    _managementController?.clearRoomState();
    await _disconnect();
  }

  /// Disconnects from the room: tears down the active room's workspace (SOCKS5
  /// proxy, System VPN, compose drafts, terminal sessions, browser tabs) and
  /// returns to onboarding at once (via [RoomController.disconnect], which
  /// persists the disconnected state), while every live terminal session and
  /// browser tab is torn down in the background so a slow SSH close never
  /// freezes the UI.
  Future<void> _disconnect() async {
    _teardownRoomWorkspace();
    if (mounted) {
      Navigator.of(context).popUntil((route) => route.isFirst);
    }
    await _roomController.disconnect();
  }
}
