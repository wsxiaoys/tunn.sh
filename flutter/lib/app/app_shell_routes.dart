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
    if (_embedsTerminal) {
      Navigator.of(context).popUntil((route) => route.isFirst);
      unawaited(_openTerminal(node));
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
        !widget.workspaceController.sessions.contains(session) ||
        session.lastTabClosed) {
      return;
    }
    if (_embedsTerminal) {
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
      return;
    }
    if (_terminalPageOpen) {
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
      workspace: widget.workspaceController,
      themeController: widget.themeController,
      sftpRepository: widget.sftpRepository,
      embedded: embedded,
      onCloseEmbedded: onCloseEmbedded,
      embeddedWorkspaceNav: embeddedWorkspaceNav,
      onRevealTabInSidebar: onRevealTabInSidebar,
      onOpenNodeWeb: onOpenNodeWeb,
      deps: TerminalPageDeps(
        draftStore: _composeDraftStore,
        onOpenBrowserUrl: _openTerminalUrl,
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
    );
  }

  void _closeEmbeddedTerminal() {
    final session = widget.workspaceController.activeSession;
    if (session != null) {
      unawaited(widget.workspaceController.close(session));
    }
    _navigationCoordinator.handleTerminalClosed();
  }

  Future<void> _openQuickSwitcher() async {
    if (_quickSwitcherOpen || !mounted) return;
    final room = widget.roomController.room;
    if (room == null) return;
    _quickSwitcherOpen = true;
    try {
      await showWideQuickSwitcher(
        context: context,
        room: room,
        palette: widget.themeController.palette,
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
    final session = widget.workspaceController.activeSession;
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
    final hostId = widget.roomController.hostFor(node).id;
    bool isNodeSession(TerminalSessionController? session) =>
        session != null && !session.lastTabClosed && session.host.id == hostId;
    final workspace = widget.workspaceController;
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
    widget.workspaceController.addListener(_onQueuedNewTabChanged);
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
        !identical(widget.workspaceController.activeSession, session)) {
      _cancelQueuedNewTab();
      return;
    }
    if (!session.isConnected || !session.hasMuxer) return;
    _cancelQueuedNewTab();
    _openQueuedNewTabAfterFrame(session);
  }

  void _openQueuedNewTabAfterFrame(TerminalSessionController session) {
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (!mounted ||
          !identical(widget.workspaceController.activeSession, session)) {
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
    widget.workspaceController.removeListener(_onQueuedNewTabChanged);
  }

  Future<void> _openNewTabSheet(TerminalSessionController session) async {
    try {
      await showTerminalNewTabFlow(
        context: context,
        session: session,
        themeController: widget.themeController,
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
    final session = widget.workspaceController.activeSession;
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
      unawaited(widget.workspaceController.close(session));
      if (_terminalPageOpen && mounted && Navigator.of(context).canPop()) {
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
    final session = widget.workspaceController.activeSession;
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
    final route = MaterialPageRoute<void>(builder: (_) => _buildTerminalPage());
    _terminalRoute = route;
    await Navigator.of(context).push(route);
    _terminalPageOpen = false;
    if (identical(_terminalRoute, route)) {
      _terminalRoute = null;
    }
    final detachedForLayout = _terminalRouteDetachedForLayout;
    _terminalRouteDetachedForLayout = false;
    if (!detachedForLayout) {
      _navigationCoordinator.handleTerminalClosed();
    }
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
    final active = widget.workspaceController.activeSession;
    if (!_embedsTerminal) {
      // Moving out of the embedded iPad workspace (Split View / Slide Over)
      // hands Fit Width back to the compact theme preference instead of
      // leaving it forced on by the embedded pane.
      widget.workspaceController.setAutoResize(
        widget.themeController.terminalAutoResize,
      );
      if (active == null || active.lastTabClosed || _terminalPageOpen) return;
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
    final route = _terminalRoute;
    if (route != null && route.isActive) {
      _terminalRouteDetachedForLayout = true;
      Navigator.of(context).removeRoute(route);
      if (!mounted) return;
      // ignore: invalid_use_of_protected_member
      setState(() {
        _terminalPageOpen = false;
        _overlaySidebarOpen = false;
      });
      // Disposing the detached compact route blurs the session it owned. The
      // newly embedded page views the same session, so re-claim focus once
      // the removal has finished (matching the rotation re-claim).
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted || !_embedsTerminal) return;
        final current = widget.workspaceController.activeSession;
        if (current == null || current.lastTabClosed) return;
        current.notifyFocus(force: true);
      });
    }
  }

  void _presentActiveSessionAsRoute() {
    if (_terminalPageOpen || _terminalRoute != null) return;
    final session = widget.workspaceController.activeSession;
    if (session == null || session.lastTabClosed || !mounted) return;
    _terminalPageOpen = true;
    _navigationCoordinator.runPreparingTerminal(() {
      widget.workspaceController.activate(session);
      session.requestSnapToBottom();
    });
    _dismissWatchedTargetAlert();
    _inboxCoordinator.maybeAutoReadViewedTab();
    _syncBlockedTargets();
    unawaited(_pushTerminalRoute());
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
    workspace.newTab(url: url, transient: true);
    await _openBrowser();
    await _cleanupTransientBrowserTabs(workspace);
  }

  Future<void> _cleanupTransientBrowserTabs(
    BrowserWorkspaceController workspace,
  ) async {
    if (workspace.isDisposed) return;
    final wasOnTransient = workspace.activeTab?.transient ?? false;
    final previousActiveTabId = _transientPreviousActiveTabId;
    _transientPreviousActiveTabId = null;
    await workspace.closeTransientTabs();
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
  Future<void> _openBrowser() async {
    if (_browserPageOpen) return;
    _browserPageOpen = true;
    unawaited(_browserWorkspace.ensureProxy());
    final route = MaterialPageRoute<void>(
      builder: (_) => BrowserPage(
        workspace: _browserWorkspace,
        roomController: widget.roomController,
        palette: widget.themeController.palette,
        onExitToHub: _navigationCoordinator.exitBrowserToHub,
      ),
    );
    _browserRoute = route;
    await Navigator.of(context).push(route);
    if (identical(_browserRoute, route)) {
      _browserRoute = null;
    }
    _browserPageOpen = false;
    if (mounted) {
      _dismissWatchedTargetAlert();
      _inboxCoordinator.maybeAutoReadViewedTab();
    }
  }

  Future<void> _openNetwork() async {
    if (!mounted) return;
    await showWorkspaceNetworkSheet(context, workspace: _browserWorkspace);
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
        controller: widget.themeController,
        extraSection: showLiveActivity
            ? LiveActivitySection(controller: liveActivity)
            : null,
      );
    } finally {
      _appearanceOpen = false;
    }
  }

  /// Opens the Room info page from the room header card: the device-global
  /// netcheck runs on open, and each online node is pinged only on demand.
  Future<void> _openRoomInfo() async {
    if (_roomInfoPageOpen) return;
    _roomInfoPageOpen = true;
    await Navigator.of(context).push(
      MaterialPageRoute<void>(
        builder: (_) => RoomInfoPage(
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
          managementController: _managementController,
          onRoomClosed: () => unawaited(_handleRoomClosed()),
          relayHostKey: _effectiveRelayHostKey,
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
    _navigationCoordinator.resetInboxFilter();
    _overlaySidebarOpen = false;
    _focusBeforeOverlay = null;
    _layoutReconcileTimer?.cancel();
    _layoutReconcileTimer = null;
    _cancelQueuedNewTab();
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
    if (_embedsTerminal && mounted) {
      Navigator.of(context).popUntil((route) => route.isFirst);
    }
    await widget.roomController.disconnect();
  }
}
