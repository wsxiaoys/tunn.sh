import 'dart:async';
import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:vt/vt.dart';

import '../../support/test_doubles.dart';

const _rexProtoAttachReset =
    '\x1b[?1049l\x1b[?1047l'
    '\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?1007l\x1b[?2004l\x1b[?2026l'
    '\x1b[?1l\x1b[?6l\x1b[?7h\x1b[?25h\x1b[?66l\x1b[4l'
    '\x1b[r\x1b[0m'
    '\x1b[2J\x1b[H';

/// Builds a multi-screen replay (> 24 rows) so earlier lines sit in scrollback
/// above the viewport, where `CSI 2 J` alone would leave them behind.
String _buildScrollbackReplay() {
  final buffer = StringBuffer('LOGO-BANNER\r\n');
  for (var i = 1; i <= 30; i += 1) {
    buffer.write('SCROLLBACK-LINE-${i.toString().padLeft(2, '0')}\r\n');
  }
  buffer.write('prompt\$ ');
  return buffer.toString();
}

class _EmittingTerminalSession implements SshTerminalSession {
  final StreamController<List<int>> _stdout = StreamController<List<int>>();
  final Completer<void> _done = Completer<void>();
  bool alive = true;

  void emitStdout(String text) {
    _stdout.add(utf8.encode(text));
  }

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stdout => _stdout.stream;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Future<void> close() async {
    alive = false;
    if (!_done.isCompleted) {
      _done.complete();
    }
    if (!_stdout.isClosed) {
      await _stdout.close();
    }
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> send(List<int> data) async {}
}

class _MuxerAuxSession extends _EmittingTerminalSession
    implements SshSessionAux {
  _MuxerAuxSession({this.state, this.fetchStateGate});

  TermState? state;
  Future<void>? fetchStateGate;

  @override
  Future<TermState?> fetchState({
    Duration timeout = const Duration(seconds: 4),
  }) async {
    final gate = fetchStateGate;
    if (gate != null) {
      await gate;
    }
    return state;
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    Duration timeout = const Duration(seconds: 5),
  }) async => state;

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(exitCode: 0, stdout: '', stderr: '');

  @override
  Future<void> focus({Duration timeout = const Duration(seconds: 2)}) async {}

  @override
  Future<void> blur({Duration timeout = const Duration(seconds: 2)}) async {}

  @override
  Future<void> releaseSize() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<SftpSession> openSftp() => throw UnimplementedError();
}

/// A session whose teardown fails: its stdout subscription refuses to cancel
/// (a transport that throws on the way out) and `close()` throws as well. Both
/// are awaited inside the controller's teardown, so a missing guard there would
/// escape with `_disconnecting` still latched — after which connect() and
/// disconnect() both early-return and the session is wedged for good.
class ThrowingTeardownSession implements SshTerminalSession {
  ThrowingTeardownSession() {
    _stdout = StreamController<List<int>>(
      onCancel: () async => throw StateError('cancel failed'),
    );
  }

  late final StreamController<List<int>> _stdout;
  final Completer<void> _done = Completer<void>();
  bool alive = true;
  int closeCount = 0;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => alive && !_done.isCompleted;

  @override
  Stream<List<int>> get stdout => _stdout.stream;

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Future<void> close() async {
    closeCount += 1;
    throw StateError('close failed');
  }

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> send(List<int> data) async {}
}

