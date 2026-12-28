import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';

void main() {
  group('TunnRefreshButton', () {
    testWidgets('renders icon when idle and invokes callback on tap', (
      tester,
    ) async {
      var taps = 0;
      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TunnRefreshButton(
              busy: false,
              onPressed: () => taps += 1,
            ),
          ),
        ),
      );

      expect(find.byIcon(Icons.refresh_rounded), findsOneWidget);
      expect(find.byType(CircularProgressIndicator), findsNothing);

      await tester.tap(find.byType(TunnRefreshButton));
      await tester.pump();
      expect(taps, 1);
    });

    testWidgets('shows spinner and disables tap while busy', (tester) async {
      var taps = 0;
      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TunnRefreshButton(
              busy: true,
              onPressed: () => taps += 1,
            ),
          ),
        ),
      );

      expect(find.byType(CircularProgressIndicator), findsOneWidget);
      expect(find.byIcon(Icons.refresh_rounded), findsNothing);

      await tester.tap(find.byType(TunnRefreshButton));
      await tester.pump();
      expect(taps, 0);
    });

    testWidgets(
      'suppresses duplicate spinner while staying disabled when suppressed',
      (tester) async {
        var taps = 0;
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TunnRefreshButton(
                busy: true,
                suppressed: true,
                onPressed: () => taps += 1,
              ),
            ),
          ),
        );

        expect(find.byType(CircularProgressIndicator), findsNothing);
        expect(find.byIcon(Icons.refresh_rounded), findsOneWidget);

        await tester.tap(find.byType(TunnRefreshButton));
        await tester.pump();
        expect(taps, 0);
      },
    );
  });

  group('TunnSurfaceOverlay', () {
    testWidgets('renders spinner, title, subtitle, and actions', (
      tester,
    ) async {
      var retried = false;
      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TunnSurfaceOverlay(
              loading: true,
              framedIndicator: true,
              title: 'Reconnecting…',
              subtitle: 'Will switch once the link returns.',
              actions: [
                FilledButton(
                  onPressed: () => retried = true,
                  child: const Text('Retry'),
                ),
              ],
            ),
          ),
        ),
      );

      expect(find.byType(CircularProgressIndicator), findsOneWidget);
      expect(find.text('Reconnecting…'), findsOneWidget);
      expect(find.text('Will switch once the link returns.'), findsOneWidget);

      await tester.tap(find.text('Retry'));
      expect(retried, isTrue);
    });
  });

}
