part of 'app_shell.dart';

extension _AppShellPages on _AppShellState {
  Widget _roomPage(RoomController controller) {
    final selectedTab = _navigationCoordinator.selectedTab;
    final inboxCount = _inboxCoordinator.badgeCount;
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
              palette: _themeController.palette,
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
              webSectionBuilder: (_) => RoomWebHubView(
                workspace: _browserWorkspace,
                onOpenBrowser: () => unawaited(_openBrowser()),
                onOpenDiagnostics: () => unawaited(_openNetworkDiagnostics()),
                isActive: selectedTab == 1,
                focusAddress:
                    selectedTab == 1 &&
                    _navigationCoordinator.pendingBrowserHubFocus,
                onFocusAddressConsumed:
                    _navigationCoordinator.consumeBrowserHubFocus,
              ),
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
    final host =
        _feedbackHostKey.currentState ??
        FeedbackScreenshotHost.maybeOf(context);
    if (host != null) {
      unawaited(host.openFeedbackSheet());
    }
  }
}
