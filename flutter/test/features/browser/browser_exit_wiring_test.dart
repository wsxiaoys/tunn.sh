import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/core_doubles.dart';

void main() {
  group('TunnSocksProxy.setExitAsync', () {
    test('parses status on success and throws AppFailure on error', () async {
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);

      // Calling before start throws AppFailure.
      await expectLater(
        proxy.setExitAsync('tokyo-vps'),
        throwsA(isA<AppFailure>()),
      );

      proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k');

      backend.setExitReply =
          '{"ok":true,"node":"tokyo-vps","status":"direct-wan"}';
      expect(await proxy.setExitAsync('tokyo-vps'), 'direct-wan');
      expect(backend.exitCalls.last, {
        'addr': backend.addr,
        'node': 'tokyo-vps',
      });

      backend.setExitReply = '{"ok":true,"node":"","status":"idle"}';
      expect(await proxy.setExitAsync(''), 'idle');

      backend.setExitReply = '{"error":"exit: UDP blocked"}';
      await expectLater(
        proxy.setExitAsync('blocked'),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.cause,
            'cause',
            'exit: UDP blocked',
          ),
        ),
      );
    });

    test('uses injectable setExitInvoker when provided', () async {
      final backend = FakeSocksBackend();
      final calls = <(String, String)>[];
      final proxy = TunnSocksProxy(
        backend,
        setExitInvoker: (addr, node) async {
          calls.add((addr, node));
          return '{"ok":true,"node":"$node","status":"direct"}';
        },
      );
      proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k');

      expect(await proxy.setExitAsync('frankfurt-01'), 'direct');
      expect(calls, [(backend.addr, 'frankfurt-01')]);
      expect(backend.exitCalls, isEmpty);
    });
  });

  group('BrowserWorkspaceController exit wiring with TunnSocksProxy', () {
    test(
      'selectExitNode transitions connecting -> resolved status and reverts on error',
      () async {
        final backend = FakeSocksBackend();
        final firstCompleter = Completer<String>();
        final secondCompleter = Completer<String>();
        var callCount = 0;

        final proxy = TunnSocksProxy(
          backend,
          setExitInvoker: (addr, node) {
            callCount += 1;
            if (callCount == 1) {
              return firstCompleter.future;
            }
            return secondCompleter.future;
          },
        );
        final endpoint = proxy.start(
          relay: 'tunn.sh',
          user: 'tunn',
          keyPem: 'k',
        );

        final workspace = BrowserWorkspaceController(
          startProxy: () async => endpoint,
          socksProxy: proxy,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();

        // Start selecting tokyo-vps: immediately enters connecting state.
        final firstFuture = workspace.selectExitNode('tokyo-vps');
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);

        firstCompleter.complete(
          '{"ok":true,"node":"tokyo-vps","status":"direct"}',
        );
        expect(await firstFuture, isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.direct);

        // Switching to a failing node reverts back to tokyo-vps / direct.
        final secondFuture = workspace.selectExitNode('bad-node');
        expect(workspace.exitNodeName, 'bad-node');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);

        secondCompleter.complete('{"error":"exit: UDP blocked"}');
        final err = await secondFuture;
        expect(err, 'exit: UDP blocked');
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.direct);
      },
    );

    test('ignores stale out-of-order setExitAsync completions', () async {
      final backend = FakeSocksBackend();
      final completers = <String, Completer<String>>{
        'tokyo-vps': Completer<String>(),
        'frankfurt-01': Completer<String>(),
      };
      final proxy = TunnSocksProxy(
        backend,
        setExitInvoker: (addr, node) => completers[node]!.future,
      );
      final endpoint = proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k');

      final workspace = BrowserWorkspaceController(
        startProxy: () async => endpoint,
        socksProxy: proxy,
      );
      addTearDown(workspace.dispose);
      await workspace.ensureProxy();

      final f1 = workspace.selectExitNode('tokyo-vps');
      final f2 = workspace.selectExitNode('frankfurt-01');

      // Second completes first.
      completers['frankfurt-01']!.complete(
        '{"ok":true,"node":"frankfurt-01","status":"direct-wan"}',
      );
      expect(await f2, isNull);
      expect(workspace.exitNodeName, 'frankfurt-01');
      expect(workspace.exitStatus, BrowserExitStatus.directWan);

      // Stale first completion arrives late and must be ignored.
      completers['tokyo-vps']!.complete('{"error":"timed out"}');
      await f1;
      expect(workspace.exitNodeName, 'frankfurt-01');
      expect(workspace.exitStatus, BrowserExitStatus.directWan);
    });

    test('ensureProxy applies pre-selected exit node once started', () async {
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);

      final workspace = BrowserWorkspaceController(
        startProxy: () async =>
            proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k'),
        socksProxy: proxy,
      );
      addTearDown(workspace.dispose);

      // Select before proxy starts -> stays connecting, no FFI call yet.
      expect(await workspace.selectExitNode('tokyo-vps'), isNull);
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.connecting);
      expect(backend.exitCalls, isEmpty);

      // Starting proxy automatically pushes the selected exit node.
      await workspace.ensureProxy();
      expect(backend.exitCalls, [
        {'addr': backend.addr, 'node': 'tokyo-vps'},
      ]);
      expect(workspace.exitNodeName, 'tokyo-vps');
      expect(workspace.exitStatus, BrowserExitStatus.directWan);
    });

    test('updateNodes clears selected exit node when removed from room', () async {
      final backend = FakeSocksBackend();
      final proxy = TunnSocksProxy(backend);
      final endpoint = proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k');

      final workspace = BrowserWorkspaceController(
        startProxy: () async => endpoint,
        socksProxy: proxy,
      );
      addTearDown(workspace.dispose);
      await workspace.ensureProxy();

      workspace.updateNodes(const [
        RoomNode(name: 'tokyo-vps', online: true, relay: true),
        RoomNode(name: 'frankfurt-01', online: true, relay: true),
      ]);
      expect(await workspace.selectExitNode('tokyo-vps'), isNull);
      expect(workspace.exitNodeName, 'tokyo-vps');

      // Node still present (case-insensitive) -> kept.
      workspace.updateNodes(const [
        RoomNode(name: 'TOKYO-VPS', online: true, relay: true),
      ]);
      expect(workspace.exitNodeName, 'tokyo-vps');

      // Node removed -> cleared back to off.
      workspace.updateNodes(const [
        RoomNode(name: 'frankfurt-01', online: true, relay: true),
      ]);
      expect(workspace.exitNodeName, isNull);
      expect(workspace.exitStatus, BrowserExitStatus.off);
    });
  });
}
