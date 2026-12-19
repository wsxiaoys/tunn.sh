import 'package:flutter_test/flutter_test.dart';

/// Pumps frames until [finder] matches at least one widget, then settles.
Future<void> pumpUntilFound(
  WidgetTester tester,
  Finder finder, {
  Duration timeout = const Duration(seconds: 5),
}) async {
  final deadline = DateTime.now().add(timeout);
  while (DateTime.now().isBefore(deadline)) {
    await tester.pump();
    if (finder.evaluate().isNotEmpty) {
      await tester.pumpAndSettle();
      return;
    }
    await tester.runAsync(
      () => Future<void>.delayed(const Duration(milliseconds: 10)),
    );
  }
  await tester.pumpAndSettle();
  expect(finder, findsOneWidget);
}

/// Pumps frames until [predicate] returns true.
///
/// By default one frame is pumped before [predicate] is checked. Pass
/// [checkFirst] to test [predicate] before the first pump, for callers that
/// must not advance a frame when the condition is already satisfied.
Future<void> pumpUntilCondition(
  WidgetTester tester,
  bool Function() predicate, {
  Duration timeout = const Duration(seconds: 5),
  Duration? pumpDuration,
  Duration pollInterval = const Duration(milliseconds: 10),
  bool settle = false,
  bool checkFirst = false,
  String? reason,
}) async {
  final deadline = DateTime.now().add(timeout);
  while (DateTime.now().isBefore(deadline)) {
    if (checkFirst && predicate()) {
      if (settle) {
        await tester.pumpAndSettle();
      }
      return;
    }
    await tester.pump(pumpDuration);
    if (predicate()) {
      if (settle) {
        await tester.pumpAndSettle();
      }
      return;
    }
    await tester.runAsync(() => Future<void>.delayed(pollInterval));
  }
  if (settle) {
    await tester.pumpAndSettle();
  }
  expect(predicate(), isTrue, reason: reason);
}
