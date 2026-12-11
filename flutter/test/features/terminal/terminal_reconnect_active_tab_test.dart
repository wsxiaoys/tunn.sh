import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../support/test_doubles.dart';

class _ReconnectFakeSession
    implements SshTerminalSession, SshSessionAux, InitialTabAwareSession {
  _ReconnectFakeSession({
    required this.state,
    required this.initialTabAccepted,
  });

  final TermState state;

  @override
  final bool initialTabAccepted;

  final StreamController<Uint8List> _stdout = StreamController<Uint8List>();
  final StreamController<Uint8List> _stderr = StreamController<Uint8List>();
  final Completer<void> _done = Completer<void>();
  bool _alive = true;

  @override
  Stream<Uint8List> get stdout => _stdout.stream;

  @override
  Stream<Uint8List> get stderr => _stderr.stream;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => _alive && !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<TermState?> fetchState() async => state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async => state;

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  Future<void> releaseSize() async {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 5),
    int maxBytes = 64 * 1024,
  }) async => const ExecOutput(exitCode: 0, stdout: '', stderr: '');

  @override
  Future<SftpSession> openSftp() =>
      Future<SftpSession>.error(UnsupportedError('no sftp'));

  @override
  void resetCtrlBackoff() {}

  void simulateStreamClosed() {
    _alive = false;
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  Future<void> close() async {
    simulateStreamClosed();
    await _stdout.close();
    await _stderr.close();
  }
}

class _RecordingRepository implements SshTerminalRepository {
  _RecordingRepository(this._onConnect);

  final SshTerminalSession Function(int attempt, String? initialTabId)
  _onConnect;
  final List<String?> requestedInitialTabs = <String?>[];

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) async {
    final attempt = requestedInitialTabs.length;
    requestedInitialTabs.add(initialTabId);
    return _onConnect(attempt, initialTabId);
  }
}

void main() {
  test(
    'unexpected disconnect auto-reconnect passes lastKnownActiveTabId as initialTabId without arming tab-switch scrim',
    () async {
      late _ReconnectFakeSession firstSession;
      late _ReconnectFakeSession secondSession;
      final reconnected = Completer<void>();

      final repo = _RecordingRepository((attempt, initialTabId) {
        if (attempt == 0) {
          firstSession = _ReconnectFakeSession(
            initialTabAccepted: false,
            state: const TermState(
              muxer: 'hc',
              tabs: [
                TerminalTab(id: 't1', title: 'one'),
                TerminalTab(id: 't2', title: 'two', active: true),
                TerminalTab(id: 't3', title: 'three'),
              ],
            ),
          );
          return firstSession;
        }
        secondSession = _ReconnectFakeSession(
          initialTabAccepted: initialTabId == 't2',
          state: TermState(
            muxer: 'hc',
            tabs: [
              const TerminalTab(id: 't1', title: 'one'),
              TerminalTab(
                id: 't2',
                title: 'two',
                active: initialTabId == 't2',
              ),
              const TerminalTab(id: 't3', title: 'three'),
            ],
          ),
        );
        if (!reconnected.isCompleted) {
          reconnected.complete();
        }
        return secondSession;
      });

      final controller = TerminalSessionController(
        host: buildHost('l2-reconnect-tab'),
        repository: repo,
        statePollInterval: const Duration(minutes: 5),
        maxAutoReconnectAttempts: 3,
        reconnectInitialDelay: const Duration(milliseconds: 10),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(Duration.zero);

      expect(repo.requestedInitialTabs, <String?>[null]);
      expect(controller.activeTab?.id, 't2');
      expect(controller.isSwitchingTab, isFalse);

      // Simulate unexpected L1/stream termination (`stream_closed`).
      firstSession.simulateStreamClosed();
      await reconnected.future.timeout(const Duration(seconds: 2));
      await Future<void>.delayed(Duration.zero);

      // Auto-reconnect must request previously active tab `t2` without arming
      // the tab-switch scrim.
      expect(repo.requestedInitialTabs, <String?>[null, 't2']);
      expect(controller.isConnected, isTrue);
      expect(controller.activeTab?.id, 't2');
      expect(controller.isSwitchingTab, isFalse);
      expect(controller.isAwaitingSwitchRedraw, isFalse);

      await secondSession.close();
    },
  );
}
