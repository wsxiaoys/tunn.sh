part of 'app_shell.dart';

extension _AppShellInbox on _AppShellState {
  Widget _buildInboxPage(
    RoomController controller, {
    VoidCallback? onCloseDrawer,
    ValueChanged<InboxProjectionItem>? onOpenItemOverride,
    VoidCallback? onOpenRoomTabOverride,
  }) {
    final push = widget.deps.pushController;
    Widget buildPage({required bool showDeniedHint}) => InboxPage(
      controller: controller,
      hasOpenWork: _hasOpenWork,
      palette: widget.themeController.palette,
      entries: _inboxCoordinator.entries,
      onCloseDrawer: onCloseDrawer,
      actions: InboxPageActions(
        onMarkRead: _inboxCoordinator.markRead,
        onMarkUnread: _inboxCoordinator.markUnread,
        onMarkAllRead: _inboxCoordinator.markAllRead,
        onOpenItem: onOpenItemOverride ?? _onOpenInboxItem,
        onOpenRoomTab:
            onOpenRoomTabOverride ?? () => _navigationCoordinator.selectTab(1),
        onOpenAppearance: _openAppearance,
        onOpenNetwork: () => unawaited(_openNetwork()),
        networkSubtitle: formatNetworkSummary(
          exitNodeName: _browserWorkspace.exitNodeName,
          vpnModeEnabled: _browserWorkspace.vpnModeEnabled,
        ),
        onSendFeedback: _openFeedback,
        activeWebTabCount: _browserWorkspace.tabCount,
        onOpenWebHub: () => unawaited(_openWebHub()),
        onDisconnect: _disconnect,
      ),
      pushHint: InboxPushHintConfig(
        show: showDeniedHint,
        onOpenSettings: push == null
            ? null
            : () => unawaited(push.openSystemSettings()),
        onDismiss: push?.dismissDeniedHint,
      ),
      options: InboxPageOptions(
        clock: widget.deps.clock,
        filter: _navigationCoordinator.inboxFilter,
        onFilterChanged: _navigationCoordinator.setInboxFilter,
        projectRoom: _inboxCoordinator.project,
      ),
    );
    return ListenableBuilder(
      listenable: push == null
          ? _browserWorkspace
          : Listenable.merge([push, _browserWorkspace]),
      builder: (context, _) =>
          buildPage(showDeniedHint: push?.showDeniedHint ?? false),
    );
  }

  Future<void> _openInboxDrawer(RoomController controller) async {
    if (_inboxDrawerOpen || !mounted) return;
    _inboxDrawerOpen = true;
    _alertController.dismiss();
    _closeOverlaySidebar();
    try {
      await showTunnAdaptiveSheet<void>(
        context: context,
        widePresentation: AdaptiveWidePresentation.rightDrawer,
        drawerWidth: 400,
        wideSurfaceKey: const ValueKey('wide-inbox-drawer'),
        backgroundColor: widget.themeController.palette.canvasFor(
          Theme.of(context).brightness,
        ),
        builder: (drawerContext) => ListenableBuilder(
          listenable: Listenable.merge([
            widget.roomController,
            _inboxCoordinator,
            _navigationCoordinator,
            widget.themeController,
          ]),
          builder: (context, _) => _buildInboxPage(
            controller,
            onCloseDrawer: () => Navigator.of(drawerContext).maybePop(),
            onOpenItemOverride: (item) {
              final node = item.liveNode;
              if (node != null && (node.online || node.sleeping)) {
                Navigator.of(drawerContext).pop();
              }
              _onOpenInboxItem(item);
            },
            onOpenRoomTabOverride: () {
              Navigator.of(drawerContext).pop();
              if (_tabletOverlaySidebarActive) {
                _openOverlaySidebar();
              } else {
                _setSidebarVisible(true);
              }
            },
          ),
        ),
      );
    } finally {
      _inboxDrawerOpen = false;
    }
  }

  void _onOpenInboxItem(InboxProjectionItem item) {
    final node = item.liveNode;
    if (node != null && (node.online || node.sleeping)) {
      _inboxCoordinator.markOpened(item);
      unawaited(
        _openTerminal(
          node,
          initialTabId: item.entry.tab,
          expectBlocked: item.isLiveBlocked,
          previewSnippet: item.entry.snippet,
          previewTimestamp: item.effectiveTimestamp,
          previewAlertState: item.entry.alertState,
        ),
      );
      return;
    }
    if (!mounted) return;
    ScaffoldMessenger.of(context)
      ..hideCurrentSnackBar()
      ..showSnackBar(
        SnackBar(
          content: Text('${item.entry.nodeName} is offline'),
          duration: const Duration(seconds: 2),
        ),
      );
  }

  void _onSelectBlockedTarget(BlockedAgentTarget target) {
    _navigationCoordinator.navigateToAgentTarget(
      nodeName: target.nodeName,
      tab: target.tab,
      expectBlocked: true,
      previewSnippet: target.previewSnippet.isNotEmpty
          ? target.previewSnippet
          : null,
      previewTimestamp: target.previewTimestamp.isNotEmpty
          ? target.previewTimestamp
          : null,
      previewAlertState: AgentState.blocked,
    );
  }
}
