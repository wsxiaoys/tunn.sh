import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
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
  static int disposeCount = 0;

  @override
  void initState() {
    super.initState();
    initCount += 1;
  }

  @override
  void dispose() {
    disposeCount += 1;
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return ColoredBox(
      key: const Key('mock_standalone_web_surface'),
      color: const Color(0xFF1A1D21),
      child: Center(
        child: Text(
          'Mock Chat ${widget.request.url} reload=${widget.request.reloadToken}',
        ),
      ),
    );
  }
}

void main() {
  setUp(() {
    _StatefulMockWebSurfaceState.initCount = 0;
    _StatefulMockWebSurfaceState.disposeCount = 0;
  });

  group('TerminalSessionController.chatPort', () {
    test(
      'tracks live TermState.chatPort and clears to 0 on disconnect',
      () async {
        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );
        final controller = await connectTerminalController(session: session);
        expect(controller.chatPort, 7318);
        expect(
          controller.resolveChatUrl(dark: true),
          'http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=dark',
        );
        expect(
          controller.resolveChatUrl(dark: false, embed: false),
          'http://workstation-a.tunn:7318/pane/pane-1?theme=light',
        );

        await controller.disconnect();
        expect(controller.chatPort, 0);
        expect(controller.resolveChatUrl(dark: true), isNull);
      },
    );
  });

  group('TerminalHeader chat toggle', () {
    testWidgets(
      'hides toggle when chatPort == 0 or activeTab.chat == false and keeps 59px header height',
      (tester) async {
        addTearDown(installNoopWakelock());
        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/workspace/app',
            stats: NodeStats(cpu: 12, mem: 34, disk: 50),
            muxer: 'hc',
            chatPort: 7318,
            tabs: [TerminalTab(id: 'pane-plain', title: 'zsh', active: true)],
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
        );

        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);

        // Even with chat: true, chatPort == 0 hides the toggle.
        session.state = const TermState(
          cwd: '/home/dev/workspace/app',
          muxer: 'hc',
          tabs: [
            TerminalTab(
              id: 'pane-1',
              title: 'claude',
              chat: true,
              active: true,
            ),
          ],
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();

        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
      },
    );

    testWidgets(
      'renders Icons.forum_outlined ("Chat view") when inactive and Icons.forum_rounded ("Terminal view") when active',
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
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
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
        expect(inactiveButton.tooltip, 'Chat view');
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
  });

  group('TerminalPage Standalone Chat WebView toggle & lifecycle', () {
    testWidgets(
      'lazily mounts on tap, preserves state in Offstage, drags pill, and runs Quick Actions with non-embed Browser escalation',
      (tester) async {
        addTearDown(installNoopWakelock());
        final openedBrowserUrls = <(String, bool)>[];
        var poppedRoute = false;

        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/workspace/app',
            stats: NodeStats(cpu: 18, mem: 42, disk: 51),
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'Auth refactor',
                app: 'claude',
                chat: true,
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

        // Lazy mount: toggle is visible, WebView is NOT constructed yet.
        final toggleFinder = find.byKey(TerminalHeader.agentWebToggleKey);
        expect(toggleFinder, findsOneWidget);
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(_StatefulMockWebSurfaceState.initCount, 0);

        // 1-tap toggle ON enters chromeless Standalone Chat WebView.
        await tester.tap(toggleFinder);
        await tester.pump();

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=dark reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Right-edge Return Pill shows urgent status dot for blocked agent and is draggable.
        final pillFinder = find.byKey(TerminalAgentWebOverlay.returnPillKey);
        expect(pillFinder, findsOneWidget);
        expect(
          find.descendant(
            of: pillFinder,
            matching: find.byType(AgentStatusDot),
          ),
          findsOneWidget,
        );
        final rectBefore = tester.getRect(pillFinder);
        expect(rectBefore.right, closeTo(390.0, 0.5));

        await tester.drag(pillFinder, const Offset(0, -140));
        await tester.pump();
        final rectAfter = tester.getRect(pillFinder);
        expect(rectAfter.top, lessThan(rectBefore.top - 80));

        // 1-tap Return Pill switches back to native Terminal keeping WebView in Offstage.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillTapKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          find.descendant(
            of: toggleFinder,
            matching: find.byIcon(Icons.forum_outlined),
          ),
          findsOneWidget,
        );

        // Re-toggling ON reuses the mounted WebView instance (no reload).
        await tester.tap(toggleFinder);
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Tap ··· opens quick-actions sheet -> Reload page increments reloadToken.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillMoreKey));
        await pumpTransition(tester);
        expect(
          find.byKey(TerminalAgentWebOverlay.actionsSheetKey),
          findsOneWidget,
        );
        expect(
          find.text('workstation-a.tunn:7318/pane/pane-1'),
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
            'Mock Chat http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=dark reload=1',
          ),
          findsOneWidget,
        );

        // Long-press on pill opens quick-actions sheet -> Open in Browser uses embed: false.
        await tester.longPress(pillFinder);
        await pumpTransition(tester);
        await tester.tap(
          find.byKey(TerminalAgentWebOverlay.actionOpenBrowserKey),
        );
        await pumpTransition(tester);
        expect(openedBrowserUrls, [
          ('http://workstation-a.tunn:7318/pane/pane-1?theme=dark', false),
        ]);

        // Quick-actions -> Back to Room pops the terminal route.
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
      'Return Pill hides status dot for non-urgent working status and shows it for error',
      (tester) async {
        addTearDown(installNoopWakelock());
        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                chat: true,
                active: true,
                status: AgentStatus(state: AgentState.working),
              ),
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
        final pillFinder = find.byKey(TerminalAgentWebOverlay.returnPillKey);
        expect(
          find.descendant(
            of: pillFinder,
            matching: find.byType(AgentStatusDot),
          ),
          findsNothing,
        );

        session.state = const TermState(
          muxer: 'hc',
          chatPort: 7318,
          tabs: [
            TerminalTab(
              id: 'pane-1',
              title: 'claude',
              chat: true,
              active: true,
              status: AgentStatus(state: AgentState.error),
            ),
          ],
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();
        expect(
          find.descendant(
            of: pillFinder,
            matching: find.byType(AgentStatusDot),
          ),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'switching to a non-chat tab exits Standalone Chat and clears offstage WebView',
      (tester) async {
        addTearDown(installNoopWakelock());
        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                chat: true,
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
        expect(_StatefulMockWebSurfaceState.initCount, 1);

        await tester.runAsync(() => harness.controller.selectTab('pane-2'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(_StatefulMockWebSurfaceState.disposeCount, 1);
      },
    );

    testWidgets(
      'switching to another chat tab while active replaces the chat slot cleanly, while switching in Terminal drops offstage slot lazily',
      (tester) async {
        addTearDown(installNoopWakelock());
        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                chat: true,
                active: true,
              ),
              TerminalTab(id: 'pane-2', title: 'codex', chat: true),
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
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=dark reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Switch to another chat tab while active -> replaces slot cleanly.
        await tester.runAsync(() => harness.controller.selectTab('pane-2'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/pane/pane-2?embed=1&theme=dark reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 2);
        expect(_StatefulMockWebSurfaceState.disposeCount, 1);

        // Return to Terminal (pane-2 stays in Offstage), then switch back to pane-1:
        // pane-2's offstage slot is disposed and pane-1 is NOT mounted eagerly.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillTapKey));
        await tester.pump();
        expect(_StatefulMockWebSurfaceState.disposeCount, 1);

        await tester.runAsync(() => harness.controller.selectTab('pane-1'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(_StatefulMockWebSurfaceState.disposeCount, 2);
        expect(_StatefulMockWebSurfaceState.initCount, 2);
      },
    );

    testWidgets(
      'same-tab agent exit grace keeps active reader mounted until Return Pill, then hides toggle and disposes slot',
      (tester) async {
        addTearDown(installNoopWakelock());
        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                chat: true,
                active: true,
              ),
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

        // Enter Standalone Chat on pane-1.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(_StatefulMockWebSurfaceState.initCount, 1);

        // Same active tab flips chat: true -> false (e.g. user ran /exit).
        session.state = const TermState(
          muxer: 'hc',
          chatPort: 7318,
          tabs: [TerminalTab(id: 'pane-1', title: 'zsh', active: true)],
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();

        // Grace period: user is NOT kicked out, surface stays mounted on last URL.
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=dark reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // User taps Return Pill -> returns to Terminal, toggle is gone, offstage slot disposed.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillTapKey));
        await tester.pump();

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(_StatefulMockWebSurfaceState.disposeCount, 1);
      },
    );

    testWidgets(
      'same-tab agent exit while in Terminal immediately clears offstage WebView slot',
      (tester) async {
        addTearDown(installNoopWakelock());
        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                chat: true,
                active: true,
              ),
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

        // Open Chat then return to Terminal (WebView parked in Offstage).
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillTapKey));
        await tester.pump();
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Agent exits while user is in Terminal -> offstage slot is cleared immediately.
        session.state = const TermState(
          muxer: 'hc',
          chatPort: 7318,
          tabs: [TerminalTab(id: 'pane-1', title: 'zsh', active: true)],
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();

        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(_StatefulMockWebSurfaceState.disposeCount, 1);
      },
    );

    testWidgets(
      'dark/light theme brightness changes sync ?theme= query parameter without remounting',
      (tester) async {
        addTearDown(installNoopWakelock());
        final openedBrowserUrls = <(String, bool)>[];
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setThemeMode(ThemeMode.dark);

        final session = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          connectSynchronously: true,
          deps: TerminalPageDeps(
            onOpenBrowserUrl: (url, {initialCommentMode = false}) {
              openedBrowserUrls.add((url, initialCommentMode));
            },
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
          wrapApp: (page) => ListenableBuilder(
            listenable: themeController,
            builder: (context, _) => MaterialApp(
              themeMode: themeController.themeMode,
              theme: AppTheme.build(
                brightness: Brightness.light,
                palette: themeController.palette,
              ),
              darkTheme: AppTheme.build(
                brightness: Brightness.dark,
                palette: themeController.palette,
              ),
              home: page,
            ),
          ),
        );

        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=dark reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);

        // Flip to light mode -> URL updates to ?embed=1&theme=light in place.
        await tester.runAsync(
          () => themeController.setThemeMode(ThemeMode.light),
        );
        await pumpTransition(tester);

        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/pane/pane-1?embed=1&theme=light reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Open in Browser uses light theme with embed: false.
        await tester.tap(find.byKey(TerminalAgentWebOverlay.returnPillMoreKey));
        await pumpTransition(tester);
        await tester.tap(
          find.byKey(TerminalAgentWebOverlay.actionOpenBrowserKey),
        );
        await pumpTransition(tester);
        expect(openedBrowserUrls, [
          ('http://workstation-a.tunn:7318/pane/pane-1?theme=light', false),
        ]);
      },
    );
  });
}
