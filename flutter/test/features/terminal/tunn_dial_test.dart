import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/terminal/data/dart_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../support/native_test_helpers.dart';
import '../../support/test_doubles.dart';

class FakeTunnDialBackend implements TunnDialBackend {
  FakeTunnDialBackend(
    this.reply, {
    this.writeResult = 0,
    this.onWrite,
    this.netcheckReply = '{}',
    this.pingReply = '{}',
    this.roomInfoReply = '{"output":"{\\"room\\":\\"r\\"}"}',
    this.relayExecReply = '{"ok":true,"stdout":""}',
    this.roomWatchStartReply = '{"id":"w1"}',
  });

  final String reply;
  int writeResult;
  final int Function(String id, Uint8List data)? onWrite;
  final String netcheckReply;
  String pingReply;
  String roomInfoReply;
  String relayExecReply;
  String roomWatchStartReply;
  final starts = <Map<String, Object?>>[];
  final writes = <({String id, Uint8List data})>[];
  final stops = <String>[];
  final probes = <String>[];
  final netchecks = <String>[];
  final roomInfos = <Map<String, String>>[];
  final relayExecs = <Map<String, String>>[];
  final pings = <Map<String, String>>[];
  final resets = <int>[];
  final roomWatchStarts = <Map<String, Object?>>[];
  final roomWatchStops = <String>[];

