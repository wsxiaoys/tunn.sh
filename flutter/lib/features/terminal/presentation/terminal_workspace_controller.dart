import 'dart:async';

import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/domain/network_connectivity.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:flutter/foundation.dart';

class TerminalWorkspaceController extends ChangeNotifier {
  TerminalWorkspaceController(
    this._repository, [
    this._connectivity,
  ]);

  final SshTerminalRepository _repository;
  final NetworkConnectivity? _connectivity;

  final List<TerminalSessionController> _sessions = [];
  final Map<String, List<RoomAgent>> _snapshotAgentsByHostId = {};
  final Map<String, List<RoomAgent>> _snapshotAgentsByName = {};
  int _activeIndex = 0;
  TerminalEnterSequence _enterSequence = TerminalEnterSequence.cr;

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

  /// Foreground-resume hook: ask every open session to verify/reconnect, and
  /// re-assert focus on the active session.
  Future<void> handleAppResumed() async {
    final active = activeSession;
    for (final session in List<TerminalSessionController>.of(_sessions)) {
      await session.handleAppResumed(isActive: identical(session, active));
    }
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
    if (existingIndex != -1) {
      final existing = _sessions[existingIndex];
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

    final session = TerminalSessionController(
      host: host,
      repository: _repository,
      connectivity: _connectivity,
      enterSequence: _enterSequence,
      snapshotAgents: resolvedAgents,
    );
    session.addListener(notifyListeners);
    _sessions.add(session);
    _activeIndex = _sessions.length - 1;
    previous?.notifyBlur();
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

  Future<void> close(TerminalSessionController session) async {
    final index = _sessions.indexOf(session);
    if (index == -1) {
      return;
    }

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

    session.removeListener(notifyListeners);
    await session.disconnect();
    session.dispose();
  }

  /// Drops every session from the workspace at once, then disconnects them in
  /// parallel. A session whose disconnect throws is still disposed, and one
  /// slow (or stalled) close never holds up the others.
  Future<void> closeAll() async {
    final sessions = List<TerminalSessionController>.from(_sessions);
    _sessions.clear();
    _activeIndex = 0;
    notifyListeners();

    await Future.wait([
      for (final session in sessions) _closeDetached(session),
    ]);
  }

  Future<void> _closeDetached(TerminalSessionController session) async {
    session.removeListener(notifyListeners);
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
    for (final session in _sessions) {
      session.removeListener(notifyListeners);
      session.dispose();
    }
    _sessions.clear();
    super.dispose();
  }
}
