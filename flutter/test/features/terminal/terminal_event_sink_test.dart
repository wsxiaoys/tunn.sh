import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';

import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/data/node_daemon_http_client.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

ControllableAuxSession _newAuxSession({
  TermState? initialState,
  ValueListenable<TunnelRoute?>? route,
}) => ControllableAuxSession(
  state: initialState ?? const TermState(),
  route: route,
  newTabIdPrefix: 't',
);

NodeDaemonHttpClient _singleStateClient({
  required String cwd,
  TerminalEventSink? eventSink,
}) {
  final ports = <int, ReceivePort>{};
  final backend = FakeTunnSshBackend(
    onUnixHttp: (sessionId, req, dartPort, dartApi) {
      final port = ports[dartPort]!;
      scheduleMicrotask(() {
        final path = req['path']! as String;
        final body = path == '/ext/app/v1/muxer/tabs'
            ? {
                'muxer': 'herdr',
                'home': '/home/dev',
                'tabs': [
                  {'id': 't1', 'title': 'shell', 'cwd': cwd, 'active': true},
                ],
              }
            : <String, Object?>{
                'extensions': {
                  'app': {'transport': 'yamux'},
                },
              };
        port.sendPort.send(
          jsonEncode({
            'status': 200,
            'body_b64': base64Encode(utf8.encode(jsonEncode(body))),
            'content_type': 'application/json',
          }),
        );
      });
      return '{"ok":true}';
    },
  );
  return NodeDaemonHttpClient(
    backend: backend,
    sessionId: 1,
    dartApi: nullptr,
    eventSink: eventSink,
    createReceivePort: () {
      final port = ReceivePort();
      ports[port.sendPort.nativePort] = port;
      return port;
    },
  );
}

