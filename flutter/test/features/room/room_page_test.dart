import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  Future<RoomController> readyController(List<RoomNode> nodes) async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: RoomInfo(room: 'ab12', self: 'meng', admin: true, nodes: nodes),
    );
    final controller = RoomController(repository, client);
    await controller.init();
    return controller;
  }

  Widget wrap(RoomController controller, {ValueChanged<RoomNode>? onTerminal}) {
    return MaterialApp(
      home: RoomPage(
        controller: controller,
        palette: AppPalette.catppuccin,
        onOpenTerminal: onTerminal ?? (_) {},
        onOpenFiles: (_) {},
        onOpenMachines: () {},
        onOpenTrustedKeys: () {},
        onLock: () {},
      ),
    );
  }

  testWidgets('renders the room header and every node', (tester) async {
    final controller = await readyController(const [
      RoomNode(
        name: 'laptop',
        online: true,
        platform: 'darwin/arm64',
        note: 'my laptop',
      ),
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.text('ab12'), findsOneWidget);
    expect(find.textContaining('you are meng'), findsOneWidget);
    expect(find.text('laptop'), findsOneWidget);
    expect(find.textContaining('darwin/arm64'), findsOneWidget);
    expect(find.text('gpu'), findsOneWidget);
    expect(find.textContaining('offline'), findsOneWidget);
  });

  testWidgets('tapping an online node opens its terminal', (tester) async {
    RoomNode? opened;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(
      wrap(controller, onTerminal: (node) => opened = node),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.text('laptop'));
    await tester.pump();

    expect(opened?.name, 'laptop');
  });

  testWidgets('an offline node is not tappable', (tester) async {
    var taps = 0;
    final controller = await readyController(const [
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller, onTerminal: (_) => taps += 1));
    await tester.pumpAndSettle();

    await tester.tap(find.text('gpu'));
    await tester.pump();

    expect(taps, 0);
  });

  testWidgets('an empty room shows the add-a-node hint', (tester) async {
    final controller = await readyController(const []);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.textContaining('No nodes yet'), findsOneWidget);
  });
}
