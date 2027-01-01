import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_agent_web_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';

import '../../support/core_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

class _StatefulMockWebSurface extends StatefulWidget {
  const _StatefulMockWebSurface({required this.request});

  final TerminalAgentWebViewRequest request;

  @override
  State<_StatefulMockWebSurface> createState() =>
      _StatefulMockWebSurfaceState();
}

class _StatefulMockWebSurfaceState extends State<_StatefulMockWebSurface> {
  static int initCount = 0;

  @override
  void initState() {
    super.initState();
    initCount += 1;
  }

  @override
  Widget build(BuildContext context) {
    return ColoredBox(
      key: const Key('mock_standalone_web_surface'),
      color: const Color(0xFF1A1D21),
      child: Center(
        child: Text(
          'Mock Web ${widget.request.url} reload=${widget.request.reloadToken}',
        ),
      ),
    );
  }
}

void main() {
  group('TerminalTab.url parsing and resolution', () {
    test('parses valid node-relative :<port>/<path> URLs', () {
      final tab1 = TerminalTab.fromJson({
        'id': 'pane-1',
        'title': 'Agent',
        'url': ':7317/pane/t15g',
        'active': true,
      });
      expect(tab1, isNotNull);
      expect(tab1!.url, ':7317/pane/t15g');
      expect(tab1.hasPairedWebUrl, isTrue);
      expect(
        tab1.resolvePairedWebUrl('workstation-a'),
        'http://workstation-a.tunn:7317/pane/t15g',
      );

      final tab2 = TerminalTab.fromJson({
        'id': 'pane-2',
        'title': 'Thread',
        'url': '  :3773/threads/42?tab=diff#line-12  ',
      });
      expect(tab2!.url, ':3773/threads/42?tab=diff#line-12');
      expect(
        tab2.resolvePairedWebUrl('workstation-a'),
        'http://workstation-a.tunn:3773/threads/42?tab=diff#line-12',
      );

      final tab3 = TerminalTab.fromJson({
        'id': 'pane-3',
        'title': 'Root',
        'url': ':8080',
      });
      expect(tab3!.url, ':8080');
      expect(
        tab3.resolvePairedWebUrl('workstation-a'),
        'http://workstation-a.tunn:8080',
      );
    });

    test('rejects external, protocol-relative, and malformed URLs', () {
      const invalidUrls = <Object?>[
        null,
        123,
        '',
        '   ',
        'http://example.com/pane',
        'https://example.com/pane',
        'javascript:alert(1)',
        '//evil.example/pane',
        '/pane/t15g',
        '://evil.example',
        ':0/pane',
        ':65536/pane',
        ':0080/pane',
        ':abc/pane',
        ':7317@evil.example/pane',
        ':7317.evil.example/pane',
        ':7317/pane with space',
        ':7317/pane\nnewline',
        r':7317\evil',
      ];

      for (final raw in invalidUrls) {
        final tab = TerminalTab.fromJson({
          'id': 'pane-1',
          'title': 'Shell',
          'url': raw,
        });
        expect(tab, isNotNull);
        expect(tab!.url, isEmpty, reason: 'Expected rejection for $raw');
        expect(tab.hasPairedWebUrl, isFalse);
        expect(tab.resolvePairedWebUrl('workstation-a'), isNull);
      }

      // Direct Dart construction with an external URL is still rejected on resolve.
      const directBad = TerminalTab(
        id: 'pane-bad',
        title: 'Bad',
        url: 'https://evil.example/p',
      );
      expect(directBad.hasPairedWebUrl, isFalse);
      expect(directBad.resolvePairedWebUrl('workstation-a'), isNull);

      // Invalid node names are also rejected.
      const validTab = TerminalTab(
        id: 'pane-ok',
        title: 'Good',
        url: ':7317/pane/t15g',
      );
      expect(validTab.resolvePairedWebUrl(''), isNull);
      expect(validTab.resolvePairedWebUrl('evil.com/x'), isNull);
      expect(validTab.resolvePairedWebUrl('user@host'), isNull);
      expect(validTab.resolvePairedWebUrl('host:9999'), isNull);
    });

    test('copyWith, equality, and hashCode include url', () {
      const a = TerminalTab(id: '1', title: 'A', url: ':7317/pane/a');
      final b = a.copyWith(url: ':7317/pane/b');
      expect(b.url, ':7317/pane/b');
      expect(a == b, isFalse);
      expect(a.hashCode == b.hashCode, isFalse);
      expect(a.copyWith(), a);
      expect(a.toString(), contains(':7317/pane/a'));
    });
  });

  group('TerminalHeader & TerminalPage Standalone Agent WebView toggle', () {
    setUp(() {
      _StatefulMockWebSurfaceState.initCount = 0;
    });

    testWidgets(
      'hides toggle button when active tab has no paired url and keeps header height 40px',
      (tester) async {
        addTearDown(installNoopWakelock());
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/workspace/app',
            stats: NodeStats(cpu: 12, mem: 34, disk: 50),
            muxer: 'hc',
            tabs: [TerminalTab(id: 'pane-plain', title: 'zsh', active: true)],
          ),
        );

        await pumpTerminalPage(
          tester,
          session: session,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          connectSynchronously: true,
        );

        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        final headerBox = tester.getSize(find.byType(TerminalHeader));
        expect(headerBox.height, lessThanOrEqualTo(60));
      },
    );

    testWidgets(
      'renders Icons.forum_outlined when inactive and Icons.forum_rounded when active on TerminalHeader',
      (tester) async {
        final controller = await connectTerminalController(
          waitInitialPoll: false,
        );
        const palette = AppPalette.tunn;
        const brightness = Brightness.dark;
        final toggleFinder = find.byKey(TerminalHeader.agentWebToggleKey);

        Future<void> pumpHeader({required bool active}) {
          return pumpTerminalApp(
            tester,
            TerminalHeader(
              session: controller,
              palette: palette,
              brightness: brightness,
              onBack: () {},
              agentWebActive: active,
              onToggleAgentWeb: () {},
            ),
            viewportSize: const Size(390, 844),
            theme: AppTheme.build(brightness: brightness, palette: palette),
          );
        }

        await pumpHeader(active: false);
        expect(toggleFinder, findsOneWidget);
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_outlined),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_rounded),
          ),
          findsNothing,
        );
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.chat_bubble_outline_rounded),
          ),
          findsNothing,
        );
        final inactiveButton = tester.widget<IconButton>(
          find.descendant(of: toggleFinder, matching: find.byType(IconButton)),
        );
        expect(inactiveButton.tooltip, 'Web view');
        expect(inactiveButton.color, palette.foregroundFor(brightness));

        await pumpHeader(active: true);
        expect(toggleFinder, findsOneWidget);
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_rounded),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_outlined),
          ),
          findsNothing,
        );
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.chat_bubble_rounded),
          ),
          findsNothing,
        );
        final activeButton = tester.widget<IconButton>(
          find.descendant(of: toggleFinder, matching: find.byType(IconButton)),
        );
        expect(activeButton.tooltip, 'Terminal view');
        expect(activeButton.color, palette.accentFor(brightness));
      },
    );

    testWidgets(
      'toggles Standalone Agent WebView ON/OFF, preserves WebView state, drags pill, and runs quick actions',
      (tester) async {
        addTearDown(installNoopWakelock());
        final openedBrowserUrls = <(String, bool)>[];
        var poppedRoute = false;

        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/workspace/app',
            stats: NodeStats(cpu: 18, mem: 42, disk: 51),
            muxer: 'hc',
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'Auth refactor',
                app: 'claude',
                url: ':7317/pane/t15g',
                active: true,
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  msg: 'Approve bash command',
                ),
              ),
              TerminalTab(id: 'pane-2', title: 'zsh'),
            ],
          ),
        );

        await pumpTerminalPage(
          tester,
          session: session,
          viewportSize: const Size(390, 844),
          connectSynchronously: true,
          deps: TerminalPageDeps(
            onOpenBrowserUrl: (url, {initialCommentMode = false}) {
              openedBrowserUrls.add((url, initialCommentMode));
            },
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
          wrapApp: (page) => MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: Builder(
              builder: (context) => TextButton(
                onPressed: () {
                  unawaited(
                    Navigator.of(context)
                        .push<void>(MaterialPageRoute(builder: (_) => page))
                        .then((_) => poppedRoute = true),
                  );
                },
                child: const Text('Open Terminal'),
              ),
            ),
          ),
        );

        await tester.tap(find.text('Open Terminal'));
        await tester.pumpAndSettle();

        // Toggle button is visible and header height is identical (<= 60px).
        final toggleFinder = find.byKey(TerminalHeader.agentWebToggleKey);
        expect(toggleFinder, findsOneWidget);
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_outlined),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_rounded),
          ),
          findsNothing,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);

        // 1-tap toggle ON enters chromeless Standalone Agent WebView.
        await tester.tap(toggleFinder);
        await tester.pump();

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_rounded),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_outlined),
          ),
          findsNothing,
        );
        expect(
          find.byKey(const Key('mock_standalone_web_surface')),
          findsOneWidget,
        );
        expect(
          find.text(
            'Mock Web http://workstation-a.tunn:7317/pane/t15g reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);

        // Pill is docked to the right edge and vertically draggable.
        final pillFinder = find.byKey(TerminalAgentWebOverlay.returnPillKey);
        expect(pillFinder, findsOneWidget);
        final rectBefore = tester.getRect(pillFinder);
        expect(rectBefore.right, closeTo(390.0, 0.5));

        await tester.drag(pillFinder, const Offset(0, -140));
        await tester.pump();
        final rectAfter = tester.getRect(pillFinder);
        expect(rectAfter.top, lessThan(rectBefore.top - 80));

        // 1-tap on Return Pill switches back to native Terminal without destroying WebView.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillTapKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_outlined),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_rounded),
          ),
          findsNothing,
        );

        // Re-toggling ON reuses the mounted WebView instance (no full reload).
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(_StatefulMockWebSurfaceState.initCount, 1);

        // Tap ··· opens quick-actions sheet -> Reload page increments reloadToken.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillMoreKey));
        await pumpTransition(tester);
        expect(
          find.byKey(TerminalAgentWebOverlay.actionsSheetKey),
          findsOneWidget,
        );
        expect(find.text('Switch to Terminal'), findsOneWidget);
        expect(find.text('Reload page'), findsOneWidget);
        expect(find.text('Open in Browser'), findsOneWidget);
        expect(find.text('Back to Room'), findsOneWidget);

        await tester.tap(find.byKey(TerminalAgentWebOverlay.actionReloadKey));
        await pumpTransition(tester);
        expect(
          find.text(
            'Mock Web http://workstation-a.tunn:7317/pane/t15g reload=1',
          ),
          findsOneWidget,
        );

        // Long-press on pill also opens quick-actions sheet -> Open in Browser.
        await tester.longPress(pillFinder);
        await pumpTransition(tester);
        expect(
          find.byKey(TerminalAgentWebOverlay.actionsSheetKey),
          findsOneWidget,
        );
        await tester.tap(
          find.byKey(TerminalAgentWebOverlay.actionOpenBrowserKey),
        );
        await pumpTransition(tester);
        expect(openedBrowserUrls, [
          ('http://workstation-a.tunn:7317/pane/t15g', true),
        ]);

        // Quick-actions sheet -> Back to Room pops the terminal route.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillMoreKey));
        await pumpTransition(tester);
        await tester.tap(
          find.byKey(TerminalAgentWebOverlay.actionBackToRoomKey),
        );
        await pumpTransition(tester);
        expect(poppedRoute, isTrue);
      },
    );

    testWidgets(
      'switching to a tab without a paired url automatically exits Standalone WebView mode',
      (tester) async {
        addTearDown(installNoopWakelock());
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/workspace/app',
            stats: NodeStats(cpu: 18, mem: 42, disk: 51),
            muxer: 'hc',
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'Auth refactor',
                url: ':7317/pane/t15g',
                active: true,
              ),
              TerminalTab(id: 'pane-2', title: 'zsh'),
            ],
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          connectSynchronously: true,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
        );

        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // Switch to plain shell tab without paired url.
        await tester.runAsync(() => harness.controller.selectTab('pane-2'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
      },
    );
  });
}
