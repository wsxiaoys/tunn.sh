import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  testWidgets('pinch zoom changes the terminal appearance font size', (
    tester,
  ) async {
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    final workspace = TerminalWorkspaceController(
      ImmediateTerminalRepository(FakeTerminalSession()),
    );
    addTearDown(workspace.dispose);
    workspace.open(buildHost('zoom'));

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

    final initialFontSize = themeController.terminalFontSize;
    final terminalCenter = tester.getCenter(find.byType(TerminalView));
    final firstFinger = await tester.createGesture(pointer: 1);
    final secondFinger = await tester.createGesture(pointer: 2);

    await firstFinger.down(terminalCenter.translate(-40, 0));
    await secondFinger.down(terminalCenter.translate(40, 0));
    await tester.pump();
    await firstFinger.moveTo(terminalCenter.translate(-80, 0));
    await secondFinger.moveTo(terminalCenter.translate(80, 0));
    await tester.pump();
    await firstFinger.up();
    await secondFinger.up();
    await tester.pump(const Duration(milliseconds: 300));

    expect(themeController.terminalFontSize, greaterThan(initialFontSize));
  });

  test('terminal font size supports the wider zoom range', () async {
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();

    await themeController.setTerminalFontSize(terminalFontSizeMin - 1);
    expect(themeController.terminalFontSize, terminalFontSizeMin);

    await themeController.setTerminalFontSize(terminalFontSizeMax + 1);
    expect(themeController.terminalFontSize, terminalFontSizeMax);
  });
}
