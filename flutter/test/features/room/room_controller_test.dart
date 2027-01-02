import 'dart:async';
import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/room_doubles.dart';

class _GatedRoomRepository extends InMemoryRoomRepository {
  _GatedRoomRepository({super.relay, super.paired});

  Completer<void>? loadRelayGate;
  Completer<void>? loadIdentityGate;
  Completer<void>? saveRelayGate;

  @override
  Future<RelayConfig> loadRelay() async {
    final gate = loadRelayGate;
    if (gate != null) await gate.future;
    return super.loadRelay();
  }

  @override
  Future<RoomIdentity?> loadIdentity() async {
    final gate = loadIdentityGate;
    if (gate != null) await gate.future;
    return super.loadIdentity();
  }

  @override
  Future<void> saveRelay(RelayConfig config) async {
    final gate = saveRelayGate;
    if (gate != null) await gate.future;
    await super.saveRelay(config);
  }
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
        'presence': {
          'agents': fakePresenceBlobJson(
            roomId: roomId,
            agents: agents,
            keyFingerprint: recipient.fingerprintSha256,
          ),
        },
      },
    ],
  });
}

void main() {
  RoomController build(
    InMemoryRoomRepository repository,
    FakeRoomClient client, {
    DateTime Function()? clock,
    Duration? closedTabTombstoneTtl,
  }) {
    final c = RoomController(
      repository,
      client,
      agentsDecoder: const FakeRoomAgentsDecoder(),
      clock: clock ?? DateTime.now,
      closedTabTombstoneTtl:
          closedTabTombstoneTtl ?? const Duration(seconds: 30),
    );
    addTearDown(c.dispose);
    return c;
  }

  group('lifecycle, onboarding, and RoomTarget builders', () {
    test(
      'fresh install generates key and shows onboarding; connect stores paired flag; setRelay persists',
      () async {
        final repo = InMemoryRoomRepository();
        final c = build(repo, FakeRoomClient());

        await c.init();
        expect(repo.createCount, 1);
        expect(c.identity!.publicKeyOpenSsh, startsWith('ssh-ed25519 '));
        expect(c.status, RoomStatus.needsSetup);
        expect(c.room, isNull);

        await c.setRelay(
          const RelayConfig(host: 'relay.example.com', port: 2200),
        );
        expect((await repo.loadRelay()).port, 2200);

        await c.connect();
        expect(c.status, RoomStatus.ready);
        expect(await repo.loadPaired(), isTrue);
      },
    );

    test(
      'enrolled install opens room, reinstall auto-connects with existing Keychain key, and refused probe clears cache',
      () async {
        // Enrolled install.
        final enrolledClient = FakeRoomClient(info: _cachedRoom);
        final enrolled = build(
          InMemoryRoomRepository(paired: true),
          enrolledClient,
        );
        await enrolled.init();
        expect(enrolled.status, RoomStatus.ready);
        expect(enrolled.room!.nodes.single.name, 'laptop');

        // Reinstall with Keychain key surviving (paired unset) -> auto-connects.
        final reinstallRepo = InMemoryRoomRepository();
        await reinstallRepo.createIdentity();
        final reinstall = build(
          reinstallRepo,
          FakeRoomClient(info: _cachedRoom),
        );
        await reinstall.init();
        expect(reinstall.status, RoomStatus.ready);
        expect(await reinstallRepo.loadPaired(), isTrue);

        // Refused reinstall probe -> onboarding + cache cleared.
        final refusedRepo = InMemoryRoomRepository(cachedRoom: _cachedRoom);
        await refusedRepo.createIdentity();
        final refused = build(
          refusedRepo,
          FakeRoomClient(error: const AppFailure('permission denied')),
        );
        await refused.init();
        expect(refused.status, RoomStatus.needsSetup);
        expect(refusedRepo.cachedRoom, isNull);
      },
    );

    test(
      'disconnect keeps identity, prevents auto-reconnect on relaunch, and clears cache; regenerateIdentity clears cache',
      () async {
        final repo = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(info: _cachedRoom);
        final c = build(repo, client);
        await c.init();
        final pubKey = c.identity!.publicKeyOpenSsh;
        expect(repo.cachedRoom, isNotNull);

        await c.disconnect();
        expect(c.status, RoomStatus.needsSetup);
        expect(c.room, isNull);
        expect(repo.cachedRoom, isNull);
        expect(c.identity!.publicKeyOpenSsh, pubKey);
        expect(await repo.loadPaired(), isFalse);

        // Relaunch stays on onboarding without probing relay.
        final relaunched = build(repo, client);
        await relaunched.init();
        expect(relaunched.status, RoomStatus.needsSetup);
        expect(client.fetchCount, 1);

        // Reconnect then regenerateIdentity clears cached room.
        await c.connect();
        expect(repo.cachedRoom, isNotNull);
        await c.regenerateIdentity();
        expect(repo.cachedRoom, isNull);
        expect(c.status, RoomStatus.needsSetup);
      },
    );

    test(
      'relay failure surfaces error message and hostFor populates relay metadata, shell, and platform',
      () async {
        final errCtrl = build(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(error: const AppFailure('not in a room')),
        );
        await errCtrl.init();
        expect(errCtrl.status, RoomStatus.error);
        expect(errCtrl.errorMessage, contains('not in a room'));

        final c = build(
          InMemoryRoomRepository(
            paired: true,
            relay: const RelayConfig(
              host: 'relay.example.com',
              port: 2222,
              hostKey: 'ssh-ed25519 AAAArelay',
            ),
          ),
          FakeRoomClient(),
        );
        await c.init();
        final host = c.hostFor(
          const RoomNode(
            name: 'gpu',
            status: NodeStatus.online,
            shell: 'zellij attach -c tunn',
            platform: 'darwin/arm64',
          ),
        );
        expect(host.endpoint, 'gpu.tunn:22');
        expect(host.relayHost, 'relay.example.com');
        expect(host.relayPort, 2222);
        expect(host.relayHostKey, 'ssh-ed25519 AAAArelay');
        expect(host.privateKey, c.identity!.privateKeyPem);
        expect(host.shell, 'zellij attach -c tunn');
        expect(host.platform, 'darwin/arm64');
      },
    );
  });

  group(
    'stale-while-revalidate, refreshSilently, applyWatchedRoom, and liveSnapshotVersion',
    () {
      test(
        'stale-while-revalidate shows cached room while connecting, keeps it on error, and updates on success',
        () async {
          final repo = InMemoryRoomRepository(
            paired: true,
            cachedRoom: _cachedRoom,
          );
          await repo.createIdentity();
          final client = FakeRoomClient(info: _freshRoom)
            ..gate = Completer<void>();
          final c = build(repo, client);

          final initDone = c.init();
          await pumpEventQueue();
          expect(c.status, RoomStatus.connecting);
          expect(c.room!.nodes.single.name, 'laptop');
          expect(c.liveSnapshotVersion, 0);

          client.gate!.complete();
          await initDone;
          expect(c.status, RoomStatus.ready);
          expect(c.liveSnapshotVersion, 1);
          expect(repo.cachedRoom!.nodes.map((n) => n.name), ['gpu', 'laptop']);

          // Failed refresh reports error yet keeps cached room intact and does not bump version.
          client
            ..gate = null
            ..error = const AppFailure('relay unreachable');
          await c.refresh();
          expect(c.status, RoomStatus.error);
          expect(c.room, isNotNull);
          expect(c.liveSnapshotVersion, 1);

          // Successful refresh bumps version to 2.
          client
            ..error = null
            ..info = _cachedRoom;
          await c.refresh();
          expect(c.status, RoomStatus.ready);
          expect(c.liveSnapshotVersion, 2);
        },
      );

      test(
        'refreshSilently updates without flashing loading, keeps last good room on error, and caches result',
        () async {
          final repo = InMemoryRoomRepository(paired: true);
          final client = FakeRoomClient(info: _cachedRoom);
          final c = build(repo, client);
          await c.init();

          final observed = <RoomStatus>[];
          c.addListener(() => observed.add(c.status));

          client.info = _freshRoom;
          await c.refreshSilently();
          expect(observed, isNot(contains(RoomStatus.connecting)));
          expect(observed, isNot(contains(RoomStatus.loading)));
          expect(repo.cachedRoom!.nodes.map((n) => n.name), ['gpu', 'laptop']);
          expect(c.liveSnapshotVersion, 2);

          client.error = const AppFailure('network down');
          await c.refreshSilently();
          expect(c.status, RoomStatus.ready);
          expect(c.errorMessage, isNull);
          expect(c.liveSnapshotVersion, 2);
        },
      );

      test(
        'applyWatchedRoom decodes sealed watch line without mutating cache and bumps liveSnapshotVersion',
        () async {
          final repo = InMemoryRoomRepository(paired: true);
          final c = build(repo, FakeRoomClient(info: _cachedRoom));
          await c.init();

          expect(RoomInfo.tryParse('{"error":"EOF"}'), isNull);
          expect(RoomInfo.tryParse('not json'), isNull);

          final parsed = RoomInfo.tryParse(
            _sealedWatchLine(
              roomId: 'ab12',
              self: 'meng',
              nodeName: 'gpu',
              recipient: c.identity!,
              agents: const [
                {
                  'tab': 'p1',
                  'title': 'claude',
                  'state': 'blocked',
                  'kind': 'permission',
                },
              ],
            ),
          )!;
          c.applyWatchedRoom(parsed);
          expect(c.room!.nodes.single.agents.single.state, AgentState.blocked);
          expect(repo.cachedRoom!.nodes.single.name, 'laptop');
          expect(c.liveSnapshotVersion, 2);
        },
      );
    },
  );

  group('live node agents override & closed-tab tombstones', () {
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
        RoomNode(
          name: 'server',
          status: NodeStatus.offline,
          agents: [offlineAgent],
        ),
      ],
    );

    test(
      'applyLiveNodeAgents overrides online nodes, ignores offline, preserves since, deduplicates notifications, and clears on room switch/disconnect',
      () async {
        final repo = InMemoryRoomRepository(paired: true);
        final c = build(repo, FakeRoomClient(info: roomWithAgents));
        await c.init();

        var notifications = 0;
        c.addListener(() => notifications += 1);

        const liveOverride = {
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
          'server': <RoomAgent>[],
        };
        c.applyLiveNodeAgents(liveOverride);
        expect(notifications, 1);
        final laptop = c.room!.nodes.firstWhere((n) => n.name == 'laptop');
        expect(laptop.hasVerifiedAgentsSnapshot, isTrue);
        expect(laptop.agents.single.effectiveSince, '2026-12-10T10:00:00Z');
        expect(c.room!.nodes.firstWhere((n) => n.name == 'server').agents, [
          offlineAgent,
        ]);

        // No-op does not notify again.
        c.applyLiveNodeAgents(liveOverride);
        expect(notifications, 1);

        // Empty list clears online node immediately; cache stays raw.
        c.applyLiveNodeAgents(const {'laptop': []});
        expect(
          c.room!.nodes.firstWhere((n) => n.name == 'laptop').agents,
          isEmpty,
        );
        expect(repo.cachedRoom, roomWithAgents);

        // Room switch & disconnect clear overrides and tombstones.
        c.markTabClosedOptimistically('laptop', 'p-1');
        c.applyWatchedRoom(
          const RoomInfo(
            room: 'cd34',
            self: 'meng',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [blockedAgent],
              ),
            ],
          ),
        );
        expect(c.room!.nodes.single.agents.map((a) => a.tab), ['p-1']);

        c.applyLiveNodeAgents(const {'laptop': []});
        c.markTabClosedOptimistically('laptop', 'p-1');
        await c.disconnect();
        await c.connect();
        expect(
          c.room!.nodes
              .firstWhere((n) => n.name == 'laptop')
              .agents
              .map((a) => a.tab),
          ['p-1', 'p-2'],
        );
      },
    );

    test(
      'closed-tab tombstone suppresses stale watch, rolls back, auto-prunes on absence, and expires after TTL',
      () {
        final baseTime = DateTime.utc(2026, 12, 11, 12);
        fakeAsync((async) {
          final c = RoomController(
            InMemoryRoomRepository(paired: true),
            FakeRoomClient(info: roomWithAgents),
            clock: () => async.getClock(baseTime).now(),
            closedTabTombstoneTtl: const Duration(milliseconds: 40),
          );
          addTearDown(c.dispose);
          unawaited(c.init());
          async.flushMicrotasks();

          List<String> tabs() => c.room!.nodes
              .firstWhere((n) => n.name == 'laptop')
              .agents
              .map((a) => a.tab)
              .toList();

          c.markTabClosedOptimistically('laptop', 'p-1');
          expect(tabs(), ['p-2']);
          c.applyWatchedRoom(roomWithAgents);
          expect(tabs(), ['p-2']);

          c.rollbackClosedTab('laptop', 'p-1');
          expect(tabs(), ['p-1', 'p-2']);

          // Auto-prunes when confirmed absent so reused p-1 renders.
          c.markTabClosedOptimistically('laptop', 'p-1');
          c.applyWatchedRoom(
            const RoomInfo(
              room: 'ab12',
              self: 'meng',
              nodes: [
                RoomNode(
                  name: 'laptop',
                  status: NodeStatus.online,
                  agents: [workingAgent],
                ),
              ],
            ),
          );
          c.applyWatchedRoom(roomWithAgents);
          expect(tabs(), ['p-1', 'p-2']);

          // Expires after TTL if still present.
          c.markTabClosedOptimistically('laptop', 'p-1');
          expect(tabs(), ['p-2']);
          async.elapse(const Duration(milliseconds: 40));
          expect(tabs(), ['p-1', 'p-2']);
        });
      },
    );
  });

  group('in-flight fetchRoom & post-dispose race guards', () {
    for (final silent in [true, false]) {
      test(
        '${silent ? 'refreshSilently' : 'refresh'} racing with disconnect, regenerateIdentity, and dispose drops stale completions',
        () async {
          Future<void> runRace(
            Future<void> Function(RoomController c) interrupt, {
            bool failFetch = false,
            bool disposed = false,
          }) async {
            final repo = InMemoryRoomRepository(paired: true);
            final client = FakeRoomClient(info: _cachedRoom);
            final c = RoomController(
              repo,
              client,
              agentsDecoder: const FakeRoomAgentsDecoder(),
            );
            await c.init();

            final gate = Completer<void>();
            client
              ..info = _freshRoom
              ..error = failFetch ? const AppFailure('relay down') : null
              ..gate = gate;

            final done = silent ? c.refreshSilently() : c.refresh();
            await pumpEventQueue();
            await interrupt(c);
            gate.complete();
            await done;

            if (!disposed) {
              expect(c.status, RoomStatus.needsSetup);
              expect(c.room, isNull);
              expect(c.errorMessage, isNull);
              expect(await repo.loadPaired(), isFalse);
              expect(repo.cachedRoom, isNull);
              c.dispose();
            } else {
              expect(repo.cachedRoom, _cachedRoom);
            }
          }

          await runRace((c) => c.disconnect());
          await runRace((c) => c.regenerateIdentity(), failFetch: !silent);
          await runRace((c) async => c.dispose(), disposed: true);
        },
      );
    }

    test('applyWatchedRoom is a no-op after dispose', () async {
      final c = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(info: _cachedRoom),
      );
      await c.init();
      final vBefore = c.liveSnapshotVersion;
      final rBefore = c.room;
      c.dispose();
      c.applyWatchedRoom(_freshRoom);
      expect(c.liveSnapshotVersion, vBefore);
      expect(c.room, rBefore);
    });

    test(
      'disconnect swallows throwing onUnpair with zero uncaught zone errors while resetting state and storage',
      () async {
        for (final syncThrow in [false, true]) {
          final repo = InMemoryRoomRepository(
            paired: true,
            activeInvite: ActiveInvite(
              secret: 'sec-1',
              kind: InviteKind.node,
              code: 'ABC-1',
              commandOrLink: 'ssh tunn.sh connect --code ABC-1 | sh',
              expiresAt: DateTime.utc(2026, 12, 20, 12, 5),
            ),
          );
          final uncaught = <Object>[];
          late RoomController c;
          await runZonedGuarded(() async {
            c = RoomController(
              repo,
              FakeRoomClient(info: _cachedRoom),
              onUnpair: (_, _) {
                if (syncThrow) throw StateError('sync unpair boom');
                return Future<void>.error(StateError('async unpair boom'));
              },
            );
            addTearDown(c.dispose);
            await c.init();
            await c.disconnect();
            await pumpEventQueue();
          }, (error, _) => uncaught.add(error));

          expect(uncaught, isEmpty);
          expect(c.status, RoomStatus.needsSetup);
          expect(c.room, isNull);
          expect(await repo.loadPaired(), isFalse);
          expect(repo.cachedRoom, isNull);
          expect(repo.activeInvite, isNull);
        }
      },
    );

    test(
      'dispose or disconnect while init is suspended on loadRelay or loadIdentity prevents createIdentity and fetchRoom',
      () async {
        for (final gateName in ['loadRelay', 'loadIdentity']) {
          for (final useDispose in [true, false]) {
            final gate = Completer<void>();
            final repo = _GatedRoomRepository(paired: true);
            if (gateName == 'loadRelay') {
              repo.loadRelayGate = gate;
            } else {
              repo.loadIdentityGate = gate;
            }
            final client = FakeRoomClient(info: _cachedRoom);
            final c = RoomController(repo, client);
            if (!useDispose) addTearDown(c.dispose);

            final initFuture = c.init();
            await pumpEventQueue();
            if (useDispose) {
              c.dispose();
            } else {
              await c.disconnect();
            }
            gate.complete();
            await initFuture;

            expect(
              repo.createCount,
              0,
              reason: 'gate=$gateName dispose=$useDispose',
            );
            expect(
              client.fetchCount,
              0,
              reason: 'gate=$gateName dispose=$useDispose',
            );
            if (!useDispose) {
              expect(c.status, RoomStatus.needsSetup);
            }
          }
        }
      },
    );

    test(
      'dispose while regenerateIdentity is suspended on onUnpair skips createIdentity and storage writes',
      () async {
        final unpairGate = Completer<void>();
        final invite = ActiveInvite(
          secret: 'sec-regen',
          kind: InviteKind.node,
          code: 'REG-1',
          commandOrLink: 'ssh tunn.sh connect --code REG-1 | sh',
          expiresAt: DateTime.utc(2026, 12, 20, 12, 5),
        );
        final repo = InMemoryRoomRepository(paired: true, activeInvite: invite);
        final c = RoomController(
          repo,
          FakeRoomClient(info: _cachedRoom),
          onUnpair: (_, _) => unpairGate.future,
        );
        await c.init();
        expect(repo.createCount, 1);

        final regenFuture = c.regenerateIdentity();
        await pumpEventQueue();
        c.dispose();
        unpairGate.complete();
        await regenFuture;

        expect(repo.createCount, 1);
        expect(repo.paired, isTrue);
        expect(repo.cachedRoom, _cachedRoom);
        expect(repo.activeInvite, invite);
      },
    );

    test(
      'self-hosted jump-relay pairWithLink completes setRelay + connect cleanly, and disconnect or dispose during setRelay aborts connect',
      () async {
        // 1. Happy path: setRelay(jump) bumps _stateEpoch yet connect() still runs.
        {
          final repo = _GatedRoomRepository();
          final client = FakeRoomClient(info: _freshRoom);
          final pairing = ScriptedNativePairing();
          final c = RoomController(repo, client, pairingClient: pairing.client);
          addTearDown(c.dispose);
          await c.init();

          final pairFuture = c.pairWithLink(
            'https://app.tunn.sh/#t=secret123&relay=wss://relay.example.com',
          );
          await pumpEventQueue();
          pairing.push({'type': 'pending', 'fingerprint': 'SHA256:jump-fp'});
          await pumpEventQueue();
          expect(c.pairingPhase, PairingPhase.pending);

          pairing.push({
            'type': 'welcome',
            'room': 'ab12',
            'name': 'iphone',
            'jump': 'ssh.example.com:2222',
          });
          await pairFuture;

          expect(c.status, RoomStatus.ready);
          expect(c.isFinishingPairing, isFalse);
          expect(
            c.relay,
            const RelayConfig(host: 'ssh.example.com', port: 2222),
          );
          expect(client.fetchCount, 1);
          expect(client.lastRelay, c.relay);
        }

        // 2. disconnect() / dispose() while suspended inside await setRelay(jump) aborts connect().
        for (final useDispose in [false, true]) {
          final repo = _GatedRoomRepository();
          final client = FakeRoomClient(info: _freshRoom);
          final pairing = ScriptedNativePairing();
          final c = RoomController(repo, client, pairingClient: pairing.client);
          if (!useDispose) addTearDown(c.dispose);
          await c.init();

          repo.saveRelayGate = Completer<void>();
          final pairFuture = c.pairWithLink(
            'https://app.tunn.sh/#t=secret123&relay=wss://relay.example.com',
          );
          await pumpEventQueue();
          pairing.push({
            'type': 'welcome',
            'room': 'ab12',
            'name': 'iphone',
            'jump': 'ssh.example.com:2222',
          });
          await pumpEventQueue();
          expect(c.isFinishingPairing, isTrue);

          if (useDispose) {
            c.dispose();
          } else {
            await c.disconnect();
            expect(c.isFinishingPairing, isFalse);
            expect(c.status, RoomStatus.needsSetup);
          }
          repo.saveRelayGate!.complete();
          await pairFuture;

          expect(client.fetchCount, 0, reason: 'dispose=$useDispose');
          expect(c.isFinishingPairing, isFalse);
          if (!useDispose) {
            expect(c.status, RoomStatus.needsSetup);
          }
        }
      },
    );

    test(
      'clearRelayHostKey racing with disconnect or dispose during saveRelay aborts refresh',
      () async {
        for (final useDispose in [false, true]) {
          final repo = _GatedRoomRepository(
            relay: const RelayConfig(hostKey: 'ssh-ed25519 AAAAold'),
            paired: true,
          );
          final client = FakeRoomClient(info: _cachedRoom);
          final c = RoomController(repo, client);
          if (!useDispose) addTearDown(c.dispose);
          await c.init();
          expect(client.fetchCount, 1);

          repo.saveRelayGate = Completer<void>();
          final clearFuture = c.clearRelayHostKey();
          await pumpEventQueue();
          if (useDispose) {
            c.dispose();
          } else {
            await c.disconnect();
          }
          repo.saveRelayGate!.complete();
          await clearFuture;

          expect(client.fetchCount, 1, reason: 'dispose=$useDispose');
          if (!useDispose) {
            expect(c.status, RoomStatus.needsSetup);
          }
        }
      },
    );
  });
}
