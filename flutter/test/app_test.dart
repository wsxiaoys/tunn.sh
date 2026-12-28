import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_banner.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/feedback/presentation/feedback_screenshot_host.dart';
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

  testWidgets(
    'does not rebuild MaterialApp or app-shell overlays on terminal preference changes, '
    'but rebuilds on palette and themeMode changes',
    (tester) async {
      final themeController = ThemeController(InMemoryThemePreferences());
      final roomController = RoomController(
        InMemoryRoomRepository(),
        FakeRoomClient(),
      );
      final session = FakeTerminalSession();
      final terminalRepo = FakeTerminalRepository.immediate(session);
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

      final initialApp = tester.widget<MaterialApp>(find.byType(MaterialApp));
      final initialFeedbackHost = tester.widget<FeedbackScreenshotHost>(
        find.byType(FeedbackScreenshotHost),
      );
      final initialAlertBanner = tester.widget<InAppAlertBanner>(
        find.byType(InAppAlertBanner),
      );

      // Mutating terminal-only preferences must not schedule any app-shell
      // rebuild or AnimatedTheme transition.
      await themeController.setTerminalInputLineMode(true);
      await themeController.setTerminalFontSize(18);
      await themeController.setTerminalAutoResize(true);
      await themeController.setTerminalEnterSequence(TerminalEnterSequence.lf);
      await themeController.setTerminalLastHarness('claude');
      await themeController.recordTerminalRecentFolder(
        'workstation-a',
        '/home/dev/project',
      );

      expect(tester.binding.hasScheduledFrame, isFalse);
      expect(tester.binding.transientCallbackCount, 0);

      await tester.pump();
      expect(
        identical(
          tester.widget<MaterialApp>(find.byType(MaterialApp)),
          initialApp,
        ),
        isTrue,
      );
      expect(
        identical(
          tester.widget<FeedbackScreenshotHost>(
            find.byType(FeedbackScreenshotHost),
          ),
          initialFeedbackHost,
        ),
        isTrue,
      );
      expect(
        identical(
          tester.widget<InAppAlertBanner>(find.byType(InAppAlertBanner)),
          initialAlertBanner,
        ),
        isTrue,
      );

      // _syncTerminalPreferences must still have synced workspace preferences.
      final opened = workspaceController.open(buildHost('workstation-a'));
      expect(opened.autoResize, isTrue);
      expect(opened.enterSequence, TerminalEnterSequence.lf);

      // Actual palette changes rebuild MaterialApp and app-shell theme hosts.
      await themeController.setPalette(AppPalette.nord);
      expect(tester.binding.hasScheduledFrame, isTrue);
      await tester.pump();

      final nordApp = tester.widget<MaterialApp>(find.byType(MaterialApp));
      expect(identical(nordApp, initialApp), isFalse);
      expect(
        identical(
          nordApp.theme,
          AppTheme.build(brightness: Brightness.light, palette: AppPalette.nord),
        ),
        isTrue,
      );
      expect(
        tester
            .widget<FeedbackScreenshotHost>(find.byType(FeedbackScreenshotHost))
            .palette,
        AppPalette.nord,
      );
      expect(
        tester.widget<InAppAlertBanner>(find.byType(InAppAlertBanner)).palette,
        AppPalette.nord,
      );

      // Actual themeMode changes rebuild MaterialApp with the new mode.
      await themeController.setThemeMode(ThemeMode.dark);
      await tester.pump();
      expect(
        tester.widget<MaterialApp>(find.byType(MaterialApp)).themeMode,
        ThemeMode.dark,
      );
      await tester.pumpAndSettle();
    },
  );
}
