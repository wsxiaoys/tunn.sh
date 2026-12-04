import 'dart:async';

import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/alerts/presentation/push_controller.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/domain/network_connectivity.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:flutter/foundation.dart';

class TerminalWorkspaceController extends ChangeNotifier {
  TerminalWorkspaceController(
    this._repository, [
    this._connectivity,
    DefaultView defaultView = DefaultView.chat,
    this.pushController,
  ]) : _defaultView = defaultView;

  final SshTerminalRepository _repository;
  final NetworkConnectivity? _connectivity;
  final PushController? pushController;

  final List<TerminalSessionController> _sessions = [];
  int _activeIndex = 0;
  TerminalEnterSequence _enterSequence = TerminalEnterSequence.cr;
  DefaultView _defaultView;

  /// Which view every session opened from here starts in; the terminal page
  /// keeps it in step with the Appearance preference.
  DefaultView get defaultView => _defaultView;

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

  /// Applies the Appearance "Default view" preference to every open session.
  /// A session whose view is still undecided opens accordingly; a session whose
  /// view is already on screen keeps it.
  void setDefaultView(DefaultView view) {
    if (_defaultView == view) {
      return;
    }
    _defaultView = view;
    for (final session in _sessions) {
      session.defaultView = view;
    }
  }

  /// Foreground-resume hook: ask every open session to verify/reconnect.
  Future<void> handleAppResumed() async {
    for (final session in List<TerminalSessionController>.of(_sessions)) {
      await session.handleAppResumed();
    }
  }

  TerminalSessionController open(RoomTarget host) {
    final existingIndex = _sessions.indexWhere(
      (session) => session.host.id == host.id,
    );
    if (existingIndex != -1) {
      _activeIndex = existingIndex;
      notifyListeners();
      return _sessions[existingIndex];
    }

    final session = TerminalSessionController(
      host: host,
      repository: _repository,
      connectivity: _connectivity,
      pushController: pushController,
      defaultView: _defaultView,
      enterSequence: _enterSequence,
    );
    session.addListener(notifyListeners);
    _sessions.add(session);
    _activeIndex = _sessions.length - 1;
    notifyListeners();
    return session;
  }

  void activate(TerminalSessionController session) {
    final index = _sessions.indexOf(session);
    if (index == -1 || index == _activeIndex) {
      return;
    }
    _activeIndex = index;
    notifyListeners();
  }

  Future<void> close(TerminalSessionController session) async {
    final index = _sessions.indexOf(session);
    if (index == -1) {
      return;
    }

    _sessions.removeAt(index);
    if (_sessions.isEmpty) {
      _activeIndex = 0;
    } else if (_activeIndex >= _sessions.length) {
      _activeIndex = _sessions.length - 1;
    } else if (index < _activeIndex) {
      _activeIndex -= 1;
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
