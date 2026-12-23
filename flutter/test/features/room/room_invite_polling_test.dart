import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/data/native_room_management_service.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';

import '../../support/room_doubles.dart';

class _PollingFakeService implements RoomManagementService {
  _PollingFakeService({required this.onPoll});

  ActiveInvite? persistedInvite;
  final Future<InviteStatus> Function(String secret) onPoll;
  List<RoomNode> nodes = const <RoomNode>[];
  List<RoomDevice> devices = const <RoomDevice>[];
  final List<String> polledSecrets = <String>[];

  @override
  String get roomId => 'calm-otter-42';

  @override
  Future<List<RoomNode>> listNodes() async => nodes;

  @override
  Future<List<RoomDevice>> listDevices() async => devices;

  @override
  Future<String> createRoom() async => roomId;

  @override
  Future<ActiveInvite> startInvite(InviteKind kind) async {
    final invite = ActiveInvite(
      secret: 'sec-123',
      kind: kind,
      code: kind == InviteKind.node ? 'CODE-1' : '',
      commandOrLink: kind == InviteKind.node
          ? 'ssh tunn.sh connect --code CODE-1 | sh'
          : 'https://app.tunn.sh/#t=dev-1',
      expiresAt: DateTime.utc(2026, 12, 20, 12, 10),
    );
    persistedInvite = invite;
    return invite;
  }

  @override
  Future<ActiveInvite?> restoreActiveInvite() async => persistedInvite;

  @override
  Future<InviteStatus> pollInviteStatus(String secret) async {
    polledSecrets.add(secret);
    return onPoll(secret);
  }

  @override
  Future<void> approveInvite({
    required String name,
    bool restricted = false,
  }) async {
    persistedInvite = null;
  }

  @override
  Future<void> denyInvite() async {
    persistedInvite = null;
  }

  @override
  Future<void> cancelInvite() async {
    persistedInvite = null;
  }

  @override
  Future<RoomDevice> addSshKey({
    required String publicKey,
    required String name,
  }) => throw UnimplementedError();

  @override
  Future<void> renameNode({
    required String oldName,
    required String newName,
  }) async {}

  @override
  Future<void> editNodeNote({
    required String name,
    required String note,
  }) async {}

  @override
  Future<void> setNodeRestricted(String name, bool restricted) async {}

  @override
  Future<void> revokeNode(String name) async {}

  @override
  Future<void> renameDevice({
    required String oldName,
    required String newName,
  }) async {}

  @override
  Future<void> revokeDevice(String name) async {}

  @override
  Future<void> closeRoom(String confirmRoomId) async {}
}