  @override
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    starts.add({
      'relay': relay,
      'target': target,
      'port': port,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'dartPort': dartPort,
      'dartApi': dartApi,
    });
    return reply;
  }

  @override
  int write(String id, Uint8List data) {
    writes.add((id: id, data: Uint8List.fromList(data)));
    if (onWrite != null) {
      return onWrite!(id, data);
    }
    return writeResult;
  }

  @override
  void stop(String id) => stops.add(id);

  @override
  void probe(String id) => probes.add(id);

  @override
  String netcheck(String relay) {
    netchecks.add(relay);
    return netcheckReply;
  }

  @override
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    roomInfos.add({
      'relay': relay,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
    });
    return roomInfoReply;
  }

  @override
  String ping({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    pings.add({
      'relay': relay,
      'target': target,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
    });
    return pingReply;
  }

  @override
  String relayExec({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) {
    relayExecs.add({
      'relay': relay,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'cmd': cmd,
    });
    return relayExecReply;
  }

  @override
  String resetRelay() {
    resets.add(resets.length);
    return '{"ok":true}';
  }

  @override
  String roomWatchStart({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) {
    roomWatchStarts.add({
      'relay': relay,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'port': port,
      'dartApi': dartApi,
    });
    return roomWatchStartReply;
  }

  @override
  void roomWatchStop(String id) {
    roomWatchStops.add(id);
  }
}

class FakeTunnDial implements TunnDial {
  FakeTunnDial({this.fail = false});

  final bool fail;
  TunnDialTarget? lastTarget;
  String? lastKeyPem;

  final FakeSocket socket = FakeSocket();

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) async {
    lastTarget = target;
    lastKeyPem = keyPem;
    if (fail) {
      throw const AppFailure('no direct link');
    }
    return socket;
  }
}

class FakeSocket implements SSHSocket {
  @override
  Stream<Uint8List> get stream => const Stream.empty();

  @override
  StreamSink<List<int>> get sink => StreamController<List<int>>().sink;

  @override
  Future<void> get done => Future.value();

  @override
  Future<void> close() async {}

  @override
  void destroy() {}
}

void main() {
  group('tunnTargetForHost', () {
    test('parses a <node>.tunn host with default relay', () {
      final target = tunnTargetForHost('gpu.tunn', relayPort: 2222);
      expect(target, isNotNull);
      expect(target!.relay, 'tunn.sh');
      expect(target.relayPort, 2222);
      expect(target.target, 'gpu.tunn');
      expect(target.port, 22);
      expect(target.relayAddress, 'tunn.sh:2222');
    });

    test('matches .tunn case-insensitively', () {
      final target = tunnTargetForHost('GPU.TUNN');
      expect(target, isNotNull);
      expect(target!.relay, 'tunn.sh');
      expect(target.target, 'gpu.tunn');
    });

    test('defaults the relay port to 22', () {
      final target = tunnTargetForHost('gpu.tunn');
      expect(target!.relayAddress, 'tunn.sh');
    });

    test('returns null for ordinary hosts, legacy plus forms, and malformed names', () {
      expect(tunnTargetForHost('192.168.1.1'), isNull);
      expect(tunnTargetForHost('example.com'), isNull);
      expect(tunnTargetForHost('tunn.sh+gpu'), isNull);
      expect(tunnTargetForHost('node+gpu'), isNull);
      expect(tunnTargetForHost('tunn.sh+gpu.tunn'), isNull);
      expect(tunnTargetForHost('+gpu'), isNull);
      expect(tunnTargetForHost('.tunn'), isNull);
      expect(tunnTargetForHost('a.b.tunn'), isNull);
      expect(tunnTargetForHost('gpu.tunn.tunn'), isNull);
      expect(tunnTargetForHost('my gpu.tunn'), isNull);
      expect(tunnTargetForHost('-gpu.tunn'), isNull);
      expect(tunnTargetForHost('gpu-.tunn'), isNull);
      expect(tunnTargetForHost('foo@bar.tunn'), isNull);
      expect(tunnTargetForHost('${'a' * 33}.tunn'), isNull);
      expect(tunnTargetForHost(''), isNull);
    });

    test('accepts boundary valid single-label names', () {
      expect(tunnTargetForHost('a.tunn')?.target, 'a.tunn');
      expect(tunnTargetForHost('gpu-1.tunn')?.target, 'gpu-1.tunn');
      final maxLabel = 'a' * 32;
      expect(tunnTargetForHost('$maxLabel.tunn')?.target, '$maxLabel.tunn');
    });

    test('explicit relayHost overrides the default relay', () {
      final target = tunnTargetForHost(
        'gpu.tunn',
        relayHost: 'relay.custom.internal',
        relayPort: 2222,
      );
      expect(target, isNotNull);
      expect(target!.relay, 'relay.custom.internal');
      expect(target.relayAddress, 'relay.custom.internal:2222');
      expect(target.target, 'gpu.tunn');
    });

    test('blank or whitespace-only relayHost falls back to tunn.sh', () {
      final empty = tunnTargetForHost('gpu.tunn', relayHost: '');
      final spaces = tunnTargetForHost('gpu.tunn', relayHost: '   \t\n  ');
      expect(empty!.relay, 'tunn.sh');
      expect(spaces!.relay, 'tunn.sh');
    });

    test('trims leading and trailing whitespace from relayHost', () {
      final target = tunnTargetForHost(
        'gpu.tunn',
        relayHost: '  relay.example.net  ',
      );
      expect(target, isNotNull);
      expect(target!.relay, 'relay.example.net');
      expect(target.relayAddress, 'relay.example.net');
    });
  });

  group('parseTunnDialStart', () {
    test('reads the opaque session id on success', () {
      expect(parseTunnDialStart('{"id":"d1"}'), 'd1');
    });

    test('throws the bridge error on failure', () {
      expect(
        () => parseTunnDialStart('{"error":"no such node"}'),
        throwsA(
          isA<AppFailure>().having(
            (failure) => failure.toString(),
            'message',
            contains('no such node'),
          ),
        ),
      );
    });

    test('throws on malformed or missing-id reply', () {
      expect(() => parseTunnDialStart('{"nope":1}'), throwsA(isA<AppFailure>()));
      expect(() => parseTunnDialStart('{"id":""}'), throwsA(isA<AppFailure>()));
      expect(() => parseTunnDialStart('not json'), throwsA(isA<AppFailure>()));
    });
  });

  group('parseTunnDialEvent', () {
    test('parses pushed status events with route, RTT, and link', () {
      final evt = parseTunnDialEvent(
        '{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"up"}',
      );
      expect(evt, isA<TunnDialStatusEvent>());
      final route = (evt! as TunnDialStatusEvent).route;
      expect(route, isNotNull);
      expect(route!.kind, TunnelRouteKind.direct);
      expect(route.rtt, const Duration(milliseconds: 12));
      expect(route.link, TunnelLink.up);
      expect(route.linkDown, isFalse);

      final down =
          (parseTunnDialEvent(
                    '{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"down"}',
                  )!
                  as TunnDialStatusEvent)
              .route!;
      expect(down.link, TunnelLink.down);
      expect(down.linkDown, isTrue);
      expect(down.kind, route.kind);
      expect(down.rtt, route.rtt);

      final pending = parseTunnDialEvent(
        '{"event":"status","state":"pending","link":"up"}',
      );
      expect(pending, isA<TunnDialStatusEvent>());
      expect((pending! as TunnDialStatusEvent).route, isNull);
    });

    test('parses missing or unrecognized link as TunnelLink.unknown', () {
      final missing =
          (parseTunnDialEvent(
                    '{"event":"status","state":"ready","route":"direct","rtt_ms":12}',
                  )!
                  as TunnDialStatusEvent)
              .route!;
      final garbage =
          (parseTunnDialEvent(
                    '{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"sideways"}',
                  )!
                  as TunnDialStatusEvent)
              .route!;
      final wrongType =
          (parseTunnDialEvent(
                    '{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":7}',
                  )!
                  as TunnDialStatusEvent)
              .route!;
      final missingRoute =
          (parseTunnDialEvent('{"event":"status","state":"ready"}')!
                  as TunnDialStatusEvent)
              .route;
      expect(missing.link, TunnelLink.unknown);
      expect(garbage.link, TunnelLink.unknown);
      expect(wrongType.link, TunnelLink.unknown);
      expect(missingRoute, isNull);
    });

    test('parses pushed closed events with optional error', () {
      final clean = parseTunnDialEvent('{"event":"closed"}');
      expect(clean, isA<TunnDialClosedEvent>());
      expect((clean! as TunnDialClosedEvent).error, isNull);

      final withErr = parseTunnDialEvent(
        '{"event":"closed","error":"target offline"}',
      );
      expect(withErr, isA<TunnDialClosedEvent>());
      expect((withErr! as TunnDialClosedEvent).error, 'target offline');
    });

    test('returns null for unknown or malformed events', () {
      expect(parseTunnDialEvent('not json'), isNull);
      expect(parseTunnDialEvent('[]'), isNull);
      expect(parseTunnDialEvent('{"event":"unknown"}'), isNull);
      expect(parseTunnDialEvent('{"state":"ready"}'), isNull);
    });

    test('a link-only change is a different value', () {
      const up = TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 12),
        link: TunnelLink.up,
      );
      const down = TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 12),
        link: TunnelLink.down,
      );
      expect(up == down, isFalse);
      expect(up.hashCode, isNot(down.hashCode));
    });

    test('parses reconnect diagnostics when link is down and ignores when up', () {
      final downEvt =
          parseTunnDialEvent(
                '{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"down","reconnect_phase":"backoff","reconnect_attempt":3,"reconnect_error":"dial timeout"}',
              )!
              as TunnDialStatusEvent;
      final downRoute = downEvt.route!;
      expect(downRoute.linkDown, isTrue);
      expect(
        downRoute.reconnect,
        const TunnelReconnectInfo(
          phase: 'backoff',
          attempt: 3,
          lastError: 'dial timeout',
        ),
      );
      expect(downRoute.reconnect!.summary, 'backoff #3: dial timeout');

      final noErrEvt =
          parseTunnDialEvent(
                '{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"down","reconnect_phase":"dial","reconnect_attempt":2}',
              )!
              as TunnDialStatusEvent;
      expect(noErrEvt.route!.reconnect?.lastError, isNull);
      expect(noErrEvt.route!.reconnect?.summary, 'dial #2');
      expect(downRoute == noErrEvt.route, isFalse);
      expect(downRoute.hashCode, isNot(noErrEvt.route.hashCode));

      final upEvt =
          parseTunnDialEvent(
                '{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"up","reconnect_phase":"backoff","reconnect_attempt":3,"reconnect_error":"stale"}',
              )!
              as TunnDialStatusEvent;
      expect(upEvt.route!.reconnect, isNull);

      final emptyPhaseEvt =
          parseTunnDialEvent(
                '{"event":"status","state":"ready","route":"direct","rtt_ms":12,"link":"down","reconnect_phase":"","reconnect_attempt":1}',
              )!
              as TunnDialStatusEvent;
      expect(emptyPhaseEvt.route!.reconnect, isNull);
    });
  });

  group('NativeTunnDial & TunnDialSocket (in-process FFI stream)', () {
    test(
      'R1: round-trips bytes over ReceivePort with zero TCP socket, buffers early banner before listen, and supports addStream',
      () async {
        late ReceivePort port;
        final backend = FakeTunnDialBackend(
          '{"id":"d42"}',
          onWrite: (id, data) {
            // Echo outbound bytes right back over the ReceivePort.
            port.sendPort.send(Uint8List.fromList(data));
            return 0;
          },
        );
        final dial = NativeTunnDial(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final socket = await dial.connect(
          const TunnDialTarget(
            relay: 'tunn.sh',
            relayPort: 22,
            target: 'gpu.tunn',
          ),
          keyPem: 'KEY',
          timeout: const Duration(seconds: 5),
        );

        expect(backend.starts.single['relay'], 'tunn.sh');
        expect(backend.starts.single['target'], 'gpu.tunn');
        expect(backend.starts.single['keyPem'], 'KEY');
        expect(
          backend.starts.single['dartPort'],
          port.sendPort.nativePort,
        );

        // Push early SSH banner BEFORE dartssh2 attaches a stream listener:
        // single-subscription StreamController must buffer it cleanly.
        port.sendPort.send(Uint8List.fromList(utf8.encode('SSH-2.0-tunn\r\n')));
        await Future<void>.delayed(const Duration(milliseconds: 10));

        final received = <int>[];
        final sub = socket.stream.listen(received.addAll);

        // Bidirectional write via sink.add (List<int> and Uint8List) and addStream.
        socket.sink.add(utf8.encode('hi '));
        socket.sink.add(Uint8List.fromList(utf8.encode('there')));
        await socket.sink.addStream(
          Stream<List<int>>.fromIterable([
            utf8.encode('!'),
            utf8.encode('\n'),
          ]),
        );

        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(utf8.decode(received), 'SSH-2.0-tunn\r\nhi there!\n');
        expect(backend.writes.map((w) => w.id).toSet(), {'d42'});
        expect(
          utf8.decode(backend.writes.expand((w) => w.data).toList()),
          'hi there!\n',
        );

        await sub.cancel();
        await socket.close();
        expect(backend.stops, ['d42']);
      },
    );

    test(
      'R1: pushed status events update route immediately across route upgrade and link up -> down -> up',
      () async {
        late ReceivePort port;
        final backend = FakeTunnDialBackend('{"id":"d7"}');
        final dial = NativeTunnDial(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final socket =
            await dial.connect(
                  const TunnDialTarget(
                    relay: 'tunn.sh',
                    relayPort: 22,
                    target: 'gpu.tunn',
                  ),
                  keyPem: 'KEY',
                  timeout: const Duration(seconds: 5),
                )
                as TunnDialSocket;

        final updates = <TunnelRoute?>[];
        socket.route.addListener(() => updates.add(socket.route.value));

        // Pending status leaves route null.
        port.sendPort.send('{"event":"status","state":"pending","link":"up"}');
        await Future<void>.delayed(const Duration(milliseconds: 10));
        expect(socket.route.value, isNull);
        expect(updates, isEmpty);

        // Initial relay route with link up.
        port.sendPort.send(
          '{"event":"status","state":"ready","route":"relay","rtt_ms":0,"link":"up"}',
        );
        await Future<void>.delayed(const Duration(milliseconds: 10));
        expect(socket.route.value?.kind, TunnelRouteKind.relay);
        expect(socket.route.value?.link, TunnelLink.up);

        // Background upgrade to direct.
        port.sendPort.send(
          '{"event":"status","state":"ready","route":"direct","rtt_ms":7,"link":"up"}',
        );
        await Future<void>.delayed(const Duration(milliseconds: 10));
        expect(socket.route.value?.kind, TunnelRouteKind.direct);
        expect(socket.route.value?.rtt, const Duration(milliseconds: 7));
        expect(socket.route.value?.link, TunnelLink.up);

        // Link drops (same route, same RTT): must notify immediately.
        port.sendPort.send(
          '{"event":"status","state":"ready","route":"direct","rtt_ms":7,"link":"down"}',
        );
        await Future<void>.delayed(const Duration(milliseconds: 10));
        expect(socket.route.value?.linkDown, isTrue);
        expect(socket.route.value?.kind, TunnelRouteKind.direct);
        expect(socket.route.value?.rtt, const Duration(milliseconds: 7));

        // Link reattaches: back to up without socket closing.
        port.sendPort.send(
          '{"event":"status","state":"ready","route":"direct","rtt_ms":7,"link":"up"}',
        );
        await Future<void>.delayed(const Duration(milliseconds: 10));
        expect(socket.route.value?.link, TunnelLink.up);
        expect(socket.route.value?.linkDown, isFalse);
        expect(updates.length, 4);

        await socket.close();
        expect(backend.stops, ['d7']);
      },
    );

    test(
      'R1: remote closed event ends stream and completes done cleanly without premature route disposal',
      () async {
        late ReceivePort port;
        final backend = FakeTunnDialBackend('{"id":"d9"}');
        final dial = NativeTunnDial(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final socket =
            await dial.connect(
                  const TunnDialTarget(
                    relay: 'tunn.sh',
                    relayPort: 22,
                    target: 'gpu.tunn',
                  ),
                  keyPem: 'KEY',
                  timeout: const Duration(seconds: 5),
                )
                as TunnDialSocket;

        var streamDone = false;
        final chunks = <int>[];
        socket.stream.listen(
          chunks.addAll,
          onDone: () => streamDone = true,
        );

        port.sendPort.send(Uint8List.fromList(utf8.encode('bye')));
        port.sendPort.send('{"event":"closed","error":"node offline"}');

        await socket.done.timeout(const Duration(seconds: 2));
        await Future<void>.delayed(const Duration(milliseconds: 10));

        expect(utf8.decode(chunks), 'bye');
        expect(streamDone, isTrue);
        expect(socket.closeError, 'node offline');

        // Route notifier remains safely removable/readable until local close().
        void noop() {}
        socket.route.addListener(noop);
        socket.route.removeListener(noop);

        await socket.close();
        expect(backend.stops, ['d9']);
      },
    );

    test(
      'sink.add on write closed (-1) closes only the write sink so queued tail bytes drain before remote closed completes done',
      () async {
        final port = ReceivePort();
        final route = ValueNotifier<TunnelRoute?>(null);
        var writeCalls = 0;
        var stops = 0;
        final socket = TunnDialSocket(
          receivePort: port,
          write: (_) {
            writeCalls += 1;
            return -1;
          },
          stop: () => stops += 1,
          route: route,
        );

        final received = <int>[];
        var streamDone = false;
        var socketDone = false;
        unawaited(socket.done.then((_) => socketDone = true));
        socket.stream.listen(received.addAll, onDone: () => streamDone = true);

        // Queue tail bytes on the ReceivePort before write returns -1.
        port.sendPort.send(Uint8List.fromList(utf8.encode('tail-bytes')));
        socket.sink.add([4, 5]);
        // Subsequent writes after sink closed are dropped without calling write.
        socket.sink.add([6, 7]);
        await socket.sink.done.timeout(const Duration(seconds: 1));
        await Future<void>.delayed(const Duration(milliseconds: 20));

        expect(writeCalls, 1);
        expect(utf8.decode(received), 'tail-bytes');
        expect(streamDone, isFalse);
        expect(socketDone, isFalse);
        expect(stops, 0);

        // Go's {"event":"closed"} arrives next and completes socket.done cleanly.
        port.sendPort.send('{"event":"closed","error":"peer closed"}');
        await socket.done.timeout(const Duration(seconds: 1));
        await Future<void>.delayed(const Duration(milliseconds: 10));

        expect(streamDone, isTrue);
        expect(socket.closeError, 'peer closed');

        await socket.close();
        expect(stops, 1);
      },
    );

    test(
      'sink.add closes transport on write buffer overflow (-2) instead of silently dropping SSH bytes',
      () async {
        final port = ReceivePort();
        final route = ValueNotifier<TunnelRoute?>(null);
        var stops = 0;
        final socket = TunnDialSocket(
          receivePort: port,
          write: (_) => -2,
          stop: () => stops += 1,
          route: route,
        );

        socket.sink.add([1, 2, 3]);
        await socket.done.timeout(const Duration(seconds: 1));
        expect(socket.closeError, 'dialbridge: write buffer full');
        expect(stops, 1);

        // Subsequent close is idempotent and does not invoke stop() twice.
        await socket.close();
        expect(stops, 1);
      },
    );

    test('rejects an empty identity key before starting the bridge', () {
      final backend = FakeTunnDialBackend('{"id":"d1"}');
      final dial = NativeTunnDial(backend, dartApi: nullptr);
      expect(
        () => dial.connect(
          const TunnDialTarget(relay: 'tunn.sh', relayPort: 22, target: 'x.tunn'),
          keyPem: '  ',
          timeout: const Duration(seconds: 1),
        ),
        throwsA(isA<AppFailure>()),
      );
      expect(backend.starts, isEmpty);
    });

    test('closes ReceivePort and throws AppFailure when bridge start returns an error',
        () async {
      final backend = FakeTunnDialBackend('{"error":"bad key"}');
      var createdPort = false;
      final dial = NativeTunnDial(
        backend,
        dartApi: nullptr,
        createReceivePort: () {
          createdPort = true;
          return ReceivePort();
        },
      );

      await expectLater(
        dial.connect(
          const TunnDialTarget(
            relay: 'tunn.sh',
            relayPort: 22,
            target: 'gpu.tunn',
          ),
          keyPem: 'KEY',
          timeout: const Duration(seconds: 2),
        ),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.toString(),
            'message',
            contains('bad key'),
          ),
        ),
      );
      expect(createdPort, isTrue);
      expect(backend.stops, isEmpty);
    });

    test(
      'disposes route on close (even if stream never listened) and tolerates double close/destroy',
      () async {
        final backend = FakeTunnDialBackend('{"id":"d11"}');
        late ValueNotifier<TunnelRoute?> createdRoute;
        final dial = NativeTunnDial(
          backend,
          dartApi: nullptr,
          createRoute: () {
            createdRoute = ValueNotifier<TunnelRoute?>(null);
            return createdRoute;
          },
        );

        final socket =
            await dial.connect(
                  const TunnDialTarget(
                    relay: 'tunn.sh',
                    relayPort: 22,
                    target: 'gpu.tunn',
                  ),
                  keyPem: 'KEY',
                  timeout: const Duration(seconds: 5),
                )
                as TunnDialSocket;

        // Close without ever listening to socket.stream must not hang.
        await socket.close().timeout(const Duration(seconds: 2));
        await socket.done.timeout(const Duration(seconds: 1));
        expect(
          () => createdRoute.addListener(() {}),
          throwsA(
            isA<Error>().having(
              (e) => e.toString(),
              'message',
              contains('was used after being disposed'),
            ),
          ),
        );

        await socket.close();
        socket.destroy();
        expect(backend.stops, ['d11']);
      },
    );

    test('disposes route on destroy and tolerates double destroy/close',
        () async {
      final route = ValueNotifier<TunnelRoute?>(null);
      var stops = 0;
      var closes = 0;
      final socket = TunnDialSocket(
        receivePort: ReceivePort(),
        write: (_) => 0,
        stop: () => stops += 1,
        route: route,
        onClose: () => closes += 1,
      );

      socket.destroy();
      await socket.done.timeout(const Duration(seconds: 1));
      expect(
        () => route.addListener(() {}),
        throwsA(
          isA<Error>().having(
            (e) => e.toString(),
            'message',
            contains('was used after being disposed'),
          ),
        ),
      );
      expect(stops, 1);
      expect(closes, 1);

      socket.destroy();
      await socket.close();
      expect(stops, 1);
      expect(closes, 1);
    });
  });

  group('SshClientFactory tunndial routing', () {
    const relay = RoomTarget(
      id: 'tunn.room.relay',
      name: 'tunn.sh',
      host: 'tunn.sh',
      port: 2222,
      privateKey: 'RELAY-KEY',
    );
    const node = RoomTarget(
      id: 'tunn.room.node.gpu',
      name: 'gpu',
      host: 'gpu.tunn',
      port: 22,
      privateKey: 'NODE-KEY',
      bastionHostId: 'tunn.room.relay',
    );

    test('routes a tunn node through the embedded dial with its relay port',
        () async {
      final dial = FakeTunnDial();
      final factory = SshClientFactory(
        resolveBastionHost: (id) => id == 'tunn.room.relay' ? relay : null,
        tunnDial: dial,
      );

      final socket = await factory.tunnDialForTesting(node);

      expect(socket, same(dial.socket));
      expect(dial.lastTarget!.relay, 'tunn.sh');
      expect(dial.lastTarget!.relayPort, 2222);
      expect(dial.lastTarget!.target, 'gpu.tunn');
      expect(dial.lastTarget!.relayAddress, 'tunn.sh:2222');
      expect(dial.lastKeyPem, 'NODE-KEY');
    });

    test('does not dial a non-tunn host', () async {
      final dial = FakeTunnDial();
      final factory = SshClientFactory(
        resolveBastionHost: (id) => id == 'tunn.room.relay' ? relay : null,
        tunnDial: dial,
      );

      expect(await factory.tunnDialForTesting(buildHost('plain')), isNull);
      expect(dial.lastTarget, isNull);
    });

    test('does not dial a tunn node without a private key', () async {
      final dial = FakeTunnDial();
      final factory = SshClientFactory(
        resolveBastionHost: (id) => id == 'tunn.room.relay' ? relay : null,
        tunnDial: dial,
      );
      const keylessNode = RoomTarget(
        id: 'tunn.room.node.nokey',
        name: 'nokey',
        host: 'nokey.tunn',
        port: 22,
        bastionHostId: 'tunn.room.relay',
      );

      expect(await factory.tunnDialForTesting(keylessNode), isNull);
      expect(dial.lastTarget, isNull);
    });

    test('degrades to null when the bridge fails', () async {
      final dial = FakeTunnDial(fail: true);
      final factory = SshClientFactory(
        resolveBastionHost: (id) => id == 'tunn.room.relay' ? relay : null,
        tunnDial: dial,
      );

      expect(await factory.tunnDialForTesting(node), isNull);
    });
  });

  group('TunnDialBackend ping', () {
    test('forwards the five arguments and returns the engine reply', () {
      final backend = FakeTunnDialBackend(
        '{"id":"d1"}',
        pingReply:
            '{"target":"gpu.tunn","routes":[],"verdict":"all routes ok"}',
      );
      final reply = backend.ping(
        relay: 'tunn.sh',
        target: 'gpu.tunn',
        user: 'tunn.sh',
        keyPem: 'KEY',
        relayHostKey: 'ssh-ed25519 AAAA',
      );
      expect(reply, contains('"verdict":"all routes ok"'));
      expect(backend.pings.single, {
        'relay': 'tunn.sh',
        'target': 'gpu.tunn',
        'user': 'tunn.sh',
        'keyPem': 'KEY',
        'relayHostKey': 'ssh-ed25519 AAAA',
      });
    });
  });

  group('TunnDialLibrary.tryLoad', () {
    test('iOS resolves the engine from the process image and falls back to null',
        () {
      var consulted = false;
      final library = TunnDialLibrary.tryLoad(
        isIOS: true,
        environment: const {},
        processLibrary: () {
          consulted = true;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(consulted, isTrue);
      expect(library, isNull);
    });

    test('iOS falls back to null when the process lookup throws', () {
      final library = TunnDialLibrary.tryLoad(
        isIOS: true,
        environment: const {},
        processLibrary: () => throw StateError('no process image'),
      );
      expect(library, isNull);
    });

    test('a non-iOS host does not consult the process image', () {
      var consulted = false;
      TunnDialLibrary.tryLoad(
        isIOS: false,
        overridePath: '/nonexistent/libtunn.dylib',
        environment: const {},
        openLibrary: (_) => throw ArgumentError('missing dylib'),
        processLibrary: () {
          consulted = true;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(consulted, isFalse);
    });
  });

  group('TunnDialSocket.probe', () {
    test('forwards probe to backend while open and becomes a no-op after close',
        () async {
      final backend = FakeTunnDialBackend('{"id":"d-probe-1"}');
      final dial = NativeTunnDial(backend, dartApi: nullptr);
      final socket =
          await dial.connect(
                const TunnDialTarget(
                  relay: 'tunn.sh',
                  relayPort: 22,
                  target: 'gpu.tunn',
                ),
                keyPem: 'KEY',
                timeout: const Duration(seconds: 5),
              )
              as TunnDialSocket;

      socket.probe();
      expect(backend.probes, ['d-probe-1']);

      await socket.close();
      socket.probe();
      expect(backend.probes, ['d-probe-1']);
    });
  });

  group('DartSshTerminalSession.rehome', () {
    test(
      'rehome forwards to TunnDialSocket.probe via onRehome and becomes a no-op after close',
      () async {
        final backend = FakeTunnDialBackend('{"id":"d-roam-1"}');
        final dial = NativeTunnDial(backend, dartApi: nullptr);
        final socket =
            await dial.connect(
                  const TunnDialTarget(
                    relay: 'tunn.sh',
                    relayPort: 22,
                    target: 'gpu.tunn',
                  ),
                  keyPem: 'KEY',
                  timeout: const Duration(seconds: 5),
                )
                as TunnDialSocket;
        addTearDown(socket.close);

        final session = DartSshTerminalSession(
          client: _StubSshClient(),
          shell: _StubSshSession(),
          tunnelRoute: socket.route,
          onRehome: socket.probe,
        );

        final connectivity = _ManualConnectivity();
        addTearDown(connectivity.dispose);
        final controller = TerminalSessionController(
          host: buildHost('roam-node'),
          repository: ImmediateTerminalRepository(session),
          connectivity: connectivity,
        );
        addTearDown(controller.dispose);

        await controller.connect();
        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(backend.probes, ['d-roam-1']);

        await session.rehome();
        expect(backend.probes, ['d-roam-1', 'd-roam-1']);

        await session.close();
        await session.rehome();
        expect(backend.probes, ['d-roam-1', 'd-roam-1']);
      },
    );

    test('rehome is a safe no-op for non-TunnDialSocket sessions (null onRehome)',
        () async {
      final session = DartSshTerminalSession(
        client: _StubSshClient(),
        shell: _StubSshSession(),
      );
      addTearDown(session.close);

      await expectLater(session.rehome(), completes);
    });
  });
}

class _ManualConnectivity implements NetworkConnectivity {
  final StreamController<void> _controller = StreamController<void>.broadcast();

  @override
  Stream<void> get onNetworkChanged => _controller.stream;

  void emitChange() => _controller.add(null);

  Future<void> dispose() => _controller.close();
}

class _StubSshClient implements SSHClient {
  final Completer<void> _done = Completer<void>();
  bool _closed = false;

  @override
  bool get isClosed => _closed;

  @override
  Future<void> get done => _done.future;

  @override
  void close() {
    _closed = true;
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

class _StubSshSession implements SSHSession {
  final Completer<void> _done = Completer<void>();

  @override
  Stream<Uint8List> get stdout => const Stream.empty();

  @override
  Stream<Uint8List> get stderr => const Stream.empty();

  @override
  Future<void> get done => _done.future;

  @override
  void resizeTerminal(int width, int height, [int pixelWidth = 0, int pixelHeight = 0]) {}

  @override
  void close() {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}
