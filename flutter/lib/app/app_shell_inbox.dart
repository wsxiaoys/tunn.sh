part of 'app_shell.dart';

extension _AppShellInbox on _AppShellState {
  Widget _buildInboxPage(RoomController controller) {
    final push = widget.deps.pushController;
    Widget buildPage({required bool showDeniedHint}) => InboxPage(
      controller: controller,
      hasOpenWork: _hasOpenWork,
      palette: _themeController.palette,
      entries: _inboxCoordinator.entries,
      actions: InboxPageActions(
        onMarkRead: _inboxCoordinator.markRead,
        onMarkUnread: _inboxCoordinator.markUnread,
        onMarkAllRead: _inboxCoordinator.markAllRead,
        onOpenItem: _onOpenInboxItem,
        onOpenRoomTab: () =>
            _navigationCoordinator.navigateToRoom(section: RoomSection.agents),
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
