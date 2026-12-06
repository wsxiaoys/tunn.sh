import 'dart:async';

import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/inbox_ack_repository.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/foundation.dart';

/// Coordinates per-room Inbox acknowledgements: loading from persistence,
/// garbage-collecting stale entries against live room snapshots, manual
/// acknowledgement, and auto-acknowledging `done` agents while the user is
/// actively viewing their terminal tab.
class InboxAckCoordinator extends ChangeNotifier {
  InboxAckCoordinator({
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    required bool Function() isTerminalActivelyViewed,
    InboxAckRepository? repository,
  }) : _roomController = roomController,
       _workspaceController = workspaceController,
       _isTerminalActivelyViewed = isTerminalActivelyViewed,
       _repository = repository;

  RoomController _roomController;
  TerminalWorkspaceController _workspaceController;
  final bool Function() _isTerminalActivelyViewed;
  InboxAckRepository? _repository;

  Map<String, String> _ackedSince = const <String, String>{};
  String? _acksLoadedForRoom;
  String? _acksLoadingForRoom;
  bool _disposed = false;

  /// Current per-room ack map (`"${node}:${tab}" -> since`).
  Map<String, String> get ackedSince => _ackedSince;

  void update({
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    InboxAckRepository? repository,
  }) {
    _roomController = roomController;
    _workspaceController = workspaceController;
    _repository = repository;
  }

  /// Synchronizes loaded acks with the current room and prunes stale entries
  /// once the room is [RoomStatus.ready].
  void sync() {
    if (_disposed) return;
    if (_roomController.status == RoomStatus.needsSetup) {
      final hadAcks = _ackedSince.isNotEmpty;
      _ackedSince = const <String, String>{};
      _acksLoadedForRoom = null;
      _acksLoadingForRoom = null;
      if (hadAcks) {
        notifyListeners();
      }
      return;
    }
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) {
      return;
    }
    final roomId = room.room;
    if (_acksLoadedForRoom != roomId) {
      final repo = _repository;
      if (repo == null) {
        _acksLoadedForRoom = roomId;
        _acksLoadingForRoom = null;
        if (_roomController.status == RoomStatus.ready) {
          _gc(room);
        }
        maybeAutoAckViewedDoneTab();
        return;
      }
      if (_acksLoadingForRoom == roomId) return;
      _acksLoadingForRoom = roomId;
      unawaited(_load(roomId, repo));
      return;
    }
    if (_roomController.status == RoomStatus.ready) {
      _gc(room);
    }
  }

  Future<void> _load(String roomId, InboxAckRepository repo) async {
    final loaded = await repo.load(roomId);
    if (_disposed) return;
    final currentRoom = _roomController.room;
    if (currentRoom == null || currentRoom.room != roomId) return;
    _acksLoadingForRoom = null;
    _acksLoadedForRoom = roomId;
    var next = Map<String, String>.from(loaded)..addAll(_ackedSince);
    if (_roomController.status == RoomStatus.ready) {
      final pruned = pruneAckedSince(currentRoom, next);
      if (pruned.length != next.length || next.length != loaded.length) {
        next = pruned;
        unawaited(repo.save(roomId, pruned));
      }
    }
    _ackedSince = next;
    notifyListeners();
    maybeAutoAckViewedDoneTab();
  }

  void _gc(RoomInfo room) {
    if (_ackedSince.isEmpty) return;
    final pruned = pruneAckedSince(room, _ackedSince);
    if (pruned.length == _ackedSince.length) return;
    _ackedSince = pruned;
    final repo = _repository;
    if (repo != null) {
      unawaited(repo.save(room.room, pruned));
    }
    notifyListeners();
  }

  /// Manually acknowledges [item] for its current `since` timestamp.
  void ack(InboxItem item) {
    if (_disposed) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) return;
    final updated = Map<String, String>.from(_ackedSince)
      ..[item.ackKey] = item.agent.since;
    _ackedSince = updated;
    notifyListeners();
    final repo = _repository;
    if (repo != null) {
      unawaited(repo.save(room.room, updated));
    }
  }

  /// Auto-acks a `done` agent in the Inbox when the user is actively viewing
  /// its `(node, tab)` in the terminal. Never auto-acks `error` or `blocked`.
  void maybeAutoAckViewedDoneTab() {
    if (_disposed || !_isTerminalActivelyViewed()) {
      return;
    }
    final room = _roomController.room;
    if (room == null ||
        room.room.isEmpty ||
        _roomController.status != RoomStatus.ready ||
        _acksLoadedForRoom != room.room) {
      return;
    }
    final session = _workspaceController.activeSession;
    if (session == null || session.isSwitchingTab) {
      return;
    }
    final activeTabId = session.activeTab?.id;
    if (activeTabId == null || activeTabId.isEmpty) {
      return;
    }
    final nodeName = session.host.name;

    for (final node in room.nodes) {
      if (!node.online || node.name != nodeName) continue;
      for (final agent in node.agents) {
        if (agent.tab != activeTabId) continue;
        if (agent.state != AgentState.done) return;
        final ackKey = inboxAckKey(node.name, agent.tab);
        if (_ackedSince[ackKey] == agent.since) return;
        final updated = Map<String, String>.from(_ackedSince)
          ..[ackKey] = agent.since;
        _ackedSince = updated;
        notifyListeners();
        final repo = _repository;
        if (repo != null) {
          unawaited(repo.save(room.room, updated));
        }
        return;
      }
    }
  }

  @override
  void dispose() {
    _disposed = true;
    super.dispose();
  }
}
