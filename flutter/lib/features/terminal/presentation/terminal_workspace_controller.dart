import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

class TerminalWorkspaceController extends ChangeNotifier {
  TerminalWorkspaceController(
    this._repository, {
    this._inactiveResumeHeadStart = const Duration(milliseconds: 150),
    this._eventSink,
    this._latencyTracker,
  });

  final SshTerminalRepository _repository;
  final Duration _inactiveResumeHeadStart;
  final TerminalEventSink? _eventSink;
  final ResumeLatencyTracker? _latencyTracker;

  final List<TerminalSessionController> _sessions = [];
  final Map<TerminalSessionController, VoidCallback> _sessionListeners = {};
  final Set<TerminalSessionController> _pendingRouteClose = {};
  final TerminalFloatingController floatingWindows =
      TerminalFloatingController();
  final Map<String, List<RoomAgent>> _snapshotAgentsByHostId = {};
  final Map<String, List<RoomAgent>> _snapshotAgentsByName = {};
  final Set<VoidCallback> _cancelResumeGates = {};
  int _activeIndex = 0;
  TerminalEnterSequence _enterSequence = TerminalEnterSequence.cr;
  bool _autoResize = false;
  bool _disposed = false;
  void Function(String nodeName, String tabId)? _onTabCloseStarted;
  void Function(String nodeName, String tabId)? _onTabCloseRolledBack;
  void Function(TerminalSessionController session)? _onLastTabCloseRolledBack;

  List<TerminalSessionController> get sessions => List.unmodifiable(_sessions);

  TerminalSessionController? get activeSession {
    if (_sessions.isEmpty) {
      return null;
    }
    return _sessions[_activeIndex.clamp(0, _sessions.length - 1)];
  }

  bool get hasSessions => _sessions.isNotEmpty;

  int get liveSessionCount => _sessions
      .where(
        (session) =>
            session.status == TerminalConnectionStatus.connecting ||
            session.status == TerminalConnectionStatus.connected,
      )
      .length;

  bool get hasLiveSessions => liveSessionCount > 0;

  void setEnterSequence(TerminalEnterSequence sequence) {
    _enterSequence = sequence;
    for (final session in _sessions) {
      session.enterSequence = sequence;
    }
  }

  void setAutoResize(bool enabled) {
    _autoResize = enabled;
    for (final session in _sessions) {
      session.autoResize = enabled;
    }
  }

  /// Registers callbacks invoked whenever any session starts or rolls back an
  /// optimistic tab close, so callers (e.g. `AppShell`) can arm or clear
  /// room-level closed-tab tombstones and restore the terminal route if an
  /// optimistic last-tab close is refused.
  void setTabCloseHooks({
    void Function(String nodeName, String tabId)? onStarted,
    void Function(String nodeName, String tabId)? onRolledBack,
    void Function(TerminalSessionController session)? onLastTabCloseRolledBack,
  }) {
    _onTabCloseStarted = onStarted;
    _onTabCloseRolledBack = onRolledBack;
    _onLastTabCloseRolledBack = onLastTabCloseRolledBack;
  }

  /// Syncs the room's already-decrypted [RoomNode.agents] snapshots into open
  /// terminal sessions (and caches them for newly opened sessions) so the `[N]`
  /// tab button can fall back to the snapshot whenever `tunn.ctrl:0` is down.
  void syncRoomNodes(List<RoomNode> nodes) {
    _snapshotAgentsByHostId.clear();
    _snapshotAgentsByName.clear();
    for (final node in nodes) {
      _snapshotAgentsByHostId[roomNodeHostId(node.name)] = node.agents;
      _snapshotAgentsByName[node.name] = node.agents;
    }
    for (final session in _sessions) {
      final agents =
          _snapshotAgentsByHostId[session.host.id] ??
          _snapshotAgentsByName[session.host.name];
      if (agents != null) {
        session.updateSnapshotAgents(agents);
      }
    }
  }

