import 'dart:ffi';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/browser/data/tunn_socks_library.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:flutter_test/flutter_test.dart';

class FakeTunnSocksBackend implements TunnSocksBackend {
  FakeTunnSocksBackend(
    this.startReply, {
    this.updateReply = '{"ok":true}',
    this.resetReply = '{"ok":true}',
  });

  final String startReply;
  String updateReply;
  String resetReply;

  final starts = <Map<String, String>>[];
  final updates = <Map<String, String>>[];
  final resets = <String>[];
  final stops = <String>[];

  @override
  String start({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) {
    starts.add({
      'relay': relay,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'nodesJson': nodesJson,
    });
    return startReply;
  }

  @override
  String updateNodes(String addr, String nodesJson) {
    updates.add({'addr': addr, 'nodesJson': nodesJson});
    return updateReply;
  }

  @override
  String reset(String addr) {
    resets.add(addr);
    return resetReply;
  }

  @override
  void stop(String addr) => stops.add(addr);
}

const _endpointReply =
    '{"addr":"127.0.0.1:54321","user":"abcd","pass":"ef01"}';

void main() {
  group('encodeSocksNodes', () {
    test('renders the name/host_key objects the C API takes', () {
      final json = encodeSocksNodes(const [
        SocksNode(name: 'laptop', hostKey: 'ssh-ed25519 AAAA'),
        SocksNode(name: 'gpu', hostKey: 'ssh-ed25519 BBBB'),
      ]);
      expect(json, '[{"name":"laptop","host_key":"ssh-ed25519 AAAA"},'
          '{"name":"gpu","host_key":"ssh-ed25519 BBBB"}]');
    });

    test('renders an empty list for no nodes', () {
      expect(encodeSocksNodes(const []), '[]');
    });
  });

  group('parseTunnSocksStart', () {
    test('reads the address and credentials on success', () {
      final endpoint = parseTunnSocksStart(_endpointReply);
      expect(endpoint.addr, '127.0.0.1:54321');
      expect(endpoint.user, 'abcd');
      expect(endpoint.password, 'ef01');
      expect(endpoint.host, '127.0.0.1');
      expect(endpoint.port, 54321);
    });

    test('throws the bridge error on failure', () {
      expect(
        () => parseTunnSocksStart('{"error":"no identity key"}'),
        throwsA(
          isA<AppFailure>().having(
            (failure) => failure.toString(),
            'message',
            contains('no identity key'),
          ),
        ),
      );
    });

    test('throws on a reply without an address or credentials', () {
      expect(
        () => parseTunnSocksStart('{"addr":"127.0.0.1:1"}'),
        throwsA(isA<AppFailure>()),
      );
      expect(() => parseTunnSocksStart('{"nope":1}'), throwsA(isA<AppFailure>()));
      expect(() => parseTunnSocksStart('not json'), throwsA(isA<AppFailure>()));
    });
  });

  group('parseTunnSocksAck', () {
    test('accepts an ok reply', () {
      expect(() => parseTunnSocksAck('{"ok":true}'), returnsNormally);
    });

    test('throws the bridge error and a missing confirmation', () {
      expect(
        () => parseTunnSocksAck('{"error":"unknown socks proxy"}'),
        throwsA(
          isA<AppFailure>().having(
            (failure) => failure.toString(),
            'message',
            contains('unknown socks proxy'),
          ),
        ),
      );
      expect(() => parseTunnSocksAck('{"ok":false}'), throwsA(isA<AppFailure>()));
      expect(() => parseTunnSocksAck('not json'), throwsA(isA<AppFailure>()));
    });
  });

  group('TunnSocksProxy', () {
    test('starts the bridge and remembers the endpoint', () {
      final backend = FakeTunnSocksBackend(_endpointReply);
      final proxy = TunnSocksProxy(backend);

      final endpoint = proxy.start(
        relay: 'tunn.sh:2222',
        user: 'tunn.sh',
        keyPem: 'KEY',
        relayHostKey: 'ssh-ed25519 RELAY',
        nodes: const [SocksNode(name: 'laptop', hostKey: 'ssh-ed25519 L')],
      );

      expect(endpoint.addr, '127.0.0.1:54321');
      expect(proxy.isRunning, isTrue);
      expect(proxy.endpoint, endpoint);
      expect(backend.starts.single['relay'], 'tunn.sh:2222');
      expect(backend.starts.single['user'], 'tunn.sh');
      expect(backend.starts.single['keyPem'], 'KEY');
      expect(backend.starts.single['relayHostKey'], 'ssh-ed25519 RELAY');
      expect(backend.starts.single['nodesJson'], '[{"name":"laptop","host_key":"ssh-ed25519 L"}]');
    });

    test('propagates a bridge start error and stays stopped', () {
      final backend = FakeTunnSocksBackend('{"error":"no identity key"}');
      final proxy = TunnSocksProxy(backend);

      expect(
        () => proxy.start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: ''),
        throwsA(isA<AppFailure>()),
      );
      expect(proxy.isRunning, isFalse);
      expect(proxy.endpoint, isNull);
    });

    test('updates the node list of the running proxy', () {
      final backend = FakeTunnSocksBackend(_endpointReply);
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      proxy.updateNodes(const [SocksNode(name: 'gpu', hostKey: 'ssh-ed25519 G')]);

      expect(backend.updates.single['addr'], '127.0.0.1:54321');
      expect(backend.updates.single['nodesJson'], '[{"name":"gpu","host_key":"ssh-ed25519 G"}]');
    });

    test('surfaces an updateNodes bridge error', () {
      final backend = FakeTunnSocksBackend(
        _endpointReply,
        updateReply: '{"error":"unknown socks proxy"}',
      );
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      expect(
        () => proxy.updateNodes(const []),
        throwsA(isA<AppFailure>()),
      );
    });

    test('refuses updateNodes and reset while stopped', () {
      final backend = FakeTunnSocksBackend(_endpointReply);
      final proxy = TunnSocksProxy(backend);

      expect(() => proxy.updateNodes(const []), throwsA(isA<AppFailure>()));
      expect(proxy.reset, throwsA(isA<AppFailure>()));
      expect(backend.updates, isEmpty);
      expect(backend.resets, isEmpty);
    });

    test('resets the proxy keeping its listener', () {
      final backend = FakeTunnSocksBackend(_endpointReply);
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      proxy.reset();

      expect(backend.resets, ['127.0.0.1:54321']);
      expect(proxy.endpoint!.addr, '127.0.0.1:54321');
    });

    test('surfaces a reset bridge error', () {
      final backend = FakeTunnSocksBackend(
        _endpointReply,
        resetReply: '{"error":"unknown socks proxy"}',
      );
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      expect(proxy.reset, throwsA(isA<AppFailure>()));
    });

    test('stop is idempotent and a no-op before start', () {
      final backend = FakeTunnSocksBackend(_endpointReply);
      final proxy = TunnSocksProxy(backend);

      proxy.stop();
      expect(backend.stops, isEmpty);

      proxy.start(relay: 'tunn.sh', user: 'u', keyPem: 'K');
      proxy.stop();
      expect(backend.stops, ['127.0.0.1:54321']);
      expect(proxy.isRunning, isFalse);

      proxy.stop();
      expect(backend.stops, ['127.0.0.1:54321']);
    });
  });

  group('TunnSocksLibrary.tryLoad', () {
    test('iOS resolves the engine from the process image and degrades to null',
        () {
      var consulted = false;
      final library = TunnSocksLibrary.tryLoad(
        isIOS: true,
        processLibrary: () {
          consulted = true;
          return DynamicLibrary.process();
        },
      );
      expect(consulted, isTrue);
      // The test process carries no tunn_socks_* symbols, so the loader must
      // degrade to null rather than throwing.
      expect(library, isNull);
    });

    test('iOS degrades to null when the process lookup throws', () {
      final library = TunnSocksLibrary.tryLoad(
        isIOS: true,
        processLibrary: () => throw StateError('no process image'),
      );
      expect(library, isNull);
    });

    test('a non-iOS host does not consult the process image', () {
      var consulted = false;
      TunnSocksLibrary.tryLoad(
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
