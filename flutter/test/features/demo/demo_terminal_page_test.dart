import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/demo/presentation/demo_terminal_page.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/presentation/onboarding_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_conversation_view.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  WakelockPlusPlatformInterface.instance = _NoopWakelock();

  /// Loaded appearance preferences for the demo. The two terminal tests pin the
  /// Default view to the terminal (the Chat view is exercised on its own below);
  /// the demo's own default is Appearances's, which is Chat.
  Future<ThemeController> loadedThemeController({
    DefaultView defaultView = DefaultView.terminal,
  }) async {
    final controller = ThemeController(
      InMemoryThemePreferences(
        ThemePreferences(
          themeMode: ThemeMode.system,
          palette: AppPalette.catppuccin,
          defaultView: defaultView,
        ),
      ),
    );
    await controller.load();
    return controller;
  }

  /// Lets the surface's post-frame connect and the demo session's first writes
  /// land. Deliberately not `pumpAndSettle`: the demo session polls its status
  /// on a timer, so the tree never settles.
  Future<void> settleDemo(WidgetTester tester) async {
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));
  }

  String terminalText(WidgetTester tester) {
    final surface = tester.widget<TerminalSurface>(
      find.byType(TerminalSurface),
    );
    return surface.session.terminal.buffer.getText();
  }

  testWidgets('the demo runs its bundled session and opens no SSH client', (
    tester,
  ) async {
    final themeController = await loadedThemeController();
    await tester.pumpWidget(
      MaterialApp(
        home: DemoTerminalPage(
          themeController: themeController,
          // Throws on any use: the demo must never route a connect through it.
          sshRepository: NoNetworkTerminalRepository(),
        ),
      ),
    );
    await settleDemo(tester);

    expect(find.byType(TerminalSurface), findsOneWidget);
    // A failed connect would show the disconnect overlay; the demo session is
    // local, so the screen stays connected.
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
    expect(terminalText(tester), contains('demo@tunn.sh'));
  });

  testWidgets('the demo terminal answers a typed command', (tester) async {
    final themeController = await loadedThemeController();
    await tester.pumpWidget(
      MaterialApp(home: DemoTerminalPage(themeController: themeController)),
    );
    await settleDemo(tester);

    await tester.enterText(find.byType(TextField), 'help');
    await tester.pump();
    await tester.tap(find.byTooltip('Send'));
    await tester.pump(const Duration(milliseconds: 400));

    expect(terminalText(tester), contains('uname -a'));
  });

  testWidgets('the demo opens in the Chat view when Default view is Chat', (
    tester,
  ) async {
    final themeController = await loadedThemeController(
      defaultView: DefaultView.chat,
    );
    await tester.pumpWidget(
      MaterialApp(home: DemoTerminalPage(themeController: themeController)),
    );
    await settleDemo(tester);

    // The demo's shell reports a coding agent, so chat-first lands in the Chat
    // view; the terminal stays mounted underneath it.
    expect(find.byType(TerminalConversationView), findsOneWidget);
    expect(find.byType(TerminalSurface), findsOneWidget);
  });

  testWidgets('the room store is unchanged around the demo screen', (
    tester,
  ) async {
    final themeController = await loadedThemeController();
    final repository = InMemoryRoomRepository();
    final controller = RoomController(repository, FakeRoomClient());
    await controller.init();
    final identity = controller.identity;
    expect(controller.status, RoomStatus.needsSetup);
    expect(repository.createCount, 1);

    await tester.pumpWidget(
      MaterialApp(
        home: Builder(
          builder: (context) => OnboardingPage(
            controller: controller,
            palette: AppPalette.catppuccin,
            onOpenDemo: () => Navigator.of(context).push(
              MaterialPageRoute<void>(
                builder: (_) => DemoTerminalPage(themeController: themeController),
              ),
            ),
          ),
        ),
      ),
    );
    await tester.pump();

    // The onboarding body is a fill-and-scroll column, not a ListView; the demo
    // row sits under the pairing panel.
    await tester.drag(find.byType(SingleChildScrollView), const Offset(0, -800));
    await tester.pump();
    expect(find.text('Try the demo'), findsOneWidget);
    await tester.tap(find.text('Try the demo'));
    await settleDemo(tester);
    expect(find.byType(TerminalSurface), findsOneWidget);

    // Entering the demo left the store byte-identical.
    expect(controller.status, RoomStatus.needsSetup);
    expect(controller.identity, identity);
    expect(repository.identity, identity);
    expect(repository.createCount, 1);
    expect(repository.paired, isNull);
    expect(repository.relay, const RelayConfig());

    Navigator.of(tester.element(find.byType(DemoTerminalPage))).pop();
    await settleDemo(tester);

    // Leaving it does too.
    expect(find.text('Try the demo'), findsOneWidget);
    expect(repository.identity, identity);
    expect(repository.createCount, 1);
    expect(repository.paired, isNull);
    expect(controller.identity, identity);
  });
}
