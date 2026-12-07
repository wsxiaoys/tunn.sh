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
  String? _pendingTabReadsRoom;
  final Map<String, DateTime> _pendingTabReads = <String, DateTime>{};
  Future<void> _saveQueue = Future<void>.value();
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
      _clearPendingTabReads();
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
      _clearPendingTabReads();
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
    if (_pendingTabReadsRoom != null && _pendingTabReadsRoom != roomId) {
      _clearPendingTabReads();
    }
    if (_loadedForRoom != roomId) {
      final switchingRooms =
          (_loadedForRoom != null && _loadedForRoom != roomId) ||
          (_loadingForRoom != null && _loadingForRoom != roomId);
      if (switchingRooms) {
        final hadEntries = _entries.isNotEmpty;
        _entries = const <InboxEntry>[];
        _loadedForRoom = null;
        _loadingForRoom = null;
        _clearPendingTabReads();
        if (hadEntries) {
          notifyListeners();
        }
      }
      final repo = _repository;
      if (repo == null) {
        _loadedForRoom = roomId;
        _loadingForRoom = null;
        final now = _clock();
        var next = _roomController.status == RoomStatus.ready
            ? reconcileInboxWithRoom(_entries, room, now: now)
            : applyInboxHousekeeping(_entries, now: now);
        next = _applyPendingTabReads(next, roomId: roomId, now: now);
        if (_pushController == null && _pendingTabReadsRoom == roomId) {
          _clearPendingTabReads();
        }
        next = _autoReadViewedTabEntries(next, room: room, now: now);
        if (!_sameEntries(next, _entries)) {
          _entries = next;
          notifyListeners();
        }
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
    var next = _roomController.status == RoomStatus.ready
        ? reconcileInboxWithRoom(base, currentRoom, now: now)
        : applyInboxHousekeeping(base, now: now);
    next = _applyPendingTabReads(next, roomId: roomId, now: now);
    if (_pushController == null && _pendingTabReadsRoom == roomId) {
      _clearPendingTabReads();
    }
    next = _autoReadViewedTabEntries(next, room: currentRoom, now: now);
    _entries = next;
    notifyListeners();
    if (!_sameEntries(next, loaded)) {
      _enqueueSave(repo, roomId, next);
    }
    unawaited(drainDeliveredAlerts());
  }

  void _reconcile(RoomInfo room) {
    final now = _clock();
    var next = reconcileInboxWithRoom(_entries, room, now: now);
    next = _autoReadViewedTabEntries(next, room: room, now: now);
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
      if (_disposed) return;
      final currentRoom = _roomController.room;
      if (currentRoom == null || currentRoom.room != room.room) return;
      final pendingSnapshot = _pendingTabReadsRoom == currentRoom.room
          ? Map<String, DateTime>.of(_pendingTabReads)
          : const <String, DateTime>{};
      if (alerts.isEmpty) {
        _consumePendingTabReads(currentRoom.room, pendingSnapshot);
        return;
      }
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
      next = _applyPendingTabReads(
        next,
        roomId: currentRoom.room,
        now: now,
        snapshot: pendingSnapshot,
      );
      _consumePendingTabReads(currentRoom.room, pendingSnapshot);
      next = _autoReadViewedTabEntries(next, room: currentRoom, now: now);
      if (!_sameEntries(next, _entries)) {
        _apply(currentRoom.room, next);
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
  ///
  /// When initial storage load is still in flight or a push drain may run
  /// asynchronously, also records a room-scoped pending tab-read timestamp so
  /// entries hydrated shortly afterward are marked `read` atomically.
  void markTabRead({required String nodeName, required String tab}) {
    if (_disposed || nodeName.isEmpty || tab.isEmpty) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) return;
    final now = _clock();
    final nowUtc = now.toUtc();
    if (_loadedForRoom != room.room || _pushController != null) {
      if (_pendingTabReadsRoom != room.room) {
        _pendingTabReads.clear();
        _pendingTabReadsRoom = room.room;
      }
      final key = '$nodeName:$tab';
      final existing = _pendingTabReads[key];
      if (existing == null || nowUtc.isAfter(existing)) {
        _pendingTabReads[key] = nowUtc;
      }
    }
    if (_loadedForRoom != room.room) return;
    final next = markTabInboxEntriesRead(
      _entries,
      nodeName: nodeName,
      tab: tab,
      now: now,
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
    if (_disposed) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty || _loadedForRoom != room.room) {
      return;
    }
    final next = _autoReadViewedTabEntries(
      _entries,
      room: room,
      now: _clock(),
    );
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  List<InboxEntry> _autoReadViewedTabEntries(
    List<InboxEntry> entries, {
    required RoomInfo room,
    required DateTime now,
  }) {
    if (_disposed ||
        !_isTerminalActivelyViewed() ||
        _roomController.status != RoomStatus.ready ||
        room.room.isEmpty) {
      return entries;
    }
    final session = _workspaceController.activeSession;
    if (session == null || session.isSwitchingTab) {
      return entries;
    }
    final activeTabId = session.activeTab?.id;
    if (activeTabId == null || activeTabId.isEmpty) {
      return entries;
    }
    return markTabInboxEntriesRead(
      entries,
      nodeName: session.host.name,
      tab: activeTabId,
      now: now,
    );
  }

  List<InboxEntry> _applyPendingTabReads(
    List<InboxEntry> entries, {
    required String roomId,
    required DateTime now,
    Map<String, DateTime>? snapshot,
  }) {
    final pending =
        snapshot ?? (_pendingTabReadsRoom == roomId ? _pendingTabReads : null);
    if (pending == null || pending.isEmpty) return entries;
    final nowUtc = now.toUtc();
    var changed = false;
    final updated = <InboxEntry>[];
    for (final entry in entries) {
      if (entry.status == InboxItemStatus.unread) {
        final tappedAt = pending['${entry.nodeName}:${entry.tab}'];
        if (tappedAt != null) {
          final sinceTime = entry.since.isNotEmpty
              ? DateTime.tryParse(entry.since)?.toUtc()
              : null;
          final isAtOrBeforeTap =
              !entry.receivedAt.isAfter(tappedAt) ||
              (sinceTime != null && !sinceTime.isAfter(tappedAt));
          if (isAtOrBeforeTap) {
            updated.add(
              entry.copyWith(status: InboxItemStatus.read, readAt: nowUtc),
            );
            changed = true;
            continue;
          }
        }
      }
      updated.add(entry);
    }
    return changed ? List<InboxEntry>.unmodifiable(updated) : entries;
  }

  void _consumePendingTabReads(String roomId, Map<String, DateTime> applied) {
    if (applied.isEmpty || _pendingTabReadsRoom != roomId) return;
    for (final item in applied.entries) {
      final current = _pendingTabReads[item.key];
      if (current != null && !current.isAfter(item.value)) {
        _pendingTabReads.remove(item.key);
      }
    }
    if (_pendingTabReads.isEmpty) {
      _pendingTabReadsRoom = null;
    }
  }

  void _clearPendingTabReads() {
    _pendingTabReadsRoom = null;
    _pendingTabReads.clear();
  }

  void _apply(String roomId, List<InboxEntry> next) {
    _entries = next;
    notifyListeners();
    final repo = _repository;
    if (repo != null) {
      _enqueueSave(repo, roomId, next);
    }
  }

  void _enqueueSave(InboxRepository repo, String roomId, List<InboxEntry> next) {
    final snapshot = List<InboxEntry>.unmodifiable(next);
    _saveQueue = _saveQueue
        .then((_) => repo.save(roomId, snapshot))
        .catchError((Object _) {});
    unawaited(_saveQueue);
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