void main() {
  group('TerminalEventSink — no-op and exception safety', () {
    test(
      'controller and NodeDaemonHttpClient work normally when eventSink is null',
      () async {
        final session = _newAuxSession(
          initialState: const TermState(
            cwd: '/repo',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't1', title: 'shell', active: true)],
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

        final client = _singleStateClient(cwd: '/ok');
        addTearDown(client.close);

        expect((await client.fetchState())?.cwd, '/ok');
      },
    );

    test(
      'a throwing sink never breaks connect, tab actions, or ctrl requests',
      () async {
        void throwingSink(TerminalEvent _) {
          throw StateError('sink exploded');
        }

        final session = _newAuxSession(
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

        final client = _singleStateClient(
          cwd: '/still-works',
          eventSink: throwingSink,
        );
        addTearDown(client.close);

        expect((await client.fetchState())?.cwd, '/still-works');
      },
    );
  });

  group('TerminalEventSink — TerminalSessionController schema', () {
    test('emits status transitions with exact schema and toJson()', () async {
      final events = <TerminalEvent>[];
      final session = _newAuxSession();
      final controller = _controllerFor(session, eventSink: events.add);
      addTearDown(controller.dispose);

      await controller.connect();
      await pumpEventQueue();
      await controller.disconnect();

      final statusEvents = events
          .where((e) => e.kind == 'status')
          .toList(growable: false);
      expect(statusEvents, hasLength(3));

      expect(
        statusEvents[0].fields.keys,
        unorderedEquals(['from', 'to', 'reason']),
      );
      expect(
        statusEvents[0].fields['from'],
        TerminalConnectionStatus.idle.name,
      );
      expect(
        statusEvents[0].fields['to'],
        TerminalConnectionStatus.connecting.name,
      );
      expect(statusEvents[0].fields['reason'], 'connect');

      expect(
        statusEvents[1].fields['from'],
        TerminalConnectionStatus.connecting.name,
      );
      expect(
        statusEvents[1].fields['to'],
        TerminalConnectionStatus.connected.name,
      );
      expect(statusEvents[1].fields['reason'], 'connect');

      expect(
        statusEvents[2].fields['from'],
        TerminalConnectionStatus.connected.name,
      );
      expect(
        statusEvents[2].fields['to'],
        TerminalConnectionStatus.disconnected.name,
      );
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
        repository: FakeTerminalRepository.callback(
          (_, _, _) => throw const AppFailure('Connection refused'),
        ),
        pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
          Duration(hours: 1),
          cpuWarmupDelay: Duration(hours: 1),
        ),
        eventSink: events.add,
      );
      addTearDown(controller.dispose);

      await controller.connect();

      final statusEvents = events
          .where((e) => e.kind == 'status')
          .toList(growable: false);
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
      final session = _newAuxSession(route: route);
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

      final linkEvents = events
          .where((e) => e.kind == 'link')
          .toList(growable: false);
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

    test(
      'emits tab_action for new, select, and close with post-action state',
      () async {
        final events = <TerminalEvent>[];
        final session = _newAuxSession(
          initialState: const TermState(
            cwd: '/repo',
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't1', title: 'shell', active: true)],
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

        final tabEvents = events
            .where((e) => e.kind == 'tab_action')
            .toList(growable: false);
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
      },
    );

    test(
      'emits state_applied with source ctrl and source room_fallback',
      () async {
        final ctrlEvents = <TerminalEvent>[];
        final auxSession = _newAuxSession(
          initialState: const TermState(
            cwd: '/repo',
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 't1', title: 'shell', active: true),
              TerminalTab(id: 't2', title: 'agent'),
            ],
          ),
        );
        final ctrlController = _controllerFor(
          auxSession,
          eventSink: ctrlEvents.add,
        );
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
        final plainSession = FakeTerminalSession();
        final fallbackController = TerminalSessionController(
          host: buildHost('fallback'),
          repository: FakeTerminalRepository.immediate(plainSession),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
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
      },
    );
  });

  group('TerminalEventSink — NodeDaemonHttpClient schema', () {
    test('emits ctrl_req, ctrl_degraded, ctrl_error, and ctrl_recovered', () async {
      final events = <TerminalEvent>[];
      final ports = <int, ReceivePort>{};
      var failCount = 2;

      final backend = FakeTunnSshBackend(
        onUnixHttp: (sessionId, req, dartPort, dartApi) {
          final port = ports[dartPort]!;
          final path = req['path']! as String;
          scheduleMicrotask(() {
            if (path == '/ext/app/v1/muxer/tabs' && req['method'] == 'GET') {
              if (failCount > 0) {
                failCount -= 1;
                port.sendPort.send(
                  '{"error":"ssh: channel open failed","code":"transport_closed"}',
                );
                return;
              }
              port.sendPort.send(
                jsonEncode({
                  'status': 200,
                  'body_b64': base64Encode(
                    utf8.encode(
                      jsonEncode({
                        'muxer': 'herdr',
                        'home': '/home/dev',
                        'tabs': [
                          {
                            'id': 't1',
                            'title': 'shell',
                            'cwd': '/home/dev/recovered',
                            'active': true,
                          },
                        ],
                      }),
                    ),
                  ),
                  'content_type': 'application/json',
                }),
              );
            } else if (path == '/v1/status') {
              port.sendPort.send(
                jsonEncode({
                  'status': 200,
                  'body_b64': base64Encode(
                    utf8.encode(
                      jsonEncode({
                        'extensions': {
                          'app': {'transport': 'yamux'},
                        },
                      }),
                    ),
                  ),
                  'content_type': 'application/json',
                }),
              );
            } else if (path == '/ext/app/v1/muxer/tabs' &&
                req['method'] == 'POST') {
              port.sendPort.send(
                jsonEncode({
                  'status': 404,
                  'body_b64': base64Encode(
                    utf8.encode(jsonEncode({'error': 'no muxer'})),
                  ),
                  'content_type': 'application/json',
                }),
              );
            }
          });
          return '{"ok":true}';
        },
        onPtyRequest: (sessionId, req, dartPort, dartApi) {
          final port = ports[dartPort]!;
          scheduleMicrotask(() => port.sendPort.send('{"ok":true}'));
          return '{"ok":true}';
        },
      );

      final client = NodeDaemonHttpClient(
        backend: backend,
        sessionId: 1,
        dartApi: nullptr,
        eventSink: events.add,
        createReceivePort: () {
          final port = ReceivePort();
          ports[port.sendPort.nativePort] = port;
          return port;
        },
      );
      addTearDown(client.close);

      // 1st failed fetch -> ctrl_error + ctrl_degraded, no ctrl_req.
      expect(await client.fetchState(), isNull);
      expect(events.where((e) => e.kind == 'ctrl_degraded'), hasLength(1));
      expect(events.where((e) => e.kind == 'ctrl_error'), hasLength(1));
      expect(events.where((e) => e.kind == 'ctrl_req'), isEmpty);

      // 2nd failed fetch -> increments failure attempts.
      events.clear();
      expect(await client.fetchState(), isNull);
      expect(events.where((e) => e.kind == 'ctrl_degraded'), hasLength(1));

      // 3rd fetch succeeds -> emits ctrl_recovered(attempts: 2) + ctrl_req(op: state, ok: true).
      events.clear();
      final state = await client.fetchState();
      expect(state?.cwd, '/home/dev/recovered');
      final recovered = events.firstWhere((e) => e.kind == 'ctrl_recovered');
      expect(recovered.toJson()['fields'], {'attempts': 2});
      final stateReq = events.firstWhere((e) => e.kind == 'ctrl_req');
      expect(
        stateReq.fields.keys,
        unorderedEquals(['op', 'ok', 'ms', 'error']),
      );
      expect(stateReq.fields['op'], 'state');
      expect(stateReq.fields['ok'], isTrue);
      expect(stateReq.fields['error'], isNull);

      // tab, focus, blur ops emit ctrl_req with the expected op names.
      events.clear();
      expect(await client.tabAction(TerminalTabAction.newTab), isNull);
      final tabReq = events.single;
      expect(tabReq.kind, 'ctrl_req');
      expect(tabReq.fields['op'], 'tab');
      expect(tabReq.fields['ok'], isFalse);
      expect(tabReq.fields['error'], 'no muxer');

      events.clear();
      await client.focus();
      expect(events.single.kind, 'ctrl_req');
      expect(events.single.fields['op'], 'focus');
      expect(events.single.fields['ok'], isTrue);

      events.clear();
      await client.blur();
      expect(events.single.kind, 'ctrl_req');
      expect(events.single.fields['op'], 'blur');
      expect(events.single.fields['ok'], isTrue);
    });

    test('clean first fetch never emits ctrl_recovered', () async {
      final events = <TerminalEvent>[];
      final ports = <int, ReceivePort>{};
      final backend = FakeTunnSshBackend(
        onUnixHttp: (sessionId, req, dartPort, dartApi) {
          final port = ports[dartPort]!;
          scheduleMicrotask(() {
            port.sendPort.send(
              jsonEncode({
                'status': 200,
                'body_b64': base64Encode(
                  utf8.encode(jsonEncode({'muxer': '', 'tabs': <Object?>[]})),
                ),
                'content_type': 'application/json',
              }),
            );
          });
          return '{"ok":true}';
        },
      );
      final client = NodeDaemonHttpClient(
        backend: backend,
        sessionId: 1,
        dartApi: nullptr,
        eventSink: events.add,
        createReceivePort: () {
          final port = ReceivePort();
          ports[port.sendPort.nativePort] = port;
          return port;
        },
      );
      addTearDown(client.close);

      expect(await client.fetchState(), isNotNull);
      expect(events.where((e) => e.kind == 'ctrl_recovered'), isEmpty);
      expect(events.where((e) => e.kind == 'ctrl_req'), hasLength(1));
    });
  });
}

TerminalSessionController _controllerFor(
  SshTerminalSession session, {
  TerminalEventSink? eventSink,
}) {
  return TerminalSessionController(
    host: buildHost('node'),
    repository: FakeTerminalRepository.immediate(session),
    pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
      Duration(hours: 1),
      cpuWarmupDelay: Duration(hours: 1),
    ),
    eventSink: eventSink,
  );
}
