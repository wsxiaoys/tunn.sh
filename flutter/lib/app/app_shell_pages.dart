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
    return LayoutBuilder(
      builder: (context, constraints) {
        final layoutClass = resolveShellLayoutClass(
          Size(constraints.maxWidth, constraints.maxHeight),
          defaultTargetPlatform,
        );
        final previous = _lastBuiltLayoutClass;
        _lastBuiltLayoutClass = layoutClass;
        _layoutClass = layoutClass;
        if (previous != layoutClass) {
          if (previous != null) {
            // Overlay openness is transient and never survives a layout change.
            _overlaySidebarOpen = false;
            _focusBeforeOverlay = null;
            _scheduleLayoutReconcile();
          }
          // The outer shell (shortcut layer, etc.) is built before this
          // LayoutBuilder runs; schedule one rebuild so it sees the new class.
          WidgetsBinding.instance.addPostFrameCallback((_) {
            if (mounted && _layoutClass == layoutClass) {
              // ignore: invalid_use_of_protected_member
              setState(() {});
            }
          });
        }
        if (layoutClass == ShellLayoutClass.compact) {
          return _buildCompactShell(controller, selectedTab, inboxCount);
        }
        return _buildWorkspaceShell(
          controller,
          layoutClass,
          constraints.maxWidth,
          inboxCount,
        );
      },
    );
  }

  Widget _buildCompactShell(
    RoomController controller,
    int selectedTab,
    int inboxCount,
  ) {
    return Scaffold(
      key: const ValueKey('shell-layout-compact'),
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

  Widget _buildWorkspaceShell(
    RoomController controller,
    ShellLayoutClass layoutClass,
    double availableWidth,
    int inboxCount,
  ) {
    final theme = Theme.of(context);
    final dividerColor = theme.dividerColor;
    final accentColor = theme.colorScheme.primary;
    final brightness = theme.brightness;
    final palette = widget.themeController.palette;
    final active = widget.workspaceController.activeSession;
    final hasVisibleTerminal =
        active != null && !active.lastTabClosed && !_terminalPageOpen;
    final isOverlay =
        layoutClass == ShellLayoutClass.tabletOverlay && hasVisibleTerminal;
    final inlineSidebar = isOverlay ? false : _sidebarVisible;
    // A 56dp slim rail (node switching, Inbox, search and appearance one tap
    // away) instead of an empty edge: on a docked iPad while the sidebar is
    // collapsed, and in portrait overlay whenever a terminal is visible. The
    // overlay sidebar slides over the rail, which stays put behind it so
    // opening it never shifts the terminal.
    final showRail =
        isOverlay ||
        (layoutClass == ShellLayoutClass.tabletDocked && !inlineSidebar);
    final showWorkspaceNavCluster = !inlineSidebar && !showRail;
    final hasBlockedAgent = roomHasBlockedAgent(controller.room);
    final overlayWidth = math.min(
      _AppShellState._tabletOverlaySidebarMaxWidth,
      availableWidth * 0.85,
    );

    final workspaceNav = WorkspaceNavCluster(
      onToggleSidebar: _toggleSidebarForLayout,
      onOpenInbox: () {
        _closeOverlaySidebar();
        unawaited(_openInboxDrawer(controller));
      },
      inboxCount: inboxCount,
      hasBlockedAgent: hasBlockedAgent,
      sidebarVisible: inlineSidebar,
      palette: palette,
      brightness: brightness,
      dimension: 44,
    );

    Widget buildSidebar() {
      return ListenableBuilder(
        listenable: Listenable.merge([
          _browserWorkspace.tabState,
          widget.workspaceController,
        ]),
        builder: (context, _) {
          return WideWorkspaceSidebar(
            controller: controller,
            hasOpenWork: _hasOpenWork,
            palette: palette,
            inboxCount: inboxCount,
            activeSession: widget.workspaceController.activeSession,
            workspaceController: widget.workspaceController,
            onToggleSidebar: isOverlay ? _closeOverlaySidebar : _toggleSidebar,
            onDismissRequested: isOverlay ? _closeOverlaySidebar : null,
            presentedAsOverlay: isOverlay,
            toggleKey: isOverlay
                ? const ValueKey('wide-sidebar-overlay-toggle')
                : const ValueKey('wide-sidebar-toggle'),
            onQuickSwitch: () {
              _closeOverlaySidebar();
              unawaited(_openQuickSwitcher());
            },
            onOpenInbox: () {
              _closeOverlaySidebar();
              unawaited(_openInboxDrawer(controller));
            },
            onOpenTerminal: (node, tabId) {
              _closeOverlaySidebar();
              unawaited(_openTerminal(node, initialTabId: tabId));
            },
            onNewTab: _handleShortcutNewTab,
            onNewTabForNode: _handleSidebarNewTabForNode,
            onOpenAppearance: () {
              _closeOverlaySidebar();
              unawaited(_openAppearance());
            },
            onSendFeedback: () {
              _closeOverlaySidebar();
              _openFeedback();
            },
            onOpenRoomInfo: () {
              _closeOverlaySidebar();
              unawaited(_openRoomInfo());
            },
            onOpenNetwork: () {
              _closeOverlaySidebar();
              unawaited(_openNetwork());
            },
            networkSubtitle: formatNetworkSummary(
              exitNodeName: _browserWorkspace.exitNodeName,
              vpnModeEnabled: _browserWorkspace.vpnModeEnabled,
            ),
            onDisconnect: () {
              _closeOverlaySidebar();
              unawaited(_disconnect());
            },
            activeWebTabCount: _browserWorkspace.tabCount,
            onOpenWebHub: () {
              _closeOverlaySidebar();
              unawaited(_openWebHub());
            },
            clock: widget.deps.clock,
          );
        },
      );
    }

    Widget buildRail() {
      return ListenableBuilder(
        listenable: Listenable.merge([
          controller,
          widget.workspaceController,
          _browserWorkspace.tabState,
        ]),
        builder: (context, _) => WideSidebarRail(
          controller: controller,
          palette: palette,
          brightness: brightness,
          inboxCount: inboxCount,
          hasBlockedAgent: hasBlockedAgent,
          activeSession: widget.workspaceController.activeSession,
          onToggleSidebar: _toggleSidebarForLayout,
          onOpenInbox: () {
            _closeOverlaySidebar();
            unawaited(_openInboxDrawer(controller));
          },
          onOpenQuickSwitch: () {
            _closeOverlaySidebar();
            unawaited(_openQuickSwitcher());
          },
          onOpenAppearance: () {
            _closeOverlaySidebar();
            unawaited(_openAppearance());
          },
          onOpenTerminal: (node, tabId) {
            _closeOverlaySidebar();
            unawaited(_openTerminal(node, initialTabId: tabId));
          },
          onToggleTheme: () => unawaited(
            widget.themeController.setThemeMode(
              brightness == Brightness.dark ? ThemeMode.light : ThemeMode.dark,
            ),
          ),
        ),
      );
    }

    final Widget content;
    if (hasVisibleTerminal) {
      final activeOnlineNode = _onlineNodeOf(controller, active);
      content = _buildTerminalPage(
        key: _embeddedTerminalKey,
        embedded: true,
        onCloseEmbedded: _closeEmbeddedTerminal,
        embeddedWorkspaceNav: showWorkspaceNavCluster ? workspaceNav : null,
        onRevealTabInSidebar: _revealActiveTabInSidebar,
        onOpenNodeWeb: activeOnlineNode == null
            ? null
            : () => unawaited(_openNodeWeb(activeOnlineNode)),
      );
    } else {
      content = WideEmptyWorkspace(
        palette: palette,
        onQuickSwitch: () => unawaited(_openQuickSwitcher()),
        onOpenAppearance: () => unawaited(_openAppearance()),
        onRefresh: () => unawaited(controller.refresh()),
        workspaceNav: showWorkspaceNavCluster ? workspaceNav : null,
        showShortcutHints: _hardwareKeyboardSeen,
      );
    }

    return Scaffold(
      // The embedded TerminalPage owns the soft-keyboard inset (keyboard
      // bar, dismiss control, locked PTY rows); letting this shell Scaffold
      // also shrink would strip viewInsets from the body so the embedded
      // page would never see the keyboard.
      resizeToAvoidBottomInset: false,
      body: Stack(
        children: [
          Row(
            children: [
              if (inlineSidebar)
                SizedBox(
                  key: const ValueKey('wide-sidebar-pane'),
                  width: _sidebarWidth,
                  child: buildSidebar(),
                )
              else if (showRail)
                SizedBox(
                  key: const ValueKey('wide-sidebar-rail-pane'),
                  width: WideSidebarRail.width,
                  child: buildRail(),
                ),
              Expanded(
                key: const ValueKey('shell-workspace-content'),
                child: content,
              ),
            ],
          ),
          if (inlineSidebar)
            Positioned(
              left: _sidebarWidth - 8,
              top: 0,
              bottom: 0,
              width: 16,
              child: _WideSidebarResizeHandle(
                key: const ValueKey('wide-sidebar-resize-handle'),
                accentColor: accentColor,
                dividerColor: dividerColor,
                onDragDelta: _adjustSidebarWidth,
                onReset: _resetSidebarWidth,
              ),
            ),
          if (isOverlay)
            Positioned.fill(
              child: TabletSidebarOverlay(
                open: _overlaySidebarOpen,
                width: overlayWidth,
                onClose: _closeOverlaySidebar,
                child: buildSidebar(),
              ),
            ),
          if (isOverlay && !_overlaySidebarOpen)
            Positioned(
              left: 0,
              top: 0,
              bottom: 0,
              width: 16,
              child: TabletSidebarEdgeSwipe(onOpen: _openOverlaySidebar),
            ),
          SizedBox.shrink(key: ValueKey('shell-layout-${layoutClass.name}')),
        ],
      ),
    );
  }

  /// The online room node hosting [session], or null when the node is offline,
  /// sleeping or no longer in the room. The shell rebuilds on room changes, so
  /// the header's web action follows the node's live status.
  RoomNode? _onlineNodeOf(
    RoomController controller,
    TerminalSessionController session,
  ) {
    for (final node in controller.room?.nodes ?? const <RoomNode>[]) {
      if (node.online && controller.hostFor(node).id == session.host.id) {
        return node;
      }
    }
    return null;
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

class _WideSidebarResizeHandle extends StatefulWidget {
  const _WideSidebarResizeHandle({
    required this.accentColor,
    required this.dividerColor,
    required this.onDragDelta,
    required this.onReset,
    super.key,
  });

  final Color accentColor;
  final Color dividerColor;
  final ValueChanged<double> onDragDelta;
  final VoidCallback onReset;

  @override
  State<_WideSidebarResizeHandle> createState() =>
      _WideSidebarResizeHandleState();
}

class _WideSidebarResizeHandleState extends State<_WideSidebarResizeHandle> {
  bool _hovered = false;
  bool _dragging = false;

  @override
  Widget build(BuildContext context) {
    final active = _hovered || _dragging;
    return MouseRegion(
      cursor: SystemMouseCursors.resizeColumn,
      onEnter: (_) => setState(() => _hovered = true),
      onExit: (_) => setState(() => _hovered = false),
      child: GestureDetector(
        behavior: HitTestBehavior.translucent,
        dragStartBehavior: DragStartBehavior.down,
        onDoubleTap: widget.onReset,
        onHorizontalDragStart: (_) => setState(() => _dragging = true),
        onHorizontalDragUpdate: (details) =>
            widget.onDragDelta(details.delta.dx),
        onHorizontalDragEnd: (_) => setState(() => _dragging = false),
        onHorizontalDragCancel: () => setState(() => _dragging = false),
        child: SizedBox(
          width: 8,
          child: Center(
            child: AnimatedContainer(
              duration: const Duration(milliseconds: 120),
              width: active ? 2 : 1,
              color: active
                  ? widget.accentColor.withValues(alpha: 0.72)
                  : widget.dividerColor.withValues(alpha: 0.45),
            ),
          ),
        ),
      ),
    );
  }
}
