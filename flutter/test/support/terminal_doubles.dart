import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/roaming_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

enum _FakeTerminalRepoMode {
  noNetwork,
  completing,
  pending,
  mapped,
  immediate,
  callback,
  counting,
}

class FakeTerminalRepository implements SshTerminalRepository {
  FakeTerminalRepository._(
    this._mode, [
    this._session,
    this._onConnect,
    this._sessionForCount,
    this.sessions = const {},
    this.byName = false,
    this.fallback,
  ]);

  FakeTerminalRepository() : this.completing();

  FakeTerminalRepository.noNetwork() : this._(_FakeTerminalRepoMode.noNetwork);

  FakeTerminalRepository.completing()
    : this._(_FakeTerminalRepoMode.completing);

  FakeTerminalRepository.pending() : this._(_FakeTerminalRepoMode.pending);

  FakeTerminalRepository.mapped(
    Map<String, SshTerminalSession> sessions, {
    bool byName = false,
    SshTerminalSession Function(RoomTarget host)? fallback,
  }) : this._(
         _FakeTerminalRepoMode.mapped,
         null,
         null,
         null,
         sessions,
         byName,
         fallback,
       );

  FakeTerminalRepository.immediate(SshTerminalSession session)
    : this._(_FakeTerminalRepoMode.immediate, session);

  FakeTerminalRepository.callback(
    FutureOr<SshTerminalSession> Function(
      RoomTarget host,
      String? initialTabId,
      int callIndex,
    )
    onConnect,
  ) : this._(_FakeTerminalRepoMode.callback, null, onConnect);

  FakeTerminalRepository.counting(
    SshTerminalSession Function(int connectCount) sessionForCount,
  ) : this._(_FakeTerminalRepoMode.counting, null, null, sessionForCount);

  final _FakeTerminalRepoMode _mode;
  final Map<String, SshTerminalSession> sessions;
  final bool byName;
  final SshTerminalSession Function(RoomTarget host)? fallback;
  final SshTerminalSession? _session;
  final FutureOr<SshTerminalSession> Function(
    RoomTarget host,
    String? initialTabId,
    int callIndex,
  )?
  _onConnect;
  final SshTerminalSession Function(int connectCount)? _sessionForCount;

  final Completer<SshTerminalSession> _completer =
      Completer<SshTerminalSession>();
  final List<({String host, String hostKey, String? initialTabId})> connects =
      [];
  int connectCount = 0;

  void complete(SshTerminalSession session) {
    _completer.complete(session);
  }

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) {
    switch (_mode) {
      case _FakeTerminalRepoMode.noNetwork:
        throw StateError('This test does not open network connections.');
      case _FakeTerminalRepoMode.pending:
        return _completer.future;
      case _FakeTerminalRepoMode.completing:
      case _FakeTerminalRepoMode.mapped:
      case _FakeTerminalRepoMode.immediate:
      case _FakeTerminalRepoMode.callback:
      case _FakeTerminalRepoMode.counting:
        return _connectAsync(
          host,
          columns: columns,
          rows: rows,
          initialTabId: initialTabId,
          keepSize: keepSize,
        );
    }
  }

  Future<SshTerminalSession> _connectAsync(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) async {
    switch (_mode) {
      case _FakeTerminalRepoMode.noNetwork:
      case _FakeTerminalRepoMode.pending:
        throw StateError('Unreachable');
      case _FakeTerminalRepoMode.completing:
        return FakeTerminalSession();
      case _FakeTerminalRepoMode.mapped:
        final key = byName ? host.name : host.id;
        return sessions[key] ?? fallback?.call(host) ?? FakeTerminalSession();
      case _FakeTerminalRepoMode.immediate:
        return _session!;
      case _FakeTerminalRepoMode.callback:
        final index = connects.length;
        connects.add((
          host: host.name,
          hostKey: host.hostKey,
          initialTabId: initialTabId,
        ));
        return _onConnect!(host, initialTabId, index);
      case _FakeTerminalRepoMode.counting:
        final session = _sessionForCount!(connectCount);
        connectCount += 1;
        return session;
    }
  }
}

class FakeTerminalSession implements SshTerminalSession {
  FakeTerminalSession({
    this.completeAfterSends,
    this.tunnelRoute,
    this.closeGate,
  });

  final int? completeAfterSends;
  final Completer<void> _done = Completer<void>();
  final List<List<int>> sent = <List<int>>[];
  int closeCount = 0;
  bool alive = true;

  /// When set, `close()` waits for it before completing, so a test can observe
  /// the controller while a teardown is still in flight.
  final Future<void>? closeGate;

  @override
  final ValueListenable<TunnelRoute?>? tunnelRoute;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Stream<List<int>> get stdout => const Stream.empty();

