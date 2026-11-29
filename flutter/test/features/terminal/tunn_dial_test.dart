import 'dart:async';
import 'dart:ffi';
import 'dart:io';
import 'dart:typed_data';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/hosts/domain/saved_host.dart';
import 'package:conduit/features/terminal/data/native_tunn_dial.dart';
import 'package:conduit/features/terminal/data/ssh_client_factory.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

class FakeTunnDialBackend implements TunnDialBackend {
  FakeTunnDialBackend(
    this.reply, {
    this.statusReply = '{"state":"pending"}',
    this.netcheckReply = '{}',
  });

  final String reply;
  String statusReply;
  final String netcheckReply;
  final starts = <Map<String, String>>[];
  final stops = <String>[];
  final statuses = <String>[];
  final netchecks = <String>[];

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
    test('parses the relay and node from a tunn.sh+node host', () {
      final target = tunnTargetForHost('tunn.sh+gpu', relayPort: 2222);
      expect(target, isNotNull);
      expect(target!.relay, 'tunn.sh');
      expect(target.relayPort, 2222);
      expect(target.target, 'tunn.sh+gpu');
      expect(target.port, 22);
      expect(target.relayAddress, 'tunn.sh:2222');
    });

    test('defaults the relay port to 22', () {
      final target = tunnTargetForHost('tunn.sh+gpu');
      expect(target!.relayAddress, 'tunn.sh');
    });

    test('returns null for ordinary hosts and malformed names', () {
      expect(tunnTargetForHost('192.168.1.1'), isNull);
      expect(tunnTargetForHost('example.com'), isNull);
      expect(tunnTargetForHost('+gpu'), isNull);
      expect(tunnTargetForHost('tunn.sh+'), isNull);
      expect(tunnTargetForHost(''), isNull);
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
          target: 'tunn.sh+gpu',
        ),
        keyPem: 'KEY',
        timeout: const Duration(seconds: 5),
      );

      expect(backend.starts.single['relay'], 'tunn.sh');
      expect(backend.starts.single['target'], 'tunn.sh+gpu');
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
          target: 'tunn.sh+gpu',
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

    test('rejects an empty identity key before starting the bridge', () {
      final backend = FakeTunnDialBackend('{"addr":"127.0.0.1:1"}');
      final dial = NativeTunnDial(backend);
      expect(
        () => dial.connect(
          const TunnDialTarget(relay: 'tunn.sh', relayPort: 22, target: 'tunn.sh+x'),
          keyPem: '  ',
          timeout: const Duration(seconds: 1),
        ),
        throwsA(isA<AppFailure>()),
      );
      expect(backend.starts, isEmpty);
    });
  });

  group('SshClientFactory tunndial routing', () {
    const relay = SavedHost(
      id: 'tunn.room.relay',
      name: 'tunn.sh',
      host: 'tunn.sh',
      port: 2222,
      username: 'tunn.sh',
      authMethod: SshAuthMethod.privateKey,
      privateKey: 'RELAY-KEY',
    );
    const node = SavedHost(
      id: 'tunn.room.node.gpu',
      name: 'gpu',
      host: 'tunn.sh+gpu',
      port: 22,
      username: 'gpu',
      authMethod: SshAuthMethod.privateKey,
      privateKey: 'NODE-KEY',
      bastionHostId: 'tunn.room.relay',
    );

    test('routes a tunn node through the embedded dial with its relay port',
        () async {
      final dial = FakeTunnDial();
      final factory = SshClientFactory(
        NoopVerifier(),
        resolveBastionHost: (id) => id == 'tunn.room.relay' ? relay : null,
        tunnDial: dial,
      );

      final socket = await factory.tunnDialForTesting(node);

      expect(socket, same(dial.socket));
      expect(dial.lastTarget!.relay, 'tunn.sh');
      expect(dial.lastTarget!.relayPort, 2222);
      expect(dial.lastTarget!.target, 'tunn.sh+gpu');
      expect(dial.lastTarget!.relayAddress, 'tunn.sh:2222');
      expect(dial.lastKeyPem, 'NODE-KEY');
    });

    test('does not dial a non-tunn host', () async {
      final dial = FakeTunnDial();
      final factory = SshClientFactory(
        NoopVerifier(),
        resolveBastionHost: (id) => id == 'tunn.room.relay' ? relay : null,
        tunnDial: dial,
      );

      expect(await factory.tunnDialForTesting(buildHost('plain')), isNull);
      expect(dial.lastTarget, isNull);
    });

    test('does not dial a tunn node with a non-private-key identity', () async {
      final dial = FakeTunnDial();
      final factory = SshClientFactory(
        NoopVerifier(),
        resolveBastionHost: (id) => id == 'tunn.room.relay' ? relay : null,
        tunnDial: dial,
      );
      const passwordNode = SavedHost(
        id: 'tunn.room.node.pw',
        name: 'pw',
        host: 'tunn.sh+pw',
        port: 22,
        username: 'pw',
        authMethod: SshAuthMethod.password,
        password: 'pw',
        bastionHostId: 'tunn.room.relay',
      );

      expect(await factory.tunnDialForTesting(passwordNode), isNull);
      expect(dial.lastTarget, isNull);
    });

    test('degrades to null when the bridge fails', () async {
      final dial = FakeTunnDial(fail: true);
      final factory = SshClientFactory(
        NoopVerifier(),
        resolveBastionHost: (id) => id == 'tunn.room.relay' ? relay : null,
        tunnDial: dial,
      );

      expect(await factory.tunnDialForTesting(node), isNull);
    });
  });

  group('TunnDialLibrary.tryLoad', () {
    test('iOS resolves the engine from the process image and falls back to null',
        () {
      var consulted = false;
      final library = TunnDialLibrary.tryLoad(
        isIOS: true,
        processLibrary: () {
          consulted = true;
          return DynamicLibrary.process();
        },
      );
      expect(consulted, isTrue);
      // The test process carries no tunn_dial_* symbols, so the loader must
      // degrade to null (the caller then uses the relay bastion) rather than
      // throwing.
      expect(library, isNull);
    });

    test('iOS falls back to null when the process lookup throws', () {
      final library = TunnDialLibrary.tryLoad(
        isIOS: true,
        processLibrary: () => throw StateError('no process image'),
      );
      expect(library, isNull);
    });

    test('a non-iOS host does not consult the process image', () {
      var consulted = false;
      TunnDialLibrary.tryLoad(
        isIOS: false,
        overridePath: '/nonexistent/libtunn.dylib',
        processLibrary: () {
          consulted = true;
          return DynamicLibrary.process();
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
