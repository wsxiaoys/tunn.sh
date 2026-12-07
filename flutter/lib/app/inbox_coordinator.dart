import 'dart:async';

import 'package:conduit/features/push/presentation/push_controller.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/inbox_repository.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/foundation.dart';

/// Coordinates the per-room persistent Inbox: loading and saving via
/// [InboxRepository], reconciling live [RoomInfo] snapshots, draining
/// background iOS `NotificationService` alerts via [PushController],
/// auto-reading entries for actively viewed terminal tabs, and handling manual
/// read/unread actions.
class InboxCoordinator extends ChangeNotifier {
  InboxCoordinator({
    required this._roomController,
    required this._workspaceController,
    required this._isTerminalActivelyViewed,
    this._repository,
    this._pushController,
    this._clock = DateTime.now,
  });

  RoomController _roomController;
  TerminalWorkspaceController _workspaceController;
  final bool Function() _isTerminalActivelyViewed;
  InboxRepository? _repository;
  PushController? _pushController;
  DateTime Function() _clock;

  List<InboxEntry> _entries = const <InboxEntry>[];
  String? _loadedForRoom;
  String? _loadingForRoom;
  bool _drainingDeliveredAlerts = false;
  bool _disposed = false;

  /// Current per-room Inbox entries.
  List<InboxEntry> get entries => _entries;

  /// Projects [entries] against [room].
  InboxProjection project(RoomInfo room) => projectInbox(room, _entries);

  /// Current Inbox nav badge count for the active room.
  int get badgeCount {
    final room = _roomController.room;
    if (room == null) return 0;
    return projectInbox(room, _entries).badgeCount;
  }

  void update({
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    InboxRepository? repository,
    PushController? pushController,
    DateTime Function()? clock,
  }) {
    final repoChanged = _repository != repository;
    _roomController = roomController;
    _workspaceController = workspaceController;
    _repository = repository;
    _pushController = pushController;
    if (clock != null) {
      _clock = clock;
    }
    if (repoChanged) {
      _entries = const <InboxEntry>[];
      _loadedForRoom = null;
      _loadingForRoom = null;
    }
  }

