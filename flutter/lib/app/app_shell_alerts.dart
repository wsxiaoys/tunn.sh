part of 'app_shell.dart';

extension _AppShellAlerts on _AppShellState {
  void _dismissWatchedTargetAlert() {
    if (!_routeState.isTerminalTopmost) {
      return;
    }
    final session = _workspaceController.activeSession;
    if (session == null) return;
    final watchedTab =
        session.switchingTabId ??
        session.activeTab?.id ??
        session.effectiveActiveTabId;
    if (watchedTab != null && watchedTab.isNotEmpty) {
      _alertController.dismissTarget(session.host.name, watchedTab);
    }
  }

  bool get _shouldSuppressAllAlerts =>
      !_resumeCoordinator.isForeground ||
      _routeState.isPageOpen(AppShellPage.demo) ||
      (_routeState.isRootVisible &&
          _navigationCoordinator.inboxVisible &&
          _navigationCoordinator.selectedTab == ShellTab.inbox);

  bool _isWatchingAlertTarget(String nodeName, String tab) {
    if (!_routeState.isTerminalTopmost) {
      return false;
    }
    final session = _workspaceController.activeSession;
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
    final controller = _roomController;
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
      listenable: Listenable.merge([
        _alertController,
        _themeController.appThemeListenable,
      ]),
      builder: (context, _) {
        return Positioned(
          top: 0,
          left: 0,
          right: 0,
          child: InAppAlertBanner(
            alert: _alertController.currentAlert,
            overflowCount: _alertController.overflowCount,
            palette: _themeController.palette,
            onTapAlert: _navigationCoordinator.handleAlertTap,
            onTapOverflow: _navigationCoordinator.handleAlertOverflow,
            onDismiss: _alertController.dismiss,
          ),
        );
      },
    );
  }
}
