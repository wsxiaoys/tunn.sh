import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/room_management_controller.dart';

import '../../support/mock_room_management_service.dart';

class _GatedRoomManagementService extends MockRoomManagementService {
  _GatedRoomManagementService() : super(roomId: 'calm-otter-42');

  Completer<void>? listNodesGate;
  Completer<void>? startInviteGate;
  final List<String> events = <String>[];

  @override
  Future<List<RoomNode>> listNodes() async {
    events.add('listNodes:start');
    final gate = listNodesGate;
    if (gate != null) {
      await gate.future;
    }
    final result = await super.listNodes();
    events.add('listNodes:end');
    return result;
  }

  @override
  Future<ActiveInvite> startInvite(InviteKind kind) async {
    events.add('startInvite:start');
    final gate = startInviteGate;
    if (gate != null) {
      await gate.future;
    }
    final result = await super.startInvite(kind);
    events.add('startInvite:end');
    return result;
  }
}

void main() {
  group('RoomManagementController lifecycle & concurrency', () {
    test(
      'serializes concurrent refresh() and startInvite() without dropping or clobbering busy',
      () async {
        final service = _GatedRoomManagementService();
        final listGate = Completer<void>();
        final inviteGate = Completer<void>();
        service
          ..listNodesGate = listGate
          ..startInviteGate = inviteGate;

        final controller = RoomManagementController(service: service);
        addTearDown(controller.dispose);

        final refreshFuture = controller.refresh();
        final inviteFuture = controller.startInvite(InviteKind.node);

        await pumpEventQueue();
        expect(controller.busy, isTrue);
        // startInvite must wait for refresh to finish before starting.
        expect(service.events, ['listNodes:start']);

        listGate.complete();
        await refreshFuture;

        // refresh finished, but startInvite is still in flight -> busy stays true.
        expect(controller.busy, isTrue);
        expect(service.events, [
          'listNodes:start',
          'listNodes:end',
          'startInvite:start',
        ]);

        inviteGate.complete();
        final invite = await inviteFuture;

        expect(invite, isNotNull);
        expect(controller.activeInvite, invite);
        expect(controller.busy, isFalse);
        expect(service.events, [
          'listNodes:start',
          'listNodes:end',
          'startInvite:start',
          'startInvite:end',
        ]);
      },
    );

    test(
      'dispose during in-flight action skips post-await mutations and notifications',
      () async {
        final service = _GatedRoomManagementService();
        final inviteGate = Completer<void>();
        service.startInviteGate = inviteGate;

        final controller = RoomManagementController(service: service);
        var notifications = 0;
        controller.addListener(() => notifications += 1);

        final inviteFuture = controller.startInvite(InviteKind.node);
        await pumpEventQueue();
        final countBeforeDispose = notifications;

        controller.dispose();
        inviteGate.complete();
        final invite = await inviteFuture;

        expect(invite, isNull);
        expect(controller.activeInvite, isNull);
        expect(notifications, countBeforeDispose);
      },
    );
  });
}
