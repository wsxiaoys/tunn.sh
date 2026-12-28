import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/platform/external_url_bridge.g.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/data/tunn_ctrl_client.dart';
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
  final List<
    ({
      RoomTarget host,
      int columns,
      int rows,
      String? initialTabId,
      bool keepSize,
    })
  >
  connectCalls = [];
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
    connectCalls.add((
      host: host,
      columns: columns,
      rows: rows,
      initialTabId: initialTabId,
      keepSize: keepSize,
    ));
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
    this.closeError,
    bool streaming = false,
    bool broadcastStdout = true,
    FutureOr<void> Function()? onStdoutCancel,
  }) : _stdout = onStdoutCancel != null
           ? StreamController<List<int>>(onCancel: onStdoutCancel)
           : streaming
           ? (broadcastStdout
                 ? StreamController<List<int>>.broadcast()
                 : StreamController<List<int>>())
           : null;

  final int? completeAfterSends;
  final StreamController<List<int>>? _stdout;
  final Completer<void> _done = Completer<void>();
  final List<List<int>> sent = <List<int>>[];
  final List<(int, int, int, int)> resizes = <(int, int, int, int)>[];
  int closeCount = 0;
  bool alive = true;

  /// When set, `close()` waits for it before completing, so a test can observe
  /// the controller while a teardown is still in flight.
  final Future<void>? closeGate;

  /// When set, `close()` increments [closeCount] and throws this error.
  final Object? closeError;

  List<String> get sentStrings => [
    for (final chunk in sent) utf8.decode(chunk, allowMalformed: true),
  ];

  void emitStdout(String text) {
    final controller = _stdout;
    if (controller == null) {
      throw StateError(
        'FakeTerminalSession must be created with streaming: true to emitStdout',
      );
    }
    if (!controller.isClosed) {
      controller.add(utf8.encode(text));
    }
  }

  void emitStdoutBytes(List<int> bytes) {
    final controller = _stdout;
    if (controller == null) {
      throw StateError(
        'FakeTerminalSession must be created with streaming: true to emitStdoutBytes',
      );
    }
    if (!controller.isClosed) {
      controller.add(bytes);
    }
  }

  /// Completes [done] with [error] to simulate an unexpected SSH stream error
  /// (as opposed to a clean `stream_closed` via [close]).
  void triggerStreamError([Object error = 'stream error']) {
    alive = false;
    if (!_done.isCompleted) {
      _done.completeError(error);
    }
  }

  @override
  final ValueListenable<TunnelRoute?>? tunnelRoute;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Stream<List<int>> get stdout => _stdout?.stream ?? const Stream.empty();

  @override
  Future<void> close() async {
    closeCount += 1;
    if (closeError != null) {
      throw closeError!;
    }
    alive = false;
    final gate = closeGate;
    if (gate != null) {
      await gate;
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
    final controller = _stdout;
    if (controller != null && !controller.isClosed) {
      await controller.close();
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {
    resizes.add((columns, rows, pixelWidth, pixelHeight));
  }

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
    this.holdFetchState = false,
    this.holdTabActions = false,
    this.applyTabActionOnRelease = false,
    this.refuseTabActions = false,
    this.failTabActions = false,
    this.failFetchState = false,
    this.fetchStateGate,
    this.selectGate,
    this.closeGate,
    this.completeOnClose = true,
    this.sftpSession,
    this.onOpenSftp,
    this.hangSftp = false,
    this.updateStateOnSelect = true,
    this.cwdForSelectedTab,
    this.newTabIdPrefix = '',
    this.onFetchState,
    this.onTabAction,
    this.onExec,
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
  bool holdFetchState;
  bool holdTabActions;
  bool applyTabActionOnRelease;
  bool refuseTabActions;
  bool failTabActions;
  bool failFetchState;
  Completer<void>? fetchStateGate;
  Completer<void>? selectGate;
  Completer<void>? closeGate;
  final bool completeOnClose;
  final SftpSession? sftpSession;
  final Future<SftpSession> Function()? onOpenSftp;
  bool hangSftp;
  final bool updateStateOnSelect;
  final String? Function(String tabId)? cwdForSelectedTab;
  final String newTabIdPrefix;
  FutureOr<TermState?> Function()? onFetchState;
  FutureOr<TermState?> Function(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  })?
  onTabAction;
  FutureOr<ExecOutput> Function(String command)? onExec;
  final ExecOutput defaultExecOutput;

  final List<String> selectedTabs = <String>[];
  final List<(TerminalTabAction, String?, String?, String?)> tabCalls =
      <(TerminalTabAction, String?, String?, String?)>[];
  final List<
    ({
      TerminalTabAction action,
      String? id,
      String? cwd,
      String? harness,
      String? prompt,
    })
  >
  tabActionCalls = [];
  final List<(TermState?, Completer<TermState?>)> pendingStates = [];
  final List<Completer<TermState?>> pendingTabActions =
      <Completer<TermState?>>[];
  final List<
    (TerminalTabAction, String?, String?, String?, Completer<TermState?>)
  >
  pendingTabRequests = [];
  final List<List<int>> sent = <List<int>>[];
  final List<(int, int, int, int)> resizes = <(int, int, int, int)>[];
  final Map<String, ExecOutput> execResults;
  final List<String> commands = <String>[];
  int fetchStateCalls = 0;
  int resetBackoffCalls = 0;
  int focusCalls = 0;
  int blurCalls = 0;
  int releaseSizeCount = 0;
  int openSftpCalls = 0;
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

  void emitStdoutError(Object error) {
    if (!_stdout.isClosed) {
      _stdout.addError(error);
    }
  }

  void triggerDrop() {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  void setCwd(String cwd) {
    final current = state;
    if (current == null) {
      state = TermState(cwd: cwd);
      return;
    }
    state = TermState(
      cwd: cwd,
      stats: current.stats,
      muxer: current.muxer,
      tabs: current.tabs,
    );
  }

  void releaseNextState() {
    final (snapshot, completer) = pendingStates.removeAt(0);
    completer.complete(snapshot);
  }

  void releaseNextTabAction({
    TermState? overrideState,
    bool refuse = false,
    String? cwdOverride,
  }) {
    final completer = pendingTabActions.removeAt(0);
    final (action, id, cwd, harness, _) = pendingTabRequests.removeAt(0);
    if (refuse) {
      completer.complete(null);
      return;
    }
    if (overrideState != null) {
      state = overrideState;
    } else if (applyTabActionOnRelease) {
      _applyTabAction(action, id: id, cwd: cwd, harness: harness);
    }
    if (cwdOverride != null && state != null) {
      final current = state!;
      state = TermState(
        cwd: cwdOverride,
        stats: current.stats,
        muxer: current.muxer,
        tabs: current.tabs,
      );
    }
    completer.complete(state);
  }

  void releaseAllTabActions() {
    while (pendingTabActions.isNotEmpty) {
      releaseNextTabAction();
    }
  }

  void _applyTabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
  }) {
    final current = state;
    if (current == null) {
      return;
    }
    switch (action) {
      case TerminalTabAction.select:
        if (!updateStateOnSelect || id == null) {
          return;
        }
        state = TermState(
          cwd: cwdForSelectedTab?.call(id) ?? current.cwd,
          stats: current.stats,
          muxer: current.muxer,
          tabs: [
            for (final tab in current.tabs) tab.copyWith(active: tab.id == id),
          ],
        );
      case TerminalTabAction.newTab:
        final space = cwd ?? '';
        final label = space.isEmpty
            ? ''
            : current.tabs
                  .firstWhere(
                    (tab) => tab.workspace == space,
                    orElse: () => const TerminalTab(id: '', title: ''),
                  )
                  .workspaceLabel;
        state = TermState(
          cwd: current.cwd,
          stats: current.stats,
          muxer: current.muxer,
          tabs: [
            for (final tab in current.tabs) tab.copyWith(active: false),
            TerminalTab(
              id: '$newTabIdPrefix${current.tabs.length + 1}',
              title: 'new',
              workspace: space,
              workspaceLabel: label,
              active: true,
            ),
          ],
        );
      case TerminalTabAction.close:
        if (id == null) {
          return;
        }
        final index = current.tabs.indexWhere((tab) => tab.id == id);
        if (index < 0) {
          return;
        }
        final wasActive = current.tabs[index].active;
        final remaining = [...current.tabs]..removeAt(index);
        if (wasActive && remaining.isNotEmpty) {
          final next = index < remaining.length ? index : remaining.length - 1;
          remaining[next] = remaining[next].copyWith(active: true);
        }
        state = TermState(
          cwd: current.cwd,
          stats: current.stats,
          muxer: current.muxer,
          tabs: remaining,
        );
    }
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
    if (!completeOnClose) {
      return;
    }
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
  Future<TermState?> fetchState() {
    fetchStateCalls += 1;
    if (onFetchState != null) {
      return Future<TermState?>.sync(onFetchState!).then((resolved) {
        state = resolved;
        return resolved;
      });
    }
    if (holdFetchState) {
      final completer = Completer<TermState?>();
      pendingStates.add((state, completer));
      return completer.future;
    }
    final gate = fetchStateGate;
    if (gate != null) {
      return gate.future.then((_) => failFetchState ? null : state);
    }
    return Future.value(failFetchState ? null : state);
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async {
    tabCalls.add((action, id, cwd, harness));
    tabActionCalls.add((
      action: action,
      id: id,
      cwd: cwd,
      harness: harness,
      prompt: prompt,
    ));
    if (action == TerminalTabAction.select && id != null) {
      selectedTabs.add(id);
    }
    if (failTabActions) {
      throw StateError('the node dropped the tab action');
    }
    if (onTabAction != null) {
      return onTabAction!(
        action,
        id: id,
        cwd: cwd,
        harness: harness,
        prompt: prompt,
      );
    }
    if (holdTabActions) {
      final completer = Completer<TermState?>();
      pendingTabActions.add(completer);
      pendingTabRequests.add((action, id, cwd, harness, completer));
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
    _applyTabAction(action, id: id, cwd: cwd, harness: harness);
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
    if (onExec != null) {
      return onExec!(command);
    }
    return execResults[command] ?? defaultExecOutput;
  }

  @override
  Future<SftpSession> openSftp() {
    openSftpCalls += 1;
    final custom = onOpenSftp;
    if (custom != null) {
      return custom();
    }
    if (hangSftp) {
      return Completer<SftpSession>().future;
    }
    if (sftpSession != null) {
      return Future.value(sftpSession!);
    }
    return Future.error(UnsupportedError('no sftp in test'));
  }
}

class FakeCtrlTransport implements TunnCtrlTransport {
  final StreamController<List<int>> _incoming = StreamController<List<int>>();
  final List<int> _raw = <int>[];
  final List<String> sentLines = <String>[];
  int closeCount = 0;
  bool throwOnSend = false;

  @override
  Stream<List<int>> get incoming => _incoming.stream;

  @override
  void send(List<int> data) {
    if (throwOnSend) {
      throw StateError('broken channel');
    }
    _raw.addAll(data);
    while (true) {
      final newline = _raw.indexOf(0x0a);
      if (newline == -1) {
        return;
      }
      sentLines.add(utf8.decode(_raw.sublist(0, newline)));
      _raw.removeRange(0, newline + 1);
    }
  }

  @override
  Future<void> close() async {
    closeCount += 1;
    // A single-subscription controller's close future only completes once the
    // stream is consumed; the client may have already cancelled its listener,
    // so do not await it here.
    unawaited(_incoming.close());
  }

  void respond(String text) => _incoming.add(utf8.encode(text));

  void fail(Object error) => _incoming.addError(error);

  Future<void> eof() => _incoming.close();
}

class FakeExternalUrlHostApi implements TunnExternalUrlHostApi {
  FakeExternalUrlHostApi(this._onOpen);

  final Future<bool> Function(String url) _onOpen;

  @override
  // ignore: non_constant_identifier_names
  BinaryMessenger? get pigeonVar_binaryMessenger => null;

  @override
  // ignore: non_constant_identifier_names
  String get pigeonVar_messageChannelSuffix => '';

  @override
  Future<bool> open(String url) => _onOpen(url);
}
