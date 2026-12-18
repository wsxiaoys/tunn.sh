import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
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
      'selectExitNode transitions connecting -> resolved status and rolls back to off on error',
      () async {
        final backend = FakeSocksBackend();
        final completers = <Completer<String>>[
          Completer<String>(),
          Completer<String>(),
          Completer<String>(),
        ];
        var callCount = 0;

        final proxy = TunnSocksProxy(
          backend,
          setExitInvoker: (addr, node) {
            final idx = callCount;
            callCount += 1;
            return completers[idx].future;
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

        // Failing from Off rolls back to (null, off) and returns error.
        final offFailFuture = workspace.selectExitNode('bad-initial');
        expect(workspace.exitNodeName, 'bad-initial');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);
        completers[0].complete('{"error":"exit: dial failed"}');
        expect(await offFailFuture, 'exit: dial failed');
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);

        // Selecting tokyo-vps: immediately enters connecting, then resolves.
        final okFuture = workspace.selectExitNode('tokyo-vps');
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);

        completers[1].complete(
          '{"ok":true,"node":"tokyo-vps","status":"direct"}',
        );
        expect(await okFuture, isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.direct);

        // Failing from an active node rolls back to (null, off) matching Go's
        // cleared state (never restoring the closed previous node).
        final activeFailFuture = workspace.selectExitNode('bad-node');
        expect(workspace.exitNodeName, 'bad-node');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);

        completers[2].complete('{"error":"exit: UDP blocked"}');
        final err = await activeFailFuture;
        expect(err, 'exit: UDP blocked');
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
      },
    );

    test(
      'racing selectExitNode calls: superseded failure returns null and second failure rolls back to off',
      () async {
        final backend = FakeSocksBackend();
        final completers = <String, Completer<String>>{
          'tokyo-vps': Completer<String>(),
          'frankfurt-01': Completer<String>(),
          'sydney-01': Completer<String>(),
          'london-01': Completer<String>(),
        };
        final proxy = TunnSocksProxy(
          backend,
          setExitInvoker: (addr, node) => completers[node]!.future,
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

        // Case A: first fails after second succeeds -> superseded failure
        // returns null (no stale error toast) and keeps second node active.
        final f1 = workspace.selectExitNode('tokyo-vps');
        final f2 = workspace.selectExitNode('frankfurt-01');

        completers['frankfurt-01']!.complete(
          '{"ok":true,"node":"frankfurt-01","status":"direct-wan"}',
        );
        expect(await f2, isNull);
        expect(workspace.exitNodeName, 'frankfurt-01');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);

        completers['tokyo-vps']!.complete('{"error":"timed out"}');
        expect(await f1, isNull);
        expect(workspace.exitNodeName, 'frankfurt-01');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);

        // Case B: two racing calls where the second fails -> rolls back cleanly
        // to (null, off) and never strands UI in connecting.
        final f3 = workspace.selectExitNode('sydney-01');
        final f4 = workspace.selectExitNode('london-01');

        completers['london-01']!.complete('{"error":"exit: UDP blocked"}');
        expect(await f4, 'exit: UDP blocked');
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);

        completers['sydney-01']!.complete(
          '{"ok":true,"node":"sydney-01","status":"direct"}',
        );
        expect(await f3, isNull);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
      },
    );

    test(
      'ensureProxy called while selectExitNode is already connecting does not fire duplicate setExitAsync',
      () async {
        final backend = FakeSocksBackend();
        final completer = Completer<String>();
        var setExitCalls = 0;
        final proxy = TunnSocksProxy(
          backend,
          setExitInvoker: (addr, node) {
            setExitCalls += 1;
            return completer.future;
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

        // Start dialing an exit node -> status is connecting.
        final pending = workspace.selectExitNode('tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.connecting);
        expect(setExitCalls, 1);

        // Calling ensureProxy() while selectExitNode is in flight must NOT
        // issue a second setExitAsync call.
        await workspace.ensureProxy();
        expect(setExitCalls, 1);

        completer.complete(
          '{"ok":true,"node":"tokyo-vps","status":"direct-wan"}',
        );
        expect(await pending, isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        expect(workspace.exitStatus, BrowserExitStatus.directWan);
      },
    );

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

    test(
      'updateNodes clears selected exit node when its pinned host key rotates or empties',
      () async {
        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);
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

        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            online: true,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA1',
          ),
        ]);
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Same hostKey -> kept.
        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            online: true,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA1',
          ),
        ]);
        expect(workspace.exitNodeName, 'tokyo-vps');

        // Host key rotated -> cleared.
        workspace.updateNodes(const [
          RoomNode(
            name: 'tokyo-vps',
            online: true,
            relay: true,
            hostKey: 'ssh-ed25519 AAAA2',
          ),
        ]);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);

        // Re-select with new key, then empty host key -> cleared.
        expect(await workspace.selectExitNode('tokyo-vps'), isNull);
        expect(workspace.exitNodeName, 'tokyo-vps');
        workspace.updateNodes(const [
          RoomNode(name: 'tokyo-vps', online: true, relay: true, hostKey: ''),
        ]);
        expect(workspace.exitNodeName, isNull);
        expect(workspace.exitStatus, BrowserExitStatus.off);
      },
    );

    test(
      'setExitRoute persists, syncs to running proxy, and hydrates on loadPersisted + ensureProxy',
      () async {
        final kv = MemoryKvStore();
        final storage = BrowserStorageRepository(kv);
        await storage.saveExitRoute('bypass:86');

        final backend = FakeSocksBackend();
        final proxy = TunnSocksProxy(backend);

        final workspace = BrowserWorkspaceController(
          startProxy: () async =>
              proxy.start(relay: 'tunn.sh', user: 'tunn', keyPem: 'k'),
          socksProxy: proxy,
          storage: storage,
        );
        addTearDown(workspace.dispose);

        await workspace.loadPersisted();
        expect(workspace.exitRoute, 'bypass:86');
        expect(backend.exitRouteCalls, isEmpty);

        // Starting proxy pushes persisted non-empty exitRoute automatically.
        await workspace.ensureProxy();
        expect(backend.exitRouteCalls, [
          {'addr': backend.addr, 'route': 'bypass:86'},
        ]);

        // Changing route pushes immediately and persists.
        workspace.setExitRoute('only:86');
        expect(workspace.exitRoute, 'only:86');
        expect(backend.exitRouteCalls.last, {
          'addr': backend.addr,
          'route': 'only:86',
        });
        expect(await storage.loadExitRoute(), 'only:86');

        // Clearing via "all" normalizes to "" and deletes stored key.
        workspace.setExitRoute('all');
        expect(workspace.exitRoute, '');
        expect(backend.exitRouteCalls.last, {
          'addr': backend.addr,
          'route': '',
        });
        expect(await kv.read(BrowserStorageRepository.exitRouteKey), isNull);
      },
    );
  });
}
