import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_socks_library.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';

import '../../support/core_doubles.dart';
import '../../support/native_test_helpers.dart';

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

  group('parseTunnSocksReset', () {
    const current = TunnSocksEndpoint(
      addr: '127.0.0.1:54321',
      user: 'u',
      password: 'p',
    );

    test('a reply without an address keeps the current endpoint', () {
      expect(identical(parseTunnSocksReset('{"ok":true}', current), current), isTrue);
      expect(identical(parseTunnSocksReset('{"ok":true,"addr":""}', current), current), isTrue);
    });

    test('a reply with a new address re-points it, keeping the credentials', () {
      final updated = parseTunnSocksReset(
        '{"ok":true,"addr":"127.0.0.1:60000"}',
        current,
      );
      expect(updated.addr, '127.0.0.1:60000');
      expect(updated.user, 'u');
      expect(updated.password, 'p');
    });

    test('throws on a bridge error or a missing confirmation', () {
      expect(
        () => parseTunnSocksReset('{"error":"unknown socks proxy"}', current),
        throwsA(isA<AppFailure>()),
      );
      expect(
        () => parseTunnSocksReset('{"ok":false,"addr":"127.0.0.1:1"}', current),
        throwsA(isA<AppFailure>()),
      );
      expect(() => parseTunnSocksReset('not json', current), throwsA(isA<AppFailure>()));
    });
  });

  group('parseTunnSocksSetExitRoute', () {
    test('returns canonical route on ok and throws on error', () {
      expect(
        parseTunnSocksSetExitRoute('{"ok":true,"route":"bypass:86"}'),
        'bypass:86',
      );
      expect(parseTunnSocksSetExitRoute('{"ok":true,"route":""}'), '');
      expect(parseTunnSocksSetExitRoute('{"ok":true}'), '');
      expect(
        () => parseTunnSocksSetExitRoute('{"error":"invalid policy"}'),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.cause,
            'cause',
            'invalid policy',
          ),
        ),
      );
      expect(
        () => parseTunnSocksSetExitRoute('{"ok":false}'),
        throwsA(isA<AppFailure>()),
      );
    });
  });

  group('TunnSocksProxy', () {
    test('starts the bridge and remembers the endpoint', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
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
      final backend = FakeSocksBackend(startReply: '{"error":"no identity key"}');
      final proxy = TunnSocksProxy(backend);

      expect(
        () => proxy.start(relay: 'tunn.sh', user: 'tunn.sh', keyPem: ''),
        throwsA(isA<AppFailure>()),
      );
      expect(proxy.isRunning, isFalse);
      expect(proxy.endpoint, isNull);
    });

    test('updates the node list of the running proxy', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      proxy.updateNodes(const [SocksNode(name: 'gpu', hostKey: 'ssh-ed25519 G')]);

      expect(backend.updateCalls.single['addr'], '127.0.0.1:54321');
      expect(backend.updateCalls.single['nodesJson'], '[{"name":"gpu","host_key":"ssh-ed25519 G"}]');
    });

    test('surfaces an updateNodes bridge error', () {
      final backend = FakeSocksBackend(
        startReply: _endpointReply,
        updateReply: '{"error":"unknown socks proxy"}',
      );
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      expect(
        () => proxy.updateNodes(const []),
        throwsA(isA<AppFailure>()),
      );
    });

    test('refuses updateNodes, setRewriteHosts, and reset while stopped', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend);

      expect(() => proxy.updateNodes(const []), throwsA(isA<AppFailure>()));
      expect(() => proxy.setRewriteHosts(const []), throwsA(isA<AppFailure>()));
      expect(proxy.reset, throwsA(isA<AppFailure>()));
      expect(backend.updateCalls, isEmpty);
      expect(backend.rewriteHostUpdateCalls, isEmpty);
      expect(backend.resets, isEmpty);
    });

    test('setRewriteHosts encodes JSON array and passes running addr', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      proxy.setRewriteHosts(const ['laptop.tunn:5173', 'dev.tunn:3000']);

      expect(backend.rewriteHostUpdateCalls.single['addr'], '127.0.0.1:54321');
      expect(
        backend.rewriteHostUpdateCalls.single['originsJson'],
        '["laptop.tunn:5173","dev.tunn:3000"]',
      );
    });

    test('surfaces a setRewriteHosts bridge error', () {
      final backend = FakeSocksBackend(
        startReply: _endpointReply,
        setRewriteHostsReply: '{"error":"unknown socks proxy"}',
      );
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      expect(
        () => proxy.setRewriteHosts(const ['laptop.tunn:5173']),
        throwsA(isA<AppFailure>()),
      );
    });

    test('setExitRoute sends addr and route and surfaces errors', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend);

      expect(() => proxy.setExitRoute('bypass:86'), throwsA(isA<AppFailure>()));

      proxy.start(relay: 'tunn.sh', user: 'u', keyPem: 'K');
      proxy.setExitRoute('bypass:86');
      expect(backend.exitRouteCalls.single, {
        'addr': '127.0.0.1:54321',
        'route': 'bypass:86',
      });

      backend.setExitRouteReply = '{"error":"invalid policy"}';
      expect(() => proxy.setExitRoute('bad'), throwsA(isA<AppFailure>()));
    });

    test('resets the proxy keeping its listener', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      final endpoint = proxy.reset();

      expect(backend.resets, ['127.0.0.1:54321']);
      expect(endpoint.addr, '127.0.0.1:54321');
      expect(proxy.endpoint!.addr, '127.0.0.1:54321');
    });

    test('a reset that re-bound a new port updates the endpoint', () {
      final backend = FakeSocksBackend(
        startReply: _endpointReply,
        resetReply: '{"ok":true,"addr":"127.0.0.1:60000"}',
      );
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      final endpoint = proxy.reset();

      expect(endpoint.addr, '127.0.0.1:60000');
      expect(endpoint.port, 60000);
      // The per-start credentials survive a re-bind.
      expect(endpoint.user, 'abcd');
      expect(endpoint.password, 'ef01');
      expect(proxy.endpoint, endpoint);
      expect(proxy.isRunning, isTrue);
    });

    test('a reset reply naming the same address keeps the same endpoint', () {
      final backend = FakeSocksBackend(
        startReply: _endpointReply,
        resetReply: '{"ok":true,"addr":"127.0.0.1:54321"}',
      );
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');
      final before = proxy.endpoint;

      final endpoint = proxy.reset();

      expect(identical(endpoint, before), isTrue);
      expect(proxy.endpoint, before);
    });

    test('surfaces a reset bridge error', () {
      final backend = FakeSocksBackend(
        startReply: _endpointReply,
        resetReply: '{"error":"unknown socks proxy"}',
      );
      final proxy = TunnSocksProxy(backend)..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      expect(proxy.reset, throwsA(isA<AppFailure>()));
    });

    test('resetAsync awaits an injected resetInvoker and updates endpoint', () async {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final gate = Completer<String>();
      final calls = <String>[];
      final proxy = TunnSocksProxy(
        backend,
        resetInvoker: (addr) {
          calls.add(addr);
          return gate.future;
        },
      )..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      final pending = proxy.resetAsync();
      expect(calls, ['127.0.0.1:54321']);
      expect(backend.resets, isEmpty);

      gate.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
      final updated = await pending;
      expect(updated.addr, '127.0.0.1:61234');
      expect(proxy.endpoint!.addr, '127.0.0.1:61234');
    });

    test('resetAsync does not resurrect endpoint if stopped while in flight', () async {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final gate = Completer<String>();
      final proxy = TunnSocksProxy(
        backend,
        resetInvoker: (_) => gate.future,
      )..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      final pending = proxy.resetAsync();
      proxy.stop();
      expect(proxy.isRunning, isFalse);

      gate.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
      await pending;
      expect(proxy.isRunning, isFalse);
      expect(proxy.endpoint, isNull);
    });

    test('resetAsync falls back to backend.reset for non-FFI backends', () async {
      final backend = FakeSocksBackend(
        startReply: _endpointReply,
        resetReply: '{"ok":true,"addr":"127.0.0.1:60123"}',
      );
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', user: 'u', keyPem: 'K');

      final updated = await proxy.resetAsync();
      expect(backend.resets, ['127.0.0.1:54321']);
      expect(updated.addr, '127.0.0.1:60123');
      expect(proxy.endpoint!.addr, '127.0.0.1:60123');
    });

    test('resetAsync refuses while stopped', () async {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend);

      await expectLater(proxy.resetAsync(), throwsA(isA<AppFailure>()));
    });

    test('stop is idempotent and a no-op before start', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend);

      proxy.stop();
      expect(backend.stoppedAddrs, isEmpty);

      proxy.start(relay: 'tunn.sh', user: 'u', keyPem: 'K');
      proxy.stop();
      expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
      expect(proxy.isRunning, isFalse);

      proxy.stop();
      expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
    });
  });

  group('TunnSocksLibrary.tryLoad', () {
    test('iOS resolves the engine from the process image and degrades to null',
        () {
      var consulted = false;
      final library = TunnSocksLibrary.tryLoad(
        isIOS: true,
        environment: const {},
        processLibrary: () {
          consulted = true;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(consulted, isTrue);
      // A library carrying no tunn_socks_* symbols must degrade to null rather
      // than throwing.
      expect(library, isNull);
    });

    test('iOS degrades to null when the process lookup throws', () {
      final library = TunnSocksLibrary.tryLoad(
        isIOS: true,
        environment: const {},
        processLibrary: () => throw StateError('no process image'),
      );
      expect(library, isNull);
    });

    test('a non-iOS host does not consult the process image', () {
      var consulted = false;
      TunnSocksLibrary.tryLoad(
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
