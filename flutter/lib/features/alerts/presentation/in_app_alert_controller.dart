import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/alerts/domain/agent_alert_event.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

/// Coordinates Phase 1 in-app online agent alerts from live [RoomInfo]
/// snapshots.
///
/// [AgentState.blocked], [AgentState.error], and [AgentState.done] agents on
/// online nodes trigger banners, ordered by `blocked > error > done` priority
/// (most recent wins within the same tier). Cold-start baselines,
/// background-to-foreground resumes, deduplication, suppression, coalescing,
/// self-healing, and auto-dismiss are all managed here without mutating Inbox
/// acknowledgements.
class InAppAlertController extends ChangeNotifier {
  static const Duration defaultAutoDismissAfter = Duration(seconds: 10);

  InAppAlertController({
    this.autoDismissAfter = defaultAutoDismissAfter,
  });

  final Duration autoDismissAfter;

  String? _baselineRoomId;
  bool _hasBaseline = false;
  bool _needsResumeBaseline = false;
  RoomInfo? _preBackgroundRoom;
  final Set<String> _seenKeys = <String>{};
  final List<AgentAlertEvent> _activeAlerts = <AgentAlertEvent>[];
  Timer? _dismissTimer;
  bool _disposed = false;

  /// Whether [state] is eligible for an in-app alert banner.
  static bool isAlertableState(AgentState state) =>
      state == AgentState.blocked ||
      state == AgentState.error ||
      state == AgentState.done;

  static int _statePriority(AgentState state) => switch (state) {
    AgentState.blocked => 3,
    AgentState.error => 2,
    AgentState.done => 1,
    AgentState.working || AgentState.idle => 0,
  };

  /// The highest-priority unconsumed alert to display (`blocked > error >
  /// done`, most recent within the same tier), or null when hidden.
  AgentAlertEvent? get currentAlert =>
      _activeAlerts.isEmpty ? null : _activeAlerts.last;

  /// All active unconsumed alerts, ordered by ascending priority (`done`,
  /// `error`, `blocked`) and oldest to newest within each tier, so
  /// [currentAlert] is always the last element.
  List<AgentAlertEvent> get activeAlerts =>
      List<AgentAlertEvent>.unmodifiable(_activeAlerts);

  /// Count of additional coalesced unconsumed alerts behind [currentAlert].
  int get overflowCount =>
      _activeAlerts.length > 1 ? _activeAlerts.length - 1 : 0;

  /// Whether a banner is currently active.
  bool get isVisible => _activeAlerts.isNotEmpty;

  /// Processes a room controller update.
  ///
  /// Only [RoomStatus.ready] snapshots are accepted so cold-start cached
  /// snapshots (which carry no agents) never establish a false baseline.
  void ingestSnapshot({
    required RoomStatus status,
    required RoomInfo? room,
    bool suspended = false,
    bool suppressAll = false,
    bool Function(String nodeName, String tab)? isWatchingTarget,
  }) {
    if (_disposed) return;

    if (status == RoomStatus.needsSetup) {
      reset();
      return;
    }

    if (status == RoomStatus.loading) {
      _hasBaseline = false;
      _needsResumeBaseline = false;
      _preBackgroundRoom = null;
      _seenKeys.clear();
      if (_clearActiveAlerts()) {
        _notify();
      }
      return;
    }

    if (status != RoomStatus.ready || room == null || room.room.isEmpty) {
      return;
    }

    var changed = false;

    // Room switch: clear baseline, seen keys, and any active banner.
    if (_baselineRoomId != null && _baselineRoomId != room.room) {
      _seenKeys.clear();
      _hasBaseline = false;
      _needsResumeBaseline = false;
      _preBackgroundRoom = null;
      if (_clearActiveAlerts()) {
        changed = true;
      }
    }

    // While backgrounded or locked, never consume `_needsResumeBaseline` or
    // emit banners. Keep `_preBackgroundRoom` pinned to the latest room seen
    // while suspended so only a fresh post-resume snapshot establishes the new
    // baseline.
    if (suspended) {
      if (_needsResumeBaseline) {
        _preBackgroundRoom = room;
      }
      if (_clearActiveAlerts()) {
        changed = true;
      }
      if (changed) _notify();
      return;
    }

    // Background / lock -> foreground resume: ignore stale notifications still
    // holding the pre-background RoomInfo instance, then seed baseline on the
    // first fresh live snapshot without showing banners.
    if (_needsResumeBaseline) {
      if (_preBackgroundRoom != null && identical(room, _preBackgroundRoom)) {
        if (changed) _notify();
        return;
      }
      _needsResumeBaseline = false;
      _preBackgroundRoom = null;
      _baselineRoomId = room.room;
      _hasBaseline = true;
      _seedSeenKeys(room);
      if (changed) _notify();
      return;
    }

    // Cold-start / room-switch baseline: seed currently online alertable agents
    // without emitting banners.
    if (!_hasBaseline) {
      _baselineRoomId = room.room;
      _hasBaseline = true;
      _seedSeenKeys(room);
      if (changed) _notify();
      return;
    }

    // Collect currently online alertable agents in deterministic snapshot order
    // and prune empty-`since` seen keys once an online agent leaves that state
    // (so timestamp-less agents re-alert on blocked -> working -> blocked or
    // done -> working -> done).
    final liveAlertable = <String, AgentAlertEvent>{};
    for (final node in room.nodes) {
      if (!node.online) continue;
      for (final agent in node.agents) {
        if (agent.state != AgentState.blocked) {
          _seenKeys.remove('${node.name}:${agent.tab}:blocked:');
        }
        if (agent.state != AgentState.error) {
          _seenKeys.remove('${node.name}:${agent.tab}:error:');
        }
        if (agent.state != AgentState.done) {
          _seenKeys.remove('${node.name}:${agent.tab}:done:');
        }
        if (!isAlertableState(agent.state)) continue;
        final event = AgentAlertEvent.fromRoomAgent(
          nodeName: node.name,
          agent: agent,
        );
        liveAlertable[event.targetKey] = event;
      }
    }

    // Self-healing: prune active alerts whose target is no longer an online
    // alertable agent with the exact same transition key.
    final beforeCount = _activeAlerts.length;
    _activeAlerts.removeWhere((alert) {
      final live = liveAlertable[alert.targetKey];
      return live == null || live.dedupKey != alert.dedupKey;
    });
    if (_activeAlerts.length != beforeCount) {
      changed = true;
    }

    // Enqueue unseen alertable events (subject to suppression), maintaining
    // ascending priority (`done`, `error`, `blocked`) and recency within each
    // tier so higher-priority active alerts are never displaced by lower ones.
    var enqueuedAny = false;
    for (final event in liveAlertable.values) {
      if (!_seenKeys.add(event.dedupKey)) {
        continue;
      }
      if (suppressAll) {
        continue;
      }
      if (isWatchingTarget != null &&
          isWatchingTarget(event.nodeName, event.tab)) {
        continue;
      }
      _activeAlerts.removeWhere(
        (existing) => existing.targetKey == event.targetKey,
      );
      _insertByPriority(event);
      enqueuedAny = true;
      changed = true;
    }

    if (enqueuedAny) {
      _restartAutoDismissTimer();
    } else if (_activeAlerts.isEmpty) {
      _cancelAutoDismissTimer();
    }

    if (changed) {
      _notify();
    }
  }

