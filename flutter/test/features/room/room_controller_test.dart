import 'dart:async';
import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/room_doubles.dart';

String _sealedWatchLine({
  required String roomId,
  required String self,
  required String nodeName,
  required RoomIdentity recipient,
  required List<Map<String, Object?>> agents,
}) {
  return jsonEncode({
    'room': roomId,
    'self': self,
    'nodes': [
      {
        'name': nodeName,
        'status': 'online',
        'host_key': 'ssh-ed25519 AAAA',
        'blob': fakeAgentsBlobJson(
          roomId: roomId,
          agents: agents,
          keyFingerprint: recipient.fingerprintSha256,
        ),
      },
    ],
  });
}

void main() {
  RoomController build(
    InMemoryRoomRepository repository,
    FakeRoomClient client,
  ) {
    return RoomController(
      repository,
      client,
      agentsDecoder: const FakeRoomAgentsDecoder(),
    );
  }

  test('a fresh install generates a key and shows onboarding', () async {
    final repository = InMemoryRoomRepository();
    final controller = build(repository, FakeRoomClient());

    await controller.init();

    expect(repository.createCount, 1);
    expect(controller.identity, isNotNull);
    expect(controller.identity!.publicKeyOpenSsh, startsWith('ssh-ed25519 '));
    expect(controller.status, RoomStatus.needsSetup);
    expect(controller.room, isNull);
  });

  test('an enrolled install opens the room on launch', () async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: const RoomInfo(
        room: 'ab12',
        self: 'meng',
        nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
      ),
    );
    final controller = build(repository, client);

    await controller.init();

    expect(controller.status, RoomStatus.ready);
    expect(controller.room!.room, 'ab12');
    expect(controller.room!.nodes.single.name, 'laptop');
    expect(client.fetchCount, 1);
  });

  test(
    'a reinstall with an existing Keychain identity auto-connects',
    () async {
      // Storage wiped (unset paired flag) but the Keychain identity survived.
      final repository = InMemoryRoomRepository();
      await repository.createIdentity();
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
        ),
      );
      final controller = build(repository, client);

      await controller.init();

      expect(controller.status, RoomStatus.ready);
      expect(await repository.loadPaired(), isTrue);
      expect(client.fetchCount, 1);
    },
  );

  test('an explicit disconnect keeps onboarding across a relaunch', () async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: const RoomInfo(room: 'ab12', self: 'meng', nodes: []),
    );
    final controller = build(repository, client);
    await controller.init();
    expect(controller.status, RoomStatus.ready);
    expect(client.fetchCount, 1);

    await controller.disconnect();

    expect(controller.status, RoomStatus.needsSetup);
    expect(controller.room, isNull);
    expect(await repository.loadPaired(), isFalse);

    // Relaunch: a fresh controller over the same repository must NOT probe the
    // relay, or it would silently reconnect straight back into the room.
    final relaunched = build(repository, client);
    await relaunched.init();

    expect(relaunched.status, RoomStatus.needsSetup);
    expect(relaunched.room, isNull);
    expect(client.fetchCount, 1);
  });

  test(
    'disconnect keeps the identity so the same key can be re-enrolled',
    () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient());
      await controller.init();
      final publicKey = controller.identity!.publicKeyOpenSsh;
      expect(repository.createCount, 1);

      await controller.disconnect();

      expect(controller.identity!.publicKeyOpenSsh, publicKey);
      expect(repository.createCount, 1);
    },
  );

  test('connecting after onboarding stores the paired flag', () async {
    final repository = InMemoryRoomRepository();
    final controller = build(repository, FakeRoomClient());

    await controller.init();
    expect(controller.status, RoomStatus.needsSetup);

    await controller.connect();

    expect(controller.status, RoomStatus.ready);
    expect(await repository.loadPaired(), isTrue);
  });

  test('a relay failure surfaces as an error state with the message', () async {
    final repository = InMemoryRoomRepository(paired: true);
    final controller = build(
      repository,
      FakeRoomClient(error: const AppFailure('not in a room')),
    );

    await controller.init();

    expect(controller.status, RoomStatus.error);
    expect(controller.errorMessage, contains('not in a room'));
  });

  test('setRelay persists the new address', () async {
    final repository = InMemoryRoomRepository();
    final controller = build(repository, FakeRoomClient());
    await controller.init();

    await controller.setRelay(
      const RelayConfig(host: 'relay.example.com', port: 2200),
    );

    expect(controller.relay.host, 'relay.example.com');
    expect((await repository.loadRelay()).port, 2200);
  });

  group('RoomTarget builders', () {
    test('hostFor addresses the node through the relay bastion', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient());
      await controller.init();

      final host = controller.hostFor(
        const RoomNode(name: 'gpu', status: NodeStatus.online),
      );

      expect(host.host, 'gpu.tunn');
      expect(host.port, 22);
      expect(host.username, isEmpty);
      expect(host.endpoint, 'gpu.tunn:22');
      expect(host.bastionHostId, roomRelayHostId);
      expect(host.privateKey, controller.identity!.privateKeyPem);
    });

    test('hostFor carries the shell the node advertised', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient());
      await controller.init();

      final host = controller.hostFor(
        const RoomNode(
          name: 'gpu',
          status: NodeStatus.online,
          shell: 'zellij attach -c tunn',
        ),
      );

      expect(host.shell, 'zellij attach -c tunn');
      expect(
        controller.hostFor(const RoomNode(name: 'gpu', status: NodeStatus.online)).shell,
        '',
      );
    });

    test('hostFor carries the platform the node advertised', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient());
      await controller.init();

      expect(
        controller
            .hostFor(
              const RoomNode(
                name: 'gpu',
                status: NodeStatus.online,
                platform: 'darwin/arm64',
              ),
            )
            .platform,
        'darwin/arm64',
      );
    });

    test('relayHost is recognised by the bastion resolver', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient());
      await controller.init();

      expect(controller.relayHost.id, roomRelayHostId);
      expect(controller.relayHost.host, 'tunn.sh');
      expect(controller.relayHost.username, isEmpty);
      expect(controller.relayHost.endpoint, 'tunn.sh:22');
      expect(controller.isRelayHost(roomRelayHostId), isTrue);
      expect(controller.isRelayHost('something-else'), isFalse);
    });
  });

  group('refreshSilently', () {
    test('updates the node list without flashing connecting/loading', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
        ),
      );
      final controller = build(repository, client);
      await controller.init();
      expect(controller.status, RoomStatus.ready);

      final observedStatuses = <RoomStatus>[];
      controller.addListener(() => observedStatuses.add(controller.status));

      client.info = const RoomInfo(
        room: 'ab12',
        self: 'meng',
        nodes: [
          RoomNode(name: 'gpu', status: NodeStatus.online),
          RoomNode(name: 'laptop', status: NodeStatus.offline),
        ],
      );

      await controller.refreshSilently();

      expect(controller.status, RoomStatus.ready);
      expect(controller.room!.nodes.map((node) => node.name), [
        'gpu',
        'laptop',
      ]);
      expect(client.fetchCount, 2);
      expect(observedStatuses, isNot(contains(RoomStatus.connecting)));
      expect(observedStatuses, isNot(contains(RoomStatus.loading)));
    });

    test('keeps the last good room when the refresh throws', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
        ),
      );
      final controller = build(repository, client);
      await controller.init();
      expect(controller.status, RoomStatus.ready);

      client.error = const AppFailure('relay unreachable');

      await controller.refreshSilently();

      expect(controller.status, RoomStatus.ready);
      expect(controller.room!.room, 'ab12');
      expect(controller.room!.nodes.single.name, 'laptop');
      expect(controller.errorMessage, isNull);
    });

    test('caches the refreshed room', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(info: _cachedRoom);
      final controller = build(repository, client);
      await controller.init();

      client.info = _freshRoom;
      await controller.refreshSilently();

      expect(repository.cachedRoom!.nodes.map((node) => node.name), [
        'gpu',
        'laptop',
      ]);
    });
  });

  group('stale-while-revalidate cold start', () {
    test(
      'shows the cached room while connecting, then the fresh one',
      () async {
        final repository = InMemoryRoomRepository(
          paired: true,
          cachedRoom: _cachedRoom,
        );
        await repository.createIdentity();
        final client = FakeRoomClient(info: _freshRoom)
          ..gate = Completer<void>();
        final controller = build(repository, client);

        final initDone = controller.init();
        await pumpEventQueue();

        // The relay fetch is still in flight: the cached room is on screen.
        expect(client.fetchCount, 1);
        expect(controller.status, RoomStatus.connecting);
        expect(controller.room, isNotNull);
        expect(controller.room!.nodes.single.name, 'laptop');

        client.gate!.complete();
        await initDone;

        expect(controller.status, RoomStatus.ready);
        expect(controller.room!.nodes.map((node) => node.name), [
          'gpu',
          'laptop',
        ]);
        expect(controller.errorMessage, isNull);
        expect(repository.cachedRoom!.nodes.map((node) => node.name), [
          'gpu',
          'laptop',
        ]);
      },
    );

    test(
      'keeps the cached room and reports the error when the fetch fails',
      () async {
        final repository = InMemoryRoomRepository(
          paired: true,
          cachedRoom: _cachedRoom,
        );
        await repository.createIdentity();
        final client = FakeRoomClient(
          error: const AppFailure('relay unreachable'),
        );
        final controller = build(repository, client);

        await controller.init();

        expect(controller.status, RoomStatus.error);
        expect(controller.room, isNotNull);
        expect(controller.room!.nodes.single.name, 'laptop');
        expect(controller.errorMessage, contains('relay unreachable'));
        // A failed refresh does not throw away the last-known room.
        expect(repository.cachedRoom, isNotNull);
      },
    );

    test(
      'a successful connect persists the room for the next launch',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final controller = build(repository, FakeRoomClient(info: _cachedRoom));

        await controller.init();

        expect(repository.cachedRoom!.room, 'ab12');
      },
    );

    test('an explicit disconnect never reads the cache on relaunch', () async {
      final repository = InMemoryRoomRepository(
        paired: false,
        cachedRoom: _cachedRoom,
      );
      await repository.createIdentity();
      final controller = build(repository, FakeRoomClient());

      await controller.init();

      expect(controller.status, RoomStatus.needsSetup);
      expect(controller.room, isNull);
    });

    test('disconnect clears the cached room', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient(info: _cachedRoom));
      await controller.init();
      expect(repository.cachedRoom, isNotNull);

      await controller.disconnect();

      expect(repository.cachedRoom, isNull);
      expect(controller.room, isNull);
    });

    test('regenerateIdentity clears the cached room', () async {
      final repository = InMemoryRoomRepository(paired: true);
      final controller = build(repository, FakeRoomClient(info: _cachedRoom));
      await controller.init();
      expect(repository.cachedRoom, isNotNull);

      await controller.regenerateIdentity();

      expect(repository.cachedRoom, isNull);
      expect(controller.room, isNull);
      expect(controller.status, RoomStatus.needsSetup);
    });

    test('a refused reinstall probe falls back to onboarding and clears the '
        'cache', () async {
      // Paired flag unset (storage wiped) but a stale cache somehow survived.
      final repository = InMemoryRoomRepository(cachedRoom: _cachedRoom);
      await repository.createIdentity();
      final client = FakeRoomClient(
        error: const AppFailure('permission denied'),
      );
      final controller = build(repository, client);

      await controller.init();

      expect(controller.status, RoomStatus.needsSetup);
      expect(controller.room, isNull);
      expect(repository.cachedRoom, isNull);
    });
  });

  group('applyWatchedLine / applyWatchedRoom', () {
    test(
      'applies a valid watch snapshot without writing the local cache',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final controller = build(repository, FakeRoomClient(info: _cachedRoom));
        await controller.init();
        expect(repository.cachedRoom!.nodes.single.name, 'laptop');

        final watchLine = _sealedWatchLine(
          roomId: 'ab12',
          self: 'meng',
          nodeName: 'gpu',
          recipient: controller.identity!,
          agents: const [
            {
              'tab': 'p1',
              'title': 'claude',
              'state': 'blocked',
              'kind': 'permission',
            },
          ],
        );
        controller.applyWatchedLine(watchLine);

        expect(controller.status, RoomStatus.ready);
        expect(controller.errorMessage, isNull);
        expect(controller.room!.nodes.single.name, 'gpu');
        expect(controller.room!.nodes.single.agents.single.tab, 'p1');
        expect(
          controller.room!.nodes.single.agents.single.state,
          AgentState.blocked,
        );
        // Cache must remain unchanged on watch ticks.
        expect(repository.cachedRoom!.nodes.single.name, 'laptop');
      },
    );

    test(
      'ignores unparsable lines and watch error lines without entering error',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final controller = build(repository, FakeRoomClient(info: _cachedRoom));
        await controller.init();
        expect(controller.status, RoomStatus.ready);

        controller
          ..applyWatchedLine('{"error":"EOF"}')
          ..applyWatchedLine('not json at all');

        expect(controller.status, RoomStatus.ready);
        expect(controller.errorMessage, isNull);
        expect(controller.room!.nodes.single.name, 'laptop');
      },
    );
  });

  group('liveSnapshotVersion', () {
    test(
      'does not increment on cached room load or failed refresh, and increments monotonically on live fetchRoom / refreshSilently / applyWatchedRoom',
      () async {
        final fetchGate = Completer<void>();
        final repository = InMemoryRoomRepository(
          paired: true,
          cachedRoom: _cachedRoom,
        );
        final client = FakeRoomClient(info: _freshRoom)..gate = fetchGate;
        final controller = build(repository, client);

        expect(controller.liveSnapshotVersion, 0);

        // Start init(): loads cached room while live fetch is still pending.
        final initFuture = controller.init();
        await Future<void>.delayed(Duration.zero);
        expect(controller.room, _cachedRoom);
        expect(controller.status, RoomStatus.connecting);
        expect(controller.liveSnapshotVersion, 0);

        // Complete live init fetch -> version increments to 1.
        fetchGate.complete();
        await initFuture;
        expect(controller.status, RoomStatus.ready);
        expect(controller.liveSnapshotVersion, 1);

        // Failed refreshSilently does NOT increment version.
        client
          ..gate = null
          ..error = const AppFailure('network down');
        await controller.refreshSilently();
        expect(controller.liveSnapshotVersion, 1);

        // Successful refreshSilently increments version to 2.
        client
          ..error = null
          ..info = _cachedRoom;
        await controller.refreshSilently();
        expect(controller.liveSnapshotVersion, 2);

        // Failed refresh() does NOT increment version.
        client.error = const AppFailure('relay unreachable');
        await controller.refresh();
        expect(controller.status, RoomStatus.error);
        expect(controller.liveSnapshotVersion, 2);

        // Successful refresh() increments version to 3.
        client
          ..error = null
          ..info = _freshRoom;
        await controller.refresh();
        expect(controller.status, RoomStatus.ready);
        expect(controller.liveSnapshotVersion, 3);

        // applyWatchedRoom increments version to 4.
        controller.applyWatchedRoom(_cachedRoom);
        expect(controller.liveSnapshotVersion, 4);
      },
    );
  });

  group('live node agents override and closed-tab tombstones', () {
    const blockedAgent = RoomAgent(
      tab: 'p-1',
      title: 'approve-pr',
      status: AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.permission,
        since: '2026-12-10T10:00:00Z',
      ),
      since: '2026-12-10T10:00:00Z',
    );
    const workingAgent = RoomAgent(
      tab: 'p-2',
      title: 'build',
      status: AgentStatus(
        state: AgentState.working,
        since: '2026-12-10T10:01:00Z',
      ),
      since: '2026-12-10T10:01:00Z',
    );
    const offlineAgent = RoomAgent(
      tab: 'p-off',
      title: 'offline-task',
      status: AgentStatus(state: AgentState.blocked),
    );
    const roomWithAgents = RoomInfo(
      room: 'ab12',
      self: 'meng',
      nodes: [
        RoomNode(
          name: 'laptop',
          status: NodeStatus.online,
          agents: [blockedAgent, workingAgent],
        ),
        RoomNode(name: 'server', status: NodeStatus.offline, agents: [offlineAgent]),
      ],
    );

    test(
      'applyLiveNodeAgents overrides online nodes (including empty list), ignores offline nodes, preserves since, and avoids duplicate notifications',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(info: roomWithAgents);
        final controller = RoomController(repository, client);
        addTearDown(controller.dispose);
        await controller.init();

        var notifications = 0;
        controller.addListener(() => notifications += 1);

        // Live override updates laptop with empty `since` on p-1 (should
        // preserve raw `since` because (tab, state, kind) matches), drops p-2,
        // and attempts to override offline server (must be ignored).
        controller.applyLiveNodeAgents(const {
          'laptop': [
            RoomAgent(
              tab: 'p-1',
              title: 'approve-pr-live',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
            ),
          ],
          'server': [],
        });

        expect(notifications, 1);
        final laptop = controller.room!.nodes.firstWhere(
          (n) => n.name == 'laptop',
        );
        final server = controller.room!.nodes.firstWhere(
          (n) => n.name == 'server',
        );
        expect(laptop.hasVerifiedAgentsSnapshot, isTrue);
        expect(laptop.agents, hasLength(1));
        expect(laptop.agents.single.tab, 'p-1');
        expect(laptop.agents.single.title, 'approve-pr-live');
        expect(laptop.agents.single.effectiveSince, '2026-12-10T10:00:00Z');
        expect(server.agents, [offlineAgent]);

        // Structural no-op does not notify again.
        controller.applyLiveNodeAgents(const {
          'laptop': [
            RoomAgent(
              tab: 'p-1',
              title: 'approve-pr-live',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
            ),
          ],
          'server': [],
        });
        expect(notifications, 1);

        // Closing the last tab yields an empty live list, clearing laptop's
        // agents immediately while marking it verified.
        controller.applyLiveNodeAgents(const {'laptop': []});
        expect(notifications, 2);
        final updatedLaptop = controller.room!.nodes.firstWhere(
          (n) => n.name == 'laptop',
        );
        expect(updatedLaptop.agents, isEmpty);
        expect(updatedLaptop.hasVerifiedAgentsSnapshot, isTrue);

        // Cached room persisted by refresh stays the raw relay RoomInfo.
        expect(repository.cachedRoom, roomWithAgents);
      },
    );

    test(
      'closed-tab tombstone hides agent immediately, suppresses stale watch flicker, auto-prunes when confirmed absent, and restores on rollback',
      () async {
        final now = DateTime.utc(2026, 12, 11, 12);
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(info: roomWithAgents);
        final controller = RoomController(
          repository,
          client,
          clock: () => now,
        );
        addTearDown(controller.dispose);
        await controller.init();

        controller.markTabClosedOptimistically('laptop', 'p-1');
        expect(
          controller.room!.nodes
              .firstWhere((n) => n.name == 'laptop')
              .agents
              .map((a) => a.tab),
          ['p-2'],
        );

        // Stale room_watch snapshot still listing p-1 stays suppressed.
        controller.applyWatchedRoom(roomWithAgents);
        expect(
          controller.room!.nodes
              .firstWhere((n) => n.name == 'laptop')
              .agents
              .map((a) => a.tab),
          ['p-2'],
        );

        // Rollback restores p-1 immediately.
        controller.rollbackClosedTab('laptop', 'p-1');
        expect(
          controller.room!.nodes
              .firstWhere((n) => n.name == 'laptop')
              .agents
              .map((a) => a.tab),
          ['p-1', 'p-2'],
        );

        // Arm tombstone again, then deliver a fresh live watch omitting p-1.
        // That auto-prunes the tombstone so a future tab reusing id p-1 is
        // NOT suppressed.
        controller.markTabClosedOptimistically('laptop', 'p-1');
        controller.applyWatchedRoom(
          const RoomInfo(
            room: 'ab12',
            self: 'meng',
            nodes: [
              RoomNode(name: 'laptop', status: NodeStatus.online, agents: [workingAgent]),
            ],
          ),
        );
        expect(
          controller.room!.nodes.single.agents.map((a) => a.tab),
          ['p-2'],
        );

        // Now p-1 reappears in a subsequent snapshot -> shown immediately.
        controller.applyWatchedRoom(roomWithAgents);
        expect(
          controller.room!.nodes
              .firstWhere((n) => n.name == 'laptop')
              .agents
              .map((a) => a.tab),
          ['p-1', 'p-2'],
        );
      },
    );

    test(
      'closed-tab tombstone expires after TTL and restores agent if still present',
      () {
        final baseTime = DateTime.utc(2026, 12, 11, 12);
        fakeAsync((async) {
          final repository = InMemoryRoomRepository(paired: true);
          final client = FakeRoomClient(info: roomWithAgents);
          final controller = RoomController(
            repository,
            client,
            clock: () => async.getClock(baseTime).now(),
            closedTabTombstoneTtl: const Duration(milliseconds: 40),
          );
          addTearDown(controller.dispose);
          unawaited(controller.init());
          async.flushMicrotasks();

          controller.markTabClosedOptimistically('laptop', 'p-1');
          expect(
            controller.room!.nodes
                .firstWhere((n) => n.name == 'laptop')
                .agents
                .map((a) => a.tab),
            ['p-2'],
          );

          // Advance fake clock past TTL and let expiry timer fire.
          async.elapse(const Duration(milliseconds: 40));

          expect(
            controller.room!.nodes
                .firstWhere((n) => n.name == 'laptop')
                .agents
                .map((a) => a.tab),
            ['p-1', 'p-2'],
          );
        });
      },
    );

    test(
      'disconnect and room switch clear live overrides and tombstones',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(info: roomWithAgents);
        final controller = RoomController(repository, client);
        addTearDown(controller.dispose);
        await controller.init();

        controller.applyLiveNodeAgents(const {'laptop': []});
        controller.markTabClosedOptimistically('laptop', 'p-1');
        expect(
          controller.room!.nodes.firstWhere((n) => n.name == 'laptop').agents,
          isEmpty,
        );

        // Switching to a different room ID clears both overrides and tombstones.
        controller.applyWatchedRoom(
          const RoomInfo(
            room: 'cd34',
            self: 'meng',
            nodes: [
              RoomNode(name: 'laptop', status: NodeStatus.online, agents: [blockedAgent]),
            ],
          ),
        );
        expect(
          controller.room!.nodes.single.agents.map((a) => a.tab),
          ['p-1'],
        );

        // Re-apply override and tombstone, then disconnect and reconnect to
        // verify clean slate.
        controller.applyLiveNodeAgents(const {'laptop': []});
        controller.markTabClosedOptimistically('laptop', 'p-1');
        await controller.disconnect();
        await controller.connect();
        expect(
          controller.room!.nodes
              .firstWhere((n) => n.name == 'laptop')
              .agents
              .map((a) => a.tab),
          ['p-1', 'p-2'],
        );
      },
    );
  });

  group('in-flight fetchRoom race guards', () {
    test(
      'refreshSilently racing with disconnect does not overwrite needsSetup or persist paired',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(info: _cachedRoom);
        final controller = build(repository, client);
        addTearDown(controller.dispose);
        await controller.init();
        expect(controller.status, RoomStatus.ready);

        final gate = Completer<void>();
        client
          ..info = _freshRoom
          ..gate = gate;

        final refreshDone = controller.refreshSilently();
        await pumpEventQueue();
        expect(client.fetchCount, 2);

        await controller.disconnect();
        expect(controller.status, RoomStatus.needsSetup);
        expect(controller.room, isNull);
        expect(await repository.loadPaired(), isFalse);
        expect(repository.cachedRoom, isNull);

        gate.complete();
        await refreshDone;

        expect(controller.status, RoomStatus.needsSetup);
        expect(controller.room, isNull);
        expect(await repository.loadPaired(), isFalse);
        expect(repository.cachedRoom, isNull);
      },
    );

    test(
      'refreshSilently racing with regenerateIdentity does not pull user out of onboarding',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(info: _cachedRoom);
        final controller = build(repository, client);
        addTearDown(controller.dispose);
        await controller.init();
        expect(repository.createCount, 1);

        final gate = Completer<void>();
        client
          ..info = _freshRoom
          ..gate = gate;

        final refreshDone = controller.refreshSilently();
        await pumpEventQueue();

        await controller.regenerateIdentity();
        expect(controller.status, RoomStatus.needsSetup);
        expect(repository.createCount, 2);
        expect(await repository.loadPaired(), isFalse);

        gate.complete();
        await refreshDone;

        expect(controller.status, RoomStatus.needsSetup);
        expect(controller.room, isNull);
        expect(await repository.loadPaired(), isFalse);
        expect(repository.cachedRoom, isNull);
      },
    );

    test(
      'refreshSilently racing with dispose does not throw or notify',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(info: _cachedRoom);
        final controller = build(repository, client);
        await controller.init();

        final gate = Completer<void>();
        client
          ..info = _freshRoom
          ..gate = gate;

        final refreshDone = controller.refreshSilently();
        await pumpEventQueue();

        controller.dispose();
        gate.complete();
        await refreshDone;

        // Cached room was not updated by the stale post-dispose completion.
        expect(repository.cachedRoom, _cachedRoom);
      },
    );

    test(
      'refresh (_runRefresh) racing with disconnect, regenerateIdentity, and dispose drops stale completions',
      () async {
        // Case 1: _runRefresh racing with disconnect.
        final repo1 = InMemoryRoomRepository(paired: true);
        final client1 = FakeRoomClient(info: _cachedRoom);
        final ctrl1 = build(repo1, client1);
        addTearDown(ctrl1.dispose);
        await ctrl1.init();

        final gate1 = Completer<void>();
        client1
          ..info = _freshRoom
          ..gate = gate1;
        final refresh1 = ctrl1.refresh();
        await pumpEventQueue();
        expect(ctrl1.status, RoomStatus.connecting);

        await ctrl1.disconnect();
        gate1.complete();
        await refresh1;

        expect(ctrl1.status, RoomStatus.needsSetup);
        expect(ctrl1.room, isNull);
        expect(await repo1.loadPaired(), isFalse);
        expect(repo1.cachedRoom, isNull);

        // Case 2: _runRefresh racing with regenerateIdentity (even on error).
        final repo2 = InMemoryRoomRepository(paired: true);
        final client2 = FakeRoomClient(info: _cachedRoom);
        final ctrl2 = build(repo2, client2);
        addTearDown(ctrl2.dispose);
        await ctrl2.init();

        final gate2 = Completer<void>();
        client2
          ..error = const AppFailure('relay unreachable')
          ..gate = gate2;
        final refresh2 = ctrl2.refresh();
        await pumpEventQueue();

        await ctrl2.regenerateIdentity();
        gate2.complete();
        await refresh2;

        expect(ctrl2.status, RoomStatus.needsSetup);
        expect(ctrl2.errorMessage, isNull);
        expect(await repo2.loadPaired(), isFalse);

        // Case 3: _runRefresh racing with dispose.
        final repo3 = InMemoryRoomRepository(paired: true);
        final client3 = FakeRoomClient(info: _cachedRoom);
        final ctrl3 = build(repo3, client3);
        await ctrl3.init();

        final gate3 = Completer<void>();
        client3
          ..info = _freshRoom
          ..gate = gate3;
        final refresh3 = ctrl3.refresh();
        await pumpEventQueue();

        ctrl3.dispose();
        gate3.complete();
        await refresh3;
        expect(repo3.cachedRoom, _cachedRoom);
      },
    );

    test(
      'applyWatchedRoom and applyWatchedLine are no-ops after dispose',
      () async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(info: _cachedRoom);
        final controller = build(repository, client);
        await controller.init();
        final versionBefore = controller.liveSnapshotVersion;
        final roomBefore = controller.room;

        controller.dispose();

        controller.applyWatchedRoom(_freshRoom);
        controller.applyWatchedLine(
          jsonEncode({
            'room': 'ab12',
            'self': 'meng',
            'nodes': [
              {'name': 'gpu', 'status': 'online'},
            ],
          }),
        );

        expect(controller.liveSnapshotVersion, versionBefore);
        expect(controller.room, roomBefore);
      },
    );
  });
}

const _cachedRoom = RoomInfo(
  room: 'ab12',
  self: 'meng',
  nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
);

const _freshRoom = RoomInfo(
  room: 'ab12',
  self: 'meng',
  nodes: [
    RoomNode(name: 'gpu', status: NodeStatus.online),
    RoomNode(name: 'laptop', status: NodeStatus.offline),
  ],
);
