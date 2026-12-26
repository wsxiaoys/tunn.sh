part of 'app_shell.dart';

extension _AppShellPages on _AppShellState {
  Widget _roomPage(RoomController controller) {
    final selectedTab = _navigationCoordinator.selectedTab;
    final inboxCount = _inboxCoordinator.badgeCount;
    if (_navigationCoordinator.pendingBrowserHubFocus && !_webHubSheetOpen) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!mounted || !_navigationCoordinator.pendingBrowserHubFocus) {
          return;
        }
        _navigationCoordinator.consumeBrowserHubFocus();
        unawaited(_openWebHub(focusAddress: true));
      });
    }
    return Scaffold(
      body: IndexedStack(
        index: selectedTab,
        children: [
          _buildInboxPage(controller),
          ListenableBuilder(
            listenable: Listenable.merge([
              _browserWorkspace.tabState,
              _browserWorkspace.proxyState,
            ]),
            builder: (context, _) => RoomPage(
              controller: controller,
              hasOpenWork: _hasOpenWork,
              palette: widget.themeController.palette,
              section: _navigationCoordinator.roomSection,
              onSectionChanged: _navigationCoordinator.setRoomSection,
              onOpenTerminal: _openTerminal,
              onCloseAgentTab: _closeRoomAgentTab,
              onOpenAppearance: _openAppearance,
              onOpenNetwork: () => unawaited(_openNetwork()),
              networkSubtitle: formatNetworkSummary(
                exitNodeName: _browserWorkspace.exitNodeName,
                vpnModeEnabled: _browserWorkspace.vpnModeEnabled,
              ),
              onSendFeedback: _openFeedback,
              onOpenRoomInfo: () => unawaited(_openRoomInfo()),
              onDisconnect: _disconnect,
              managementController: _managementController,
              activeWebTabCount: _browserWorkspace.tabCount,
              onOpenWebHub: () => unawaited(_openWebHub()),
              onOpenNodeWeb: (node) => unawaited(_openNodeWeb(node)),
            ),
          ),
        ],
      ),
      bottomNavigationBar: ShellBottomNavBar(
        key: const ValueKey('room-shell-nav-bar'),
        selectedIndex: selectedTab,
        onSelected: _navigationCoordinator.selectTab,
        items: [
          ShellBottomNavItem(
            key: const ValueKey('nav-tab-inbox'),
            icon: Badge.count(
              key: const ValueKey('nav-inbox-badge'),
              count: inboxCount,
              isLabelVisible: inboxCount > 0,
              child: const Icon(Icons.inbox_outlined),
            ),
            selectedIcon: Badge.count(
              key: const ValueKey('nav-inbox-badge'),
              count: inboxCount,
              isLabelVisible: inboxCount > 0,
              child: const Icon(Icons.inbox_rounded),
            ),
            label: 'Inbox',
          ),
          const ShellBottomNavItem(
            key: ValueKey('nav-tab-room'),
            icon: Icon(Icons.dns_outlined),
            selectedIcon: Icon(Icons.dns_rounded),
            label: 'Room',
          ),
        ],
      ),
    );
  }

  void _openFeedback() {
    final parentCallback = widget.deps.onSendFeedback;
    if (parentCallback != null) {
      parentCallback();
      return;
    }
    final host =
        _feedbackHostKey.currentState ??
        FeedbackScreenshotHost.maybeOf(context);
    if (host != null) {
      unawaited(host.openFeedbackSheet());
    }
  }

  String _buildRedactedDiagnostics() {
    final room = widget.roomController.room;
    final totalNodes = room?.nodes.length ?? 0;
    final onlineNodes = room?.nodes.where((n) => n.online).length ?? 0;
    final sessions = widget.workspaceController.sessions.length;
    return 'room=${widget.roomController.status.name}, '
        'nodes=$onlineNodes/$totalNodes online, '
        'sessions=$sessions, '
        'browserTabs=${_browserWorkspace.tabCount}';
  }

  Future<DebugLogAttachment?> _buildDebugLogAttachment() async {
    await _debugLogStore.refresh();
    final file = _debugLogStore.latestFile;
    if (file == null) return null;
    return DebugLogAttachment(
      fileName: file.name,
      sizeBytes: file.sizeBytes,
      content: file.content,
    );
  }
}