void main() {
  group('TerminalSessionController foreground resume', () {
    test('a still-alive session is resized, not reconnected', () async {
      final session = TrackableTerminalSession();
      final repository = CountingTerminalRepository((_) => session);
      final controller = TerminalSessionController(
        host: buildHost('resume-alive'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(repository.connectCount, 1);

      await controller.handleAppResumed();

      expect(repository.connectCount, 1);
      expect(controller.status, TerminalConnectionStatus.connected);
    });

    test('a dead session reconnects silently without a banner or replay', () async {
      final dead = TrackableTerminalSession()..alive = false;
      final fresh = TrackableTerminalSession();
      final repository = CountingTerminalRepository(
        (count) => count == 0 ? dead : fresh,
      );
      final controller = TerminalSessionController(
        host: buildHost('resume-dead'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(repository.connectCount, 1);

      // A sentinel written into the on-screen buffer must survive the silent
      // reconnect: connect() must not clear the buffer on a silent reconnect.
      controller.writeTerminal('SENTINEL-BUFFER\r\n');
      final bannersBefore = _countOccurrences(
        _terminalText(controller.terminal),
        'Connecting to',
      );
      expect(_terminalText(controller.terminal), contains('SENTINEL-BUFFER'));

      await controller.handleAppResumed();

      expect(repository.connectCount, 2);
      expect(fresh.sent, isEmpty);
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(_terminalText(controller.terminal), contains('SENTINEL-BUFFER'));
      expect(
        _countOccurrences(_terminalText(controller.terminal), 'Connecting to'),
        bannersBefore,
      );
    });

    test(
      'unexpected session drop auto-reconnects silently with backoff',
      () async {
        final fake = FakeAsync();
        final first = TrackableTerminalSession();
        final second = TrackableTerminalSession();
        var attempts = 0;
        final repository = CountingTerminalRepository((_) {
          attempts += 1;
          if (attempts == 1) return first;
          if (attempts == 2) {
            throw Exception('network still down');
          }
          return second;
        });
        late final TerminalSessionController controller;
        fake.run((_) {
          controller = TerminalSessionController(
            host: buildHost('auto-reconnect'),
            repository: repository,
            reconnectInitialDelay: const Duration(milliseconds: 10),
            reconnectMaxDelay: const Duration(milliseconds: 20),
          );
        });
        addTearDown(() => fake.run((_) => controller.dispose()));

        fake.run((_) => unawaited(controller.connect()));
        await _pumpFakeMicrotasks(fake);
        controller.writeTerminal('KEEP-ME\r\n');
        expect(controller.status, TerminalConnectionStatus.connected);

        // Simulate an unexpected remote/socket drop.
        fake.run((_) => unawaited(first.close()));
        await _pumpFakeMicrotasks(fake);

        // Retry 1 fires after initialDelay (10ms) and fails; retry 2 fires
        // after backed-off delay (20ms) and succeeds.
        fake.run((async) => async.elapse(const Duration(milliseconds: 10)));
        await _pumpFakeMicrotasks(fake);
        fake.run((async) => async.elapse(const Duration(milliseconds: 20)));
        await _pumpFakeMicrotasks(fake);

        expect(attempts, 3);
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(_terminalText(controller.terminal), contains('KEEP-ME'));
      },
    );

    test(
      'explicit disconnect disables auto-reconnect and resume reconnect',
      () async {
        final fake = FakeAsync();
        final first = TrackableTerminalSession();
        final repository = CountingTerminalRepository((_) => first);
        late final TerminalSessionController controller;
        fake.run((_) {
          controller = TerminalSessionController(
            host: buildHost('manual-disconnect'),
            repository: repository,
            reconnectInitialDelay: const Duration(milliseconds: 10),
          );
        });
        addTearDown(() => fake.run((_) => controller.dispose()));

        fake.run((_) => unawaited(controller.connect()));
        await _pumpFakeMicrotasks(fake);
        fake.run((_) => unawaited(controller.disconnect()));
        await _pumpFakeMicrotasks(fake);
        fake.run((async) => async.elapse(const Duration(milliseconds: 30)));
        await _pumpFakeMicrotasks(fake);
        fake.run((_) => unawaited(controller.handleAppResumed()));
        await _pumpFakeMicrotasks(fake);

        expect(repository.connectCount, 1);
        expect(controller.status, TerminalConnectionStatus.disconnected);
      },
    );

    test('handleAppResumed recovers a failed session with null _session', () async {
      final recovered = TrackableTerminalSession();
      var attempts = 0;
      final repository = CountingTerminalRepository((_) {
        attempts += 1;
        if (attempts == 1) {
          throw Exception('offline on initial connect');
        }
        return recovered;
      });
      final controller = TerminalSessionController(
        host: buildHost('resume-after-fail'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.failed);

      await controller.handleAppResumed();

      expect(attempts, 2);
      expect(controller.status, TerminalConnectionStatus.connected);
    });

    test('auto-reconnect stops after maxAutoReconnectAttempts', () async {
      final fake = FakeAsync();
      final first = TrackableTerminalSession();
      var attempts = 0;
      final repository = CountingTerminalRepository((_) {
        attempts += 1;
        if (attempts == 1) return first;
        throw Exception('still unreachable');
      });
      late final TerminalSessionController controller;
      fake.run((_) {
        controller = TerminalSessionController(
          host: buildHost('exhausted'),
          repository: repository,
          reconnectInitialDelay: const Duration(milliseconds: 5),
          reconnectMaxDelay: const Duration(milliseconds: 10),
          maxAutoReconnectAttempts: 2,
        );
      });
      addTearDown(() => fake.run((_) => controller.dispose()));

      fake.run((_) => unawaited(controller.connect()));
      await _pumpFakeMicrotasks(fake);
      fake.run((_) => unawaited(first.close()));
      await _pumpFakeMicrotasks(fake);

      // Retry 1 (5ms), retry 2 (10ms), then extra time to prove retries stop.
      fake.run((async) => async.elapse(const Duration(milliseconds: 5)));
      await _pumpFakeMicrotasks(fake);
      fake.run((async) => async.elapse(const Duration(milliseconds: 10)));
      await _pumpFakeMicrotasks(fake);
      fake.run((async) => async.elapse(const Duration(milliseconds: 50)));
      await _pumpFakeMicrotasks(fake);

      // 1 initial connect + 2 retries = 3 total attempts.
      expect(attempts, 3);
      expect(controller.status, TerminalConnectionStatus.failed);
      expect(
        _terminalText(controller.terminal),
        contains('Connection closed.'),
      );
    });

    test('a slow teardown stops reporting a live session first', () async {
      final release = Completer<void>();
      final session = TrackableTerminalSession(closeGate: release.future);
      final repository = CountingTerminalRepository((_) => session);
      final controller = TerminalSessionController(
        host: buildHost('slow-close'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.connected);

      final closing = controller.disconnect();
      await Future<void>.delayed(Duration.zero);

      // The close is still in flight. Reporting "connected" here would be a
      // controller advertising a session it has already dropped, with every
      // keystroke then vanishing into a null _session.
      expect(controller.status, isNot(TerminalConnectionStatus.connected));
      expect(session.closeCount, 1);

      release.complete();
      await closing;
      expect(controller.status, TerminalConnectionStatus.disconnected);
    });

    test('a teardown that throws leaves the controller recoverable', () async {
      final throwing = ThrowingTeardownSession();
      var attempts = 0;
      final repository = CountingTerminalRepository((_) {
        attempts += 1;
        return attempts == 1 ? throwing : TrackableTerminalSession();
      });
      final controller = TerminalSessionController(
        host: buildHost('teardown-throws'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(attempts, 1);

      // The OS killed the sockets while the app was backgrounded, and the
      // teardown on the way back throws.
      throwing.alive = false;
      await controller.handleAppResumed();

      expect(attempts, 2);
      expect(controller.status, TerminalConnectionStatus.connected);

      // The wedge is gone: a manual Retry reaches a connected session instead of
      // early-returning on a stuck _disconnecting.
      await controller.reconnect();
      expect(attempts, 3);
      expect(controller.status, TerminalConnectionStatus.connected);
    });

    test('isReconnecting is true while an automatic retry is pending', () async {
      final first = TrackableTerminalSession();
      final repository = CountingTerminalRepository(
        (count) => count == 0 ? first : TrackableTerminalSession(),
      );
      final controller = TerminalSessionController(
        host: buildHost('pending'),
        repository: repository,
        reconnectInitialDelay: const Duration(milliseconds: 40),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await first.close();
      await Future<void>.delayed(Duration.zero);

      expect(controller.status, TerminalConnectionStatus.disconnected);
      expect(controller.isReconnecting, isTrue);
    });

    test('reconnect() tears down and connects again', () async {
      final sessions = <TrackableTerminalSession>[];
      final repository = CountingTerminalRepository((_) {
        final session = TrackableTerminalSession();
        sessions.add(session);
        return session;
      });
      final controller = TerminalSessionController(
        host: buildHost('retry'),
        repository: repository,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await controller.disconnect();
      expect(controller.isReconnecting, isFalse);

      await controller.reconnect();

      expect(controller.status, TerminalConnectionStatus.connected);
      expect(sessions.length, 2);
    });
  });

  group('TerminalSessionController silent reconnect scrollback reset', () {
    test(
      'rex silent reconnect via fetchState keeps buffer until replay and does not duplicate across consecutive reconnects',
      () async {
        const rexState = TermState(
          muxer: 'rex',
          tabs: [TerminalTab(id: 'block:1', title: 'shell', active: true)],
        );
        final sessions = <_MuxerAuxSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _MuxerAuxSession(state: rexState);
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('rex-resume'),
          repository: repository,
          statePollInterval: const Duration(minutes: 5),
          cpuWarmupDelay: const Duration(minutes: 5),
        );
        addTearDown(controller.dispose);

        final replay = _buildScrollbackReplay();

        await controller.connect();
        await Future<void>.delayed(Duration.zero);
        expect(controller.muxer, 'rex');

        sessions[0].emitStdout('$_rexProtoAttachReset$replay');
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );

        // Track every terminal listener notification during silent reconnect to
        // verify there is no intermediate blank frame before replay arrives.
        var sawBlankFrame = false;
        void checkNoBlankFrame() {
          if (_terminalText(controller.terminal).trim().isEmpty) {
            sawBlankFrame = true;
          }
        }

        controller.terminalRepaint.addListener(checkNoBlankFrame);
        addTearDown(
          () => controller.terminalRepaint.removeListener(checkNoBlankFrame),
        );

        // 1st consecutive silent reconnect.
        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);
        expect(controller.status, TerminalConnectionStatus.connected);

        // Buffer must NOT be blanked before the first stdout arrives.
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[1].emitStdout('$_rexProtoAttachReset$replay');
        await Future<void>.delayed(Duration.zero);
        expect(sawBlankFrame, isFalse);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-30',
          ),
          1,
        );

        // 2nd consecutive silent reconnect.
        sessions[1].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 3);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[2].emitStdout('$_rexProtoAttachReset$replay');
        await Future<void>.delayed(Duration.zero);
        expect(sawBlankFrame, isFalse);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-30',
          ),
          1,
        );
      },
    );

    test(
      'rex silent reconnect via snapshotAgents resets before replay without fetchState',
      () async {
        final sessions = <_EmittingTerminalSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _EmittingTerminalSession();
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('rex-snapshot'),
          repository: repository,
          snapshotAgents: const [
            RoomAgent(
              tab: 'block:1',
              title: 'agent',
              app: 'claude',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        addTearDown(controller.dispose);

        final replay = _buildScrollbackReplay();

        await controller.connect();
        sessions[0].emitStdout(replay);
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);

        // Still visible before first stdout arrives.
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        // Even a raw replay without CSI 2 J resets cleanly because snapshotAgents
        // marked this session as muxer-backed.
        sessions[1].emitStdout(replay);
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );
      },
    );

    test(
      'hc silent reconnect replaces raw history replay without CSI 2 J',
      () async {
        const hcState = TermState(
          muxer: 'hc',
          tabs: [TerminalTab(id: 'tab-1', title: 'shell', active: true)],
        );
        final sessions = <_MuxerAuxSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _MuxerAuxSession(state: hcState);
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('hc-resume'),
          repository: repository,
          statePollInterval: const Duration(minutes: 5),
          cpuWarmupDelay: const Duration(minutes: 5),
        );
        addTearDown(controller.dispose);

        final rawHistory = _buildScrollbackReplay();

        await controller.connect();
        await Future<void>.delayed(Duration.zero);
        expect(controller.muxer, 'hc');

        sessions[0].emitStdout(rawHistory);
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);

        // Before replay arrives, old scrollback remains on screen.
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        // hc emits raw history with no CSI 2 J at all.
        sessions[1].emitStdout(rawHistory);
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-30',
          ),
          1,
        );
      },
    );

    test(
      'unexpected drop + scheduleAutoReconnect remembers muxer across clearStatus and resets before replay',
      () async {
        final fake = FakeAsync();
        const hcState = TermState(
          muxer: 'hc',
          tabs: [TerminalTab(id: 'tab-1', title: 'shell', active: true)],
        );
        final sessions = <_MuxerAuxSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _MuxerAuxSession(state: hcState);
          sessions.add(session);
          return session;
        });
        late final TerminalSessionController controller;
        fake.run((_) {
          controller = TerminalSessionController(
            host: buildHost('auto-reconnect-muxer'),
            repository: repository,
            reconnectInitialDelay: const Duration(milliseconds: 10),
            reconnectMaxDelay: const Duration(milliseconds: 20),
            statePollInterval: const Duration(minutes: 5),
            cpuWarmupDelay: const Duration(minutes: 5),
          );
        });
        addTearDown(() => fake.run((_) => controller.dispose()));

        final replay = _buildScrollbackReplay();

        fake.run((_) => unawaited(controller.connect()));
        await _pumpFakeMicrotasks(fake);
        expect(controller.muxer, 'hc');

        fake.run((_) => sessions[0].emitStdout(replay));
        await _pumpFakeMicrotasks(fake);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        // Unexpected remote drop triggers _ctrl.clearStatus() (clearing muxer
        // to '') before scheduleAutoReconnect() runs _reconnectSilently().
        fake.run((_) => unawaited(sessions[0].close()));
        await _pumpFakeMicrotasks(fake);
        expect(controller.muxer, isEmpty);
        expect(controller.isReconnecting, isTrue);

        // Advance past reconnectInitialDelay to connect sessions[1].
        fake.run((async) => async.elapse(const Duration(milliseconds: 10)));
        await _pumpFakeMicrotasks(fake);
        expect(sessions.length, 2);
        expect(controller.status, TerminalConnectionStatus.connected);

        // Still visible before first stdout arrives.
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        fake.run((_) => sessions[1].emitStdout(replay));
        await _pumpFakeMicrotasks(fake);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );
      },
    );

    test(
      'silent reconnect before any TermState poll resets when protoAttachReset arrives (single chunk and split chunks)',
      () async {
        final sessions = <_EmittingTerminalSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _EmittingTerminalSession();
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('unknown-muxer-preamble'),
          repository: repository,
        );
        addTearDown(controller.dispose);

        final replay = _buildScrollbackReplay();

        await controller.connect();
        sessions[0].emitStdout('$_rexProtoAttachReset$replay');
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        // 1st silent reconnect: protoAttachReset split across two chunks
        // before `\x1b[2J`.
        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);

        final splitAt = _rexProtoAttachReset.indexOf('\x1b[2J');
        expect(splitAt, greaterThan(0));
        sessions[1].emitStdout(_rexProtoAttachReset.substring(0, splitAt));
        await Future<void>.delayed(Duration.zero);
        // Old scrollback still intact after control-only prefix.
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[1].emitStdout('${_rexProtoAttachReset.substring(splitAt)}$replay');
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );

        // 2nd silent reconnect: split right inside `\x1b[2J` (`\x1b[2` | `J`).
        sessions[1].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 3);

        final splitMidCsi = splitAt + 3; // after `\x1b[2`
        sessions[2].emitStdout(_rexProtoAttachReset.substring(0, splitMidCsi));
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[2].emitStdout(
          '${_rexProtoAttachReset.substring(splitMidCsi)}$replay',
        );
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );

        // 3rd silent reconnect: split preamble that enters alt-screen in chunk
        // 1 (`\x1b[?1049h\x1b[2`) and finishes `CSI 2 J` in chunk 2 must stay
        // in alt-screen while clearing pre-reconnect main-buffer scrollback
        // AND viewport.
        sessions[2].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 4);

        sessions[3].emitStdout('\x1b[?1049h\x1b[2');
        await Future<void>.delayed(Duration.zero);
        expect(controller.terminal.activeScreen, TerminalScreen.alternate);

        sessions[3].emitStdout('J\x1b[HALT-REPLAY-BODY');
        await Future<void>.delayed(Duration.zero);
        expect(controller.terminal.activeScreen, TerminalScreen.alternate);
        expect(
          _terminalText(controller.terminal),
          contains('ALT-REPLAY-BODY'),
        );

        // Exiting alt-screen must reveal a cleared primary buffer and scrollback.
        sessions[3].emitStdout('\x1b[?1049l');
        await Future<void>.delayed(Duration.zero);
        expect(controller.terminal.activeScreen, TerminalScreen.primary);
        expect(controller.terminal.scrollbackRows, 0);
        final primaryText = _terminalText(controller.terminal);
        expect(primaryText, isNot(contains('LOGO-BANNER')));
        expect(primaryText, isNot(contains('SCROLLBACK-LINE-30')));

        // 4th silent reconnect: unterminated OSC aborted by `CSI 2 J` must
        // still detect `CSI 2 J` and clear stale scrollback.
        sessions[3].emitStdout('\x1b[?1049l$replay');
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[3].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 5);

        sessions[4].emitStdout('\x1b]0;unterminated\x1b[2J\x1b[H$replay');
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );
      },
    );

    test(
      'fetchState resolving muxer between split alt-screen preamble chunks preserves alt-screen and parser state',
      () async {
        const rexState = TermState(
          muxer: 'rex',
          tabs: [TerminalTab(id: 'block:1', title: 'vim', active: true)],
        );
        final initialGate = Completer<void>();
        final reconnectGate = Completer<void>();
        final sessions = <_MuxerAuxSession>[];
        final repository = CountingTerminalRepository((count) {
          final session = _MuxerAuxSession(
            state: rexState,
            fetchStateGate: count == 0
                ? initialGate.future
                : reconnectGate.future,
          );
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('race-split-alt'),
          repository: repository,
          statePollInterval: const Duration(minutes: 5),
          cpuWarmupDelay: const Duration(minutes: 5),
        );
        addTearDown(() {
          if (!initialGate.isCompleted) initialGate.complete();
          if (!reconnectGate.isCompleted) reconnectGate.complete();
          controller.dispose();
        });

        await controller.connect();
        // Initial connection drops before fetchState ever resolves, so hadMuxer
        // is still false when the silent reconnect begins.
        sessions[0].emitStdout(_buildScrollbackReplay());
        await Future<void>.delayed(Duration.zero);
        expect(controller.terminal.scrollbackRows, greaterThan(0));

        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);

        // Chunk 1 enters alt-screen and starts a split CSI 2 J.
        sessions[1].emitStdout('\x1b[?1049h\x1b[2');
        await Future<void>.delayed(Duration.zero);
        expect(controller.terminal.activeScreen, TerminalScreen.alternate);

        // Now fetchState resolves muxer: 'rex' BETWEEN chunk 1 and chunk 2!
        reconnectGate.complete();
        await Future<void>.delayed(Duration.zero);
        expect(controller.muxer, 'rex');

        // Chunk 2 finishes `CSI 2 J` and renders alt-screen replay.
        sessions[1].emitStdout('J\x1b[HALT-REPLAY-BODY');
        await Future<void>.delayed(Duration.zero);

        expect(controller.terminal.activeScreen, TerminalScreen.alternate);
        final altText = _terminalText(controller.terminal);
        expect(altText, contains('ALT-REPLAY-BODY'));
        expect(altText, isNot(contains('JALT-REPLAY-BODY')));

        // Exiting alt-screen must reveal a cleared primary buffer and scrollback.
        sessions[1].emitStdout('\x1b[?1049l');
        await Future<void>.delayed(Duration.zero);
        expect(controller.terminal.activeScreen, TerminalScreen.primary);
        expect(controller.terminal.scrollbackRows, 0);
        final primaryText = _terminalText(controller.terminal);
        expect(primaryText, isNot(contains('LOGO-BANNER')));
        expect(primaryText, isNot(contains('SCROLLBACK-LINE-30')));
      },
    );

    test(
      'split CSI 2 J without following home sequence does not print orphaned completion byte',
      () async {
        final sessions = <_EmittingTerminalSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _EmittingTerminalSession();
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('split-csi-no-home'),
          repository: repository,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);

        // Chunk 1 ends mid-CSI (`CSI 2`).
        sessions[1].emitStdout('\x1b[?2004h\x1b[2');
        await Future<void>.delayed(Duration.zero);

        // Chunk 2 sends ONLY the completion byte `J` (no `\x1b[H`, no body).
        sessions[1].emitStdout('J');
        await Future<void>.delayed(Duration.zero);

        final text = _terminalText(controller.terminal);
        expect(text, isNot(contains('J')));
        expect(text.trim(), isEmpty);
      },
    );

    test(
      'fetchState resolving hc muxer between control-only chunk 1 and raw history chunk 2 resets without duplicating',
      () async {
        const hcState = TermState(
          muxer: 'hc',
          tabs: [TerminalTab(id: 'tab-1', title: 'shell', active: true)],
        );
        final initialGate = Completer<void>();
        final reconnectGate = Completer<void>();
        final sessions = <_MuxerAuxSession>[];
        final repository = CountingTerminalRepository((count) {
          final session = _MuxerAuxSession(
            state: hcState,
            fetchStateGate: count == 0
                ? initialGate.future
                : reconnectGate.future,
          );
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('race-hc-osc'),
          repository: repository,
          statePollInterval: const Duration(minutes: 5),
          cpuWarmupDelay: const Duration(minutes: 5),
        );
        addTearDown(() {
          if (!initialGate.isCompleted) initialGate.complete();
          if (!reconnectGate.isCompleted) reconnectGate.complete();
          controller.dispose();
        });

        final replay = _buildScrollbackReplay();

        await controller.connect();
        sessions[0].emitStdout(replay);
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);

        // Chunk 1 is control-only (OSC title) while hadMuxer is still false.
        sessions[1].emitStdout('\x1b]0;tab\x07');
        await Future<void>.delayed(Duration.zero);

        // fetchState resolves muxer: 'hc' before chunk 2 arrives.
        reconnectGate.complete();
        await Future<void>.delayed(Duration.zero);
        expect(controller.muxer, 'hc');

        // Chunk 2 emits raw history with no CSI 2 J.
        sessions[1].emitStdout(replay);
        await Future<void>.delayed(Duration.zero);

        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-30',
          ),
          1,
        );
      },
    );

    test(
      'dropped session mid-OSC and mid-CSI does not corrupt output after silent or manual reconnect',
      () async {
        // 1. Plain shell silent reconnect after mid-OSC and mid-CSI drops.
        final plainSessions = <_EmittingTerminalSession>[];
        final plainController = TerminalSessionController(
          host: buildHost('parser-reset-plain'),
          repository: CountingTerminalRepository((_) {
            final s = _EmittingTerminalSession();
            plainSessions.add(s);
            return s;
          }),
        );
        addTearDown(plainController.dispose);

        await plainController.connect();
        plainSessions[0].emitStdout('BEFORE-OSC\r\n\x1b]0;partial');
        await Future<void>.delayed(Duration.zero);

        plainSessions[0].alive = false;
        await plainController.handleAppResumed();
        plainSessions[1].emitStdout('AFTER-OSC\r\n\x1b[1');
        await Future<void>.delayed(Duration.zero);

        expect(_terminalText(plainController.terminal), contains('BEFORE-OSC'));
        expect(_terminalText(plainController.terminal), contains('AFTER-OSC'));

        // Silent reconnect after mid-CSI drop (`\x1b[1`).
        plainSessions[1].alive = false;
        await plainController.handleAppResumed();
        plainSessions[2].emitStdout('mAFTER-CSI\r\n');
        await Future<void>.delayed(Duration.zero);
        expect(_terminalText(plainController.terminal), contains('mAFTER-CSI'));

        // Manual reconnect after mid-OSC drop resets both parser and buffer.
        plainSessions[2].emitStdout('\x1b]0;stuck-before-manual');
        await Future<void>.delayed(Duration.zero);
        await plainController.reconnect();
        plainSessions[3].emitStdout('MANUAL-FRESH\r\n');
        await Future<void>.delayed(Duration.zero);
        final manualText = _terminalText(plainController.terminal);
        expect(manualText, contains('MANUAL-FRESH'));
        expect(manualText, isNot(contains('BEFORE-OSC')));

        // 2. hc muxer silent reconnect after mid-OSC drop.
        const hcState = TermState(
          muxer: 'hc',
          tabs: [TerminalTab(id: 't1', title: 'shell', active: true)],
        );
        final hcSessions = <_MuxerAuxSession>[];
        final hcController = TerminalSessionController(
          host: buildHost('parser-reset-hc'),
          repository: CountingTerminalRepository((_) {
            final s = _MuxerAuxSession(state: hcState);
            hcSessions.add(s);
            return s;
          }),
          statePollInterval: const Duration(minutes: 5),
          cpuWarmupDelay: const Duration(minutes: 5),
        );
        addTearDown(hcController.dispose);

        await hcController.connect();
        await Future<void>.delayed(Duration.zero);
        hcSessions[0].emitStdout('OLD-HC-LINE\r\n\x1b]0;partial');
        await Future<void>.delayed(Duration.zero);

        hcSessions[0].alive = false;
        await hcController.handleAppResumed();
        hcSessions[1].emitStdout('FRESH-HC-REPLAY\r\n');
        await Future<void>.delayed(Duration.zero);
        final hcText = _terminalText(hcController.terminal);
        expect(hcText, contains('FRESH-HC-REPLAY'));
        expect(hcText, isNot(contains('OLD-HC-LINE')));
      },
    );

    test(
      'deferred reset is not consumed by a chunk stripped to empty by outputFilter',
      () async {
        const hcState = TermState(
          muxer: 'hc',
          tabs: [TerminalTab(id: 'tab-1', title: 'shell', active: true)],
        );
        final sessions = <_MuxerAuxSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _MuxerAuxSession(state: hcState);
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('apc-filtered'),
          repository: repository,
          statePollInterval: const Duration(minutes: 5),
          cpuWarmupDelay: const Duration(minutes: 5),
        );
        addTearDown(controller.dispose);

        final replay = _buildScrollbackReplay();

        await controller.connect();
        await Future<void>.delayed(Duration.zero);
        sessions[0].emitStdout(replay);
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);

        // First chunk is an APC sequence that TerminalStringSequenceFilter
        // strips to an empty string; it must NOT consume the deferred reset.
        sessions[1].emitStdout('\x1b_foo\x1b\\');
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );

        // Next chunk carries the real replay and must still reset cleanly.
        sessions[1].emitStdout(replay);
        await Future<void>.delayed(Duration.zero);
        expect(
          _countOccurrences(_terminalText(controller.terminal), 'LOGO-BANNER'),
          1,
        );
        expect(
          _countOccurrences(
            _terminalText(controller.terminal),
            'SCROLLBACK-LINE-01',
          ),
          1,
        );
      },
    );

    test(
      'plain shell silent reconnect preserves old scrollback when login banner arrives',
      () async {
        final sessions = <_EmittingTerminalSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _EmittingTerminalSession();
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('plain-shell-resume'),
          repository: repository,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        // Push SENTINEL-BUFFER into scrollback above the 24-row viewport so a
        // later in-session `clear` (`CSI 2 J`) proves scrollback stays intact.
        final preScrollback = StringBuffer('SENTINEL-BUFFER\r\n');
        for (var i = 1; i <= 26; i += 1) {
          preScrollback.write('shell-line-$i\r\n');
        }
        preScrollback.write('\$ ');
        sessions[0].emitStdout(preScrollback.toString());
        await Future<void>.delayed(Duration.zero);
        expect(_terminalText(controller.terminal), contains('SENTINEL-BUFFER'));

        sessions[0].alive = false;
        await controller.handleAppResumed();
        expect(sessions.length, 2);

        sessions[1].emitStdout('Last login: Mon Dec 6 12:00:00\r\n\$ ');
        await Future<void>.delayed(Duration.zero);

        final text = _terminalText(controller.terminal);
        expect(text, contains('SENTINEL-BUFFER'));
        expect(text, contains('Last login: Mon Dec 6 12:00:00'));

        // A later `clear` (`\x1b[2J\x1b[H`) sent after the login banner must
        // NOT trigger a silent-reconnect fullReset or wipe SENTINEL-BUFFER
        // from scrollback.
        sessions[1].emitStdout('\x1b[2J\x1b[H\$ ');
        await Future<void>.delayed(Duration.zero);
        expect(_terminalText(controller.terminal), contains('SENTINEL-BUFFER'));
      },
    );

    test(
      'manual reconnect resets main and alt buffers, alt-screen, and synchronized output mode',
      () async {
        final sessions = <_EmittingTerminalSession>[];
        final repository = CountingTerminalRepository((_) {
          final session = _EmittingTerminalSession();
          sessions.add(session);
          return session;
        });
        final controller = TerminalSessionController(
          host: buildHost('full-reset-reconnect'),
          repository: repository,
        );
        addTearDown(controller.dispose);

        await controller.connect();

        // Populate main-buffer scrollback, enter alt-screen, write alt content,
        // and enable synchronized output mode (?2026h).
        sessions[0].emitStdout(
          '${_buildScrollbackReplay()}\x1b[?1049hALT-SCREEN-TEXT\x1b[?2026h',
        );
        await Future<void>.delayed(Duration.zero);
        expect(controller.terminal.activeScreen, TerminalScreen.alternate);
        expect(
          controller.terminal.isModeEnabled(TerminalMode.synchronizedOutput),
          isTrue,
        );
        expect(
          _terminalText(controller.terminal),
          contains('ALT-SCREEN-TEXT'),
        );

        // Non-silent manual reconnect must perform a full reset across both
        // buffers and all modes.
        await controller.reconnect();
        expect(sessions.length, 2);
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(controller.terminal.activeScreen, TerminalScreen.primary);
        expect(
          controller.terminal.isModeEnabled(TerminalMode.synchronizedOutput),
          isFalse,
        );
        expect(controller.terminal.scrollbackRows, 0);
        expect(
          _terminalText(controller.terminal),
          isNot(contains('LOGO-BANNER')),
        );
        expect(
          _terminalText(controller.terminal),
          isNot(contains('ALT-SCREEN-TEXT')),
        );
        expect(controller.terminal.cursorX, 0);
        expect(controller.terminal.cursorY, 0);
      },
    );
  });
}

