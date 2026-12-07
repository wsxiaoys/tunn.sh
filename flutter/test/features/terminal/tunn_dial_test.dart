import 'dart:async';
import 'dart:ffi';
import 'dart:io';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/domain/room_target.dart';
import 'package:conduit/core/native/tunn_dial_library.dart';
import 'package:conduit/core/ssh/native_tunn_dial.dart';
import 'package:conduit/core/ssh/ssh_client_factory.dart';
import 'package:conduit/core/ssh/tunn_dial.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/native_test_helpers.dart';
import '../../support/test_doubles.dart';

class FakeTunnDialBackend implements TunnDialBackend {
  FakeTunnDialBackend(
    this.reply, {
    this.statusReply = '{"state":"pending"}',
    this.netcheckReply = '{}',
    this.pingReply = '{}',
    this.roomInfoReply = '{"output":"{\\"room\\":\\"r\\"}"}',
    this.relayExecReply = '{"ok":true,"stdout":""}',
    this.roomWatchStartReply = '{"id":"w1"}',
  });

  final String reply;
  String statusReply;
  final String netcheckReply;
  String pingReply;
  String roomInfoReply;
  String relayExecReply;
  String roomWatchStartReply;
  final starts = <Map<String, String>>[];
  final stops = <String>[];
  final statuses = <String>[];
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
  }) {
    starts.add({
      'relay': relay,
      'target': target,
      'port': port,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
    });
    return reply;
  }

  @override
  void stop(String addr) => stops.add(addr);

  @override
  String status(String addr) {
    statuses.add(addr);
    return statusReply;
  }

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
    test('reads the loopback address on success', () {
      expect(parseTunnDialStart('{"addr":"127.0.0.1:54321"}'), '127.0.0.1:54321');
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

    test('throws on a malformed reply', () {
      expect(() => parseTunnDialStart('{"nope":1}'), throwsA(isA<AppFailure>()));
    });
  });

  group('parseTunnDialStatus', () {
    test('reads a ready route with its RTT', () {
      final route = parseTunnDialStatus(
        '{"state":"ready","route":"direct","rtt_ms":12}',
      );
      expect(route, isNotNull);
      expect(route!.kind, TunnelRouteKind.direct);
      expect(route.rtt, const Duration(milliseconds: 12));
    });

    test('is null while the proxy is still racing', () {
      expect(parseTunnDialStatus('{"state":"pending"}'), isNull);
    });

    test('is null for an unknown proxy', () {
      expect(parseTunnDialStatus('{"error":"unknown proxy"}'), isNull);
    });

    test('is null for a malformed reply', () {
      expect(parseTunnDialStatus('not json'), isNull);
      expect(parseTunnDialStatus('{"state":"ready"}'), isNull);
    });

    test('reads the resume link state alongside the route', () {
      final up = parseTunnDialStatus(
        '{"state":"ready","route":"direct","rtt_ms":12,"link":"up"}',
      );
      expect(up, isNotNull);
      expect(up!.link, TunnelLink.up);
      expect(up.linkDown, isFalse);

      final down = parseTunnDialStatus(
        '{"state":"ready","route":"direct","rtt_ms":12,"link":"down"}',
      );
      expect(down, isNotNull);
      expect(down!.link, TunnelLink.down);
      expect(down.linkDown, isTrue);
      // Only the transport is detached: the route the session rides is the same,
      // so the header badge has nothing new to show.
      expect(down.kind, up.kind);
      expect(down.rtt, up.rtt);
    });

    test('a missing or unrecognized link is unknown, never an error', () {
      final missing = parseTunnDialStatus(
        '{"state":"ready","route":"direct","rtt_ms":12}',
      );
      final garbage = parseTunnDialStatus(
        '{"state":"ready","route":"direct","rtt_ms":12,"link":"sideways"}',
      );
      final wrongType = parseTunnDialStatus(
        '{"state":"ready","route":"direct","rtt_ms":12,"link":7}',
      );
      expect(missing!.link, TunnelLink.unknown);
      expect(garbage!.link, TunnelLink.unknown);
      expect(wrongType!.link, TunnelLink.unknown);
    });

    test('a pending reply is still null, link or not', () {
      // The poll then leaves the last published route (and its link) in place.
      expect(parseTunnDialStatus('{"state":"pending","link":"up"}'), isNull);
      expect(parseTunnDialStatus('{"state":"pending","link":"down"}'), isNull);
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
      // Without the link in the value's identity the ValueNotifier would not
      // fire and the reconnecting notice would never appear.
      expect(up == down, isFalse);
      expect(up.hashCode, isNot(down.hashCode));
    });
  });

  group('NativeTunnDial', () {
    test('starts the bridge, connects the loopback socket, and stops on close',
        () async {
      final server = await _echoServer();
      addTearDown(server.close);
      final backend = FakeTunnDialBackend(
        '{"addr":"127.0.0.1:${server.port}"}',
      );
      final dial = NativeTunnDial(backend);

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

      final received = <int>[];
      final sub = socket.stream.listen(received.addAll);
      socket.sink.add([104, 105, 10]); // "hi\n"
      await Future<void>.delayed(const Duration(milliseconds: 100));
      await sub.cancel();
      expect(received, containsAllInOrder([104, 105, 10]));

      await socket.close();
      expect(backend.stops, ['127.0.0.1:${server.port}']);
    });

    test('exposes the live route and updates it in place while open', () async {
      final server = await _echoServer();
      addTearDown(server.close);
      final backend = FakeTunnDialBackend(
        '{"addr":"127.0.0.1:${server.port}"}',
        statusReply: '{"state":"ready","route":"relay"}',
      );
      final dial = NativeTunnDial(
        backend,
        routePollInterval: const Duration(milliseconds: 10),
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
      final dialSocket = socket as TunnDialSocket;
      expect(dialSocket.route.value?.kind, TunnelRouteKind.relay);

      // The engine's background upgrade moves the session off the relay; the
      // next poll must publish the new kind and RTT.
      backend.statusReply =
          '{"state":"ready","route":"direct","rtt_ms":7}';
      await Future<void>.delayed(const Duration(milliseconds: 40));
      expect(dialSocket.route.value?.kind, TunnelRouteKind.direct);
      expect(dialSocket.route.value?.rtt, const Duration(milliseconds: 7));

      // Closing the socket stops the poll, so a dead proxy is never queried.
      await socket.close();
      final polls = backend.statuses.length;
      await Future<void>.delayed(const Duration(milliseconds: 40));
      expect(backend.statuses.length, polls);
    });

    test('notifies on a link-only change with the same route and RTT',
        () async {
      final server = await _echoServer();
      addTearDown(server.close);
      final backend = FakeTunnDialBackend(
        '{"addr":"127.0.0.1:${server.port}"}',
        statusReply: '{"state":"ready","route":"relay","rtt_ms":7,"link":"up"}',
      );
      final dial = NativeTunnDial(
        backend,
        routePollInterval: const Duration(milliseconds: 10),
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
      final dialSocket = socket as TunnDialSocket;
      final before = dialSocket.route.value;
      expect(before, isNotNull);
      expect(before!.linkDown, isFalse);

      var notifications = 0;
      dialSocket.route.addListener(() => notifications += 1);

      // The transport drops: same route, same RTT, only the link flips. The
      // poll must still publish it, or the reconnecting notice never appears.
      backend.statusReply =
          '{"state":"ready","route":"relay","rtt_ms":7,"link":"down"}';
      await Future<void>.delayed(const Duration(milliseconds: 40));

      expect(notifications, greaterThan(0));
      final after = dialSocket.route.value;
      expect(after!.linkDown, isTrue);
      expect(after.kind, before.kind);
      expect(after.rtt, before.rtt);

      await socket.close();
    });

    test('rejects an empty identity key before starting the bridge', () {
      final backend = FakeTunnDialBackend('{"addr":"127.0.0.1:1"}');
      final dial = NativeTunnDial(backend);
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

    test('disposes route on connect error and stops the bridge', () async {
      // Bind and immediately close a loopback socket so we get a port that
      // refuses connections.
      final probe = await ServerSocket.bind(InternetAddress.loopbackIPv4, 0);
      final deadPort = probe.port;
      await probe.close();

      final backend = FakeTunnDialBackend('{"addr":"127.0.0.1:$deadPort"}');
      late ValueNotifier<TunnelRoute?> createdRoute;
      final dial = NativeTunnDial(
        backend,
        createRoute: () {
          createdRoute = ValueNotifier<TunnelRoute?>(null);
          return createdRoute;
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
        throwsA(isA<AppFailure>()),
      );

      expect(backend.stops, ['127.0.0.1:$deadPort']);
      // A disposed ValueNotifier throws when a listener is added.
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
    });

    test('disposes route on close and tolerates double close/destroy',
        () async {
      final server = await _echoServer();
      addTearDown(server.close);
      final backend = FakeTunnDialBackend(
        '{"addr":"127.0.0.1:${server.port}"}',
        statusReply: '{"state":"ready","route":"relay"}',
      );
      final dial = NativeTunnDial(
        backend,
        routePollInterval: const Duration(milliseconds: 5),
      );

      final socket = await dial.connect(
        const TunnDialTarget(
          relay: 'tunn.sh',
          relayPort: 22,
          target: 'gpu.tunn',
        ),
        keyPem: 'KEY',
        timeout: const Duration(seconds: 5),
      ) as TunnDialSocket;

      await socket.close();
      expect(
        () => socket.route.addListener(() {}),
        throwsA(
          isA<Error>().having(
            (e) => e.toString(),
            'message',
            contains('was used after being disposed'),
          ),
        ),
      );

      // Repeated close and destroy calls must be no-ops, never throwing
      // "A ValueNotifier was used after being disposed".
      await socket.close();
      socket.destroy();
      await Future<void>.delayed(const Duration(milliseconds: 25));
      expect(backend.stops, ['127.0.0.1:${server.port}']);
    });

    test('disposes route on destroy and tolerates double destroy/close',
        () async {
      final route = ValueNotifier<TunnelRoute?>(null);
      var stops = 0;
      var closes = 0;
      final socket = TunnDialSocket(
        inner: FakeSocket(),
        stop: () => stops += 1,
        route: route,
        onClose: () => closes += 1,
      );

      socket.destroy();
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
        '{"addr":"127.0.0.1:1"}',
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
      // A library carrying no tunn_dial_* symbols must degrade to null (the
      // caller then uses the relay bastion) rather than throwing.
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
}

Future<ServerSocket> _echoServer() async {
  final server = await ServerSocket.bind(InternetAddress.loopbackIPv4, 0);
  server.listen((socket) {
    socket.listen(socket.add, onDone: socket.close);
  });
  return server;
}
