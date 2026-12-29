import 'dart:async';
import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/data/native_room_management_service.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';

import '../../support/mock_room_management_service.dart';
import '../../support/room_doubles.dart';

class _GatedRoomManagementService extends MockRoomManagementService {
  _GatedRoomManagementService({this.onPoll, super.initialInvite})
    : super(roomId: 'calm-otter-42');

  Completer<void>? restoreGate;
  Completer<void>? listNodesGate;
  Object? listNodesError;
  Completer<void>? startInviteGate;
  final Future<InviteStatus> Function(String secret)? onPoll;
  final List<String> events = <String>[];
  final List<String> polledSecrets = <String>[];

  @override
  Future<ActiveInvite?> restoreActiveInvite() async {
    events.add('restoreActiveInvite:start');
    if (restoreGate != null) await restoreGate!.future;
    final result = await super.restoreActiveInvite();
    events.add('restoreActiveInvite:end');
    return result;
  }

  @override
  Future<List<RoomNode>> listNodes() async {
    events.add('listNodes:start');
    if (listNodesGate != null) await listNodesGate!.future;
    if (listNodesError != null) throw listNodesError!;
    final result = await super.listNodes();
    events.add('listNodes:end');
    return result;
  }

  @override
  Future<ActiveInvite> startInvite(InviteKind kind) async {
    events.add('startInvite:start');
    if (startInviteGate != null) await startInviteGate!.future;
    final result = await super.startInvite(kind);
    events.add('startInvite:end');
    return result;
  }

  @override
  Future<void> renameNode({
    required String oldName,
    required String newName,
  }) async {
    events.add('renameNode:start');
    await super.renameNode(oldName: oldName, newName: newName);
    events.add('renameNode:end');
  }

  @override
  Future<InviteStatus> pollInviteStatus(String secret) async {
    polledSecrets.add(secret);
    if (onPoll != null) return onPoll!(secret);
    return super.pollInviteStatus(secret);
  }
}

