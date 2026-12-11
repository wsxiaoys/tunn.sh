import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/data/tunn_ctrl_client.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../support/test_doubles.dart';

void main() {
  group('TerminalEventSink — no-op and exception safety', () {
    test('controller and TunnCtrlChannel work normally when eventSink is null',
        () async {
      final session = _FakeAuxSession(
        initialState: const TermState(
          cwd: '/repo',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 't1', title: 'shell', active: true),
          ],
        ),
      );
      final controller = _controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await pumpEventQueue();
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(await controller.newTab(), isTrue);
      expect(controller.tabs, hasLength(2));
      await controller.disconnect();
      expect(controller.status, TerminalConnectionStatus.disconnected);

      final transport = _FakeCtrlTransport();
      final channel = TunnCtrlChannel(
        openTransport: () async => transport,
      );
      addTearDown(channel.close);

      final future = channel.fetchState();
      await pumpEventQueue();
      transport.respond('{"cwd":"/ok","muxer":"herdr","tabs":[]}\n');
      expect((await future)?.cwd, '/ok');
    });

    test('a throwing sink never breaks connect, tab actions, or ctrl requests',
        () async {
      void throwingSink(TerminalEvent _) {
        throw StateError('sink exploded');
      }

      final session = _FakeAuxSession(
        initialState: const TermState(
          cwd: '/repo',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 't1', title: 'shell', active: true),
            TerminalTab(id: 't2', title: 'logs'),
          ],
        ),
      );
      final controller = _controllerFor(session, eventSink: throwingSink);
      addTearDown(controller.dispose);

      await controller.connect();
      await pumpEventQueue();
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(await controller.selectTab('t2'), isTrue);
      expect(controller.activeTab?.id, 't2');
      expect(await controller.newTab(), isTrue);
      expect(await controller.closeTab('t1'), isTrue);
      await controller.disconnect();
      expect(controller.status, TerminalConnectionStatus.disconnected);

      final transport = _FakeCtrlTransport();
      final channel = TunnCtrlChannel(
        openTransport: () async => transport,
        eventSink: throwingSink,
      );
      addTearDown(channel.close);

      final future = channel.fetchState();
      await pumpEventQueue();
      transport.respond('{"cwd":"/still-works"}\n');
      expect((await future)?.cwd, '/still-works');
    });
  });

  group('TerminalEventSink — TerminalSessionController schema', () {
    test('emits status transitions with exact schema and toJson()', () async {
      final events = <TerminalEvent>[];
      final session = _FakeAuxSession();
      final controller = _controllerFor(session, eventSink: events.add);
      addTearDown(controller.dispose);

      await controller.connect();
      await pumpEventQueue();
      await controller.disconnect();

      final statusEvents =
          events.where((e) => e.kind == 'status').toList(growable: false);
      expect(statusEvents, hasLength(3));

      expect(statusEvents[0].fields.keys, unorderedEquals(['from', 'to', 'reason']));
      expect(statusEvents[0].fields['from'], TerminalConnectionStatus.idle.name);
      expect(statusEvents[0].fields['to'], TerminalConnectionStatus.connecting.name);
      expect(statusEvents[0].fields['reason'], 'connect');

      expect(statusEvents[1].fields['from'], TerminalConnectionStatus.connecting.name);
      expect(statusEvents[1].fields['to'], TerminalConnectionStatus.connected.name);
      expect(statusEvents[1].fields['reason'], 'connect');

      expect(statusEvents[2].fields['from'], TerminalConnectionStatus.connected.name);
      expect(statusEvents[2].fields['to'], TerminalConnectionStatus.disconnected.name);
      expect(statusEvents[2].fields['reason'], 'user_disconnect');

      final json = statusEvents[0].toJson();
      expect(json.keys, unorderedEquals(['ts', 'kind', 'fields']));
      expect(json['ts'], isA<String>());
      expect(DateTime.parse(json['ts']! as String).isUtc, isTrue);
      expect(json['kind'], 'status');
      expect(json['fields'], statusEvents[0].fields);
    });

    test('emits status failed when repository connect fails', () async {
      final events = <TerminalEvent>[];
      final controller = TerminalSessionController(
        host: buildHost('fail'),
        repository: _FailingRepository(),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
        eventSink: events.add,
      );
      addTearDown(controller.dispose);

      await controller.connect();

      final statusEvents =
          events.where((e) => e.kind == 'status').toList(growable: false);
      expect(statusEvents.map((e) => (e.fields['from'], e.fields['to'])), [
        ('idle', 'connecting'),
        ('connecting', 'failed'),
      ]);
      expect(statusEvents.last.fields['reason'], 'failure');
    });

    test('emits link events on initial route and route changes only', () async {
      final events = <TerminalEvent>[];
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(
          kind: TunnelRouteKind.relay,
          rtt: Duration.zero,
          link: TunnelLink.up,
        ),
      );
      addTearDown(route.dispose);
      final session = _FakeAuxSession(route: route);
      final controller = _controllerFor(session, eventSink: events.add);
      addTearDown(controller.dispose);

      await controller.connect();
      await pumpEventQueue();

      // Upgrade to direct with RTT, then link down.
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 14),
        link: TunnelLink.up,
      );
      // Duplicate value must not emit again.
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 14),
        link: TunnelLink.up,
      );
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 14),
        link: TunnelLink.down,
      );

      final linkEvents =
          events.where((e) => e.kind == 'link').toList(growable: false);
      expect(linkEvents, hasLength(3));
      expect(linkEvents[0].toJson()['fields'], {
        'route': TunnelRouteKind.relay,
        'rtt_ms': null,
        'down': false,
      });
      expect(linkEvents[1].toJson()['fields'], {
        'route': TunnelRouteKind.direct,
        'rtt_ms': 14,
        'down': false,
      });
      expect(linkEvents[2].toJson()['fields'], {
        'route': TunnelRouteKind.direct,
        'rtt_ms': 14,
        'down': true,
      });
    });

    test('emits tab_action for new, select, and close with post-action state',
        () async {
      final events = <TerminalEvent>[];
      final session = _FakeAuxSession(
        initialState: const TermState(
          cwd: '/repo',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 't1', title: 'shell', active: true),
          ],
        ),
      );
      final controller = _controllerFor(session, eventSink: events.add);
      addTearDown(controller.dispose);

      await controller.connect();
      await pumpEventQueue();
      events.clear();

      expect(await controller.newTab(), isTrue);
      expect(await controller.selectTab('t1'), isTrue);
      expect(await controller.closeTab('t2'), isTrue);

      final tabEvents =
          events.where((e) => e.kind == 'tab_action').toList(growable: false);
      expect(tabEvents, hasLength(3));

      expect(tabEvents[0].toJson()['fields'], {
        'action': 'new',
        'id': null,
        'ok': true,
        'active_after': 't2',
        'count_after': 2,
      });
      expect(tabEvents[1].toJson()['fields'], {
        'action': 'select',
        'id': 't1',
        'ok': true,
        'active_after': 't1',
        'count_after': 2,
      });
      expect(tabEvents[2].toJson()['fields'], {
        'action': 'close',
        'id': 't2',
        'ok': true,
        'active_after': 't1',
        'count_after': 1,
      });
    });

    test('emits state_applied with source ctrl and source room_fallback',
        () async {
      final ctrlEvents = <TerminalEvent>[];
      final auxSession = _FakeAuxSession(
        initialState: const TermState(
          cwd: '/repo',
          muxer: 'herdr',
          tabs: [
            TerminalTab(id: 't1', title: 'shell', active: true),
            TerminalTab(id: 't2', title: 'agent'),
          ],
        ),
      );
      final ctrlController =
          _controllerFor(auxSession, eventSink: ctrlEvents.add);
      addTearDown(ctrlController.dispose);

      await ctrlController.connect();
      await pumpEventQueue();

      final appliedCtrl = ctrlEvents
          .where((e) => e.kind == 'state_applied')
          .toList(growable: false);
      expect(appliedCtrl, isNotEmpty);
      expect(appliedCtrl.first.toJson()['fields'], {
        'muxer': 'herdr',
        'tab_count': 2,
        'active_tab': 't1',
        'source': 'ctrl',
      });

      // Room snapshot fallback case: session without SshSessionAux (degraded)
      // receiving room snapshot agents.
      final fallbackEvents = <TerminalEvent>[];
      final plainSession = _FakePlainSession();
      final fallbackController = TerminalSessionController(
        host: buildHost('fallback'),
        repository: _SingleSessionRepository(plainSession),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
        eventSink: fallbackEvents.add,
      );
      addTearDown(fallbackController.dispose);

      await fallbackController.connect();
      await pumpEventQueue();

      fallbackController.updateSnapshotAgents(const [
        RoomAgent(
          tab: 'snap-1',
          title: 'codex',
          status: AgentStatus(state: AgentState.working),
        ),
        RoomAgent(
          tab: 'snap-2',
          title: 'claude',
          status: AgentStatus(state: AgentState.done),
        ),
      ]);

      final appliedFallback = fallbackEvents
          .where((e) => e.kind == 'state_applied')
          .toList(growable: false);
      expect(appliedFallback, hasLength(1));
      expect(appliedFallback.single.toJson()['fields'], {
        'muxer': '',
        'tab_count': 2,
        'active_tab': null,
        'source': 'room_fallback',
      });
    });
  });

  group('TerminalEventSink — TunnCtrlChannel schema', () {
    test(
        'emits ctrl_open, ctrl_req, ctrl_degraded, ctrl_error, and ctrl_recovered',
        () async {
      final events = <TerminalEvent>[];
      var now = DateTime.utc(2026);
      var failCount = 2;
      late _FakeCtrlTransport liveTransport;

      final channel = TunnCtrlChannel(
        openTransport: () async {
          if (failCount > 0) {
            failCount -= 1;
            throw StateError('forwardLocal refused');
          }
          liveTransport = _FakeCtrlTransport();
          return liveTransport;
        },
        clock: () => now,
        eventSink: events.add,
      );
      addTearDown(channel.close);

      // 1st failed open -> ctrl_open(ok:false), ctrl_degraded(backoff_ms:1000), ctrl_error
      expect(await channel.fetchState(), isNull);

      final firstOpen = events.firstWhere((e) => e.kind == 'ctrl_open');
      expect(firstOpen.toJson()['fields'], {
        'ok': false,
        'error': 'Bad state: forwardLocal refused',
      });

      final firstDegraded = events.firstWhere((e) => e.kind == 'ctrl_degraded');
      expect(firstDegraded.toJson()['fields'], {
        'reason': 'Bad state: forwardLocal refused',
        'backoff_ms': 1000,
      });

      final firstErr = events.firstWhere((e) => e.kind == 'ctrl_error');
      expect(firstErr.toJson()['fields'], {
        'op': 'state',
        'error': 'channel unavailable',
      });
      // Must not emit ctrl_req when no live client was reached.
      expect(events.where((e) => e.kind == 'ctrl_req'), isEmpty);

      // Backed-off call -> emits ctrl_error('backed off'), no ctrl_req.
      events.clear();
      expect(await channel.fetchState(), isNull);
      expect(events.map((e) => e.kind), ['ctrl_error']);
      expect(events.single.toJson()['fields'], {
        'op': 'state',
        'error': 'backed off',
      });

      // Advance past 1s backoff -> 2nd failed open (backoff_ms: 2000).
      now = now.add(const Duration(seconds: 1));
      events.clear();
      expect(await channel.fetchState(), isNull);
      final secondDegraded =
          events.firstWhere((e) => e.kind == 'ctrl_degraded');
      expect(secondDegraded.fields['backoff_ms'], 2000);

      // Advance past 2s backoff -> open succeeds and recovers after 2 attempts.
      now = now.add(const Duration(seconds: 2));
      events.clear();
      final stateFuture = channel.fetchState();
      await pumpEventQueue();
      liveTransport.respond('{"cwd":"/recovered","muxer":"herdr","tabs":[]}\n');
      expect((await stateFuture)?.cwd, '/recovered');

      final openOk = events.firstWhere((e) => e.kind == 'ctrl_open');
      expect(openOk.toJson()['fields'], {'ok': true, 'error': null});

      final recovered = events.firstWhere((e) => e.kind == 'ctrl_recovered');
      expect(recovered.toJson()['fields'], {'attempts': 2});

      final stateReq = events.firstWhere((e) => e.kind == 'ctrl_req');
      expect(
        stateReq.fields.keys,
        unorderedEquals(['op', 'ok', 'ms', 'error']),
      );
      expect(stateReq.fields['op'], 'state');
      expect(stateReq.fields['ok'], isTrue);
      expect(stateReq.fields['ms'], isA<int>());
      expect(stateReq.fields['ms']! as int, greaterThanOrEqualTo(0));
      expect(stateReq.fields['error'], isNull);

      // tab, focus, blur ops emit ctrl_req with the expected wire op names.
      events.clear();
      final tabFuture = channel.tabAction(TerminalTabAction.newTab);
      await pumpEventQueue();
      liveTransport.respond('{"error":"no muxer"}\n');
      expect(await tabFuture, isNull);
      final tabReq = events.single;
      expect(tabReq.kind, 'ctrl_req');
      expect(tabReq.fields['op'], 'tab');
      expect(tabReq.fields['ok'], isFalse);
      expect(tabReq.fields['error'], 'no muxer');

      events.clear();
      final focusFuture = channel.focus();
      await pumpEventQueue();
      liveTransport.respond('{}\n');
      await focusFuture;
      expect(events.single.kind, 'ctrl_req');
      expect(events.single.fields['op'], 'focus');
      expect(events.single.fields['ok'], isTrue);

      events.clear();
      final blurFuture = channel.blur();
      await pumpEventQueue();
      liveTransport.respond('{}\n');
      await blurFuture;
      expect(events.single.kind, 'ctrl_req');
      expect(events.single.fields['op'], 'blur');
      expect(events.single.fields['ok'], isTrue);
    });

    test('clean first open emits ctrl_open but never ctrl_recovered', () async {
      final events = <TerminalEvent>[];
      final transport = _FakeCtrlTransport();
      final channel = TunnCtrlChannel(
        openTransport: () async => transport,
        eventSink: events.add,
      );
      addTearDown(channel.close);

      final future = channel.fetchState();
      await pumpEventQueue();
      transport.respond('{"cwd":"/clean"}\n');
      expect((await future)?.cwd, '/clean');

      expect(events.where((e) => e.kind == 'ctrl_open'), hasLength(1));
      expect(events.where((e) => e.kind == 'ctrl_recovered'), isEmpty);
    });
  });
}

