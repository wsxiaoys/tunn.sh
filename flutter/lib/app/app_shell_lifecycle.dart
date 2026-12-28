part of 'app_shell.dart';

extension _AppShellLifecycle on _AppShellState {
  void _syncTerminalSnapshots() {
    final room = _roomController.room;
    if (room == null) {
      return;
    }
    _workspaceController.syncRoomNodes(room.nodes);
  }

  void _attachWorkspaceTabCloseHooks(TerminalWorkspaceController workspace) {
    workspace.setTabCloseHooks(
      onStarted: (nodeName, tabId) =>
          _roomController.markTabClosedOptimistically(nodeName, tabId),
      onRolledBack: (nodeName, tabId) =>
          _roomController.rollbackClosedTab(nodeName, tabId),
      onLastTabCloseRolledBack: _handleLastTabCloseRolledBack,
    );
  }

  String get _effectiveRelayHostKey => widget.deps.relayHostKey.isNotEmpty
      ? widget.deps.relayHostKey
      : _roomController.relay.hostKey;

  bool _hasOpenWork() =>
      _workspaceController.sessions.isNotEmpty ||
      _browserWorkspace.tabCount > 0;
}