void main() {
  group('RoomManagementController lifecycle & concurrency', () {
    test(
      'serializes concurrent refresh() and startInvite() without clobbering busy',
      () async {
        final service = _GatedRoomManagementService()
          ..listNodesGate = Completer<void>()
          ..startInviteGate = Completer<void>();
        final controller = RoomManagementController(service: service);
        addTearDown(controller.dispose);

        final refreshFuture = controller.refresh();
        final inviteFuture = controller.startInvite(InviteKind.node);
        await pumpEventQueue();
        expect(controller.busy, isTrue);
        expect(service.events, ['listNodes:start']);

        service.listNodesGate!.complete();
        await refreshFuture;
        expect(controller.busy, isTrue);
        expect(service.events, [
          'listNodes:start',
          'listNodes:end',
          'startInvite:start',
        ]);

        service.startInviteGate!.complete();
        final invite = await inviteFuture;
        expect(controller.activeInvite, invite);
        expect(controller.busy, isFalse);
      },
    );

    test(
      'dispose during in-flight action skips post-await mutations and notifications',
      () async {
        final service = _GatedRoomManagementService()
          ..startInviteGate = Completer<void>();
        final controller = RoomManagementController(service: service);
        var notifications = 0;
        controller.addListener(() => notifications += 1);

        final inviteFuture = controller.startInvite(InviteKind.node);
        await pumpEventQueue();
        final beforeDispose = notifications;

        controller.dispose();
        service.startInviteGate!.complete();
        expect(await inviteFuture, isNull);
        expect(controller.activeInvite, isNull);
        expect(notifications, beforeDispose);
      },
    );

    test(
      'clearRoomState during in-flight startInvite drops stale invite, does not restart polling, and drops queued actions cleanly',
      () {
        fakeAsync((async) {
          final service = _GatedRoomManagementService(
            onPoll: (_) async => const InviteStatus(state: InviteState.waiting),
          )..startInviteGate = Completer<void>();
          final controller = RoomManagementController(service: service);
          controller.registerInviteView();

          ActiveInvite? started;
          bool? queuedOk;
          unawaited(
            controller.startInvite(InviteKind.node).then((v) => started = v),
          );
          unawaited(
            controller
                .renameNode(oldName: 'workstation-a', newName: 'renamed')
                .then((v) => queuedOk = v),
          );
          async.flushMicrotasks();
          expect(controller.busy, isTrue);
          expect(service.events, ['startInvite:start']);

          controller.clearRoomState();
          service.startInviteGate!.complete();
          async.flushMicrotasks();

          expect(started, isNull);
          expect(queuedOk, isFalse);
          expect(service.events, ['startInvite:start', 'startInvite:end']);
          expect(controller.activeInvite, isNull);
          expect(controller.busy, isFalse);
          expect(controller.errorMessage, isNull);

          async.elapse(const Duration(seconds: 5));
          expect(service.polledSecrets, isEmpty);
          controller.dispose();
        });
      },
    );

    test(
      'clearRoomState during in-flight restore, syncMembers, refresh, and approved poll drops stale writes and errors',
      () async {
        // 1. restore() suspended on restoreActiveInvite()
        fakeAsync((async) {
          final persisted = ActiveInvite(
            secret: 'sec-stale',
            kind: InviteKind.node,
            code: 'STL-1',
            commandOrLink: 'ssh tunn.sh connect --code STL-1 | sh',
            expiresAt: DateTime.utc(2026, 12, 20, 12, 5),
          );
          final service = _GatedRoomManagementService(
            initialInvite: persisted,
            onPoll: (_) async => const InviteStatus(state: InviteState.waiting),
          )..restoreGate = Completer<void>();
          final controller = RoomManagementController(service: service);
          controller.registerInviteView();

          unawaited(controller.restore());
          async.flushMicrotasks();
          controller.clearRoomState();
          service.restoreGate!.complete();
          async.flushMicrotasks();

          expect(controller.activeInvite, isNull);
          expect(controller.nodes, isEmpty);
          expect(controller.devices, isEmpty);
          async.elapse(const Duration(seconds: 3));
          expect(service.polledSecrets, isEmpty);
          controller.dispose();
        });

        // 2. syncMembers() suspended on listNodes()
        {
          final service = _GatedRoomManagementService()
            ..listNodesGate = Completer<void>();
          final controller = RoomManagementController(service: service);
          addTearDown(controller.dispose);

          final syncFuture = controller.syncMembers();
          await pumpEventQueue();
          controller.clearRoomState();
          var notificationsAfterClear = 0;
          controller.addListener(() => notificationsAfterClear += 1);
          service.listNodesGate!.complete();
          await syncFuture;

          expect(controller.nodes, isEmpty);
          expect(controller.devices, isEmpty);
          expect(notificationsAfterClear, 0);
        }

        // 3. refresh() suspended on listNodes() (success & error suppression)
        {
          final service = _GatedRoomManagementService()
            ..listNodesGate = Completer<void>();
          final controller = RoomManagementController(service: service);
          addTearDown(controller.dispose);

          final refreshOk = controller.refresh();
          await pumpEventQueue();
          controller.clearRoomState();
          service.listNodesGate!.complete();
          await refreshOk;

          expect(controller.nodes, isEmpty);
          expect(controller.devices, isEmpty);
          expect(controller.busy, isFalse);

          service
            ..listNodesGate = Completer<void>()
            ..listNodesError = StateError('stale room failure');
          final refreshErr = controller.refresh();
          await pumpEventQueue();
          controller.clearRoomState();
          service.listNodesGate!.complete();
          await refreshErr;

          expect(controller.errorMessage, isNull);
          expect(controller.busy, isFalse);
        }

        // 4. _pollInviteOnce() (InviteState.approved awaiting listNodes)
        fakeAsync((async) {
          final service = _GatedRoomManagementService(
            onPoll: (_) async => const InviteStatus(
              state: InviteState.approved,
              name: 'gpu-box',
            ),
          );
          final controller = RoomManagementController(service: service);
          controller.registerInviteView();

          unawaited(controller.startInvite(InviteKind.node));
          async.flushMicrotasks();
          expect(controller.activeInvite, isNotNull);

          service.listNodesGate = Completer<void>();
          async.elapse(const Duration(seconds: 1));
          expect(service.events, contains('listNodes:start'));

          controller.clearRoomState();
          service.listNodesGate!.complete();
          async.flushMicrotasks();

          expect(controller.nodes, isEmpty);
          expect(controller.devices, isEmpty);
          expect(controller.activeInvite, isNull);
          expect(controller.takeInviteNotice(), isNull);
          final pollsBefore = service.polledSecrets.length;
          async.elapse(const Duration(seconds: 3));
          expect(service.polledSecrets.length, pollsBefore);
          controller.dispose();
        });
      },
    );

    test('clearRoomState resets roomClosed after closeRoom', () async {
      final service = _GatedRoomManagementService();
      final controller = RoomManagementController(service: service);
      addTearDown(controller.dispose);

      expect(await controller.closeRoom(), isTrue);
      expect(controller.roomClosed, isTrue);

      controller.clearRoomState();
      expect(controller.roomClosed, isFalse);
    });
  });

  group('RoomManagementController invite polling', () {
    test('polls only while at least one view is registered and stops on dispose', () {
      fakeAsync((async) {
        final service = _GatedRoomManagementService(
          onPoll: (_) async => const InviteStatus(state: InviteState.waiting),
        );
        final controller = RoomManagementController(service: service);

        unawaited(controller.startInvite(InviteKind.node));
        async.flushMicrotasks();
        async.elapse(const Duration(seconds: 5));
        expect(service.polledSecrets, isEmpty);

        controller.registerInviteView();
        async.elapse(const Duration(seconds: 2));
        expect(service.polledSecrets, hasLength(2));

        controller.registerInviteView();
        controller.unregisterInviteView();
        async.elapse(const Duration(seconds: 1));
        expect(service.polledSecrets, hasLength(3));

        controller.unregisterInviteView();
        async.elapse(const Duration(seconds: 5));
        expect(service.polledSecrets, hasLength(3));

        controller.registerInviteView();
        async.elapse(const Duration(seconds: 1));
        expect(service.polledSecrets, hasLength(4));
        controller.dispose();
        async.elapse(const Duration(seconds: 5));
        expect(service.polledSecrets, hasLength(4));
      });
    });

    test(
      'transitions waiting -> error -> pending -> approved, refreshes members, and clears stale notices on new startInvite',
      () {
        fakeAsync((async) {
          var tick = 0;
          final service = _GatedRoomManagementService(
            onPoll: (_) async {
              tick += 1;
              if (tick == 1) return const InviteStatus(state: InviteState.waiting);
              if (tick == 2) throw Exception('transient');
              if (tick == 3) {
                return const InviteStatus(
                  state: InviteState.pending,
                  claim: InviteClaim(
                    suggestedName: 'gpu-box',
                    fingerprint: 'SHA256:claim-fp',
                  ),
                );
              }
              return const InviteStatus(
                state: InviteState.approved,
                name: 'gpu-box',
              );
            },
          );
          final controller = RoomManagementController(service: service);
          controller.registerInviteView();
          unawaited(controller.startInvite(InviteKind.node));
          async.flushMicrotasks();

          async.elapse(const Duration(seconds: 2));
          expect(controller.activeInvite, isNotNull);

          async.elapse(const Duration(seconds: 1));
          expect(controller.activeInvite?.pendingClaim?.suggestedName, 'gpu-box');

          async.elapse(const Duration(seconds: 1));
          expect(controller.activeInvite, isNull);
          expect(controller.takeInviteNotice(), 'gpu-box joined the room');
          expect(controller.takeInviteNotice(), isNull);
          async.elapse(const Duration(seconds: 3));
          expect(service.polledSecrets, hasLength(4));
          controller.dispose();
        });
      },
    );

    test(
      'terminal states (denied/canceled/expired) clear invite, set notice once, and startInvite clears unconsumed notice',
      () {
        for (final (state, expected) in const [
          (InviteState.denied, 'Connection request denied'),
          (InviteState.canceled, 'Invite cancelled'),
          (InviteState.expired, 'Invite expired'),
        ]) {
          fakeAsync((async) {
            final service = _GatedRoomManagementService(
              onPoll: (_) async => InviteStatus(state: state),
            );
            final controller = RoomManagementController(service: service);
            controller.registerInviteView();
            unawaited(controller.startInvite(InviteKind.node));
            async.flushMicrotasks();

            async.elapse(const Duration(seconds: 1));
            expect(controller.activeInvite, isNull);
            expect(controller.takeInviteNotice(), expected);
            expect(controller.takeInviteNotice(), isNull);
            controller.dispose();
          });
        }

        // Unconsumed terminal notice is cleared before startInvite notifies.
        fakeAsync((async) {
          final service = _GatedRoomManagementService(
            onPoll: (_) async => const InviteStatus(state: InviteState.expired),
          );
          final controller = RoomManagementController(service: service);
          controller.registerInviteView();
          unawaited(controller.startInvite(InviteKind.node));
          async.flushMicrotasks();
          async.elapse(const Duration(seconds: 1));

          final seen = <String>[];
          controller.addListener(() {
            final n = controller.takeInviteNotice();
            if (n != null) seen.add(n);
          });
          unawaited(controller.startInvite(InviteKind.node));
          async.flushMicrotasks();
          expect(seen, isEmpty);
          expect(controller.activeInvite, isNotNull);
          controller.dispose();
        });
      },
    );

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
        unawaited(roomController.init());
        async.flushMicrotasks();

        final commands = <String>[];
        final nativeService = NativeRoomManagementService(
          readRoom: () => roomController.room,
          readIdentity: () => roomController.identity,
          readRelay: () => roomController.relay,
          repository: repo,
          clock: () => now,
          invoke: ({
            required relay,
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
        unawaited(controller.restore());
        async.flushMicrotasks();
        expect(controller.activeInvite, persisted);
        async.elapse(const Duration(seconds: 2));
        expect(commands, isEmpty);

        controller.registerInviteView();
        async.elapse(const Duration(seconds: 2));
        expect(commands, [
          'invite status sec-relaunch --json',
          'invite status sec-relaunch --json',
        ]);
        controller.dispose();
        roomController.dispose();
      });
    });
  });
}