TerminalSessionController _controllerFor(
  SshTerminalSession session, {
  TerminalEventSink? eventSink,
}) {
  return TerminalSessionController(
    host: buildHost('node'),
    repository: _SingleSessionRepository(session),
    statePollInterval: const Duration(hours: 1),
    cpuWarmupDelay: const Duration(hours: 1),
    eventSink: eventSink,
  );
}

class _SingleSessionRepository implements SshTerminalRepository {
  _SingleSessionRepository(this.session);

  final SshTerminalSession session;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) async => session;
}

class _FailingRepository implements SshTerminalRepository {
  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
    bool keepSize = false,
  }) async {
    throw const AppFailure('Connection refused');
  }
}

class _FakePlainSession implements SshTerminalSession {
  final StreamController<List<int>> _stdout = StreamController<List<int>>();
  final StreamController<List<int>> _stderr = StreamController<List<int>>();
  final Completer<void> _done = Completer<void>();

  @override
  Stream<List<int>> get stdout => _stdout.stream;

  @override
  Stream<List<int>> get stderr => _stderr.stream;

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> close() async {
    if (!_done.isCompleted) {
      _done.complete();
    }
    await _stdout.close();
    await _stderr.close();
  }
}

class _FakeAuxSession extends _FakePlainSession implements SshSessionAux {
  _FakeAuxSession({
    TermState? initialState,
    this.route,
  }) : _state = initialState ?? const TermState();