  /// Called when the app transitions to background.
  ///
  /// Dismisses any visible banner immediately and marks the next fresh live
  /// [RoomInfo] snapshot on resume as a silent baseline (background events are
  /// surfaced in the Inbox instead of replaying stale banners).
  void suspendForBackground(RoomInfo? lastKnownRoom) {
    if (_disposed) return;
    _needsResumeBaseline = true;
    _preBackgroundRoom = lastKnownRoom;
    if (_clearActiveAlerts()) {
      _notify();
    }
  }

  /// Dismisses any active alert for `(nodeName, tab)` (for example when the
  /// user navigates directly to that target).
  void dismissTarget(String nodeName, String tab) {
    if (_disposed || _activeAlerts.isEmpty) return;
    final key = '$nodeName:$tab';
    final before = _activeAlerts.length;
    _activeAlerts.removeWhere((alert) => alert.targetKey == key);
    if (_activeAlerts.length == before) return;
    if (_activeAlerts.isEmpty) {
      _cancelAutoDismissTimer();
    }
    _notify();
  }

  /// Dismisses the current banner and clears all pending coalesced alerts.
  /// Never modifies Inbox acknowledgements.
  void dismiss() {
    if (_disposed) return;
    if (_clearActiveAlerts()) {
      _notify();
    }
  }

  /// Alias for [dismiss] when consuming alerts via banner or `+N` tap.
  void consumeAll() => dismiss();

  /// Clears baseline state, seen keys, resume latches, and active banners
  /// (e.g. on disconnect / `RoomStatus.needsSetup`).
  void reset() {
    if (_disposed) return;
    _baselineRoomId = null;
    _hasBaseline = false;
    _needsResumeBaseline = false;
    _preBackgroundRoom = null;
    _seenKeys.clear();
    if (_clearActiveAlerts()) {
      _notify();
    }
  }

  void _insertByPriority(AgentAlertEvent event) {
    final priority = _statePriority(event.state);
    var insertAt = _activeAlerts.length;
    while (insertAt > 0 &&
        _statePriority(_activeAlerts[insertAt - 1].state) > priority) {
      insertAt -= 1;
    }
    _activeAlerts.insert(insertAt, event);
  }

  void _seedSeenKeys(RoomInfo room) {
    for (final node in room.nodes) {
      if (!node.online) continue;
      for (final agent in node.agents) {
        if (!isAlertableState(agent.state)) continue;
        final event = AgentAlertEvent.fromRoomAgent(
          nodeName: node.name,
          agent: agent,
        );
        _seenKeys.add(event.dedupKey);
      }
    }
  }

  bool _clearActiveAlerts() {
    _cancelAutoDismissTimer();
    if (_activeAlerts.isEmpty) {
      return false;
    }
    _activeAlerts.clear();
    return true;
  }

  void _restartAutoDismissTimer() {
    _cancelAutoDismissTimer();
    _dismissTimer = Timer(autoDismissAfter, dismiss);
  }

  void _cancelAutoDismissTimer() {
    _dismissTimer?.cancel();
    _dismissTimer = null;
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    _cancelAutoDismissTimer();
    super.dispose();
  }
}
