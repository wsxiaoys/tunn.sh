import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/main.dart';

import 'support/test_doubles.dart';

void main() {
  testWidgets('unlocks into the room onboarding on a fresh install', (
    tester,
  ) async {
    final themeController = ThemeController(InMemoryThemePreferences());
    final roomController = RoomController(
      InMemoryRoomRepository(),
      FakeRoomClient(),
    );
    await tester.pumpWidget(
      TunnApp(
        lockController: AppLockController(AlwaysAuthenticates()),
        themeController: themeController,
        roomController: roomController,
        terminalRepository: NoNetworkTerminalRepository(),
        workspaceController: TerminalWorkspaceController(
          NoNetworkTerminalRepository(),
        ),
        sftpRepository: NoNetworkSftpRepository(),
        browserStorage: BrowserStorageRepository(MemoryKvStore()),
      ),
    );

    await tester.pumpAndSettle();

    expect(find.text('Join your room'), findsOneWidget);
    expect(find.text('Pair with your room'), findsOneWidget);
  });
}
