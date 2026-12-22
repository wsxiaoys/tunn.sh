part of 'app_shell.dart';

extension _AppShellAlerts on _AppShellState {
  bool get _hasVisibleEmbeddedTerminal {
    if (!_embedsTerminal || _terminalPageOpen) return false;
    final session = widget.workspaceController.activeSession;
    return session != null && !session.lastTabClosed;
  }

  bool get _isViewingTerminal =>
      !_inboxDrawerOpen && (_terminalPageOpen || _hasVisibleEmbeddedTerminal);

  void _dismissWatchedTargetAlert() {
    if (!_isViewingTerminal || _browserPageOpen || _roomInfoPageOpen) {
      return;
    }
    final session = widget.workspaceController.activeSession;
    if (session == null) return;
    final watchedTab =
        session.switchingTabId ??
        session.activeTab?.id ??
        session.effectiveActiveTabId;
    if (watchedTab != null && watchedTab.isNotEmpty) {
      _alertController.dismissTarget(session.host.name, watchedTab);
    }
  }

  bool get _isRoomPageVisible =>
      !_isViewingTerminal &&
      !_browserPageOpen &&
      !_demoPageOpen &&
      !_roomInfoPageOpen;

  bool get _shouldSuppressAllAlerts =>
      !_resumeCoordinator.isForeground ||
      _demoPageOpen ||
      _inboxDrawerOpen ||
      (!_embedsTerminal &&
          _isRoomPageVisible &&
          _navigationCoordinator.selectedTab == 0);

  bool _isWatchingAlertTarget(String nodeName, String tab) {
    if (!_isViewingTerminal || _browserPageOpen || _roomInfoPageOpen) {
      return false;
    }
    final session = widget.workspaceController.activeSession;
    if (session == null || session.host.name != nodeName) {
      return false;
    }
    final switching = session.switchingTabId;
    if (switching != null) {
      return switching == tab;
    }
    return session.activeTab?.id == tab || session.effectiveActiveTabId == tab;
  }

  void _syncInAppAlerts() {
    final controller = widget.roomController;
    _alertController.ingestSnapshot(
      status: controller.status,
      room: controller.room,
      suspended: !_resumeCoordinator.isForeground,
      suppressAll: _shouldSuppressAllAlerts,
      isWatchingTarget: _isWatchingAlertTarget,
    );
  }

  void _mountAlertOverlay() {
    if (_alertOverlayEntry != null || !mounted) return;
    final overlay = Overlay.maybeOf(context, rootOverlay: true);
    if (overlay == null) return;
    final entry = OverlayEntry(builder: _buildAlertOverlay);
    _alertOverlayEntry = entry;
    overlay.insert(entry);
  }

  Widget _buildAlertOverlay(BuildContext overlayContext) {
    return ListenableBuilder(
      listenable: Listenable.merge([_alertController, widget.themeController]),
      builder: (context, _) {
        return Positioned(
          top: 0,
          left: 0,
          right: 0,
          child: InAppAlertBanner(
            alert: _alertController.currentAlert,
            overflowCount: _alertController.overflowCount,
            palette: widget.themeController.palette,
            onTapAlert: _navigationCoordinator.handleAlertTap,
            onTapOverflow: _navigationCoordinator.handleAlertOverflow,
            onDismiss: _alertController.dismiss,
          ),
        );
      },
    );
  }
}
