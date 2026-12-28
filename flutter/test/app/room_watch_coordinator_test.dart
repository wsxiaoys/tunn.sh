import 'dart:async';
import 'dart:convert';
import 'dart:isolate';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';

void main() {
  Future<RoomController> readyRoomController() async {
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(
          room: 'room-1',
          self: 'phone',
          nodes: [RoomNode(name: 'mac', status: NodeStatus.online)],
        ),
      ),
    );
    await controller.init();
    return controller;
  }

  group('RoomWatchCoordinator', () {
    test('starts once for same target and applies watched snapshots', () async {
      final roomController = await readyRoomController();
      addTearDown(roomController.dispose);
      final source = FakeRoomWatchSource();
      var allowed = true;

      final coordinator = RoomWatchCoordinator(
        roomController: roomController,
        canWatch: () => allowed,
        source: source,
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      coordinator.sync();
      expect(source.handles, hasLength(1));
      expect(coordinator.isWatching, isTrue);

      source.handles.first.controller.add(
        jsonEncode({
          'room': 'room-1',
          'self': 'phone',
          'nodes': [
            {'name': 'mac', 'status': 'online'},
            {'name': 'linux', 'status': 'online'},
          ],
        }),
      );
      await Future<void>.delayed(Duration.zero);

      expect(roomController.room?.nodes.map((n) => n.name), ['mac', 'linux']);

      allowed = false;
      coordinator.sync();
      expect(coordinator.isWatching, isFalse);
      expect(source.handles.first.stopped, isTrue);
    });

    test('reconnects with backoff on stream end and resets on valid line', () {
      fakeAsync((async) {
        late RoomController roomController;
        unawaited(readyRoomController().then((c) => roomController = c));
        async.flushMicrotasks();
        addTearDown(roomController.dispose);
        final source = FakeRoomWatchSource();

        final coordinator = RoomWatchCoordinator(
          roomController: roomController,
          canWatch: () => true,
          source: source,
          baseDelay: const Duration(milliseconds: 20),
          maxDelay: const Duration(milliseconds: 60),
        );
        addTearDown(coordinator.dispose);

        coordinator.sync();
        expect(source.handles, hasLength(1));

        unawaited(source.handles.first.controller.close());
        async.flushMicrotasks();
        expect(coordinator.isWatching, isFalse);
        expect(coordinator.isReconnectPending, isTrue);

        coordinator.sync(allowBypassBackoff: false);
        expect(source.handles, hasLength(1));

        async.elapse(const Duration(milliseconds: 20));
        expect(source.handles, hasLength(2));
        expect(coordinator.isWatching, isTrue);

        unawaited(source.handles[1].controller.close());
        async.flushMicrotasks();
        expect(coordinator.isReconnectPending, isTrue);

        coordinator.sync();
        expect(source.handles, hasLength(3));
        expect(coordinator.isWatching, isTrue);
      });
    });

    test('restarts watch on relayHostKey change and explicit restart()', () async {
      final roomController = await readyRoomController();
      addTearDown(roomController.dispose);
      final source = FakeRoomWatchSource();

      final coordinator = RoomWatchCoordinator(
        roomController: roomController,
        canWatch: () => true,
        source: source,
        relayHostKey: 'ssh-ed25519 AAAA1',
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      expect(source.relayHostKeys, ['ssh-ed25519 AAAA1']);

      coordinator.update(
        roomController: roomController,
        source: source,
        relayHostKey: 'ssh-ed25519 AAAA2',
      );
      coordinator.sync();
      expect(source.handles, hasLength(2));
      expect(source.handles.first.stopped, isTrue);
      expect(source.relayHostKeys, ['ssh-ed25519 AAAA1', 'ssh-ed25519 AAAA2']);

      // sync() is a no-op for the same target; restart() forces a fresh handle.
      coordinator.sync();
      expect(source.handles, hasLength(2));

      coordinator.restart();
      expect(source.handles, hasLength(3));
      expect(source.handles[1].stopped, isTrue);
      expect(source.handles.last.stopped, isFalse);
      expect(coordinator.isWatching, isTrue);
    });
  });

  group('NativeRoomWatch', () {
    const identity = RoomIdentity(
      privateKeyPem: 'pem',
      publicKeyOpenSsh: 'ssh-ed25519 AAAA',
      fingerprintSha256: 'SHA256:abc',
    );

    test('calls roomWatchStart and idempotent roomWatchStop', () {
      final backend = FakeTunnDialBackend(
        '{}',
        roomWatchStartReply: '{"id":"w7"}',
      );
      final handle = NativeRoomWatch(backend).start(
        relay: const RelayConfig(),
        identity: identity,
      );
      expect(backend.roomWatchStarts, hasLength(1));

      handle
        ..stop()
        ..stop();
      expect(backend.roomWatchStops, ['w7']);
    });

    test('handles error start reply cleanly without leaking', () async {
      final backend = FakeTunnDialBackend(
        '{}',
        roomWatchStartReply: '{"error":"bad key"}',
      );
      final handle = NativeRoomWatch(backend).start(
        relay: const RelayConfig(),
        identity: identity,
      );
      expect(await handle.lines.toList(), isEmpty);
      handle.stop();
      expect(backend.roomWatchStops, isEmpty);
    });

    test(
      'closes ReceivePort and lines stream on terminal error notice',
      () async {
        final backend = FakeTunnDialBackend(
          '{}',
          roomWatchStartReply: '{"id":"w9"}',
        );
        late ReceivePort port;
        final handle = NativeRoomWatch(
          backend,
          createReceivePort: () => port = ReceivePort(),
        ).start(relay: const RelayConfig(), identity: identity);
        final collected = handle.lines.toList();

        port.sendPort.send('{"room":"ab12","self":"meng","nodes":[]}');
        port.sendPort.send('{"error":"EOF"}');

        expect(await collected, [
          '{"room":"ab12","self":"meng","nodes":[]}',
          '{"error":"EOF"}',
        ]);
        handle.stop();
        expect(backend.roomWatchStops, isEmpty);
      },
    );
  });
}
