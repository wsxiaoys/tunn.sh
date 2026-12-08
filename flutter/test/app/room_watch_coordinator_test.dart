import 'dart:async';
import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/room_watch_coordinator.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../support/test_doubles.dart';

class _FakeWatchHandle implements RoomWatchHandle {
  final StreamController<String> controller = StreamController<String>();
  bool stopped = false;

  @override
  Stream<String> get lines => controller.stream;

  @override
  void stop() {
    stopped = true;
    if (!controller.isClosed) {
      unawaited(controller.close());
    }
  }
}

class _FakeWatchSource implements RoomWatchSource {
  final List<_FakeWatchHandle> handles = <_FakeWatchHandle>[];
  final List<String> relayHostKeys = <String>[];

  @override
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  }) {
    relayHostKeys.add(relayHostKey);
    final handle = _FakeWatchHandle();
    handles.add(handle);
    return handle;
  }
}

void main() {
  Future<RoomController> readyRoomController() async {
    final controller = RoomController(
      InMemoryRoomRepository(paired: true),
      FakeRoomClient(
        info: const RoomInfo(
          room: 'room-1',
          self: 'phone',
          nodes: [RoomNode(name: 'mac', online: true)],
        ),
      ),
    );
    await controller.init();
    return controller;
  }

  test('starts once for same target and applies watched snapshots', () async {
    final roomController = await readyRoomController();
    addTearDown(roomController.dispose);
    final source = _FakeWatchSource();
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
          {'name': 'mac', 'online': true},
          {'name': 'linux', 'online': true},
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

  test('reconnects with backoff on stream end and resets on valid line', () async {
    final roomController = await readyRoomController();
    addTearDown(roomController.dispose);
    final source = _FakeWatchSource();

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
    await source.handles.first.controller.close();
    await Future<void>.delayed(Duration.zero);
    expect(coordinator.isWatching, isFalse);
    expect(coordinator.isReconnectPending, isTrue);

    // Non-bypassing sync keeps waiting on the backoff timer.
    coordinator.sync(allowBypassBackoff: false);
    expect(source.handles, hasLength(1));

    await Future<void>.delayed(const Duration(milliseconds: 35));
    expect(source.handles, hasLength(2));
    expect(coordinator.isWatching, isTrue);

    // Close second stream -> bypass backoff reconnects immediately.
    await source.handles[1].controller.close();
    await Future<void>.delayed(Duration.zero);
    expect(coordinator.isReconnectPending, isTrue);

    coordinator.sync();
    expect(source.handles, hasLength(3));
    expect(coordinator.isWatching, isTrue);
  });

  test('restarts watch when relayHostKey changes', () async {
    final roomController = await readyRoomController();
    addTearDown(roomController.dispose);
    final source = _FakeWatchSource();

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
}