  TermState _state;
  int _nextTabId = 2;
  final ValueListenable<TunnelRoute?>? route;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => route;

  @override
  Future<TermState?> fetchState() async => _state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    switch (action) {
      case TerminalTabAction.newTab:
        final newId = 't${_nextTabId++}';
        final tabs = [
          for (final tab in _state.tabs) tab.copyWith(active: false),
          TerminalTab(id: newId, title: 'tab $newId', active: true),
        ];
        _state = TermState(
          cwd: _state.cwd,
          stats: _state.stats,
          muxer: _state.muxer,
          tabs: tabs,
        );
      case TerminalTabAction.select:
        final tabs = [
          for (final tab in _state.tabs) tab.copyWith(active: tab.id == id),
        ];
        _state = TermState(
          cwd: _state.cwd,
          stats: _state.stats,
          muxer: _state.muxer,
          tabs: tabs,
        );
      case TerminalTabAction.close:
        final remaining = [
          for (final tab in _state.tabs)
            if (tab.id != id) tab,
        ];
        if (remaining.isNotEmpty && !remaining.any((t) => t.active)) {
          remaining[0] = remaining[0].copyWith(active: true);
        }
        _state = TermState(
          cwd: _state.cwd,
          stats: _state.stats,
          muxer: _state.muxer,
          tabs: remaining,
        );
    }
    return _state;
  }

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  Future<void> releaseSize() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1);

  @override
  Future<SftpSession> openSftp() async =>
      throw const AppFailure('SFTP not stubbed');
}

class _FakeCtrlTransport implements TunnCtrlTransport {
  final StreamController<List<int>> _incoming = StreamController<List<int>>();

  @override
  Stream<List<int>> get incoming => _incoming.stream;

  @override
  void send(List<int> data) {}

  @override
  Future<void> close() async {
    unawaited(_incoming.close());
  }

  void respond(String text) => _incoming.add(utf8.encode(text));
}
