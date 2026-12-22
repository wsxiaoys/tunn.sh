import 'dart:async';
import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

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

      // Close first stream -> reconnect scheduled after ~20ms.
      unawaited(source.handles.first.controller.close());
      async.flushMicrotasks();
      expect(coordinator.isWatching, isFalse);
      expect(coordinator.isReconnectPending, isTrue);

      // Non-bypassing sync keeps waiting on the backoff timer.
      coordinator.sync(allowBypassBackoff: false);
      expect(source.handles, hasLength(1));

      async.elapse(const Duration(milliseconds: 20));
      expect(source.handles, hasLength(2));
      expect(coordinator.isWatching, isTrue);

      // Close second stream -> bypass backoff reconnects immediately.
      unawaited(source.handles[1].controller.close());
      async.flushMicrotasks();
      expect(coordinator.isReconnectPending, isTrue);

      coordinator.sync();
      expect(source.handles, hasLength(3));
      expect(coordinator.isWatching, isTrue);
    });
  });

  test('restarts watch when relayHostKey changes', () async {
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
    expect(source.handles, hasLength(1));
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
  });

  test('restart tears down active watch and starts a fresh handle for the same target', () async {
    final roomController = await readyRoomController();
    addTearDown(roomController.dispose);
    final source = FakeRoomWatchSource();

    final coordinator = RoomWatchCoordinator(
      roomController: roomController,
      canWatch: () => true,
      source: source,
    );
    addTearDown(coordinator.dispose);

    coordinator.sync();
    expect(source.handles, hasLength(1));
    expect(source.handles.first.stopped, isFalse);

    // sync() alone is a no-op for the same target, whereas restart() forces
    // teardown and re-subscription (used on foreground network roam).
    coordinator.sync();
    expect(source.handles, hasLength(1));

    coordinator.restart();
    expect(source.handles, hasLength(2));
    expect(source.handles.first.stopped, isTrue);
    expect(source.handles.last.stopped, isFalse);
    expect(coordinator.isWatching, isTrue);
  });

  test('onError tears down the failed handle and schedules reconnect', () {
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
      final failed = source.handles.first;

      failed.controller.addError(StateError('watch stream failed'));
      async.flushMicrotasks();

      expect(coordinator.isWatching, isFalse);
      expect(coordinator.isReconnectPending, isTrue);
      expect(failed.stopped, isTrue);

      async.elapse(const Duration(milliseconds: 20));
      expect(source.handles, hasLength(2));
      expect(coordinator.isWatching, isTrue);
    });
  });

  test('stale watch restarts the stream and notifies onStaleWatch', () {
    fakeAsync((async) {
      late RoomController roomController;
      unawaited(readyRoomController().then((c) => roomController = c));
      async.flushMicrotasks();
      addTearDown(roomController.dispose);
      final source = FakeRoomWatchSource();
      var now = DateTime(2026, 1, 1, 12);
      var staleCallbacks = 0;

      final coordinator = RoomWatchCoordinator(
        roomController: roomController,
        canWatch: () => true,
        source: source,
        now: () => now,
        staleTimeout: const Duration(seconds: 90),
        onStaleWatch: () async {
          staleCallbacks += 1;
        },
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      expect(source.handles, hasLength(1));

      // 60s of silence is still healthy.
      now = now.add(const Duration(seconds: 60));
      async.elapse(const Duration(seconds: 30));
      expect(source.handles, hasLength(1));
      expect(staleCallbacks, 0);

      // 120s of silence crosses staleTimeout: restart and notify.
      now = now.add(const Duration(seconds: 60));
      async.elapse(const Duration(seconds: 30));
      expect(source.handles, hasLength(2));
      expect(source.handles.first.stopped, isTrue);
      expect(source.handles.last.stopped, isFalse);
      expect(staleCallbacks, 1);
      expect(coordinator.isWatching, isTrue);
    });
  });

  test('watch lines reset staleness so a healthy stream is not restarted', () {
    fakeAsync((async) {
      late RoomController roomController;
      unawaited(readyRoomController().then((c) => roomController = c));
      async.flushMicrotasks();
      addTearDown(roomController.dispose);
      final source = FakeRoomWatchSource();
      var now = DateTime(2026, 1, 1, 12);
      var staleCallbacks = 0;

      final coordinator = RoomWatchCoordinator(
        roomController: roomController,
        canWatch: () => true,
        source: source,
        now: () => now,
        staleTimeout: const Duration(seconds: 90),
        onStaleWatch: () async {
          staleCallbacks += 1;
        },
      );
      addTearDown(coordinator.dispose);

      coordinator.sync();
      expect(source.handles, hasLength(1));

      now = now.add(const Duration(seconds: 60));
      async.elapse(const Duration(seconds: 30));
      source.handles.first.controller.add(
        jsonEncode({
          'room': 'room-1',
          'self': 'phone',
          'nodes': [
            {'name': 'mac', 'online': true},
          ],
        }),
      );
      async.flushMicrotasks();

      // 120s since the watch started, but only 60s since the last line.
      now = now.add(const Duration(seconds: 60));
      async.elapse(const Duration(seconds: 30));
      expect(source.handles, hasLength(1));
      expect(source.handles.first.stopped, isFalse);
      expect(staleCallbacks, 0);
      expect(coordinator.isWatching, isTrue);
    });
  });
}
