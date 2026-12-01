import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  Future<void> pumpTerminalChrome(
    WidgetTester tester, {
    double keyboardInset = 0,
  }) async {
    tester.view.physicalSize = const Size(390 * 3, 844 * 3);
    tester.view.devicePixelRatio = 3.0;
    tester.view.padding = const FakeViewPadding(top: 47 * 3, bottom: 34 * 3);
    if (keyboardInset > 0) {
      tester.view.viewInsets = FakeViewPadding(bottom: keyboardInset * 3);
    }
    addTearDown(tester.view.reset);

    final workspace = TerminalWorkspaceController(NoNetworkTerminalRepository());
    addTearDown(workspace.dispose);
    final session = workspace.open(buildHost('narrow'));
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: SafeArea(
            child: Column(
              children: [
                TerminalHeader(
                  session: session,
                  palette: AppPalette.catppuccin,
                  brightness: Brightness.dark,
                  onBack: () {},
                ),
                const Expanded(child: SizedBox.expand()),
                TerminalKeyboardBar(
                  controller: session,
                  focusNode: focusNode,
                  palette: AppPalette.catppuccin,
                  brightness: Brightness.dark,
                  rows: const [
                    TerminalKeyboardRow(
                      items: [
                        TerminalKeyboardItem.builtIn(
                          TerminalKeyboardAction.control,
                        ),
                        TerminalKeyboardItem.builtIn(
                          TerminalKeyboardAction.escape,
                        ),
                        TerminalKeyboardItem.builtIn(
                          TerminalKeyboardAction.tab,
                        ),
                        TerminalKeyboardItem.builtIn(
                          TerminalKeyboardAction.arrowLeft,
                        ),
                        TerminalKeyboardItem.builtIn(
                          TerminalKeyboardAction.arrowUp,
                        ),
                        TerminalKeyboardItem.builtIn(
                          TerminalKeyboardAction.arrowDown,
                        ),
                        TerminalKeyboardItem.builtIn(
                          TerminalKeyboardAction.arrowRight,
                        ),
                      ],
                    ),
                  ],
                  globalSnippets: const [],
                  fullscreen: false,
                  onToggleFullscreen: () {},
                  onEnterMuxerScrollMode: () {},
                  onExitMuxerScrollMode: () {},
                  muxer: null,
                  muxerPrefixKey: MuxerPrefixKey.controlB,
                  muxerScrollMode: false,
                ),
              ],
            ),
          ),
        ),
      ),
    );
    await tester.pumpAndSettle();
  }

  testWidgets('terminal chrome fits an iPhone portrait', (tester) async {
    await pumpTerminalChrome(tester);

    expect(tester.takeException(), isNull);
    expect(find.text('Ctrl'), findsOneWidget);
    expect(find.text('Esc'), findsOneWidget);
    expect(find.text('Tab'), findsOneWidget);

    // Arrows are pinned inside the drawer, so they only appear once it opens.
    expect(find.byKey(keyboardBarArrowsKey), findsNothing);
    await tester.tap(find.byKey(keyboardBarToggleKey));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    final arrows = find.byKey(keyboardBarArrowsKey);
    expect(arrows, findsOneWidget);
    for (final icon in const [
      Icons.keyboard_arrow_up_rounded,
      Icons.keyboard_arrow_down_rounded,
      Icons.keyboard_arrow_left_rounded,
      Icons.keyboard_arrow_right_rounded,
    ]) {
      expect(
        find.descendant(of: arrows, matching: find.byIcon(icon)),
        findsOneWidget,
        reason: '$icon',
      );
    }
  });

  testWidgets('keyboard bar keeps its controls with a soft-keyboard inset', (
    tester,
  ) async {
    await pumpTerminalChrome(tester, keyboardInset: 336);

    expect(tester.takeException(), isNull);
    expect(find.text('Ctrl'), findsOneWidget);
    expect(find.text('Esc'), findsOneWidget);
    expect(find.text('Tab'), findsOneWidget);
    // The one-tap hide-keyboard affordance appears while the keyboard is up.
    expect(find.byTooltip('Hide keyboard'), findsOneWidget);
  });

  testWidgets('Input line page fits an iPhone portrait with the keyboard up', (
    tester,
  ) async {
    tester.view.physicalSize = const Size(390 * 3, 844 * 3);
    tester.view.devicePixelRatio = 3.0;
    tester.view.padding = const FakeViewPadding(top: 47 * 3, bottom: 34 * 3);
    tester.view.viewInsets = const FakeViewPadding(bottom: 336 * 3);
    addTearDown(tester.view.reset);

    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    addTearDown(workspace.dispose);
    workspace.open(buildHost('input-line-narrow'));

    await tester.pumpWidget(
      MaterialApp(
        home: TerminalPage(
          workspace: workspace,
          themeController: themeController,
          sftpRepository: NoNetworkSftpRepository(),
          uploadManifestRepository: InMemoryUploadManifest(),
        ),
      ),
    );
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));

    expect(tester.takeException(), isNull);
    expect(find.byType(TextField), findsOneWidget);
    expect(find.byType(TerminalKeyboardBar), findsOneWidget);
  });
}
