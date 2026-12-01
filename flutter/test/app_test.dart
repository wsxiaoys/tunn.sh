import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/host_key_prompt_coordinator.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/main.dart';
import 'package:flutter_test/flutter_test.dart';

import 'support/test_doubles.dart';

void main() {
  testWidgets('unlocks into the room onboarding on a fresh install', (
    tester,
  ) async {
    final promptCoordinator = HostKeyPromptCoordinator();
    final verifier = NoopVerifier();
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
        hostKeyVerifier: verifier,
        promptCoordinator: promptCoordinator,
        sftpRepository: NoNetworkSftpRepository(),
        uploadManifestRepository: InMemoryUploadManifest(),
        browserStorage: BrowserStorageRepository(MemoryKvStore()),
      ),
    );

    await tester.pumpAndSettle();

    expect(find.text('Join your room'), findsOneWidget);
    expect(find.text('Add this public key to your room'), findsOneWidget);
  });
}