/// Drains both [FakeAsync] microtasks and root-zone microtasks (such as
/// `StreamSubscription.cancel()` on an already-closed stream returning Dart's
/// pre-allocated `Future._nullFuture`) without advancing wall-clock time.
Future<void> _pumpFakeMicrotasks(FakeAsync fake) async {
  for (var i = 0; i < 8; i++) {
    fake.flushMicrotasks();
    await Future<void>.value();
  }
  fake.flushMicrotasks();
}

String _terminalText(VtTerminal terminal) {
  final vp = VtViewport(terminal: terminal);
  try {
    final bar = vp.scrollbar;
    final total = bar.total;
    final page = bar.length;
    if (total <= page) {
      return vp.update().viewportRows.map((r) => r.text).join('\n');
    }
    final lines = <String>[];
    var offset = 0;
    while (offset < total) {
      vp.scrollViewport(ViewportScroll.row(offset));
      final frame = vp.update();
      final actualOffset = vp.scrollbar.offset;
      final skip = offset - actualOffset;
      for (var i = skip;
          i < frame.viewportRows.length && lines.length < total;
          i++) {
        lines.add(frame.viewportRows[i].text);
      }
      offset += page;
    }
    vp.scrollToBottom();
    return lines.join('\n');
  } finally {
    vp.dispose();
  }
}

int _countOccurrences(String haystack, String needle) {
  var count = 0;
  var index = haystack.indexOf(needle);
  while (index != -1) {
    count += 1;
    index = haystack.indexOf(needle, index + needle.length);
  }
  return count;
}