  /// App pause/inactive hook: blur every open session so Rex ownership yields
  /// cleanly while the app is not foregrounded.
  void handleAppPaused() {
    for (final session in List<TerminalSessionController>.of(_sessions)) {
      session.handleAppPaused();
    }
  }

  /// Foreground-resume hook: resume the active session immediately so it never
  /// waits behind inactive sessions, give it a brief head start
  /// ([_inactiveResumeHeadStart]), and then resume all remaining sessions
  /// concurrently.
  Future<void> handleAppResumed() async {
    if (_disposed || _sessions.isEmpty) {
      return;
    }
    final active = activeSession;
    final others = [
      for (final session in List<TerminalSessionController>.of(_sessions))
        if (!identical(session, active)) session,
    ];

    final activeFuture = active != null
        ? active.handleAppResumed()
        : Future<void>.value();

    if (others.isEmpty) {
      await activeFuture;
      return;
    }

    final gate = Completer<void>();
    Timer? timer;
    late final VoidCallback openGate;
    openGate = () {
      timer?.cancel();
      timer = null;
      _cancelResumeGates.remove(openGate);
      if (!gate.isCompleted) {
        gate.complete();
      }
    };

    if (_inactiveResumeHeadStart <= Duration.zero) {
      openGate();
    } else {
      _cancelResumeGates.add(openGate);
      timer = Timer(_inactiveResumeHeadStart, openGate);
    }
    unawaited(
      activeFuture.then<void>(
        (_) => openGate(),
        onError: (Object _, StackTrace _) => openGate(),
      ),
    );

    await gate.future;
    if (_disposed) {
      return;
    }

    final othersFuture = Future.wait<void>([
      for (final session in others)
        if (_sessions.contains(session))
          session.handleAppResumed(isActive: identical(session, activeSession)),
    ]);

    await Future.wait<void>([activeFuture, othersFuture]);
  }

  TerminalSessionController open(
    RoomTarget host, {
    List<RoomAgent>? snapshotAgents,
  }) {
    final resolvedAgents =
        snapshotAgents ??
        _snapshotAgentsByHostId[host.id] ??
        _snapshotAgentsByName[host.name] ??
        const <RoomAgent>[];
    final previous = activeSession;
    final existingIndex = _sessions.indexWhere(
      (session) => session.host.id == host.id,
    );
    TerminalSessionController? removedExisting;
    if (existingIndex != -1) {
      final existing = _sessions[existingIndex];
      if (existing.isLastTabCloseConfirmed) {
        removedExisting = existing;
        _pendingRouteClose.remove(existing);
        existing.notifyBlur();
        _sessions.removeAt(existingIndex);
        if (_sessions.isEmpty) {
          _activeIndex = 0;
        } else if (_activeIndex >= _sessions.length) {
          _activeIndex = _sessions.length - 1;
        } else if (existingIndex < _activeIndex) {
          _activeIndex -= 1;
        }
        unawaited(_closeDetached(existing));
      } else {
        if (snapshotAgents != null || resolvedAgents.isNotEmpty) {
          existing.updateSnapshotAgents(resolvedAgents);
        }
        _activeIndex = existingIndex;
        if (previous != null && !identical(previous, existing)) {
          previous.notifyBlur();
        }
        existing.notifyFocus();
        notifyListeners();
        return existing;
      }
    }

    late final TerminalSessionController session;
    session = TerminalSessionController(
      host: host,
      repository: _repository,
      enterSequence: _enterSequence,
      autoResize: _autoResize,
      snapshotAgents: resolvedAgents,
      onTabCloseStarted: (tabId) => _onTabCloseStarted?.call(host.name, tabId),
      onTabCloseRolledBack: (tabId) =>
          _onTabCloseRolledBack?.call(host.name, tabId),
      onLastTabCloseRolledBack: () {
        if (!_disposed && _sessions.contains(session)) {
          _onLastTabCloseRolledBack?.call(session);
        }
      },
      eventSink: _eventSink,
      latencyTracker: _latencyTracker,
    );
    void listener() => _handleSessionChanged(session);
    _sessionListeners[session] = listener;
    session.addListener(listener);
    _sessions.add(session);
    _activeIndex = _sessions.length - 1;
    if (previous != null && !identical(previous, removedExisting)) {
      previous.notifyBlur();
    }
    session.notifyFocus();
    notifyListeners();
    return session;
  }

