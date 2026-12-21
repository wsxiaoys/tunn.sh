part of 'app_shell.dart';

extension _AppShellLifecycle on _AppShellState {
  void _syncBrowserNodes() {
    final room = widget.roomController.room;
    if (room == null) {
      if (widget.roomController.status == RoomStatus.needsSetup) {
        _browserWorkspace.updateNodes(const <RoomNode>[]);
      }
      return;
    }
    _browserWorkspace.updateNodes(room.nodes);
  }

  void _syncTerminalSnapshots() {
    final room = widget.roomController.room;
    if (room == null) {
      return;
    }
    widget.workspaceController.syncRoomNodes(room.nodes);
  }

  void _attachWorkspaceTabCloseHooks(TerminalWorkspaceController workspace) {
    workspace.setTabCloseHooks(
      onStarted: (nodeName, tabId) =>
          widget.roomController.markTabClosedOptimistically(nodeName, tabId),
      onRolledBack: (nodeName, tabId) =>
          widget.roomController.rollbackClosedTab(nodeName, tabId),
      onLastTabCloseRolledBack: _handleLastTabCloseRolledBack,
    );
  }

  String get _effectiveRelayHostKey => widget.deps.relayHostKey.isNotEmpty
      ? widget.deps.relayHostKey
      : widget.roomController.relay.hostKey;

  bool _hasOpenWork() =>
      widget.workspaceController.sessions.isNotEmpty ||
      _browserWorkspace.tabCount > 0;
}
