import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';

void main() {
  testWidgets('shows toast with default 2s duration', (tester) async {
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => TextButton(
              onPressed: () => showTunnToast(context, 'URL copied'),
              child: const Text('Trigger'),
            ),
          ),
        ),
      ),
    );

    await tester.tap(find.text('Trigger'));
    await tester.pump();

    expect(find.text('URL copied'), findsOneWidget);
    final snackBar = tester.widget<SnackBar>(find.byType(SnackBar));
    expect(snackBar.duration, kTunnToastDuration);
    expect(snackBar.duration, const Duration(seconds: 2));
  });

  testWidgets('safely no-ops when no ScaffoldMessenger is in context', (
    tester,
  ) async {
    late BuildContext bareContext;
    await tester.pumpWidget(
      Directionality(
        textDirection: TextDirection.ltr,
        child: Builder(
          builder: (context) {
            bareContext = context;
            return const SizedBox.shrink();
          },
        ),
      ),
    );

    expect(() => showTunnToast(bareContext, 'Ignored'), returnsNormally);
    await tester.pump();
    expect(find.byType(SnackBar), findsNothing);
  });

  testWidgets('rapid consecutive calls replace the current SnackBar', (
    tester,
  ) async {
    late BuildContext pageContext;
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) {
              pageContext = context;
              return const SizedBox.shrink();
            },
          ),
        ),
      ),
    );

    showTunnToast(pageContext, 'First toast');
    await tester.pump();
    expect(find.text('First toast'), findsOneWidget);

    showTunnToast(pageContext, 'Second toast');
    await tester.pumpAndSettle();

    expect(find.text('First toast'), findsNothing);
    expect(find.text('Second toast'), findsOneWidget);
  });

  testWidgets('supports optional action and custom duration', (tester) async {
    var undone = false;
    late BuildContext pageContext;
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) {
              pageContext = context;
              return const SizedBox.shrink();
            },
          ),
        ),
      ),
    );

    showTunnToast(
      pageContext,
      'Closed tab',
      action: SnackBarAction(
        label: 'Undo',
        onPressed: () => undone = true,
      ),
      duration: const Duration(seconds: 4),
    );
    await tester.pumpAndSettle();

    expect(find.text('Closed tab'), findsOneWidget);
    final snackBar = tester.widget<SnackBar>(find.byType(SnackBar));
    expect(snackBar.duration, const Duration(seconds: 4));

    await tester.tap(find.text('Undo'));
    await tester.pump();
    expect(undone, isTrue);
  });

  testWidgets('showTunnToastForMessenger safely no-ops when null or unmounted', (
    tester,
  ) async {
    expect(() => showTunnToastForMessenger(null, 'Ignored'), returnsNormally);

    ScaffoldMessengerState? captured;
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) {
              captured = ScaffoldMessenger.maybeOf(context);
              return const SizedBox.shrink();
            },
          ),
        ),
      ),
    );
    expect(captured, isNotNull);
    expect(captured!.mounted, isTrue);

    // Unmount the ScaffoldMessenger.
    await tester.pumpWidget(const SizedBox.shrink());
    expect(captured!.mounted, isFalse);

    expect(
      () => showTunnToastForMessenger(captured, 'After dispose'),
      returnsNormally,
    );
  });
}
