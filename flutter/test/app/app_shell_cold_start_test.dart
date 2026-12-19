import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';

import '../support/room_doubles.dart';
import 'app_shell_test_support.dart';

void main() {

  testWidgets(
    'a cold start renders the cached room while fetchRoom is pending',
    (tester) async {
      final repository = InMemoryRoomRepository(
        paired: true,
        cachedRoom: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'cached-laptop', status: NodeStatus.online)],
        ),
      );
      await repository.createIdentity();
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'fresh-gpu', status: NodeStatus.online)],
        ),
      )..gate = Completer<void>();
      final controller = RoomController(repository, client);

      await mountAppShell(tester, roomController: controller);

      // Switch to the Room tab to inspect the cached node and inline spinner.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settleAppShell(tester);

      // The relay round-trip is still pending, yet the room page shows the
      // cached node with the unified AppBar refresh button spinner — not a
      // full-screen takeover or a duplicate inline spinner.
      expect(client.fetchCount, 1);
      expect(controller.status, RoomStatus.connecting);
      expect(find.byType(RoomPage), findsOneWidget);
      expect(find.text('cached-laptop'), findsOneWidget);
      expect(find.text('fresh-gpu'), findsNothing);
      final appBarSpinner = find.descendant(
        of: find.byKey(const ValueKey('room-appbar-refresh')),
        matching: find.byType(CircularProgressIndicator),
      );
      expect(appBarSpinner, findsOneWidget);

      client.gate!.complete();
      await settleAppShell(tester);

      expect(controller.status, RoomStatus.ready);
      expect(find.text('fresh-gpu'), findsOneWidget);
      expect(find.text('cached-laptop'), findsNothing);
      expect(appBarSpinner, findsNothing);
    },
  );

  testWidgets('without a cache the cold start shows the full-screen spinner', (
    tester,
  ) async {
    final repository = InMemoryRoomRepository(paired: true);
    await repository.createIdentity();
    final client = FakeRoomClient()..gate = Completer<void>();
    final controller = RoomController(repository, client);

    await mountAppShell(tester, roomController: controller);

    expect(controller.status, RoomStatus.connecting);
    expect(find.byType(RoomPage), findsNothing);
    expect(find.byType(CircularProgressIndicator), findsOneWidget);

    client.gate!.complete();
    await settleAppShell(tester);
    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settleAppShell(tester);
    expect(find.byType(RoomPage), findsOneWidget);
  });
}