void main() {
  group('RoomManagementController invite polling', () {
    test('does not poll until a view is registered; stops on unregister and dispose', () {
      fakeAsync((async) {
        final service = _PollingFakeService(
          onPoll: (_) async => const InviteStatus(state: InviteState.waiting),
        );
        final controller = RoomManagementController(service: service);

        controller.startInvite(InviteKind.node);
        async.flushMicrotasks();
        expect(controller.activeInvite, isNotNull);

        // No view registered -> no polling.
        async.elapse(const Duration(seconds: 5));
        expect(service.polledSecrets, isEmpty);

        // Register a view -> polls every second.
        controller.registerInviteView();
        async.elapse(const Duration(seconds: 2));
        expect(service.polledSecrets, ['sec-123', 'sec-123']);

        // Second view registered; unregistering one keeps polling.
        controller.registerInviteView();
        controller.unregisterInviteView();
        async.elapse(const Duration(seconds: 1));
        expect(service.polledSecrets, hasLength(3));

        // Unregistering last view stops polling.
        controller.unregisterInviteView();
        async.elapse(const Duration(seconds: 5));
        expect(service.polledSecrets, hasLength(3));

        // Re-registering resumes, dispose stops permanently.
        controller.registerInviteView();
        async.elapse(const Duration(seconds: 1));
        expect(service.polledSecrets, hasLength(4));
        controller.dispose();
        async.elapse(const Duration(seconds: 5));
        expect(service.polledSecrets, hasLength(4));
      });
    });

    test('transitions waiting -> pending -> approved and refreshes members', () {
      fakeAsync((async) {
        var tick = 0;
        late final _PollingFakeService service;
        service = _PollingFakeService(
          onPoll: (_) async {
            tick += 1;
            if (tick == 1) {
              return const InviteStatus(state: InviteState.waiting);
            }
            if (tick == 2) {
              // Transient error swallowed; polling continues.
              throw Exception('transient');
            }
            if (tick == 3) {
              return const InviteStatus(
                state: InviteState.pending,
                claim: InviteClaim(
                  suggestedName: 'gpu-box',
                  fingerprint: 'SHA256:claim-fp',
                ),
              );
            }
            service.nodes = const [
              RoomNode(name: 'gpu-box', status: NodeStatus.online),
            ];
            return const InviteStatus(
              state: InviteState.approved,
              name: 'gpu-box',
            );
          },
        );
        final controller = RoomManagementController(service: service);
        controller.registerInviteView();
        controller.startInvite(InviteKind.node);
        async.flushMicrotasks();

        // Tick 1: waiting
        async.elapse(const Duration(seconds: 1));
        expect(controller.activeInvite?.pendingClaim, isNull);

        // Tick 2: transient error swallowed
        async.elapse(const Duration(seconds: 1));
        expect(controller.activeInvite, isNotNull);

        // Tick 3: pending claim exposed
        async.elapse(const Duration(seconds: 1));
        expect(controller.activeInvite?.pendingClaim?.suggestedName, 'gpu-box');
        expect(
          controller.activeInvite?.pendingClaim?.fingerprint,
          'SHA256:claim-fp',
        );

        // Tick 4: approved clears invite, stops polling, sets one-shot notice, refreshes nodes
        async.elapse(const Duration(seconds: 1));
        expect(controller.activeInvite, isNull);
        expect(controller.takeInviteNotice(), 'gpu-box joined the room');
        expect(controller.takeInviteNotice(), isNull);
        expect(controller.nodes.map((n) => n.name), ['gpu-box']);

        // No further polls after terminal state.
        async.elapse(const Duration(seconds: 5));
        expect(service.polledSecrets, hasLength(4));
        controller.dispose();
      });
    });

    for (final entry in <({InviteState state, String expectedNotice})>[
      (state: InviteState.denied, expectedNotice: 'Connection request denied'),
      (state: InviteState.canceled, expectedNotice: 'Invite cancelled'),
      (state: InviteState.expired, expectedNotice: 'Invite expired'),
    ]) {
      test('terminal state ${entry.state.name} clears invite and sets notice once', () {
        fakeAsync((async) {
          final service = _PollingFakeService(
            onPoll: (_) async => InviteStatus(state: entry.state),
          );
          final controller = RoomManagementController(service: service);
          controller.registerInviteView();
          controller.startInvite(InviteKind.node);
          async.flushMicrotasks();

          async.elapse(const Duration(seconds: 1));
          expect(controller.activeInvite, isNull);
          expect(controller.takeInviteNotice(), entry.expectedNotice);
          expect(controller.takeInviteNotice(), isNull);

          async.elapse(const Duration(seconds: 3));
          expect(service.polledSecrets, hasLength(1));
          controller.dispose();
        });
      });
    }

    test('startInvite clears a stale terminal notice before notifying listeners', () {
      fakeAsync((async) {
        final service = _PollingFakeService(
          onPoll: (_) async => const InviteStatus(state: InviteState.expired),
        );
        final controller = RoomManagementController(service: service);
        controller.registerInviteView();
        controller.startInvite(InviteKind.node);
        async.flushMicrotasks();

        // Expire the invite while no sheet is mounted (RoomPage banner only).
        async.elapse(const Duration(seconds: 1));
        expect(controller.activeInvite, isNull);

        // A new invite starts: the stale notice is cleared before the busy
        // notification, so a sheet listening for notices cannot read it and pop.
        final seenNotices = <String>[];
        controller.addListener(() {
          final notice = controller.takeInviteNotice();
          if (notice != null) seenNotices.add(notice);
        });
        controller.startInvite(InviteKind.node);
        async.flushMicrotasks();
        expect(seenNotices, isEmpty);
        expect(controller.activeInvite?.secret, 'sec-123');
        controller.dispose();
      });
    });

    test('restores persisted invite after relaunch and polls only invite status', () {
      fakeAsync((async) {
        final now = DateTime.utc(2026, 12, 20, 12);
        final persisted = ActiveInvite(
          secret: 'sec-relaunch',
          kind: InviteKind.node,
          code: 'REL-1',
          commandOrLink: 'ssh tunn.sh connect --code REL-1 | sh',
          expiresAt: now.add(const Duration(minutes: 5)),
        );
        final repo = InMemoryRoomRepository(
          paired: true,
          relay: const RelayConfig(host: 'relay.test'),
          activeInvite: persisted,
        );
        final roomController = RoomController(
          repo,
          FakeRoomClient(
            info: const RoomInfo(room: 'calm-otter-42', self: 'phone', nodes: []),
          ),
        );
        roomController.init();
        async.flushMicrotasks();

        final commands = <String>[];
        final nativeService = NativeRoomManagementService(
          roomController: roomController,
          repository: repo,
          clock: () => now,
          invoke: ({
            required relay,
            required user,
            required keyPem,
            required relayHostKey,
            required cmd,
          }) async {
            commands.add(cmd);
            return jsonEncode({
              'ok': true,
              'stdout': jsonEncode({
                'secret': 'sec-relaunch',
                'kind': 'node',
                'state': 'waiting',
                'expires_at': '2026-12-20T12:05:00Z',
              }),
            });
          },
        );

        final controller = RoomManagementController(
          service: nativeService,
          clock: () => now,
        );
        controller.restore();
        async.flushMicrotasks();

        expect(controller.activeInvite, persisted);
        // No view registered yet -> no commands issued.
        async.elapse(const Duration(seconds: 2));
        expect(commands, isEmpty);

        // Register view -> resumes `invite status <secret> --json` only.
        controller.registerInviteView();
        async.elapse(const Duration(seconds: 2));
        expect(commands, [
          'invite status sec-relaunch --json',
          'invite status sec-relaunch --json',
        ]);
        expect(
          commands.any((c) => c.contains('invite list') || c.contains('invite watch')),
          isFalse,
        );

        controller.dispose();
        roomController.dispose();
      });
    });
  });
}
