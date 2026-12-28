part of 'app_shell.dart';

extension _AppShellPages on _AppShellState {
  Color? _roomUrgentDotColor(BuildContext context, RoomInfo? room) {
    if (room == null) return null;
    AgentState? urgentState;
    for (final node in room.nodes) {
      if (!node.online && !node.sleeping) continue;
      for (final agent in node.agents) {
        if (agent.state == AgentState.blocked) {
          urgentState = AgentState.blocked;
          break;
        }
        if (agent.state == AgentState.error) {
          urgentState = AgentState.error;
        }
      }
      if (urgentState == AgentState.blocked) break;
    }
    if (urgentState == null) return null;
    return agentStatusColor(
      urgentState,
      _themeController.palette,
      Theme.of(context).brightness,
    );
  }

  Widget _roomTabIcon(
    BuildContext context, {
    required IconData icon,
    required Color? urgentDotColor,
  }) {
    final glyph = Icon(icon);
    if (urgentDotColor == null) {
      return glyph;
    }
    final navBg =
        Theme.of(context).navigationBarTheme.backgroundColor ??
        Theme.of(context).colorScheme.surface;
    return Stack(
      clipBehavior: Clip.none,
      children: [
        glyph,
        Positioned(
          right: -4,
          top: -2,
          child: Container(
            key: const ValueKey('nav-room-urgent-dot'),
            width: 8,
            height: 8,
            decoration: BoxDecoration(
              color: urgentDotColor,
              shape: BoxShape.circle,
              border: Border.all(color: navBg, width: 1.5),
            ),
          ),
        ),
      ],
    );
  }

  Widget _roomPage(RoomController controller) {
    final selectedTab = _navigationCoordinator.selectedTab;
    final inboxCount = _inboxCoordinator.badgeCount;
    final roomUrgentDotColor = _roomUrgentDotColor(context, controller.room);
    return ListenableBuilder(
      listenable: Listenable.merge([
        _browserWorkspace.tabState,
        _browserWorkspace.proxyState,
      ]),
      builder: (context, _) {
        final colorScheme = Theme.of(context).colorScheme;
        final networkSummary = formatNetworkSummary(
          exitNodeName: _browserWorkspace.exitNodeName,
          vpnModeEnabled: _browserWorkspace.vpnModeEnabled,
        );
        final webTabCount = _browserWorkspace.tabCount;
        return Scaffold(
          body: IndexedStack(
            index: selectedTab,
            children: [
              _buildInboxPage(controller),
              RoomPage(
                controller: controller,
                hasOpenWork: _hasOpenWork,
                palette: _themeController.palette,
                onOpenTerminal: _openTerminal,
                onCloseAgentTab: _closeRoomAgentTab,
                onOpenAppearance: _openAppearance,
                onOpenNetwork: () => unawaited(_openNetwork()),
                networkSubtitle: networkSummary,
                onSendFeedback: _openFeedback,
                onOpenRoomInfo: () => unawaited(_openRoomInfo()),
                onDisconnect: _disconnect,
                managementController: _managementController,
                onOpenNodeWeb: (node) => unawaited(_openNodeWeb(node)),
                pinnedNodes: _pinnedNodes,
                onTogglePinNode: _togglePinNode,
                clock: widget.deps.clock,
              ),
              if (selectedTab == 2)
                WebHubPage(
                  workspace: _browserWorkspace,
                  palette: _themeController.palette,
                  onOpenBrowser: () => unawaited(_openBrowser()),
                  focusAddress: _navigationCoordinator.pendingBrowserHubFocus,
                  onFocusAddressConsumed:
                      _navigationCoordinator.consumeBrowserHubFocus,
                  appBarActions: buildRoomAppBarActions(
                    context: context,
                    controller: controller,
                    hasOpenWork: _hasOpenWork,
                    onOpenAppearance: _openAppearance,
                    onOpenNetwork: () => unawaited(_openNetwork()),
                    networkSubtitle: networkSummary,
                    onSendFeedback: _openFeedback,
                    onDisconnect: _disconnect,
                    bodyOwnsInitialLoading: true,
                  ),
                )
              else
                const SizedBox.shrink(),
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
              ShellBottomNavItem(
                key: const ValueKey('nav-tab-room'),
                icon: _roomTabIcon(
                  context,
                  icon: Icons.dns_outlined,
                  urgentDotColor: roomUrgentDotColor,
                ),
                selectedIcon: _roomTabIcon(
                  context,
                  icon: Icons.dns_rounded,
                  urgentDotColor: roomUrgentDotColor,
                ),
                label: 'Room',
              ),
              ShellBottomNavItem(
                key: const ValueKey('nav-tab-web'),
                icon: Badge.count(
                  key: const ValueKey('nav-web-badge'),
                  count: webTabCount,
                  isLabelVisible: webTabCount > 0,
                  backgroundColor: colorScheme.onSurfaceVariant,
                  textColor: colorScheme.surface,
                  child: const Icon(Icons.public_outlined),
                ),
                selectedIcon: Badge.count(
                  key: const ValueKey('nav-web-badge'),
                  count: webTabCount,
                  isLabelVisible: webTabCount > 0,
                  backgroundColor: colorScheme.primary,
                  textColor: colorScheme.onPrimary,
                  child: const Icon(Icons.public_rounded),
                ),
                label: 'Web',
              ),
            ],
          ),
        );
      },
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