  @override
  Future<void> close() async {
    closeCount += 1;
    final gate = closeGate;
    if (gate != null) {
      await gate;
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> send(List<int> data) async {
    sent.add(List<int>.of(data));
    if (completeAfterSends != null &&
        sent.length >= completeAfterSends! &&
        !_done.isCompleted) {
      _done.complete();
    }
  }
}

class FakeRoamingTerminalSession
    implements SshTerminalSession, RoamingTerminalSession {
  final Completer<void> _done = Completer<void>();
  int rehomeCount = 0;
  bool alive = true;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Stream<List<int>> get stdout => const Stream.empty();

  @override
  Future<void> close() async {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> send(List<int> data) async {}

  @override
  Future<void> rehome() async {
    rehomeCount += 1;
  }
}

/// Reusable fake [SshTerminalSession] + [SshSessionAux] +
/// [InitialTabAwareSession] supporting gated/held tab actions, stdout emission,
/// exec scripting, SFTP delegation, and connection drops.
class ControllableAuxSession
    implements SshTerminalSession, SshSessionAux, InitialTabAwareSession {
  ControllableAuxSession({
    this.state,
    this.route,
    this.initialTabAccepted = false,
    this.holdTabActions = false,
    this.refuseTabActions = false,
    this.failFetchState = false,
    this.fetchStateGate,
    this.selectGate,
    this.closeGate,
    this.sftpSession,
    this.hangSftp = false,
    this.updateStateOnSelect = true,
    this.cwdForSelectedTab,
    this.defaultExecOutput = const ExecOutput(
      exitCode: 0,
      stdout: '',
      stderr: '',
    ),
    Map<String, ExecOutput>? execResults,
  }) : execResults = execResults != null
           ? Map<String, ExecOutput>.of(execResults)
           : <String, ExecOutput>{};

  TermState? state;
  final ValueListenable<TunnelRoute?>? route;
  @override
  final bool initialTabAccepted;
  bool holdTabActions;
  bool refuseTabActions;
  bool failFetchState;
  Completer<void>? fetchStateGate;
  Completer<void>? selectGate;
  Completer<void>? closeGate;
  final SftpSession? sftpSession;
  bool hangSftp;
  final bool updateStateOnSelect;
  final String? Function(String tabId)? cwdForSelectedTab;
  final ExecOutput defaultExecOutput;

  final List<String> selectedTabs = <String>[];
  final List<(TerminalTabAction, String?, String?, String?)> tabCalls =
      <(TerminalTabAction, String?, String?, String?)>[];
  final List<Completer<TermState?>> pendingTabActions = <Completer<TermState?>>[];
  final List<List<int>> sent = <List<int>>[];
  final List<(int, int, int, int)> resizes = <(int, int, int, int)>[];
  final Map<String, ExecOutput> execResults;
  final List<String> commands = <String>[];
  int fetchStateCalls = 0;
  int resetBackoffCalls = 0;
  int focusCalls = 0;
  int blurCalls = 0;
  int releaseSizeCount = 0;
  int closeCount = 0;
  bool alive = true;

  final _stdout = StreamController<Uint8List>.broadcast();
  final _stderr = StreamController<Uint8List>.broadcast();
  final _done = Completer<void>();

  void emitStdout(String text) {
    if (!_stdout.isClosed) {
      _stdout.add(Uint8List.fromList(utf8.encode(text)));
    }
  }

  void triggerDrop() {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  void releaseNextTabAction({TermState? overrideState, bool refuse = false}) {
    final completer = pendingTabActions.removeAt(0);
    if (refuse) {
      completer.complete(null);
      return;
    }
    if (overrideState != null) {
      state = overrideState;
    }
    completer.complete(state);
  }

  @override
  Stream<Uint8List> get stdout => _stdout.stream;

  @override
  Stream<Uint8List> get stderr => _stderr.stream;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => route;

  @override
  Future<void> send(List<int> data) async {
    sent.add(List<int>.of(data));
  }

  @override
  void resize(
    int columns,
    int rows, [
    int pixelWidth = 0,
    int pixelHeight = 0,
  ]) {
    resizes.add((columns, rows, pixelWidth, pixelHeight));
  }

  @override
  Future<void> close() async {
    closeCount += 1;
    alive = false;
    final gate = closeGate;
    if (gate != null) {
      await gate.future;
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
    if (!_stdout.isClosed) {
      await _stdout.close();
    }
    if (!_stderr.isClosed) {
      await _stderr.close();
    }
  }

  @override
  Future<TermState?> fetchState() async {
    fetchStateCalls += 1;
    final gate = fetchStateGate;
    if (gate != null) {
      await gate.future;
    }
    return failFetchState ? null : state;
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    tabCalls.add((action, id, cwd, harness));
    if (action == TerminalTabAction.select && id != null) {
      selectedTabs.add(id);
    }
    if (holdTabActions) {
      final completer = Completer<TermState?>();
      pendingTabActions.add(completer);
      return completer.future;
    }
    if (action == TerminalTabAction.select && id != null) {
      final gate = selectGate;
      if (gate != null && !gate.isCompleted) {
        await gate.future;
      }
    }
    if (refuseTabActions) {
      return null;
    }
    final current = state;
    if (updateStateOnSelect &&
        action == TerminalTabAction.select &&
        id != null &&
        current != null) {
      state = TermState(
        cwd: cwdForSelectedTab?.call(id) ?? current.cwd,
        muxer: current.muxer,
        tabs: [
          for (final tab in current.tabs) tab.copyWith(active: tab.id == id),
        ],
      );
    } else if (action == TerminalTabAction.close &&
        id != null &&
        current != null) {
      state = TermState(
        cwd: current.cwd,
        muxer: current.muxer,
        tabs: [
          for (final tab in current.tabs)
            if (tab.id != id) tab,
        ],
      );
    }
    return state;
  }

  @override
  Future<void> focus() async {
    focusCalls += 1;
  }

  @override
  Future<void> blur() async {
    blurCalls += 1;
  }

  @override
  Future<void> releaseSize() async {
    releaseSizeCount += 1;
  }

  @override
  void resetCtrlBackoff() {
    resetBackoffCalls += 1;
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    commands.add(command);
    return execResults[command] ?? defaultExecOutput;
  }

  @override
  Future<SftpSession> openSftp() {
    if (hangSftp) {
      return Completer<SftpSession>().future;
    }
    if (sftpSession != null) {
      return Future.value(sftpSession!);
    }
    return Future.error(UnsupportedError('no sftp in test'));
  }
}
