import 'dart:async';
import 'dart:ffi';

import 'package:ffi/ffi.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_native_library.dart';
import 'package:tunn_app/core/native/tunn_socks_backend.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';

import '../../support/core_doubles.dart';
import '../../support/native_test_helpers.dart';

const _endpointReply = '{"addr":"127.0.0.1:54321"}';

void main() {
  group('encodeSocksNodes', () {
    test('renders the name/host_key objects the C API takes', () {
      final json = encodeSocksNodes(const [
        SocksNode(name: 'laptop', hostKey: 'ssh-ed25519 AAAA'),
        SocksNode(name: 'gpu', hostKey: 'ssh-ed25519 BBBB'),
      ]);
      expect(
        json,
        '[{"name":"laptop","host_key":"ssh-ed25519 AAAA"},'
        '{"name":"gpu","host_key":"ssh-ed25519 BBBB"}]',
      );
    });

    test('renders an empty list for no nodes', () {
      expect(encodeSocksNodes(const []), '[]');
    });
  });

  group('parseTunnSocksStart', () {
    test('reads the address on success', () {
      final endpoint = parseTunnSocksStart(_endpointReply);
      expect(endpoint.addr, '127.0.0.1:54321');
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

    test('throws on a reply without an address', () {
      expect(
        () => parseTunnSocksStart('{"addr":""}'),
        throwsA(isA<AppFailure>()),
      );
      expect(
        () => parseTunnSocksStart('{"nope":1}'),
        throwsA(isA<AppFailure>()),
      );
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
      expect(
        () => parseTunnSocksAck('{"ok":false}'),
        throwsA(isA<AppFailure>()),
      );
      expect(() => parseTunnSocksAck('not json'), throwsA(isA<AppFailure>()));
    });
  });

  group('parseTunnSocksReset', () {
    const current = TunnSocksEndpoint(addr: '127.0.0.1:54321');

    test('a reply without an address keeps the current endpoint', () {
      expect(
        identical(parseTunnSocksReset('{"ok":true}', current), current),
        isTrue,
      );
      expect(
        identical(
          parseTunnSocksReset('{"ok":true,"addr":""}', current),
          current,
        ),
        isTrue,
      );
    });

    test('a reply with a new address re-points the endpoint', () {
      final updated = parseTunnSocksReset(
        '{"ok":true,"addr":"127.0.0.1:60000"}',
        current,
      );
      expect(updated.addr, '127.0.0.1:60000');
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
      expect(
        () => parseTunnSocksReset('not json', current),
        throwsA(isA<AppFailure>()),
      );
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
          isA<AppFailure>().having((e) => e.cause, 'cause', 'invalid policy'),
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
        keyPem: 'KEY',
        relayHostKey: 'ssh-ed25519 RELAY',
        nodes: const [SocksNode(name: 'laptop', hostKey: 'ssh-ed25519 L')],
      );

      expect(endpoint.addr, '127.0.0.1:54321');
      expect(proxy.isRunning, isTrue);
      expect(proxy.endpoint, endpoint);
      expect(backend.starts.single['relay'], 'tunn.sh:2222');
      expect(backend.starts.single['keyPem'], 'KEY');
      expect(backend.starts.single['relayHostKey'], 'ssh-ed25519 RELAY');
      expect(
        backend.starts.single['nodesJson'],
        '[{"name":"laptop","host_key":"ssh-ed25519 L"}]',
      );
    });

    test('propagates a bridge start error and stays stopped', () {
      final backend = FakeSocksBackend(
        startReply: '{"error":"no identity key"}',
      );
      final proxy = TunnSocksProxy(backend);

      expect(
        () => proxy.start(relay: 'tunn.sh', keyPem: ''),
        throwsA(isA<AppFailure>()),
      );
      expect(proxy.isRunning, isFalse);
      expect(proxy.endpoint, isNull);
    });

    test('updates the node list of the running proxy', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', keyPem: 'K');

      proxy.updateNodes(const [
        SocksNode(name: 'gpu', hostKey: 'ssh-ed25519 G'),
      ]);

      expect(backend.updateCalls.single['addr'], '127.0.0.1:54321');
      expect(
        backend.updateCalls.single['nodesJson'],
        '[{"name":"gpu","host_key":"ssh-ed25519 G"}]',
      );
    });

    test('surfaces an updateNodes bridge error', () {
      final backend = FakeSocksBackend(
        startReply: _endpointReply,
        updateReply: '{"error":"unknown socks proxy"}',
      );
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', keyPem: 'K');

      expect(() => proxy.updateNodes(const []), throwsA(isA<AppFailure>()));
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
        ..start(relay: 'tunn.sh', keyPem: 'K');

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
        ..start(relay: 'tunn.sh', keyPem: 'K');

      expect(
        () => proxy.setRewriteHosts(const ['laptop.tunn:5173']),
        throwsA(isA<AppFailure>()),
      );
    });

    test('setExitRoute sends addr and route and surfaces errors', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend);

      expect(() => proxy.setExitRoute('bypass:86'), throwsA(isA<AppFailure>()));

      proxy.start(relay: 'tunn.sh', keyPem: 'K');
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
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', keyPem: 'K');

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
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', keyPem: 'K');

      final endpoint = proxy.reset();

      expect(endpoint.addr, '127.0.0.1:60000');
      expect(endpoint.port, 60000);
      expect(proxy.endpoint, endpoint);
      expect(proxy.isRunning, isTrue);
    });

    test('a reset reply naming the same address keeps the same endpoint', () {
      final backend = FakeSocksBackend(
        startReply: _endpointReply,
        resetReply: '{"ok":true,"addr":"127.0.0.1:54321"}',
      );
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', keyPem: 'K');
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
      final proxy = TunnSocksProxy(backend)
        ..start(relay: 'tunn.sh', keyPem: 'K');

      expect(proxy.reset, throwsA(isA<AppFailure>()));
    });

    test(
      'resetAsync awaits an injected resetInvoker and updates endpoint',
      () async {
        final backend = FakeSocksBackend(startReply: _endpointReply);
        final gate = Completer<String>();
        final calls = <String>[];
        final proxy = TunnSocksProxy(
          backend,
          resetInvoker: (addr) {
            calls.add(addr);
            return gate.future;
          },
        )..start(relay: 'tunn.sh', keyPem: 'K');

        final pending = proxy.resetAsync();
        expect(calls, ['127.0.0.1:54321']);
        expect(backend.resets, isEmpty);

        gate.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
        final updated = await pending;
        expect(updated.addr, '127.0.0.1:61234');
        expect(proxy.endpoint!.addr, '127.0.0.1:61234');
      },
    );

    test(
      'resetAsync does not resurrect endpoint if stopped while in flight',
      () async {
        final backend = FakeSocksBackend(startReply: _endpointReply);
        final gate = Completer<String>();
        final proxy = TunnSocksProxy(backend, resetInvoker: (_) => gate.future)
          ..start(relay: 'tunn.sh', keyPem: 'K');

        final pending = proxy.resetAsync();
        proxy.stop();
        expect(proxy.isRunning, isFalse);

        gate.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
        await pending;
        expect(proxy.isRunning, isFalse);
        expect(proxy.endpoint, isNull);
      },
    );

    test(
      'stop during a port-rebinding resetAsync stops the orphaned rebound listener',
      () async {
        final backend = FakeSocksBackend(startReply: _endpointReply);
        final gate = Completer<String>();
        final proxy = TunnSocksProxy(backend, resetInvoker: (_) => gate.future)
          ..start(relay: 'tunn.sh', keyPem: 'K');

        final pending = proxy.resetAsync();
        proxy.stop();
        expect(backend.stoppedAddrs, ['127.0.0.1:54321']);

        gate.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
        await pending;
        expect(proxy.isRunning, isFalse);
        expect(proxy.endpoint, isNull);
        expect(backend.stoppedAddrs, ['127.0.0.1:54321', '127.0.0.1:61234']);
      },
    );

    test(
      'stop during a same-address resetAsync does not double-stop the backend',
      () async {
        final backend = FakeSocksBackend(startReply: _endpointReply);
        final gate = Completer<String>();
        final proxy = TunnSocksProxy(backend, resetInvoker: (_) => gate.future)
          ..start(relay: 'tunn.sh', keyPem: 'K');

        final pending = proxy.resetAsync();
        proxy.stop();
        expect(backend.stoppedAddrs, ['127.0.0.1:54321']);

        gate.complete('{"ok":true,"addr":"127.0.0.1:54321"}');
        await pending;
        expect(proxy.isRunning, isFalse);
        expect(proxy.endpoint, isNull);
        expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
      },
    );

    test(
      'stop and start during resetAsync stops only a different leaked addr and preserves a reused live addr',
      () async {
        // Case 1: restarted proxy binds a different address than the rebound reset.
        final backendDiff = FakeSocksBackend(startReply: _endpointReply);
        final gateDiff = Completer<String>();
        final proxyDiff = TunnSocksProxy(
          backendDiff,
          resetInvoker: (_) => gateDiff.future,
        )..start(relay: 'tunn.sh', keyPem: 'K');

        final pendingDiff = proxyDiff.resetAsync();
        proxyDiff.stop();
        backendDiff.startReply = '{"addr":"127.0.0.1:54322"}';
        proxyDiff.start(relay: 'tunn.sh', keyPem: 'K');

        gateDiff.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
        await pendingDiff;
        expect(proxyDiff.isRunning, isTrue);
        expect(proxyDiff.endpoint?.addr, '127.0.0.1:54322');
        expect(backendDiff.stoppedAddrs, [
          '127.0.0.1:54321',
          '127.0.0.1:61234',
        ]);

        // Case 2: restarted proxy reuses the exact same address as the rebound reset.
        final backendSame = FakeSocksBackend(startReply: _endpointReply);
        final gateSame = Completer<String>();
        final proxySame = TunnSocksProxy(
          backendSame,
          resetInvoker: (_) => gateSame.future,
        )..start(relay: 'tunn.sh', keyPem: 'K');

        final pendingSame = proxySame.resetAsync();
        proxySame.stop();
        backendSame.startReply = '{"addr":"127.0.0.1:61234"}';
        proxySame.start(relay: 'tunn.sh', keyPem: 'K');

        gateSame.complete('{"ok":true,"addr":"127.0.0.1:61234"}');
        await pendingSame;
        expect(proxySame.isRunning, isTrue);
        expect(proxySame.endpoint?.addr, '127.0.0.1:61234');
        expect(backendSame.stoppedAddrs, ['127.0.0.1:54321']);
      },
    );

    test(
      'overlapping resetAsync calls on the same live proxy never stop the backend',
      () async {
        final backend = FakeSocksBackend(startReply: _endpointReply);
        final gates = [Completer<String>(), Completer<String>()];
        var nextGate = 0;
        final proxy = TunnSocksProxy(
          backend,
          resetInvoker: (_) => gates[nextGate++].future,
        )..start(relay: 'tunn.sh', keyPem: 'K');

        final first = proxy.resetAsync();
        final second = proxy.resetAsync();

        gates[0].complete('{"ok":true,"addr":"127.0.0.1:61234"}');
        await first;
        expect(proxy.isRunning, isTrue);
        expect(proxy.endpoint?.addr, '127.0.0.1:61234');
        expect(backend.stoppedAddrs, isEmpty);

        gates[1].complete('{"ok":true,"addr":"127.0.0.1:61235"}');
        await second;
        expect(proxy.isRunning, isTrue);
        expect(proxy.endpoint?.addr, '127.0.0.1:61234');
        expect(backend.stoppedAddrs, isEmpty);
      },
    );

    test(
      'resetAsync falls back to backend.reset for non-FFI backends',
      () async {
        final backend = FakeSocksBackend(
          startReply: _endpointReply,
          resetReply: '{"ok":true,"addr":"127.0.0.1:60123"}',
        );
        final proxy = TunnSocksProxy(backend)
          ..start(relay: 'tunn.sh', keyPem: 'K');

        final updated = await proxy.resetAsync();
        expect(backend.resets, ['127.0.0.1:54321']);
        expect(updated.addr, '127.0.0.1:60123');
        expect(proxy.endpoint!.addr, '127.0.0.1:60123');
      },
    );

    test('resetAsync refuses while stopped', () async {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend);

      await expectLater(proxy.resetAsync(), throwsA(isA<AppFailure>()));
    });

    test(
      'resumeAsync preserves same address and updates endpoint on rebind',
      () async {
        final backend = FakeSocksBackend(
          startReply: _endpointReply,
          resumeReply: '{"ok":true,"addr":"127.0.0.1:54321"}',
        );
        final proxy = TunnSocksProxy(backend)
          ..start(relay: 'tunn.sh', keyPem: 'K');

        final same = await proxy.resumeAsync();
        expect(same.addr, '127.0.0.1:54321');
        expect(proxy.endpoint?.addr, '127.0.0.1:54321');
        expect(backend.resumes, ['127.0.0.1:54321']);
        expect(backend.resets, isEmpty);

        backend.resumeReply = '{"ok":true,"addr":"127.0.0.1:61234"}';
        final rebound = await proxy.resumeAsync();
        expect(rebound.addr, '127.0.0.1:61234');
        expect(proxy.endpoint?.addr, '127.0.0.1:61234');
        expect(backend.resumes, ['127.0.0.1:54321', '127.0.0.1:54321']);
      },
    );

    test(
      'resumeAsync refuses while stopped and stops orphaned rebind after stop',
      () async {
        final backend = FakeSocksBackend(startReply: _endpointReply);
        final gate = Completer<String>();
        final proxy = TunnSocksProxy(
          backend,
          resumeInvoker: (_) => gate.future,
        );

        await expectLater(proxy.resumeAsync(), throwsA(isA<AppFailure>()));

        proxy.start(relay: 'tunn.sh', keyPem: 'K');
        final pending = proxy.resumeAsync();
        proxy.stop();
        gate.complete('{"ok":true,"addr":"127.0.0.1:61235"}');

        await pending;
        expect(proxy.isRunning, isFalse);
        expect(backend.stoppedAddrs, ['127.0.0.1:54321', '127.0.0.1:61235']);
      },
    );

    test(
      'TunnSocksLibrary.resume uses tunn_socks_resume when present and falls back to reset when absent',
      () {
        var resetCalls = 0;
        var resumeCalls = 0;
        Pointer<Utf8> unusedStart(
          Pointer<Utf8> a,
          Pointer<Utf8> b,
          Pointer<Utf8> c,
          Pointer<Utf8> d,
        ) => '{"addr":"127.0.0.1:54321"}'.toNativeUtf8();
        Pointer<Utf8> unusedAck(Pointer<Utf8> a, Pointer<Utf8> b) =>
            '{"ok":true}'.toNativeUtf8();
        void unusedStop(Pointer<Utf8> a) {}
        void free(Pointer<Utf8> p) => malloc.free(p);

        final withResume = TunnSocksLibrary.fromFunctions(
          start: unusedStart,
          updateNodes: unusedAck,
          setRewriteHosts: unusedAck,
          setExit: unusedAck,
          setExitRoute: unusedAck,
          reset: (addr) {
            resetCalls += 1;
            return '{"ok":true,"addr":"127.0.0.1:60001"}'.toNativeUtf8();
          },
          resume: (addr) {
            resumeCalls += 1;
            return '{"ok":true,"addr":"127.0.0.1:54321"}'.toNativeUtf8();
          },
          stop: unusedStop,
          free: free,
        );

        expect(
          withResume.resume('127.0.0.1:54321'),
          '{"ok":true,"addr":"127.0.0.1:54321"}',
        );
        expect(resumeCalls, 1);
        expect(resetCalls, 0);

        final withoutResume = TunnSocksLibrary.fromFunctions(
          start: unusedStart,
          updateNodes: unusedAck,
          setRewriteHosts: unusedAck,
          setExit: unusedAck,
          setExitRoute: unusedAck,
          reset: (addr) {
            resetCalls += 1;
            return '{"ok":true,"addr":"127.0.0.1:60002"}'.toNativeUtf8();
          },
          resume: null,
          stop: unusedStop,
          free: free,
        );

        expect(
          withoutResume.resume('127.0.0.1:54321'),
          '{"ok":true,"addr":"127.0.0.1:60002"}',
        );
        expect(resetCalls, 1);
      },
    );

    test('stop is idempotent and a no-op before start', () {
      final backend = FakeSocksBackend(startReply: _endpointReply);
      final proxy = TunnSocksProxy(backend);

      proxy.stop();
      expect(backend.stoppedAddrs, isEmpty);

      proxy.start(relay: 'tunn.sh', keyPem: 'K');
      proxy.stop();
      expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
      expect(proxy.isRunning, isFalse);

      proxy.stop();
      expect(backend.stoppedAddrs, ['127.0.0.1:54321']);
    });
  });

  group('TunnSocksLibrary via TunnNativeLibrary.tryLoad', () {
    test(
      'iOS resolves the engine from the process image and degrades to null',
      () {
        var consulted = false;
        final native = TunnNativeLibrary.tryLoad(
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
        expect(native?.socks, isNull);
      },
    );

    test('iOS degrades to null when the process lookup throws', () {
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        environment: const {},
        processLibrary: () => throw StateError('no process image'),
      );
      expect(native?.socks, isNull);
    });

    test('a non-iOS host does not consult the process image', () {
      var consulted = false;
      TunnNativeLibrary.tryLoad(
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
