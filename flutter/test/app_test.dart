import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/main.dart';

import 'support/core_doubles.dart';
import 'support/room_doubles.dart';
import 'support/sftp_doubles.dart';
import 'support/terminal_doubles.dart';

void main() {
  testWidgets('boots into the room onboarding on a fresh install', (
    tester,
  ) async {
    final themeController = ThemeController(InMemoryThemePreferences());
    final roomController = RoomController(
      InMemoryRoomRepository(),
      FakeRoomClient(),
    );
    final terminalRepo = FakeTerminalRepository.noNetwork();
    final workspaceController = TerminalWorkspaceController(terminalRepo);
    final deps = AppDependencies.create(
      themeController: themeController,
      roomController: roomController,
      terminalRepository: terminalRepo,
      workspaceController: workspaceController,
      sftpRepository: NoNetworkSftpRepository(),
      browserStorage: BrowserStorageRepository(MemoryKvStore()),
    );
    addTearDown(() {
      deps.dispose();
      workspaceController.dispose();
      roomController.dispose();
      themeController.dispose();
    });

    await tester.pumpWidget(TunnApp(deps: deps));

    await tester.pumpAndSettle();

    expect(find.text('Join your room'), findsOneWidget);
    expect(find.text('Pair with your room'), findsOneWidget);
  });
}
