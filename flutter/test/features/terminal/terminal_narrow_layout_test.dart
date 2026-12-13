import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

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

    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.noNetwork(),
    );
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
                  keyboardUp: keyboardInset > 0,
                  onDismissKeyboard: () {},
                  onOpenTabs: () {},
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

    // The full arrow pad is pinned inside the drawer, so it only appears once
    // it opens (the collapsed strip carries just Up / Down).
    expect(find.byKey(keyboardBarArrowsKey), findsNothing);
    expect(find.byIcon(Icons.keyboard_arrow_left_rounded), findsNothing);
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
    // With the keyboard up the dismiss control joins the bar, left of the
    // toggle, and the bar still fits the phone width.
    final dismiss = find.byKey(keyboardBarDismissKey);
    expect(dismiss, findsOneWidget);
    expect(
      tester.getRect(dismiss).right,
      lessThanOrEqualTo(tester.getRect(find.byKey(keyboardBarToggleKey)).left),
    );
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
      FakeTerminalRepository.noNetwork(),
    );
    addTearDown(workspace.dispose);
    workspace.open(buildHost('input-line-narrow'));

    await tester.pumpWidget(
      MaterialApp(
        home: TerminalPage(
          workspace: workspace,
          themeController: themeController,
          sftpRepository: NoNetworkSftpRepository(),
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