  /// Synchronizes persisted entries with the current room and reconciles live
  /// agent state once the room is [RoomStatus.ready].
  void sync() {
    if (_disposed) return;
    if (_roomController.status == RoomStatus.needsSetup) {
      final hadEntries = _entries.isNotEmpty;
      _entries = const <InboxEntry>[];
      _loadedForRoom = null;
      _loadingForRoom = null;
      if (hadEntries) {
        notifyListeners();
      }
      return;
    }
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) {
      return;
    }
    final roomId = room.room;
    if (_loadedForRoom != roomId) {
      final switchingRooms =
          (_loadedForRoom != null && _loadedForRoom != roomId) ||
          (_loadingForRoom != null && _loadingForRoom != roomId);
      if (switchingRooms) {
        final hadEntries = _entries.isNotEmpty;
        _entries = const <InboxEntry>[];
        _loadedForRoom = null;
        _loadingForRoom = null;
        if (hadEntries) {
          notifyListeners();
        }
      }
      final repo = _repository;
      if (repo == null) {
        _loadedForRoom = roomId;
        _loadingForRoom = null;
        final now = _clock();
        final next = _roomController.status == RoomStatus.ready
            ? reconcileInboxWithRoom(_entries, room, now: now)
            : applyInboxHousekeeping(_entries, now: now);
        if (!_sameEntries(next, _entries)) {
          _entries = next;
          notifyListeners();
        }
        maybeAutoReadViewedTab();
        unawaited(drainDeliveredAlerts());
        return;
      }
      if (_loadingForRoom == roomId) return;
      _loadingForRoom = roomId;
      unawaited(_load(roomId, repo));
      return;
    }
    if (_roomController.status == RoomStatus.ready) {
      _reconcile(room);
    }
  }

  Future<void> _load(String roomId, InboxRepository repo) async {
    final loaded = await repo.load(roomId);
    if (_disposed) return;
    final currentRoom = _roomController.room;
    if (currentRoom == null || currentRoom.room != roomId) {
      if (_loadingForRoom == roomId) {
        _loadingForRoom = null;
      }
      return;
    }
    _loadingForRoom = null;
    _loadedForRoom = roomId;
    final mergedById = <String, InboxEntry>{
      for (final entry in loaded) entry.id: entry,
      for (final entry in _entries) entry.id: entry,
    };
    final now = _clock();
    final base = mergedById.values.toList();
    final next = _roomController.status == RoomStatus.ready
        ? reconcileInboxWithRoom(base, currentRoom, now: now)
        : applyInboxHousekeeping(base, now: now);
    if (!_sameEntries(next, loaded)) {
      unawaited(repo.save(roomId, next));
    }
    _entries = next;
    notifyListeners();
    maybeAutoReadViewedTab();
    unawaited(drainDeliveredAlerts());
  }

  void _reconcile(RoomInfo room) {
    final next = reconcileInboxWithRoom(_entries, room, now: _clock());
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  /// Drains decrypted push alerts queued by the iOS NotificationService
  /// extension and ingests matching-room alerts into the persistent Inbox.
  Future<void> drainDeliveredAlerts() async {
    final push = _pushController;
    if (_disposed || push == null || _drainingDeliveredAlerts) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty || _loadedForRoom != room.room) {
      return;
    }
    _drainingDeliveredAlerts = true;
    try {
      final alerts = await push.drainDeliveredAlerts();
      if (_disposed || alerts.isEmpty) return;
      final currentRoom = _roomController.room;
      if (currentRoom == null || currentRoom.room != room.room) return;
      final now = _clock();
      var next = ingestDeliveredPushAlerts(
        _entries,
        alerts,
        roomId: currentRoom.room,
        now: now,
      );
      if (_roomController.status == RoomStatus.ready) {
        next = reconcileInboxWithRoom(next, currentRoom, now: now);
      }
      if (!_sameEntries(next, _entries)) {
        _apply(currentRoom.room, next);
        maybeAutoReadViewedTab();
      }
    } finally {
      _drainingDeliveredAlerts = false;
    }
  }

  /// Marks [item] as `read` when [InboxProjectionItem.canMarkRead] is true.
  void markRead(InboxProjectionItem item) {
    if (_disposed || !item.canMarkRead) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) return;
    final next = markInboxEntryRead(_entries, item.entry.id, now: _clock());
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  /// Marks [item] as `read` when opened in the terminal (including live
  /// `blocked` items, so they auto-clear cleanly once the watcher delivers
  /// `working` even if the user navigates back first).
  void markOpened(InboxProjectionItem item) {
    if (_disposed) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) return;
    final next = markInboxEntryRead(_entries, item.entry.id, now: _clock());
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  /// Marks all `unread` entries for `(nodeName, tab)` as `read`.
  void markTabRead({required String nodeName, required String tab}) {
    if (_disposed || nodeName.isEmpty || tab.isEmpty) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) return;
    final next = markTabInboxEntriesRead(
      _entries,
      nodeName: nodeName,
      tab: tab,
      now: _clock(),
    );
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  /// Marks [item] as `unread`.
  void markUnread(InboxProjectionItem item) {
    if (_disposed) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) return;
    final next = markInboxEntryUnread(_entries, item.entry.id);
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  /// Marks all `unread` entries except live `blocked` alerts as `read`.
  void markAllRead() {
    if (_disposed) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) return;
    final projection = projectInbox(room, _entries);
    final liveBlockedIds = <String>{
      for (final item in projection.unreadItems)
        if (item.isLiveBlocked) item.entry.id,
    };
    final next = markAllInboxRead(
      _entries,
      now: _clock(),
      skipIds: liveBlockedIds,
    );
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  /// Auto-marks `unread` Inbox entries for `(node, tab)` as `read` when the
  /// user is actively viewing that tab in the terminal.
  void maybeAutoReadViewedTab() {
    if (_disposed || !_isTerminalActivelyViewed()) {
      return;
    }
    final room = _roomController.room;
    if (room == null ||
        room.room.isEmpty ||
        _roomController.status != RoomStatus.ready ||
        _loadedForRoom != room.room) {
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
    final next = markTabInboxEntriesRead(
      _entries,
      nodeName: session.host.name,
      tab: activeTabId,
      now: _clock(),
    );
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  void _apply(String roomId, List<InboxEntry> next) {
    _entries = next;
    notifyListeners();
    final repo = _repository;
    if (repo != null) {
      unawaited(repo.save(roomId, next));
    }
  }

  static bool _sameEntries(List<InboxEntry> a, List<InboxEntry> b) {
    if (a.length != b.length) return false;
    for (var i = 0; i < a.length; i++) {
      if (a[i] != b[i]) return false;
    }
    return true;
  }

  @override
  void dispose() {
    _disposed = true;
    super.dispose();
  }
}
