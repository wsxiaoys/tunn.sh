import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_float_route.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_viewer_page.dart';

import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

TerminalSessionController _buildSessionController() {
  final sftp = FakeSftpSession(
    home: '/home/u',
    tree: {
      '/home/u/repo': const [
        SftpEntry(
          name: 'README.md',
          path: '/home/u/repo/README.md',
          kind: SftpEntryKind.file,
          size: 32,
        ),
      ],
    },
    files: {
      '/home/u/repo/README.md': Uint8List.fromList(
        utf8.encode('# Hello\n\nFloating route test.\n'),
      ),
    },
    listMissingAsEmpty: true,
  );
  final aux = ControllableAuxSession(
    sftpSession: sftp,
    state: const TermState(cwd: '/home/u/repo'),
    execResults: const {},
  );
  return TerminalSessionController(
    host: buildHost('node-a'),
    repository: FakeTerminalRepository.mapped({'node-a': aux}),
  );
}

void main() {
  group('terminalFloatingTargetAlignment', () {
    test('maps left and right edges with clamped vertical fractions', () {
      expect(
        terminalFloatingTargetAlignment(TerminalFloatingDockEdge.left, 0.0),
        const Alignment(-0.96, -0.72),
      );
      expect(
        terminalFloatingTargetAlignment(TerminalFloatingDockEdge.right, 1.0),
        const Alignment(0.96, 0.72),
      );
      expect(
        terminalFloatingTargetAlignment(TerminalFloatingDockEdge.right, 0.5),
        const Alignment(0.96, 0.0),
      );
      expect(
        terminalFloatingTargetAlignment(TerminalFloatingDockEdge.left, -0.4),
        const Alignment(-0.96, -0.72),
      );
      expect(
        terminalFloatingTargetAlignment(TerminalFloatingDockEdge.right, 1.8),
        const Alignment(0.96, 0.72),
      );
    });
  });

  group('TerminalFloatablePageRoute', () {
    testWidgets('uses shrink-toward-dock transition on popAsFloat', (
      tester,
    ) async {
      final expectedAlignment = terminalFloatingTargetAlignment(
        TerminalFloatingDockEdge.left,
        0.25,
      );
      late TerminalFloatablePageRoute<String> pushedRoute;
      String? popResult;

      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) => Scaffold(
              body: TextButton(
                onPressed: () {
                  pushedRoute = TerminalFloatablePageRoute<String>(
                    floatTargetAlignment: () => expectedAlignment,
                    builder: (pageContext) => Scaffold(
                      body: TextButton(
                        onPressed: () {
                          TerminalFloatablePageRoute.popAsFloat<String>(
                            pageContext,
                            result: 'floated',
                          );
                        },
                        child: const Text('Float now'),
                      ),
                    ),
                  );
                  unawaited(
                    Navigator.of(context).push<String>(pushedRoute).then((
                      value,
                    ) {
                      popResult = value;
                    }),
                  );
                },
                child: const Text('Open'),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 120));
      expect(pushedRoute.isPoppingAsFloat, isFalse);
      expect(
        find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
        findsNothing,
      );

      await tester.pumpAndSettle();
      expect(find.text('Float now'), findsOneWidget);

      await tester.tap(find.text('Float now'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 120));

      expect(pushedRoute.isPoppingAsFloat, isTrue);
      final shrinkFinder = find.byKey(
        TerminalFloatablePageRoute.shrinkTransitionKey,
      );
      expect(shrinkFinder, findsOneWidget);

      final transform = tester.widget<Transform>(shrinkFinder);
      expect(transform.alignment, expectedAlignment);
      final scaleX = transform.transform.storage[0];
      final scaleY = transform.transform.storage[5];
      expect(scaleX, lessThan(1.0));
      expect(scaleX, greaterThan(0.14));
      expect(scaleY, closeTo(scaleX, 1e-6));

      final clip = tester.widget<ClipRRect>(
        find.descendant(of: shrinkFinder, matching: find.byType(ClipRRect)),
      );
      final resolvedRadius = clip.borderRadius.resolve(TextDirection.ltr);
      expect(resolvedRadius.topLeft.x, greaterThan(0.0));

      await tester.pumpAndSettle();
      expect(popResult, 'floated');
      expect(find.text('Open'), findsOneWidget);
    });

    testWidgets('keeps default transition on normal Navigator.pop', (
      tester,
    ) async {
      late TerminalFloatablePageRoute<String> pushedRoute;
      String? popResult;

      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) => Scaffold(
              body: TextButton(
                onPressed: () {
                  pushedRoute = TerminalFloatablePageRoute<String>(
                    builder: (pageContext) => Scaffold(
                      body: TextButton(
                        onPressed: () =>
                            Navigator.of(pageContext).pop('backed'),
                        child: const Text('Back now'),
                      ),
                    ),
                  );
                  unawaited(
                    Navigator.of(context).push<String>(pushedRoute).then((
                      value,
                    ) {
                      popResult = value;
                    }),
                  );
                },
                child: const Text('Open'),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Back now'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 120));

      expect(pushedRoute.isPoppingAsFloat, isFalse);
      expect(
        find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
        findsNothing,
      );

      await tester.pumpAndSettle();
      expect(popResult, 'backed');
    });

    testWidgets('skips shrink transform when disableAnimations is true', (
      tester,
    ) async {
      late TerminalFloatablePageRoute<bool> pushedRoute;

      await tester.pumpWidget(
        MaterialApp(
          builder: (context, child) => MediaQuery(
            data: MediaQuery.of(context).copyWith(disableAnimations: true),
            child: child!,
          ),
          home: Builder(
            builder: (context) => Scaffold(
              body: TextButton(
                onPressed: () {
                  pushedRoute = TerminalFloatablePageRoute<bool>(
                    builder: (pageContext) => Scaffold(
                      body: TextButton(
                        onPressed: () {
                          TerminalFloatablePageRoute.popAsFloat<bool>(
                            pageContext,
                            result: false,
                          );
                        },
                        child: const Text('Float reduced motion'),
                      ),
                    ),
                  );
                  unawaited(Navigator.of(context).push<bool>(pushedRoute));
                },
                child: const Text('Open'),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Float reduced motion'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 120));

      expect(pushedRoute.isPoppingAsFloat, isTrue);
      expect(
        find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
        findsNothing,
      );

      await tester.pumpAndSettle();
      expect(find.text('Open'), findsOneWidget);
    });

    testWidgets(
      'canTransitionFrom returns false so underlying iOS route does not shift',
      (tester) async {
        final previousRoute = MaterialPageRoute<void>(
          builder: (_) => const SizedBox.shrink(),
        );
        final floatRoute = TerminalFloatablePageRoute<void>(
          builder: (_) => const SizedBox.shrink(),
        );
        expect(floatRoute.canTransitionFrom(previousRoute), isFalse);
      },
    );

    testWidgets('popAsFloat resets flag when maybePop is vetoed by PopScope', (
      tester,
    ) async {
      late TerminalFloatablePageRoute<void> pushedRoute;
      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) => TextButton(
              onPressed: () {
                pushedRoute = TerminalFloatablePageRoute<void>(
                  builder: (routeContext) => PopScope(
                    canPop: false,
                    child: TextButton(
                      onPressed: () =>
                          TerminalFloatablePageRoute.popAsFloat<void>(
                            routeContext,
                          ),
                      child: const Text('Float blocked'),
                    ),
                  ),
                );
                unawaited(Navigator.of(context).push(pushedRoute));
              },
              child: const Text('Open'),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Float blocked'));
      await tester.pumpAndSettle();

      expect(pushedRoute.isPoppingAsFloat, isFalse);
      expect(find.text('Float blocked'), findsOneWidget);
    });

    testWidgets('popAsFloat ignores rapid second call on the same route', (
      tester,
    ) async {
      final results = <bool>[];
      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) => TextButton(
              onPressed: () {
                unawaited(
                  Navigator.of(context).push(
                    TerminalFloatablePageRoute<void>(
                      builder: (routeContext) => TextButton(
                        onPressed: () {
                          results.add(
                            TerminalFloatablePageRoute.popAsFloat<void>(
                              routeContext,
                            ),
                          );
                          results.add(
                            TerminalFloatablePageRoute.popAsFloat<void>(
                              routeContext,
                            ),
                          );
                        },
                        child: const Text('Float twice'),
                      ),
                    ),
                  ),
                );
              },
              child: const Text('Open'),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Float twice'));
      await tester.pumpAndSettle();

      expect(results, [true, false]);
      expect(find.text('Open'), findsOneWidget);
    });
  });

  group('Floatable viewers integration', () {
    testWidgets(
      'TerminalFileViewerPage float button shrinks while back button does not',
      (tester) async {
        final session = _buildSessionController();
        addTearDown(session.dispose);
        final palette = AppPalette.values.first;
        final targetAlignment = terminalFloatingTargetAlignment(
          TerminalFloatingDockEdge.right,
          0.6,
        );
        final floatedItems = <TerminalFloatingItem>[];

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: TextButton(
                  onPressed: () {
                    unawaited(
                      showTerminalFileViewer(
                        context: context,
                        session: session,
                        palette: palette,
                        brightness: Brightness.dark,
                        path: '/home/u/repo/README.md',
                        initialFloatingItem: TerminalFloatingItem(
                          id: TerminalFloatingItem.idFor(
                            '/home/u/repo/README.md',
                          ),
                          nodeId: 'node-a',
                          path: '/home/u/repo/README.md',
                          title: 'README.md',
                          subtitle: '~/repo',
                          cachedText: '# Hello\n\nCached text.\n',
                          floatedAt: DateTime(2026),
                        ),
                        onFloatItem: floatedItems.add,
                        floatTargetAlignment: () => targetAlignment,
                      ),
                    );
                  },
                  child: const Text('Open File'),
                ),
              ),
            ),
          ),
        );

        // Float path -> shrink transition.
        await tester.tap(find.text('Open File'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 120));

        expect(floatedItems, hasLength(1));
        final shrinkFinder = find.byKey(
          TerminalFloatablePageRoute.shrinkTransitionKey,
        );
        expect(shrinkFinder, findsOneWidget);
        final transform = tester.widget<Transform>(shrinkFinder);
        expect(transform.alignment, targetAlignment);
        expect(transform.transform.storage[0], lessThan(1.0));
        expect(transform.transform.storage[5], lessThan(1.0));

        await tester.pumpAndSettle();
        expect(find.text('Open File'), findsOneWidget);

        // Back path -> default transition (no shrink).
        await tester.tap(find.text('Open File'));
        await tester.pumpAndSettle();
        await tester.tap(find.byTooltip('Back'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 120));

        expect(shrinkFinder, findsNothing);
        await tester.pumpAndSettle();
        expect(find.text('Open File'), findsOneWidget);
      },
    );

    testWidgets(
      'TerminalDiffViewerPage float button shrinks while back button does not',
      (tester) async {
        final session = _buildSessionController();
        addTearDown(session.dispose);
        final palette = AppPalette.values.first;
        final targetAlignment = terminalFloatingTargetAlignment(
          TerminalFloatingDockEdge.left,
          0.3,
        );
        final floatedItems = <TerminalFloatingItem>[];

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: TextButton(
                  onPressed: () {
                    unawaited(
                      showTerminalDiffViewer(
                        context: context,
                        session: session,
                        palette: palette,
                        brightness: Brightness.dark,
                        path: '/home/u/repo/lib/app.dart',
                        repo: '/home/u/repo',
                        initialFloatingItem: TerminalFloatingItem(
                          id: TerminalFloatingItem.idForDiff(
                            '/home/u/repo/lib/app.dart',
                            staged: false,
                          ),
                          nodeId: 'node-a',
                          path: '/home/u/repo/lib/app.dart',
                          title: 'app.dart',
                          subtitle: 'Diff · ~/repo/lib',
                          kind: TerminalFloatingItemKind.diff,
                          diffRepo: '/home/u/repo',
                          cachedText: '@@ -1 +1 @@\n-old\n+new\n',
                          floatedAt: DateTime(2026),
                        ),
                        onFloatItem: floatedItems.add,
                        floatTargetAlignment: () => targetAlignment,
                      ),
                    );
                  },
                  child: const Text('Open Diff'),
                ),
              ),
            ),
          ),
        );

        // Float path -> shrink transition.
        await tester.tap(find.text('Open Diff'));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('terminal-diff-viewer-minimize')),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 120));

        expect(floatedItems, hasLength(1));
        final shrinkFinder = find.byKey(
          TerminalFloatablePageRoute.shrinkTransitionKey,
        );
        expect(shrinkFinder, findsOneWidget);
        final transform = tester.widget<Transform>(shrinkFinder);
        expect(transform.alignment, targetAlignment);
        expect(transform.transform.storage[0], lessThan(1.0));
        expect(transform.transform.storage[5], lessThan(1.0));

        await tester.pumpAndSettle();
        expect(find.text('Open Diff'), findsOneWidget);

        // Back path -> default transition (no shrink).
        await tester.tap(find.text('Open Diff'));
        await tester.pumpAndSettle();
        await tester.tap(find.byTooltip('Back'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 120));

        expect(shrinkFinder, findsNothing);
        await tester.pumpAndSettle();
        expect(find.text('Open Diff'), findsOneWidget);
      },
    );

    testWidgets(
      'showTerminalDevPreview markPopAsFloat shrinks while back button does not',
      (tester) async {
        final sessionListenable = ValueNotifier<TerminalDevPreviewSession>(
          mockTerminalDevPreviewSession(),
        );
        addTearDown(sessionListenable.dispose);
        final palette = AppPalette.values.first;
        final targetAlignment = terminalFloatingTargetAlignment(
          TerminalFloatingDockEdge.right,
          0.75,
        );
        MaterialPageRoute<bool>? activeRoute;
        bool? lastMinimized;

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: TextButton(
                  onPressed: () {
                    unawaited(
                      showTerminalDevPreview(
                        context: context,
                        sessionListenable: sessionListenable,
                        palette: palette,
                        brightness: Brightness.dark,
                        floatTargetAlignment: () => targetAlignment,
                        onRouteCreated: (route) => activeRoute = route,
                        onFloat: () {
                          final route = activeRoute;
                          if (route is TerminalFloatablePageRoute<bool>) {
                            route.markPopAsFloat();
                          }
                          Navigator.of(context).pop(true);
                        },
                      ).then((value) {
                        lastMinimized = value;
                      }),
                    );
                  },
                  child: const Text('Open Preview'),
                ),
              ),
            ),
          ),
        );

        // Float path -> shrink transition.
        await tester.tap(find.text('Open Preview'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.floatButtonKey));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 120));

        final shrinkFinder = find.byKey(
          TerminalFloatablePageRoute.shrinkTransitionKey,
        );
        expect(shrinkFinder, findsOneWidget);
        final transform = tester.widget<Transform>(shrinkFinder);
        expect(transform.alignment, targetAlignment);
        expect(transform.transform.storage[0], lessThan(1.0));
        expect(transform.transform.storage[5], lessThan(1.0));

        await tester.pumpAndSettle();
        expect(lastMinimized, isTrue);
        expect(find.text('Open Preview'), findsOneWidget);

        // Back path -> default transition (no shrink).
        await tester.tap(find.text('Open Preview'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(TerminalDevPreviewOverlay.backButtonKey));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 120));

        expect(shrinkFinder, findsNothing);
        await tester.pumpAndSettle();
        expect(lastMinimized, isFalse);
        expect(find.text('Open Preview'), findsOneWidget);
      },
    );

    testWidgets(
      'expandFromFloat zooms from dock anchor with matching float speed',
      (tester) async {
        final expectedAlignment = terminalFloatingTargetAlignment(
          TerminalFloatingDockEdge.right,
          0.3,
        );
        late TerminalFloatablePageRoute<String> pushedRoute;

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: TextButton(
                  onPressed: () {
                    pushedRoute = TerminalFloatablePageRoute<String>(
                      floatTargetAlignment: () => expectedAlignment,
                      expandFromFloat: true,
                      builder: (pageContext) => Scaffold(
                        body: TextButton(
                          onPressed: () {
                            TerminalFloatablePageRoute.popAsFloat<String>(
                              pageContext,
                              result: 'floated',
                            );
                          },
                          child: const Text('Float again'),
                        ),
                      ),
                    );
                    unawaited(Navigator.of(context).push<String>(pushedRoute));
                  },
                  child: const Text('Restore card'),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Restore card'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));

        expect(
          pushedRoute.transitionDuration,
          TerminalFloatablePageRoute.floatTransitionDuration,
        );
        expect(
          pushedRoute.transitionDuration,
          lessThan(const Duration(milliseconds: 300)),
        );

        final expandFinder = find.byKey(
          TerminalFloatablePageRoute.expandTransitionKey,
        );
        expect(expandFinder, findsOneWidget);

        final transform = tester.widget<Transform>(expandFinder);
        expect(transform.alignment, expectedAlignment);
        final scaleX = transform.transform.storage[0];
        final scaleY = transform.transform.storage[5];
        expect(scaleX, lessThan(1.0));
        expect(scaleX, greaterThan(0.14));
        expect(scaleY, closeTo(scaleX, 1e-6));

        final clip = tester.widget<ClipRRect>(
          find.descendant(of: expandFinder, matching: find.byType(ClipRRect)),
        );
        final resolvedRadius = clip.borderRadius.resolve(TextDirection.ltr);
        expect(resolvedRadius.topLeft.x, greaterThan(0.0));

        // Finishes within floatTransitionDuration (200ms).
        await tester.pump(const Duration(milliseconds: 120));
        expect(expandFinder, findsNothing);
        expect(find.text('Float again'), findsOneWidget);

        // Shrinking back uses the exact same floatTransitionDuration.
        await tester.tap(find.text('Float again'));
        await tester.pump();
        expect(
          pushedRoute.reverseTransitionDuration,
          TerminalFloatablePageRoute.floatTransitionDuration,
        );
        await tester.pump(const Duration(milliseconds: 100));
        expect(
          find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
          findsOneWidget,
        );
        await tester.pump(const Duration(milliseconds: 120));
        expect(
          find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
          findsNothing,
        );
        expect(find.text('Restore card'), findsOneWidget);
      },
    );

    testWidgets(
      'expandFromFloat skips scale transform when disableAnimations is true',
      (tester) async {
        await tester.pumpWidget(
          MaterialApp(
            builder: (context, child) => MediaQuery(
              data: MediaQuery.of(context).copyWith(disableAnimations: true),
              child: child!,
            ),
            home: Builder(
              builder: (context) => Scaffold(
                body: TextButton(
                  onPressed: () {
                    unawaited(
                      Navigator.of(context).push<void>(
                        TerminalFloatablePageRoute<void>(
                          expandFromFloat: true,
                          builder: (_) => const Scaffold(
                            body: Text('Reduced motion restored'),
                          ),
                        ),
                      ),
                    );
                  },
                  child: const Text('Restore reduced'),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Restore reduced'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));

        expect(
          find.byKey(TerminalFloatablePageRoute.expandTransitionKey),
          findsNothing,
        );
        await tester.pumpAndSettle();
        expect(find.text('Reduced motion restored'), findsOneWidget);
      },
    );

    testWidgets(
      'expandFromFloat keeps standard back duration and transition on normal pop',
      (tester) async {
        late TerminalFloatablePageRoute<String> pushedRoute;

        await tester.pumpWidget(
          MaterialApp(
            home: Builder(
              builder: (context) => Scaffold(
                body: TextButton(
                  onPressed: () {
                    pushedRoute = TerminalFloatablePageRoute<String>(
                      expandFromFloat: true,
                      builder: (pageContext) => Scaffold(
                        body: TextButton(
                          onPressed: () =>
                              Navigator.of(pageContext).pop('backed'),
                          child: const Text('Back'),
                        ),
                      ),
                    );
                    unawaited(Navigator.of(context).push<String>(pushedRoute));
                  },
                  child: const Text('Restore'),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Restore'));
        await tester.pumpAndSettle();

        expect(
          pushedRoute.reverseTransitionDuration,
          greaterThan(TerminalFloatablePageRoute.floatTransitionDuration),
        );

        await tester.tap(find.text('Back'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));

        expect(
          find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
          findsNothing,
        );
        expect(
          find.byKey(TerminalFloatablePageRoute.expandTransitionKey),
          findsNothing,
        );
        await tester.pumpAndSettle();
        expect(find.text('Restore'), findsOneWidget);
      },
    );

    testWidgets(
      'expandFromFloat supports iOS edge swipe-back completion without freezing',
      (tester) async {
        late TerminalFloatablePageRoute<String> pushedRoute;
        late NavigatorState navigator;
        String? popResult = 'unset';

        await tester.pumpWidget(
          MaterialApp(
            theme: ThemeData(platform: TargetPlatform.iOS),
            home: Builder(
              builder: (context) => Scaffold(
                body: TextButton(
                  onPressed: () {
                    navigator = Navigator.of(context);
                    pushedRoute = TerminalFloatablePageRoute<String>(
                      expandFromFloat: true,
                      builder: (_) => const Scaffold(
                        body: Center(child: Text('Restored floating page')),
                      ),
                    );
                    unawaited(
                      navigator.push<String>(pushedRoute).then((value) {
                        popResult = value;
                      }),
                    );
                  },
                  child: const Text('Restore'),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Restore'));
        await tester.pumpAndSettle();
        expect(find.text('Restored floating page'), findsOneWidget);

        // Start an iOS left-edge swipe-back drag and drag past halfway.
        final gesture = await tester.startGesture(const Offset(5, 300));
        await gesture.moveBy(const Offset(24, 0));
        await tester.pump();

        // Must stay on the Cupertino swipe transition and never re-enter the
        // expand-from-float IgnorePointer wrapper mid-drag.
        expect(pushedRoute.popGestureInProgress, isTrue);
        expect(
          find.byKey(TerminalFloatablePageRoute.expandTransitionKey),
          findsNothing,
        );
        expect(
          find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
          findsNothing,
        );

        await gesture.moveBy(const Offset(450, 0));
        await tester.pump();
        await gesture.up();
        await tester.pumpAndSettle();

        expect(popResult, isNull);
        expect(find.text('Restored floating page'), findsNothing);
        expect(find.text('Restore'), findsOneWidget);
        expect(navigator.userGestureInProgress, isFalse);
      },
    );

    testWidgets(
      'expandFromFloat supports iOS edge swipe-back cancel and stays interactive',
      (tester) async {
        late TerminalFloatablePageRoute<String> pushedRoute;
        var tapCount = 0;

        await tester.pumpWidget(
          MaterialApp(
            theme: ThemeData(platform: TargetPlatform.iOS),
            home: Builder(
              builder: (context) => Scaffold(
                body: TextButton(
                  onPressed: () {
                    pushedRoute = TerminalFloatablePageRoute<String>(
                      expandFromFloat: true,
                      builder: (pageContext) => Scaffold(
                        body: Center(
                          child: Column(
                            mainAxisSize: MainAxisSize.min,
                            children: [
                              TextButton(
                                onPressed: () => tapCount++,
                                child: const Text('Tap me'),
                              ),
                              TextButton(
                                onPressed: () {
                                  TerminalFloatablePageRoute.popAsFloat<String>(
                                    pageContext,
                                    result: 'floated',
                                  );
                                },
                                child: const Text('Float again'),
                              ),
                            ],
                          ),
                        ),
                      ),
                    );
                    unawaited(Navigator.of(context).push<String>(pushedRoute));
                  },
                  child: const Text('Restore'),
                ),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Restore'));
        await tester.pumpAndSettle();

        // Drag right slightly (< 50%) and release so Cupertino cancels and
        // animates forward back to 1.0.
        final gesture = await tester.startGesture(const Offset(5, 300));
        await gesture.moveBy(const Offset(40, 0));
        await tester.pump();
        expect(pushedRoute.popGestureInProgress, isTrue);
        expect(
          find.byKey(TerminalFloatablePageRoute.expandTransitionKey),
          findsNothing,
        );

        await gesture.up();
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        // Animating back to 1.0 (status == forward) must not re-trigger expand.
        expect(
          find.byKey(TerminalFloatablePageRoute.expandTransitionKey),
          findsNothing,
        );

        await tester.pumpAndSettle();
        expect(pushedRoute.popGestureInProgress, isFalse);

        // Route remains fully interactive and can still float cleanly.
        await tester.tap(find.text('Tap me'));
        await tester.pump();
        expect(tapCount, 1);

        await tester.tap(find.text('Float again'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 100));
        expect(
          find.byKey(TerminalFloatablePageRoute.shrinkTransitionKey),
          findsOneWidget,
        );
        await tester.pumpAndSettle();
        expect(find.text('Restore'), findsOneWidget);
      },
    );
  });
}
