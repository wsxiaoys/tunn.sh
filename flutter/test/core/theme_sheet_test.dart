import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/theme_sheet.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';

import '../support/core_doubles.dart';

void main() {
  testWidgets('appearance sheet toggles terminal mouse input', (tester) async {
    final controller = ThemeController(InMemoryThemePreferences());
    await controller.load();

    await tester.pumpWidget(
      MaterialApp(
        home: Builder(
          builder: (context) {
            return Scaffold(
              body: Center(
                child: FilledButton(
                  onPressed: () {
                    unawaited(
                      showThemeSheet(context: context, controller: controller),
                    );
                  },
                  child: const Text('Appearance'),
                ),
              ),
            );
          },
        ),
      ),
    );

    await tester.tap(find.text('Appearance'));
    await tester.pumpAndSettle();
    await tester.scrollUntilVisible(
      find.text('Send mouse taps'),
      120,
      scrollable: find.byType(Scrollable).last,
    );
    await tester.pumpAndSettle();

    expect(find.text('Send mouse taps'), findsOneWidget);
    expect(controller.terminalMouseInput, isTrue);

    await tester.tap(find.text('Send mouse taps'));
    await tester.pumpAndSettle();

    expect(controller.terminalMouseInput, isFalse);
  });

  testWidgets('appearance sheet changes terminal enter sequence', (
    tester,
  ) async {
    final controller = ThemeController(InMemoryThemePreferences());
    await controller.load();

    await tester.pumpWidget(
      MaterialApp(
        home: Builder(
          builder: (context) {
            return Scaffold(
              body: Center(
                child: FilledButton(
                  onPressed: () {
                    unawaited(
                      showThemeSheet(context: context, controller: controller),
                    );
                  },
                  child: const Text('Appearance'),
                ),
              ),
            );
          },
        ),
      ),
    );

    await tester.tap(find.text('Appearance'));
    await tester.pumpAndSettle();
    await tester.scrollUntilVisible(
      find.text('Enter sends'),
      120,
      scrollable: find.byType(Scrollable).last,
    );
    await tester.pumpAndSettle();

    expect(controller.terminalEnterSequence, TerminalEnterSequence.cr);

    await tester.tap(find.text('CRLF'));
    await tester.pumpAndSettle();

    expect(controller.terminalEnterSequence, TerminalEnterSequence.crlf);
  });

  testWidgets('key row editor adds and saves a custom text key', (
    tester,
  ) async {
    final controller = ThemeController(InMemoryThemePreferences());
    await controller.load();

    await tester.pumpWidget(
      MaterialApp(
        home: Builder(
          builder: (context) {
            return Scaffold(
              body: Center(
                child: FilledButton(
                  onPressed: () {
                    unawaited(
                      showThemeSheet(context: context, controller: controller),
                    );
                  },
                  child: const Text('Appearance'),
                ),
              ),
            );
          },
        ),
      ),
    );

    await tester.tap(find.text('Appearance'));
    await tester.pumpAndSettle();
    await tester.ensureVisible(find.widgetWithText(TextButton, 'Edit'));
    await tester.pumpAndSettle();
    final initialCount = controller.terminalKeyboardRows.first.items.length;
    await tester.tap(find.widgetWithText(TextButton, 'Edit'));
    await tester.pumpAndSettle();
    expect(find.text('Key Rows (1)'), findsOneWidget);

    await tester.tap(find.byTooltip('Edit keys'));
    await tester.pumpAndSettle();
    expect(find.text('Row 1 Keys ($initialCount)'), findsOneWidget);

    await tester.drag(
      find.byType(ReorderableListView).last,
      const Offset(0, -500),
    );
    await tester.pumpAndSettle();
    await tester.tap(find.widgetWithText(ActionChip, 'Custom'));
    await tester.pumpAndSettle();

    await tester.enterText(find.byType(TextField).at(0), 'gs');
    await tester.enterText(find.byType(TextField).at(1), 'git status');
    await tester.tap(find.widgetWithText(FilledButton, 'Add'));
    await tester.pumpAndSettle();
    expect(find.text('gs'), findsOneWidget);
    expect(find.text('Row 1 Keys (${initialCount + 1})'), findsOneWidget);
    expect(
      controller.terminalKeyboardRows.first.items.length,
      initialCount + 1,
    );
    expect(tester.getTopLeft(find.text('gs')).dy, greaterThanOrEqualTo(0));
    expect(
      tester.getBottomRight(find.text('gs')).dy,
      lessThanOrEqualTo(
        tester.view.physicalSize.height / tester.view.devicePixelRatio,
      ),
    );

    await tester.tap(find.widgetWithText(FilledButton, 'Done').last);
    await tester.pumpAndSettle();

    final custom = controller.terminalKeyboardRows.first.items.first;
    expect(custom.kind, TerminalKeyboardItemKind.customText);
    expect(custom.label, 'gs');
    expect(custom.text, 'git status');
  });

  testWidgets(
    'appearance sheet renders extraSection between Terminal and Palette when provided and omits it when null',
    (tester) async {
      final controller = ThemeController(InMemoryThemePreferences());
      await controller.load();

      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) => Scaffold(
              body: Column(
                mainAxisAlignment: MainAxisAlignment.center,
                children: [
                  FilledButton(
                    onPressed: () {
                      unawaited(
                        showThemeSheet(
                          context: context,
                          controller: controller,
                          extraSection: const Text(
                            'Extra Section Content',
                            key: ValueKey('extra-section-marker'),
                          ),
                        ),
                      );
                    },
                    child: const Text('With Extra'),
                  ),
                  FilledButton(
                    onPressed: () {
                      unawaited(
                        showThemeSheet(
                          context: context,
                          controller: controller,
                        ),
                      );
                    },
                    child: const Text('Without Extra'),
                  ),
                ],
              ),
            ),
          ),
        ),
      );

      // With extraSection provided
      await tester.tap(find.text('With Extra'));
      await tester.pumpAndSettle();

      final navigationFinder = find.byKey(
        const ValueKey('appearance-show-inbox-tab-toggle'),
      );
      final extraFinder = find.byKey(const ValueKey('extra-section-marker'));
      final paletteFinder = find.text('PALETTE');
      await tester.scrollUntilVisible(
        navigationFinder,
        120,
        scrollable: find.byType(Scrollable).first,
      );
      await tester.pumpAndSettle();

      expect(navigationFinder, findsOneWidget);
      expect(extraFinder, findsOneWidget);
      expect(paletteFinder, findsOneWidget);
      // Extra section sits between Navigation (Show Inbox tab) and Palette.
      expect(
        tester.getTopLeft(extraFinder).dy,
        greaterThan(tester.getTopLeft(navigationFinder).dy),
      );
      expect(
        tester.getTopLeft(paletteFinder).dy,
        greaterThan(tester.getTopLeft(extraFinder).dy),
      );

      // Dismiss sheet
      Navigator.of(tester.element(paletteFinder)).pop();
      await tester.pumpAndSettle();

      // Without extraSection (null)
      await tester.tap(find.text('Without Extra'));
      await tester.pumpAndSettle();
      await tester.scrollUntilVisible(
        find.text('PALETTE'),
        120,
        scrollable: find.byType(Scrollable).last,
      );
      await tester.pumpAndSettle();

      expect(extraFinder, findsNothing);
    },
  );

  testWidgets(
    'appearance sheet renders Show Inbox tab toggle OFF by default and updates ThemeController',
    (tester) async {
      final controller = ThemeController(InMemoryThemePreferences());
      await controller.load();

      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) {
              return Scaffold(
                body: Center(
                  child: FilledButton(
                    onPressed: () {
                      unawaited(
                        showThemeSheet(
                          context: context,
                          controller: controller,
                        ),
                      );
                    },
                    child: const Text('Appearance'),
                  ),
                ),
              );
            },
          ),
        ),
      );

      await tester.tap(find.text('Appearance'));
      await tester.pumpAndSettle();

      final toggleFinder = find.byKey(
        const ValueKey('appearance-show-inbox-tab-toggle'),
      );
      await tester.scrollUntilVisible(
        find.text('NAVIGATION'),
        120,
        scrollable: find.byType(Scrollable).first,
      );
      await tester.pumpAndSettle();

      expect(find.text('NAVIGATION'), findsOneWidget);
      expect(toggleFinder, findsOneWidget);
      expect(find.text('Show Inbox tab'), findsOneWidget);
      expect(
        find.text(
          'Show the Inbox tab in the bottom bar. Turn off to open directly to Room.',
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: toggleFinder,
          matching: find.byIcon(Icons.inbox_outlined),
        ),
        findsOneWidget,
      );
      expect(tester.widget<SwitchListTile>(toggleFinder).value, isFalse);
      expect(controller.showInboxTab, isFalse);

      await tester.tap(toggleFinder);
      await tester.pumpAndSettle();
      expect(controller.showInboxTab, isTrue);
      expect(tester.widget<SwitchListTile>(toggleFinder).value, isTrue);

      await tester.tap(toggleFinder);
      await tester.pumpAndSettle();
      expect(controller.showInboxTab, isFalse);
      expect(tester.widget<SwitchListTile>(toggleFinder).value, isFalse);
    },
  );
}
