import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_floating_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

class TerminalWorkspaceController extends ChangeNotifier {
  TerminalWorkspaceController(
    this._repository, {
    this._inactiveResumeHeadStart = const Duration(milliseconds: 150),
    this._eventSink,
    this._latencyTracker,
    this._linkResumeHardTimeout =
        TerminalSessionController.defaultLinkResumeHardTimeout,
    this._resetRelayTimeout =
        TerminalSessionController.defaultResetRelayTimeout,
    Future<void> Function()? resetRelay,
  }) : _resetRelay = resetRelay;

  final SshTerminalRepository _repository;
  final Duration _inactiveResumeHeadStart;
  final TerminalEventSink? _eventSink;
  final ResumeLatencyTracker? _latencyTracker;
  final Duration? _linkResumeHardTimeout;
  final Duration _resetRelayTimeout;
  Future<void> Function()? _resetRelay;

  /// Wires a best-effort relay-pool reset callback when none was supplied at
  /// construction time (e.g. from `AppDependencies.create`).
  void configureResetRelayIfUnset(Future<void> Function() resetRelay) {
    if (_resetRelay != null) {
      return;
    }
    _resetRelay = resetRelay;
    for (final session in _sessions) {
      session.configureResetRelayIfUnset(resetRelay);
    }
  }

  final List<TerminalSessionController> _sessions = [];
  final Map<TerminalSessionController, VoidCallback> _sessionListeners = {};
  final Set<TerminalSessionController> _pendingRouteClose = {};
  final Set<TerminalSessionController> _backgroundOnlySessions = {};
  final Map<TerminalSessionController, Completer<void>>
  _pendingConnectForClose = {};
  final Map<TerminalSessionController, int> _suppressLastTabRollbackCount = {};
  final TerminalFloatingController floatingWindows =
      TerminalFloatingController();
  final Map<String, List<RoomAgent>> _snapshotAgentsByHostId = {};
  final Map<String, List<RoomAgent>> _snapshotAgentsByName = {};
  final Map<String, String> _hostKeysByHostId = {};
  final Map<String, String> _hostKeysByName = {};

  /// Latest non-empty live muxer tab list per node name, so the wide sidebar
  /// keeps listing a node's tabs after focus moves to another node.
  final Map<String, List<TerminalTab>> _cachedTabsByNode = {};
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

