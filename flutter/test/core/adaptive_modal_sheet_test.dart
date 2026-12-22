import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';

void main() {
  Future<void> pumpTrigger(
    WidgetTester tester, {
    required Size size,
    required VoidCallback onOpen,
  }) async {
    tester.view.physicalSize = size;
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Center(
            child: Builder(
              builder: (context) => ElevatedButton(
                onPressed: onOpen,
                child: const Text('Open'),
              ),
            ),
          ),
        ),
      ),
    );
  }

  testWidgets(
    'iPad wide dialog mode renders centered dialog without BottomSheet and dismisses on Escape',
    (tester) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      String? result;
      tester.view.physicalSize = const Size(1280, 800);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: Center(
              child: Builder(
                builder: (context) => ElevatedButton(
                  onPressed: () async {
                    result = await showTunnAdaptiveSheet<String>(
                      context: context,
                      maxWidth: 440,
                      builder: (sheetContext) => Padding(
                        padding: const EdgeInsets.all(20),
                        child: Column(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            const Text('Dialog body'),
                            TextButton(
                              onPressed: () =>
                                  Navigator.of(sheetContext).pop('confirmed'),
                              child: const Text('Confirm'),
                            ),
                          ],
                        ),
                      ),
                    );
                  },
                  child: const Text('Open'),
                ),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      expect(find.byKey(kAdaptiveDialogSurfaceKey), findsOneWidget);
      expect(find.byKey(kAdaptiveRightDrawerSurfaceKey), findsNothing);
      expect(find.byType(BottomSheet), findsNothing);
      expect(find.text('Dialog body'), findsOneWidget);

      final rect = tester.getRect(find.byKey(kAdaptiveDialogSurfaceKey));
      expect(rect.width, lessThanOrEqualTo(440.0));
      expect(rect.center.dx, closeTo(640.0, 1.0));
      expect(rect.center.dy, closeTo(400.0, 1.0));

      // Escape dismisses cleanly.
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await tester.pumpAndSettle();
      expect(find.byKey(kAdaptiveDialogSurfaceKey), findsNothing);
      expect(result, isNull);

      // Re-open and confirm value propagation.
      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Confirm'));
      await tester.pumpAndSettle();
      expect(result, 'confirmed');
    },
  );

  testWidgets(
    'iPad wide rightDrawer mode renders full-height right-aligned drawer without BottomSheet',
    (tester) async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      tester.view.physicalSize = const Size(1280, 800);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: Center(
              child: Builder(
                builder: (context) => ElevatedButton(
                  onPressed: () {
                    showTunnAdaptiveSheet<void>(
                      context: context,
                      widePresentation:
                          AdaptiveWidePresentation.rightDrawer,
                      drawerWidth: 420,
                      builder: (_) => const Padding(
                        padding: EdgeInsets.all(16),
                        child: Text('Drawer body'),
                      ),
                    );
                  },
                  child: const Text('Open'),
                ),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      expect(find.byKey(kAdaptiveRightDrawerSurfaceKey), findsOneWidget);
      expect(find.byKey(kAdaptiveDialogSurfaceKey), findsNothing);
      expect(find.byType(BottomSheet), findsNothing);
      expect(find.text('Drawer body'), findsOneWidget);

      final rect = tester.getRect(find.byKey(kAdaptiveRightDrawerSurfaceKey));
      expect(rect.right, closeTo(1280.0, 0.5));
      expect(rect.width, closeTo(420.0, 0.5));
      expect(rect.height, closeTo(800.0, 0.5));

      // Escape dismisses drawer.
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await tester.pumpAndSettle();
      expect(find.byKey(kAdaptiveRightDrawerSurfaceKey), findsNothing);
    },
  );

  testWidgets(
    'narrow (390x844) renders showModalBottomSheet for both dialog and rightDrawer modes',
    (tester) async {
      late BuildContext capturedContext;
      await pumpTrigger(
        tester,
        size: const Size(390, 844),
        onOpen: () {},
      );
      capturedContext = tester.element(find.text('Open'));

      // Dialog mode falls back to BottomSheet on narrow screens.
      final dialogFuture = showTunnAdaptiveSheet<void>(
        context: capturedContext,
        builder: (_) => const SizedBox(
          height: 200,
          child: Center(child: Text('Mobile sheet dialog')),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byType(BottomSheet), findsOneWidget);
      expect(find.byKey(kAdaptiveDialogSurfaceKey), findsNothing);
      expect(find.text('Mobile sheet dialog'), findsOneWidget);

      Navigator.of(capturedContext).pop();
      await tester.pumpAndSettle();
      await dialogFuture;

      // Right-drawer mode also falls back to BottomSheet on narrow screens.
      final drawerFuture = showTunnAdaptiveSheet<void>(
        context: capturedContext,
        widePresentation: AdaptiveWidePresentation.rightDrawer,
        builder: (_) => const SizedBox(
          height: 200,
          child: Center(child: Text('Mobile sheet drawer')),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byType(BottomSheet), findsOneWidget);
      expect(find.byKey(kAdaptiveRightDrawerSurfaceKey), findsNothing);
      expect(find.text('Mobile sheet drawer'), findsOneWidget);

      Navigator.of(capturedContext).pop();
      await tester.pumpAndSettle();
      await drawerFuture;
    },
  );
}