  void activate(TerminalSessionController session) {
    final index = _sessions.indexOf(session);
    if (index == -1 || index == _activeIndex) {
      return;
    }
    final previous = activeSession;
    _activeIndex = index;
    previous?.notifyBlur();
    session.notifyFocus();
    notifyListeners();
  }

  /// Defers automatic closing of [session] (for example after its last tab
  /// closes) until [whenDone] settles, such as a popping route's completion
  /// future, so the outgoing route does not flash another node mid-animation.
  void deferCloseUntil(
    TerminalSessionController session,
    Future<void> whenDone,
  ) {
    if (_disposed || !_sessions.contains(session)) {
      return;
    }
    _pendingRouteClose.add(session);
    unawaited(
      whenDone.whenComplete(() {
        _pendingRouteClose.remove(session);
        if (!_disposed && session.isLastTabCloseConfirmed) {
          unawaited(close(session));
        }
      }),
    );
  }

  void _handleSessionChanged(TerminalSessionController session) {
    if (_disposed) {
      return;
    }
    notifyListeners();
    if (!_disposed &&
        session.isLastTabCloseConfirmed &&
        !_pendingRouteClose.contains(session) &&
        _sessions.contains(session)) {
      unawaited(close(session));
    }
  }

  void _detachListener(TerminalSessionController session) {
    final listener = _sessionListeners.remove(session);
    if (listener != null) {
      session.removeListener(listener);
    }
  }

  Future<void> close(TerminalSessionController session) async {
    if (_disposed) {
      return;
    }
    final index = _sessions.indexOf(session);
    if (index == -1) {
      return;
    }

    _pendingRouteClose.remove(session);
    final wasActive = identical(session, activeSession);
    session.notifyBlur();
    _sessions.removeAt(index);
    if (_sessions.isEmpty) {
      _activeIndex = 0;
    } else if (_activeIndex >= _sessions.length) {
      _activeIndex = _sessions.length - 1;
    } else if (index < _activeIndex) {
      _activeIndex -= 1;
    }
    if (wasActive) {
      activeSession?.notifyFocus();
    }
    floatingWindows.clearNode(session.host.id);
    notifyListeners();

    _detachListener(session);
    await session.disconnect();
    session.dispose();
  }

  /// Drops every session from the workspace at once, then disconnects them in
  /// parallel. A session whose disconnect throws is still disposed, and one
  /// slow (or stalled) close never holds up the others.
  Future<void> closeAll() async {
    final sessions = List<TerminalSessionController>.from(_sessions);
    _pendingRouteClose.clear();
    _sessions.clear();
    _activeIndex = 0;
    for (final session in sessions) {
      floatingWindows.clearNode(session.host.id);
    }
    notifyListeners();

    await Future.wait([
      for (final session in sessions) _closeDetached(session),
    ]);
  }

  Future<void> _closeDetached(TerminalSessionController session) async {
    _pendingRouteClose.remove(session);
    _detachListener(session);
    try {
      await session.disconnect();
    } catch (_) {
      // Teardown is best-effort; the session is disposed regardless.
    } finally {
      session.dispose();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    _onTabCloseStarted = null;
    _onTabCloseRolledBack = null;
    _onLastTabCloseRolledBack = null;
    _pendingRouteClose.clear();
    for (final cancelGate in List<VoidCallback>.of(_cancelResumeGates)) {
      cancelGate();
    }
    _cancelResumeGates.clear();
    for (final session in _sessions) {
      _detachListener(session);
      session.dispose();
    }
    _sessionListeners.clear();
    _sessions.clear();
    floatingWindows.dispose();
    super.dispose();
  }
}