  /// The latest live muxer tabs recorded for [nodeName] by any of its
  /// sessions, or empty when none are cached (never seen, node went offline,
  /// or the muxer reported no tabs).
  List<TerminalTab> cachedTabsForNode(String nodeName) =>
      _cachedTabsByNode[nodeName] ?? const <TerminalTab>[];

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
    _hostKeysByHostId.clear();
    _hostKeysByName.clear();
    for (final node in nodes) {
      final hostId = roomNodeHostId(node.name);
      _snapshotAgentsByHostId[hostId] = node.agents;
      _snapshotAgentsByName[node.name] = node.agents;
      final trimmedHostKey = node.hostKey.trim();
      if (trimmedHostKey.isNotEmpty) {
        _hostKeysByHostId[hostId] = trimmedHostKey;
        _hostKeysByName[node.name] = trimmedHostKey;
      }
    }
    final onlineNodeNames = {
      for (final node in nodes)
        if (node.online) node.name,
    };
    final cacheLengthBefore = _cachedTabsByNode.length;
    _cachedTabsByNode.removeWhere(
      (nodeName, _) => !onlineNodeNames.contains(nodeName),
    );
    if (_cachedTabsByNode.length != cacheLengthBefore) {
      notifyListeners();
    }
    for (final session in _sessions) {
      final agents =
          _snapshotAgentsByHostId[session.host.id] ??
          _snapshotAgentsByName[session.host.name];
      if (agents != null) {
        session.updateSnapshotAgents(agents);
      }
      final hostKey =
          _hostKeysByHostId[session.host.id] ??
          _hostKeysByName[session.host.name];
      if (hostKey != null) {
        session.updateHostKey(hostKey);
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

  /// Transient `inactive -> resumed` hook: resumes paused control-channel
  /// polling timers on all sessions without triggering a background reconnect.
  void handleAppResumedFromInactive() {
    for (final session in List<TerminalSessionController>.of(_sessions)) {
      session.handleAppResumedFromInactive();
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
    bool activate = true,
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
        final effectiveHostKey = host.hostKey.trim().isNotEmpty
            ? host.hostKey
            : (_hostKeysByHostId[host.id] ?? _hostKeysByName[host.name] ?? '');
        if (effectiveHostKey.isNotEmpty) {
          existing.updateHostKey(effectiveHostKey);
        }
        if (snapshotAgents != null || resolvedAgents.isNotEmpty) {
          existing.updateSnapshotAgents(resolvedAgents);
        }
        if (activate) {
          _backgroundOnlySessions.remove(existing);
          _activeIndex = existingIndex;
          if (previous != null && !identical(previous, existing)) {
            previous.notifyBlur();
          }
          existing.notifyFocus();
          notifyListeners();
        }
        return existing;
      }
    }

    final initialHostKey = host.hostKey.trim().isNotEmpty
        ? host.hostKey
        : (_hostKeysByHostId[host.id] ?? _hostKeysByName[host.name] ?? '');
    final resolvedHost = initialHostKey != host.hostKey
        ? host.copyWith(hostKey: initialHostKey)
        : host;

    late final TerminalSessionController session;
    session = TerminalSessionController(
      host: resolvedHost,
      repository: _repository,
      linkResumeHardTimeout: _linkResumeHardTimeout,
      resetRelayTimeout: _resetRelayTimeout,
      resetRelay: _resetRelay,
      isActiveSession: () =>
          identical(session, activeSession) &&
          !_backgroundOnlySessions.contains(session),
      enterSequence: _enterSequence,
      autoResize: _autoResize,
      snapshotAgents: resolvedAgents,
      onTabCloseStarted: (tabId) => _onTabCloseStarted?.call(host.name, tabId),
      onTabCloseRolledBack: (tabId) =>
          _onTabCloseRolledBack?.call(host.name, tabId),
      onLastTabCloseRolledBack: () {
        if (!_disposed &&
            _sessions.contains(session) &&
            (_suppressLastTabRollbackCount[session] ?? 0) == 0) {
          _onLastTabCloseRolledBack?.call(session);
        }
      },
      eventSink: _eventSink,
      latencyTracker: _latencyTracker,
      resolveHostKey: () =>
          _hostKeysByHostId[host.id] ?? _hostKeysByName[host.name],
    );
    void listener() => _handleSessionChanged(session);
    _sessionListeners[session] = listener;
    session.addListener(listener);
    _sessions.add(session);
    if (activate) {
      _activeIndex = _sessions.length - 1;
      if (previous != null && !identical(previous, removedExisting)) {
        previous.notifyBlur();
      }
      session.notifyFocus();
    } else {
      _backgroundOnlySessions.add(session);
      if (_sessions.length == 1) {
        _activeIndex = 0;
      }
    }
    notifyListeners();
    return session;
  }

  /// Closes [tabId] on [host] from outside the terminal view (e.g. RoomPage's
  /// Agents section). Reuses an existing session when present or opens and
  /// connects a real [TerminalSessionController] in the workspace so any
  /// remaining tabs on [host] reuse the warm SSH connection without a second
  /// cold handshake.
  Future<bool> closeAgentTab(
    RoomTarget host,
    String tabId, {
    List<RoomAgent>? snapshotAgents,
  }) async {
    if (_disposed || tabId.isEmpty) {
      return false;
    }
    _onTabCloseStarted?.call(host.name, tabId);

    TerminalSessionController? session;
    for (final candidate in List<TerminalSessionController>.of(_sessions)) {
      if ((candidate.host.id == host.id || candidate.host.name == host.name) &&
          !candidate.isLastTabCloseConfirmed) {
        session = candidate;
        break;
      }
    }
    var createdNew = false;
    if (session == null) {
      session = open(host, snapshotAgents: snapshotAgents, activate: false);
      createdNew = true;
    } else if (host.hostKey.trim().isNotEmpty) {
      session.updateHostKey(host.hostKey);
    }

    if (!session.isConnected || !session.isSessionAlive) {
      await _ensureConnectedForClose(session, forceKeepSize: createdNew);
      if (_disposed || !session.isConnected || !session.isSessionAlive) {
        if (!_disposed &&
            _backgroundOnlySessions.contains(session) &&
            _sessions.contains(session) &&
            session.status != TerminalConnectionStatus.connecting &&
            !session.isConnected) {
          await close(session);
        }
        if (!_disposed) {
          _onTabCloseRolledBack?.call(host.name, tabId);
        }
        return false;
      }
    }

    _suppressLastTabRollbackCount[session] =
        (_suppressLastTabRollbackCount[session] ?? 0) + 1;
    var ok = false;
    try {
      ok = await session.closeTab(tabId);
    } finally {
      final remaining = (_suppressLastTabRollbackCount[session] ?? 1) - 1;
      if (remaining <= 0) {
        _suppressLastTabRollbackCount.remove(session);
      } else {
        _suppressLastTabRollbackCount[session] = remaining;
      }
    }
    if (_disposed) {
      return ok;
    }
    if (ok) {
      if (!session.tabs.any((tab) => tab.id == tabId)) {
        _onTabCloseStarted?.call(host.name, tabId);
      }
    } else {
      _onTabCloseRolledBack?.call(host.name, tabId);
    }
    return ok;
  }

  Future<void> _ensureConnectedForClose(
    TerminalSessionController session, {
    required bool forceKeepSize,
  }) async {
    final existing = _pendingConnectForClose[session];
    if (existing != null) {
      await existing.future;
      return;
    }
    final completer = Completer<void>();
    _pendingConnectForClose[session] = completer;
    try {
      if (session.status == TerminalConnectionStatus.connecting) {
        await session.connect(awaitInFlight: true);
      } else {
        if (session.isConnected && !session.isSessionAlive) {
          await session.disconnect(quiet: true, reason: 'stale_session');
        }
        await session.connect(
          forceKeepSize: forceKeepSize,
          awaitInFlight: true,
        );
      }
    } finally {
      if (identical(_pendingConnectForClose[session], completer)) {
        _pendingConnectForClose.remove(session);
      }
      if (!completer.isCompleted) {
        completer.complete();
      }
    }
  }

  void activate(TerminalSessionController session) {
    final index = _sessions.indexOf(session);
    if (index == -1) {
      return;
    }
    _backgroundOnlySessions.remove(session);
    if (index == _activeIndex) {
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
        _backgroundOnlySessions.remove(session);
        _pendingConnectForClose.remove(session);
        if (!_disposed && session.isLastTabCloseConfirmed) {
          unawaited(close(session));
        }
      }),
    );
  }

  /// Records [session]'s live muxer tabs (pending placeholders excluded) in
  /// [_cachedTabsByNode], or drops the entry once the connected muxer reports
  /// no tabs. Room-snapshot fallback tabs are never cached.
  void _cacheSessionTabs(TerminalSessionController session) {
    if (session.muxer.isEmpty || session.isUsingSnapshotTabs) {
      return;
    }
    final nodeName = session.host.name;
    final tabs = [
      for (final tab in session.tabs)
        if (!TerminalSessionController.isPendingTabId(tab.id)) tab,
    ];
    if (tabs.isNotEmpty) {
      _cachedTabsByNode[nodeName] = List.unmodifiable(tabs);
    } else if (session.isConnected && session.tabs.isEmpty) {
      _cachedTabsByNode.remove(nodeName);
    }
  }

  void _handleSessionChanged(TerminalSessionController session) {
    if (_disposed) {
      return;
    }
    _cacheSessionTabs(session);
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
    _backgroundOnlySessions.remove(session);
    _pendingConnectForClose.remove(session);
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
    _backgroundOnlySessions.clear();
    _pendingConnectForClose.clear();
    _suppressLastTabRollbackCount.clear();
    _sessions.clear();
    _activeIndex = 0;
    notifyListeners();

    await Future.wait([
      for (final session in sessions) _closeDetached(session),
    ]);
  }

  Future<void> _closeDetached(TerminalSessionController session) async {
    _pendingRouteClose.remove(session);
    _backgroundOnlySessions.remove(session);
    _pendingConnectForClose.remove(session);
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
    _backgroundOnlySessions.clear();
    _pendingConnectForClose.clear();
    _suppressLastTabRollbackCount.clear();
    _cachedTabsByNode.clear();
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
