import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_url_sheet.dart';

void main() {
  Future<TerminalUrlAction?> showSheetAndTap(
    WidgetTester tester, {
    required TerminalUrlSheet sheet,
    required void Function() verifyButtons,
    required String tapLabel,
  }) async {
    TerminalUrlAction? result;
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => TextButton(
              onPressed: () async {
                result = await showModalBottomSheet<TerminalUrlAction>(
                  context: context,
                  builder: (_) => sheet,
                );
              },
              child: const Text('Show'),
            ),
          ),
        ),
      ),
    );
    await tester.tap(find.text('Show'));
    await tester.pumpAndSettle();

    verifyButtons();

    await tester.tap(find.text(tapLabel));
    await tester.pumpAndSettle();
    return result;
  }

  Finder outlinedButtonLabeled(String label) => find.ancestor(
    of: find.text(label),
    matching: find.byType(OutlinedButton),
  );

  Finder filledButtonLabeled(String label) =>
      find.ancestor(of: find.text(label), matching: find.byType(FilledButton));

  group('TerminalUrlSheet', () {
    testWidgets(
      'external link with in-app browser makes Open primary and External/Copy secondary',
      (tester) async {
        const sheet = TerminalUrlSheet(
          url: 'https://example.com/guide',
          external: true,
        );

        void verifyButtons() {
          expect(outlinedButtonLabeled('Copy'), findsOneWidget);
          expect(outlinedButtonLabeled('External'), findsOneWidget);
          expect(filledButtonLabeled('Open'), findsOneWidget);
          expect(find.text('Browser'), findsNothing);
        }

        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'Copy',
          ),
          TerminalUrlAction.copy,
        );
        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'External',
          ),
          TerminalUrlAction.openExternal,
        );
        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'Open',
          ),
          TerminalUrlAction.openInApp,
        );
      },
    );

    testWidgets(
      'external link without in-app browser falls back to External as primary',
      (tester) async {
        const sheet = TerminalUrlSheet(
          url: 'https://example.com/guide',
          external: true,
          canOpenInApp: false,
        );

        void verifyButtons() {
          expect(outlinedButtonLabeled('Copy'), findsOneWidget);
          expect(filledButtonLabeled('External'), findsOneWidget);
          expect(find.text('Open'), findsNothing);
        }

        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'Copy',
          ),
          TerminalUrlAction.copy,
        );
        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'External',
          ),
          TerminalUrlAction.openExternal,
        );
      },
    );

    testWidgets(
      'loopback link without dev preview shows Copy secondary and Open primary',
      (tester) async {
        const sheet = TerminalUrlSheet(
          url: 'http://box.tunn:5173',
          rewrittenFrom: 'http://localhost:5173',
        );

        void verifyButtons() {
          expect(outlinedButtonLabeled('Copy'), findsOneWidget);
          expect(filledButtonLabeled('Open'), findsOneWidget);
          expect(find.text('External'), findsNothing);
          expect(find.text('Open in Browser'), findsNothing);
        }

        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'Copy',
          ),
          TerminalUrlAction.copy,
        );
        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'Open',
          ),
          TerminalUrlAction.openInApp,
        );
      },
    );

    testWidgets(
      'rewritten loopback link hides External and uses unified Open primary label',
      (tester) async {
        const sheet = TerminalUrlSheet(
          url: 'http://box.tunn:5173',
          rewrittenFrom: 'http://localhost:5173',
        );

        void verifyButtons() {
          expect(outlinedButtonLabeled('Copy'), findsOneWidget);
          expect(filledButtonLabeled('Open'), findsOneWidget);
          expect(find.text('External'), findsNothing);
          expect(find.text('Preview'), findsNothing);
          expect(find.text('Rewritten from http://localhost:5173'), findsOneWidget);
        }

        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'Copy',
          ),
          TerminalUrlAction.copy,
        );
        expect(
          await showSheetAndTap(
            tester,
            sheet: sheet,
            verifyButtons: verifyButtons,
            tapLabel: 'Open',
          ),
          TerminalUrlAction.openInApp,
        );
      },
    );
  });
}
