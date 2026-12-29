import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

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
  }) {
    _subscribeToPushDismiss();
  }

  RoomController _roomController;
  TerminalWorkspaceController _workspaceController;
  final bool Function() _isTerminalActivelyViewed;
  InboxRepository? _repository;
  PushController? _pushController;
  DateTime Function() _clock;

  StreamSubscription<PushAlertDismissEvent>? _dismissSub;
  StreamSubscription<void>? _deliveredAlertSub;
  List<InboxEntry> _entries = const <InboxEntry>[];
  RoomInfo? _cachedProjectionRoom;
  List<InboxEntry>? _cachedProjectionEntries;
  InboxProjection? _cachedProjection;
  String? _loadedForRoom;
  String? _loadingForRoom;
  String? _pendingTabReadsRoom;
  final Map<String, DateTime> _pendingTabReads = <String, DateTime>{};
  String? _pendingDismissedAlertsRoom;
  final Set<DismissedAlertTarget> _pendingDismissedAlerts =
      <DismissedAlertTarget>{};
  Future<void> _saveQueue = Future<void>.value();
  bool _drainingDeliveredAlerts = false;
  bool _drainAgain = false;
  int? _staleSnapshotVersion;
  bool _disposed = false;

  /// Marks the currently held [RoomController.room] snapshot as stale (e.g.
  /// when the app enters the background or locks) so drained push alerts are
  /// not reconciled against a pre-background room snapshot before a fresh live
  /// [RoomInfo] arrives.
  void markRoomSnapshotStale() {
    if (_disposed) return;
    _staleSnapshotVersion = _roomController.liveSnapshotVersion;
  }

  bool get _isRoomSnapshotStale {
    final staleVersion = _staleSnapshotVersion;
    if (staleVersion == null) return false;
    if (_roomController.liveSnapshotVersion != staleVersion) {
      _staleSnapshotVersion = null;
      return false;
    }
    return true;
  }

  bool get _canReconcileLiveRoom =>
      _roomController.status == RoomStatus.ready && !_isRoomSnapshotStale;

  /// Current per-room Inbox entries.
  List<InboxEntry> get entries => _entries;

  /// Projects [entries] against [room], memoized by the `(room, entries)`
  /// snapshot pair so nav badge reads and [InboxPage] builds share a single
  /// computation until either changes.
  InboxProjection project(RoomInfo room) {
    final cached = _cachedProjection;
    if (cached != null &&
        identical(_cachedProjectionRoom, room) &&
        identical(_cachedProjectionEntries, _entries)) {
      return cached;
    }
    final projection = projectInbox(room, _entries);
    _cachedProjectionRoom = room;
    _cachedProjectionEntries = _entries;
    _cachedProjection = projection;
    return projection;
  }

  /// Current Inbox nav badge count for the active room.
  int get badgeCount {
    final room = _roomController.room;
    if (room == null) return 0;
    return project(room).badgeCount;
  }

  void update({
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    InboxRepository? repository,
    PushController? pushController,
    DateTime Function()? clock,
  }) {
    final roomControllerChanged = !identical(_roomController, roomController);
    final repoChanged = _repository != repository;
    final pushChanged = _pushController != pushController;
    _roomController = roomController;
    _workspaceController = workspaceController;
    _repository = repository;
    _pushController = pushController;
    if (roomControllerChanged) {
      _staleSnapshotVersion = null;
    }
    if (pushChanged) {
      _subscribeToPushDismiss();
    }
    if (clock != null) {
      _clock = clock;
    }
    if (repoChanged) {
      _setEntries(const <InboxEntry>[]);
      _loadedForRoom = null;
      _loadingForRoom = null;
      _drainAgain = false;
      _clearPendingTabReads();
      _clearPendingDismissedAlertIds();
    }
  }

  /// Synchronizes persisted entries with the current room and reconciles live
  /// agent state once the room is [RoomStatus.ready].
  void sync() {
    if (_disposed) return;
    if (_roomController.status == RoomStatus.needsSetup) {
      final hadEntries = _entries.isNotEmpty;
      _setEntries(const <InboxEntry>[]);
      _loadedForRoom = null;
      _loadingForRoom = null;
      _drainAgain = false;
      _staleSnapshotVersion = null;
      _clearPendingTabReads();
      _clearPendingDismissedAlertIds();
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
    if (_pendingDismissedAlertsRoom != null &&
        _pendingDismissedAlertsRoom != roomId) {
      _clearPendingDismissedAlertIds();
    }
    if (_loadedForRoom != roomId) {
      final switchingRooms =
          (_loadedForRoom != null && _loadedForRoom != roomId) ||
          (_loadingForRoom != null && _loadingForRoom != roomId);
      if (switchingRooms) {
        final hadEntries = _entries.isNotEmpty;
        _setEntries(const <InboxEntry>[]);
        _loadedForRoom = null;
        _loadingForRoom = null;
        _drainAgain = false;
        _staleSnapshotVersion = null;
        _clearPendingTabReads();
        _clearPendingDismissedAlertIds();
        if (hadEntries) {
          notifyListeners();
        }
      }
      final repo = _repository;
      if (repo == null) {
        _completeHydration(
          roomId: roomId,
          room: room,
          base: _entries,
          baseline: _entries,
          alwaysNotify: false,
        );
        return;
      }
      if (_loadingForRoom == roomId) return;
      _loadingForRoom = roomId;
      unawaited(_load(roomId, repo));
      return;
    }
    if (_canReconcileLiveRoom) {
      _reconcile(room);
    }
  }

  Future<void> _load(String roomId, InboxRepository repo) async {
    try {
      await _saveQueue.catchError((Object _) {});
      if (_disposed) return;
      final roomBeforeLoad = _roomController.room;
      if (roomBeforeLoad == null || roomBeforeLoad.room != roomId) {
        return;
      }
      final loaded = await repo.load(roomId);
      if (_disposed) return;
      final currentRoom = _roomController.room;
      if (currentRoom == null || currentRoom.room != roomId) {
        return;
      }
      final mergedById = <String, InboxEntry>{
        for (final entry in loaded) entry.id: entry,
        for (final entry in _entries) entry.id: entry,
      };
      _completeHydration(
        roomId: roomId,
        room: currentRoom,
        base: mergedById.values.toList(),
        baseline: loaded,
        alwaysNotify: true,
        saveRepo: repo,
      );
    } catch (_) {
      // Best-effort load; leaving _loadedForRoom unset allows the next sync()
      // to retry instead of permanently wedging _loadingForRoom.
    } finally {
      if (_loadingForRoom == roomId) {
        _loadingForRoom = null;
      }
    }
  }

  void _completeHydration({
    required String roomId,
    required RoomInfo room,
    required List<InboxEntry> base,
    required List<InboxEntry> baseline,
    required bool alwaysNotify,
    InboxRepository? saveRepo,
  }) {
    _loadingForRoom = null;
    _loadedForRoom = roomId;
    final now = _clock();
    final baselineIds = <String>{for (final entry in baseline) entry.id};
    var next = _canReconcileLiveRoom
        ? reconcileInboxWithRoom(base, room, now: now)
        : applyInboxHousekeeping(base, now: now);
    final newlyHydratedIds = <String>{
      for (final entry in next)
        if (!baselineIds.contains(entry.id)) entry.id,
    };
    next = _applyPendingTabReads(
      next,
      roomId: roomId,
      now: now,
      unconditionalIds: newlyHydratedIds,
    );
    next = _applyPendingDismissedAlertIds(
      next,
      roomId: roomId,
      now: now,
    );
    if (_pushController == null && _pendingTabReadsRoom == roomId) {
      _clearPendingTabReads();
    }
    if (_pushController == null && _pendingDismissedAlertsRoom == roomId) {
      _clearPendingDismissedAlertIds();
    }
    next = _autoReadViewedTabEntries(next, room: room, now: now);
    final changedFromBaseline = !_sameEntries(next, baseline);
    if (alwaysNotify || changedFromBaseline) {
      _setEntries(next);
      notifyListeners();
    }
    if (saveRepo != null && changedFromBaseline) {
      _enqueueSave(saveRepo, roomId, next);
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
    if (_disposed || push == null) return;
    final initialRoom = _roomController.room;
    if (initialRoom == null ||
        initialRoom.room.isEmpty ||
        _loadedForRoom != initialRoom.room) {
      return;
    }
    if (_drainingDeliveredAlerts) {
      _drainAgain = true;
      return;
    }
    _drainingDeliveredAlerts = true;
    try {
      do {
        _drainAgain = false;
        final activePush = _pushController;
        final room = _roomController.room;
        if (_disposed ||
            activePush == null ||
            room == null ||
            room.room.isEmpty ||
            _loadedForRoom != room.room) {
          break;
        }
        final roomId = room.room;
        final alerts = await activePush.drainDeliveredAlerts();
        if (_disposed) break;
        final dismissed = await activePush.drainDismissedAlerts();
        if (_disposed) break;
        final currentRoom = _roomController.room;
        if (currentRoom == null ||
            currentRoom.room != roomId ||
            _loadedForRoom != roomId) {
          break;
        }
        final pendingSnapshot = _pendingTabReadsRoom == roomId
            ? Map<String, DateTime>.of(_pendingTabReads)
            : const <String, DateTime>{};
        final pendingDismissSnapshot = _pendingDismissedAlertsRoom == roomId
            ? Set<DismissedAlertTarget>.of(_pendingDismissedAlerts)
            : const <DismissedAlertTarget>{};
        final dismissedTargets = <DismissedAlertTarget>{
          ...pendingDismissSnapshot,
          for (final event in dismissed)
            if (event.room == roomId && event.id.isNotEmpty)
              (id: event.id, node: event.node),
        };
        final filteredAlerts = dismissedTargets.isEmpty
            ? alerts
            : alerts
                  .where(
                    (alert) => !dismissedTargets.any(
                      (target) =>
                          target.id == alert.id &&
                          (target.node.isEmpty || target.node == alert.node),
                    ),
                  )
                  .toList(growable: false);
        if (filteredAlerts.isEmpty && dismissedTargets.isEmpty) {
          if (!_drainAgain) {
            _consumePendingTabReads(roomId, pendingSnapshot);
            _consumePendingDismissedAlertIds(roomId, pendingDismissSnapshot);
          }
          continue;
        }
        final now = _clock();
        var next = _entries;
        if (filteredAlerts.isNotEmpty) {
          final existingIds = <String>{for (final entry in next) entry.id};
          final idsWithoutLocalReceivedAt = <String>{};
          for (final alert in filteredAlerts) {
            if (alert.room != roomId || alert.receivedAt != null) {
              continue;
            }
            final state = AgentState.fromWire(alert.state);
            if (state == null || !isInboxAlertState(state)) continue;
            idsWithoutLocalReceivedAt.add(
              inboxEntryId(
                nodeName: alert.node,
                tab: alert.tab,
                state: state,
                since: alert.since.trim(),
                pushEnvelopeId: alert.id,
              ),
            );
          }
          next = ingestDeliveredPushAlerts(
            next,
            filteredAlerts,
            roomId: roomId,
            now: now,
          );
          if (_canReconcileLiveRoom) {
            next = reconcileInboxWithRoom(next, currentRoom, now: now);
          }
          final newlyIngestedIds = <String>{
            for (final entry in next)
              if (!existingIds.contains(entry.id)) entry.id,
          };
          next = _applyPendingTabReads(
            next,
            roomId: roomId,
            now: now,
            snapshot: pendingSnapshot,
            eligibleIds: newlyIngestedIds,
            idsWithoutLocalReceivedAt: idsWithoutLocalReceivedAt,
          );
        }
        if (dismissedTargets.isNotEmpty) {
          next = dismissInboxAlerts(
            next,
            roomId: roomId,
            dismissed: dismissedTargets,
            now: now,
          );
        }
        if (!_drainAgain) {
          _consumePendingTabReads(roomId, pendingSnapshot);
          _consumePendingDismissedAlertIds(roomId, pendingDismissSnapshot);
        }
        next = _autoReadViewedTabEntries(next, room: currentRoom, now: now);
        if (!_sameEntries(next, _entries)) {
          _apply(roomId, next);
        }
      } while (_drainAgain && !_disposed);
    } finally {
      _drainingDeliveredAlerts = false;
      _drainAgain = false;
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
    if (_pendingTabReadsRoom == room.room) {
      _pendingTabReads.remove('${item.entry.nodeName}:${item.entry.tab}');
      if (_pendingTabReads.isEmpty) {
        _pendingTabReadsRoom = null;
      }
    }
    if (_pendingDismissedAlertsRoom == room.room) {
      _pendingDismissedAlerts.removeWhere(
        (target) => inboxEntryMatchesAlertId(
          item.entry,
          roomId: room.room,
          alertId: target.id,
          nodeName: target.node,
        ),
      );
      if (_pendingDismissedAlerts.isEmpty) {
        _pendingDismissedAlertsRoom = null;
      }
    }
    final next = markInboxEntryUnread(_entries, item.entry.id);
    if (_sameEntries(next, _entries)) return;
    _apply(room.room, next);
  }

  /// Marks all `unread` entries except live `blocked` alerts as `read`.
  void markAllRead() {
    if (_disposed) return;
    final room = _roomController.room;
    if (room == null || room.room.isEmpty) return;
    final projection = project(room);
    final liveBlockedIds = <String>{
      for (final item in projection.needsAttentionItems)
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
    Set<String>? eligibleIds,
    Set<String> unconditionalIds = const <String>{},
    Set<String> idsWithoutLocalReceivedAt = const <String>{},
  }) {
    final pending =
        snapshot ?? (_pendingTabReadsRoom == roomId ? _pendingTabReads : null);
    if (pending == null || pending.isEmpty) return entries;
    final nowUtc = now.toUtc();
    var changed = false;
    final updated = <InboxEntry>[];
    for (final entry in entries) {
      if (entry.status == InboxItemStatus.unread &&
          (eligibleIds == null || eligibleIds.contains(entry.id))) {
        final tappedAt = pending['${entry.nodeName}:${entry.tab}'];
        if (tappedAt != null) {
          final bool matches;
          if (unconditionalIds.contains(entry.id)) {
            matches = true;
          } else if (idsWithoutLocalReceivedAt.contains(entry.id)) {
            final sinceTime = entry.since.isNotEmpty
                ? DateTime.tryParse(entry.since)?.toUtc()
                : null;
            matches = sinceTime == null || !sinceTime.isAfter(tappedAt);
          } else {
            matches = !entry.receivedAt.isAfter(tappedAt);
          }
          if (matches) {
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

  void _subscribeToPushDismiss() {
    unawaited(_dismissSub?.cancel());
    unawaited(_deliveredAlertSub?.cancel());
    _dismissSub = _pushController?.onAlertDismiss.listen(_onAlertDismiss);
    _deliveredAlertSub = _pushController?.onDeliveredAlert.listen(
      (_) => unawaited(drainDeliveredAlerts()),
    );
  }

  void _onAlertDismiss(PushAlertDismissEvent event) {
    if (_disposed || event.id.isEmpty || event.room.isEmpty) return;
    final currentRoomId = _roomController.room?.room;
    if (currentRoomId != null &&
        currentRoomId.isNotEmpty &&
        currentRoomId != event.room) {
      return;
    }
    final target = (id: event.id, node: event.node);
    if (_pendingDismissedAlertsRoom != event.room) {
      _pendingDismissedAlerts.clear();
      _pendingDismissedAlertsRoom = event.room;
    }
    _pendingDismissedAlerts.add(target);
    if (_loadedForRoom == event.room) {
      final next = dismissInboxAlerts(
        _entries,
        roomId: event.room,
        dismissed: <DismissedAlertTarget>[target],
        now: _clock(),
      );
      if (!_sameEntries(next, _entries)) {
        _apply(event.room, next);
      }
    }
  }

  List<InboxEntry> _applyPendingDismissedAlertIds(
    List<InboxEntry> entries, {
    required String roomId,
    required DateTime now,
  }) {
    if (_pendingDismissedAlertsRoom != roomId ||
        _pendingDismissedAlerts.isEmpty) {
      return entries;
    }
    return dismissInboxAlerts(
      entries,
      roomId: roomId,
      dismissed: _pendingDismissedAlerts,
      now: now,
    );
  }

  void _consumePendingDismissedAlertIds(
    String roomId,
    Set<DismissedAlertTarget> applied,
  ) {
    if (applied.isEmpty || _pendingDismissedAlertsRoom != roomId) return;
    _pendingDismissedAlerts.removeAll(applied);
    if (_pendingDismissedAlerts.isEmpty) {
      _pendingDismissedAlertsRoom = null;
    }
  }

  void _clearPendingDismissedAlertIds() {
    _pendingDismissedAlertsRoom = null;
    _pendingDismissedAlerts.clear();
  }

  void _setEntries(List<InboxEntry> next) {
    _entries = next;
    _invalidateProjectionCache();
  }

  void _invalidateProjectionCache() {
    _cachedProjectionRoom = null;
    _cachedProjectionEntries = null;
    _cachedProjection = null;
  }

  void _apply(String roomId, List<InboxEntry> next) {
    _setEntries(next);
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
    _drainAgain = false;
    _invalidateProjectionCache();
    unawaited(_dismissSub?.cancel());
    unawaited(_deliveredAlertSub?.cancel());
    _dismissSub = null;
    _deliveredAlertSub = null;
    super.dispose();
  }
}
