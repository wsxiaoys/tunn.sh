import 'dart:async';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/room/presentation/room_shell.dart';
import 'package:conduit/features/terminal/presentation/host_key_prompt_coordinator.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  Widget shell(RoomController controller) {
    return MaterialApp(
      home: RoomShell(
        roomController: controller,
        terminalRepository: NoNetworkTerminalRepository(),
        workspaceController: TerminalWorkspaceController(
          NoNetworkTerminalRepository(),
        ),
        themeController: ThemeController(InMemoryThemePreferences()),
        lockController: AppLockController(AlwaysAuthenticates()),
        hostKeyVerifier: NoopVerifier(),
        promptCoordinator: HostKeyPromptCoordinator(),
        sftpRepository: NoNetworkSftpRepository(),
        uploadManifestRepository: InMemoryUploadManifest(),
        browserStorage: BrowserStorageRepository(MemoryKvStore()),
      ),
    );
  }

  Future<void> settle(WidgetTester tester) async {
    // The room header's NAT probe never settles in this harness; drive a
    // bounded number of frames instead of pumpAndSettle.
    for (var i = 0; i < 25; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

  testWidgets(
    'a cold start renders the cached room while fetchRoom is pending',
    (tester) async {
      final repository = InMemoryRoomRepository(
        paired: true,
        cachedRoom: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          manage: true,
          nodes: [RoomNode(name: 'cached-laptop', online: true)],
        ),
      );
      await repository.createIdentity();
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          manage: true,
          nodes: [RoomNode(name: 'fresh-gpu', online: true)],
        ),
      )..gate = Completer<void>();
      final controller = RoomController(repository, client);

      await tester.pumpWidget(shell(controller));
      await settle(tester);

      // The relay round-trip is still pending, yet the room page shows the
      // cached node with the inline "Nodes" spinner — not the full-screen one.
      expect(client.fetchCount, 1);
      expect(controller.status, RoomStatus.connecting);
      expect(find.byType(RoomPage), findsOneWidget);
      expect(find.text('cached-laptop'), findsOneWidget);
      expect(find.text('fresh-gpu'), findsNothing);
      final inlineSpinner = find.descendant(
        of: find.byType(RoomPage),
        matching: find.byWidgetPredicate(
          (widget) =>
              widget is SizedBox &&
              widget.width == 13 &&
              widget.height == 13 &&
              widget.child is CircularProgressIndicator,
        ),
      );
      expect(inlineSpinner, findsOneWidget);

      client.gate!.complete();
      await settle(tester);

      expect(controller.status, RoomStatus.ready);
      expect(find.text('fresh-gpu'), findsOneWidget);
      expect(find.text('cached-laptop'), findsNothing);
      expect(inlineSpinner, findsNothing);
    },
  );

  testWidgets('without a cache the cold start shows the full-screen spinner', (
    tester,
  ) async {
    final repository = InMemoryRoomRepository(paired: true);
    await repository.createIdentity();
    final client = FakeRoomClient()..gate = Completer<void>();
    final controller = RoomController(repository, client);

    await tester.pumpWidget(shell(controller));
    await settle(tester);

    expect(controller.status, RoomStatus.connecting);
    expect(find.byType(RoomPage), findsNothing);
    expect(find.byType(CircularProgressIndicator), findsOneWidget);

    client.gate!.complete();
    await settle(tester);
    expect(find.byType(RoomPage), findsOneWidget);
  });
}
