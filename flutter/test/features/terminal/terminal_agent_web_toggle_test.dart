import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_connection_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_agent_web_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_viewer.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_floating_dock.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_url_sheet.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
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
  static final List<TerminalAgentWebViewRequest> observedRequests =
      <TerminalAgentWebViewRequest>[];

  @override
  void initState() {
    super.initState();
    initCount += 1;
    observedRequests.add(widget.request);
  }

  @override
  void didUpdateWidget(covariant _StatefulMockWebSurface oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.request != widget.request) {
      observedRequests.add(widget.request);
    }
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

const String _tunnDarkPaletteQuery =
    '&bg=161616&panel=1c1c1c&raised=232323&line=2c2c2c&fg=e4e4e4&dim=8a8a8a';
const String _catppuccinDarkPaletteQuery =
    '&bg=0f0f18&panel=181825&raised=1e1e2e&line=313244&fg=cdd6f4&dim=9399b2';

String _paletteQuery(AppPalette palette, Brightness brightness) {
  final p = terminalChatPaletteFor(palette, brightness);
  return '&bg=${p.bg}&panel=${p.panel}&raised=${p.raised}'
      '&line=${p.line}&fg=${p.fg}&dim=${p.dim}';
}

String _hexRgb(Color color) =>
    (color.toARGB32() & 0xFFFFFF).toRadixString(16).padLeft(6, '0');

void main() {
  setUp(() {
    _StatefulMockWebSurfaceState.initCount = 0;
    _StatefulMockWebSurfaceState.disposeCount = 0;
    _StatefulMockWebSurfaceState.observedRequests.clear();
  });

  group('terminalChatPaletteFor', () {
    test(
      'maps Tunn Dark and Light to exact 6-hex AppPaletteDetails tokens',
      () {
        expect(
          terminalChatPaletteFor(AppPalette.tunn, Brightness.dark),
          const TerminalChatPalette(
            bg: '161616',
            panel: '1c1c1c',
            raised: '232323',
            line: '2c2c2c',
            fg: 'e4e4e4',
            dim: '8a8a8a',
          ),
        );
        expect(
          terminalChatPaletteFor(AppPalette.tunn, Brightness.light),
          const TerminalChatPalette(
            bg: 'f6f6f4',
            panel: 'ffffff',
            raised: 'ffffff',
            line: 'dadad6',
            fg: '1f1f1f',
            dim: '6b6b6b',
          ),
        );
      },
    );

    test(
      'maps Catppuccin Dark and Solarized Light with leading-zero padding',
      () {
        expect(
          terminalChatPaletteFor(AppPalette.catppuccin, Brightness.dark),
          const TerminalChatPalette(
            bg: '0f0f18',
            panel: '181825',
            raised: '1e1e2e',
            line: '313244',
            fg: 'cdd6f4',
            dim: '9399b2',
          ),
        );

        const solarized = AppPalette.solarized;
        const light = Brightness.light;
        final solarizedLight = terminalChatPaletteFor(solarized, light);
        expect(solarizedLight.bg, 'fdf6e3');
        expect(solarizedLight.panel, _hexRgb(solarized.panelFor(light)));
        expect(solarizedLight.raised, 'ffffff');
        expect(solarizedLight.line, _hexRgb(solarized.borderFor(light)));
        expect(solarizedLight.fg, '073642');
        expect(
          solarizedLight.dim,
          _hexRgb(solarized.mutedForegroundFor(light)),
        );
      },
    );

    test(
      'produces strictly valid lowercase 6-hex tokens for every AppPalette in Dark and Light',
      () {
        final strictLowerHex6 = RegExp(r'^[0-9a-f]{6}$');
        for (final palette in AppPalette.values) {
          for (final brightness in Brightness.values) {
            final actual = terminalChatPaletteFor(palette, brightness);
            expect(actual.bg, _hexRgb(palette.canvasFor(brightness)));
            expect(actual.panel, _hexRgb(palette.panelFor(brightness)));
            expect(
              actual.raised,
              _hexRgb(palette.panelElevatedFor(brightness)),
            );
            expect(actual.line, _hexRgb(palette.borderFor(brightness)));
            expect(actual.fg, _hexRgb(palette.foregroundFor(brightness)));
            expect(actual.dim, _hexRgb(palette.mutedForegroundFor(brightness)));
            for (final hex in [
              actual.bg,
              actual.panel,
              actual.raised,
              actual.line,
              actual.fg,
              actual.dim,
            ]) {
              expect(
                strictLowerHex6.hasMatch(hex),
                isTrue,
                reason: '$palette ($brightness) emitted non-6-hex "$hex"',
              );
            }
          }
        }
      },
    );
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
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark',
        );
        expect(
          controller.resolveChatUrl(
            dark: true,
            palette: terminalChatPaletteFor(AppPalette.tunn, Brightness.dark),
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_tunnDarkPaletteQuery',
        );
        expect(
          controller.resolveChatUrl(
            dark: true,
            palette: terminalChatPaletteFor(AppPalette.tunn, Brightness.dark),
            tabCount: 3,
          ),
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_tunnDarkPaletteQuery&tabs=3',
        );
        expect(
          controller.resolveChatUrl(
            dark: false,
            embed: false,
            palette: terminalChatPaletteFor(AppPalette.tunn, Brightness.light),
            tabCount: 3,
          ),
          'http://workstation-a.tunn:7318/pane/pane-1?theme=light',
        );

        await controller.disconnect();
        expect(controller.chatPort, 0);
        expect(controller.resolveChatUrl(dark: true), isNull);
      },
    );
  });

  group('TerminalHeader chat mode controls', () {
    testWidgets(
      'hides toggle and does not preload WebView when chatPort == 0 or activeTab.chat == false',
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
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
        );

        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsNothing,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 0);
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);

        // Even with chat: true, chatPort == 0 hides toggle and never preloads.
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
        await tester.pump();

        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(_StatefulMockWebSurfaceState.initCount, 0);
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
      },
    );

    testWidgets(
      'orders trailing actions [Fit] [Input] [Chat] [Files] in Terminal mode and [Chat] [Files] in Chat mode with pixel-identical Chat and Files rects across toggle ON/OFF and long-press reload only in Chat mode',
      (tester) async {
        final controller = await connectTerminalController(
          waitInitialPoll: false,
        );
        const palette = AppPalette.tunn;
        const brightness = Brightness.dark;
        final toggleFinder = find.byKey(TerminalHeader.agentWebToggleKey);
        final fitFinder = find.byKey(
          const Key('terminal_header_resize_toggle'),
        );
        final inputFinder = find.ancestor(
          of: find.byIcon(Icons.edit_note_rounded),
          matching: find.byType(IconButton),
        );
        final filesFinder = find.ancestor(
          of: find.byIcon(Icons.folder_open_rounded),
          matching: find.byType(IconButton),
        );
        var toggles = 0;
        var reloads = 0;

        Future<void> pumpHeader({
          required bool active,
          bool showToggle = true,
          bool showFiles = true,
        }) {
          return pumpTerminalApp(
            tester,
            TerminalHeader(
              session: controller,
              palette: palette,
              brightness: brightness,
              onBack: () {},
              onOpenFiles: showFiles ? () {} : null,
              onToggleAutoResize: () {},
              onToggleKeyboardCompose: () {},
              agentWebActive: active,
              onToggleAgentWeb: showToggle ? () => toggles += 1 : null,
              onLongPressAgentWeb: () => reloads += 1,
            ),
            viewportSize: const Size(390, 844),
            theme: AppTheme.build(brightness: brightness, palette: palette),
          );
        }

        // Plain shell tab: [Fit] [Input] [Files] with Files rightmost.
        await pumpHeader(active: false, showToggle: false);
        expect(toggleFinder, findsNothing);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        final fitRectPlain = tester.getRect(fitFinder);
        final inputRectPlain = tester.getRect(inputFinder);
        final filesRectPlain = tester.getRect(filesFinder);
        expect(fitRectPlain.right, inputRectPlain.left);
        expect(inputRectPlain.right, filesRectPlain.left);

        // Agent tab (Terminal mode): [Fit] [Input] [Chat] [Files].
        await pumpHeader(active: false);
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
        expect(toggleFinder, findsOneWidget);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        expect(find.byIcon(Icons.forum_outlined), findsOneWidget);
        expect(find.byIcon(Icons.forum_rounded), findsNothing);
        expect(find.byIcon(Icons.fit_screen_rounded), findsOneWidget);
        expect(find.byIcon(Icons.edit_note_rounded), findsOneWidget);
        expect(find.byIcon(Icons.folder_open_rounded), findsOneWidget);
        expect(find.byIcon(Icons.chat_bubble_outline_rounded), findsNothing);
        expect(find.byIcon(Icons.chat_bubble_rounded), findsNothing);
        final inactiveButton = tester.widget<IconButton>(
          find.descendant(of: toggleFinder, matching: find.byType(IconButton)),
        );
        expect(inactiveButton.tooltip, 'Chat view');
        expect(inactiveButton.color, palette.foregroundFor(brightness));
        expect(inactiveButton.onLongPress, isNull);
        final fitRectTerminal = tester.getRect(fitFinder);
        final inputRectTerminal = tester.getRect(inputFinder);
        final toggleRectBefore = tester.getRect(toggleFinder);
        final filesRectBefore = tester.getRect(filesFinder);
        expect(fitRectTerminal.right, inputRectTerminal.left);
        expect(inputRectTerminal.right, toggleRectBefore.left);
        expect(toggleRectBefore.right, filesRectBefore.left);
        expect(filesRectBefore, filesRectPlain);
        // Long-pressing Chat in Terminal mode does not trigger reload or toggle.
        await tester.longPress(toggleFinder);
        await tester.pump();
        expect(reloads, 0);
        expect(toggles, 0);

        // Agent tab (Chat mode): [Chat] [Files] only, with 0px shift on Chat & Files.
        await pumpHeader(active: true);
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
        expect(toggleFinder, findsOneWidget);
        expect(find.byIcon(Icons.forum_rounded), findsOneWidget);
        expect(find.byIcon(Icons.forum_outlined), findsNothing);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        expect(find.byIcon(Icons.folder_open_rounded), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsNothing);
        expect(find.byIcon(Icons.edit_note_rounded), findsNothing);
        expect(find.byIcon(Icons.chat_bubble_outline_rounded), findsNothing);
        expect(find.byIcon(Icons.chat_bubble_rounded), findsNothing);
        // Only Back + Chat + Files exist in TerminalHeader.
        expect(
          find.descendant(
            of: find.byType(TerminalHeader),
            matching: find.byType(IconButton),
          ),
          findsNWidgets(3),
        );
        final activeButton = tester.widget<IconButton>(
          find.descendant(of: toggleFinder, matching: find.byType(IconButton)),
        );
        expect(activeButton.tooltip, 'Terminal view');
        expect(activeButton.color, palette.accentFor(brightness));
        expect(activeButton.onLongPress, isNotNull);
        final toggleRectActive = tester.getRect(toggleFinder);
        final filesRectActive = tester.getRect(filesFinder);
        expect(toggleRectActive.right, filesRectActive.left);
        expect(toggleRectActive, toggleRectBefore);
        expect(filesRectActive, filesRectBefore);
        // Long-pressing Chat in Chat mode triggers reload without toggling.
        await tester.longPress(toggleFinder);
        await tester.pump();
        expect(reloads, 1);
        expect(toggles, 0);
        // Tapping Chat still triggers the toggle callback normally.
        await tester.tap(toggleFinder);
        await tester.pump();
        expect(toggles, 1);
        expect(reloads, 1);

        // Toggle back OFF to Terminal mode: Chat & Files remain pixel-identical.
        await pumpHeader(active: false);
        expect(tester.getRect(toggleFinder), toggleRectBefore);
        expect(tester.getRect(filesFinder), filesRectBefore);

        // Without Files capability: Chat stays anchored rightmost with 0px shift.
        await pumpHeader(active: false, showFiles: false);
        final toggleRectNoFilesBefore = tester.getRect(toggleFinder);
        expect(toggleRectNoFilesBefore, filesRectPlain);
        await pumpHeader(active: true, showFiles: false);
        expect(tester.getRect(toggleFinder), toggleRectNoFilesBefore);
        await pumpHeader(active: false, showFiles: false);
        expect(tester.getRect(toggleFinder), toggleRectNoFilesBefore);
      },
    );

    testWidgets(
      'applies +1.5px vertical optical offset to forum Chat toggle glyph in both states while keeping 40x40 hit box, 0px horizontal shift, and Offset.zero on adjacent buttons',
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
              onOpenFiles: () {},
              onToggleAutoResize: () {},
              onToggleKeyboardCompose: () {},
              agentWebActive: active,
              onToggleAgentWeb: () {},
              onLongPressAgentWeb: () {},
            ),
            viewportSize: const Size(390, 844),
            theme: AppTheme.build(brightness: brightness, palette: palette),
          );
        }

        void expectUnshiftedButton(IconData icon) {
          final iconFinder = find.byIcon(icon);
          expect(iconFinder, findsOneWidget);
          final buttonFinder = find.ancestor(
            of: iconFinder,
            matching: find.byType(IconButton),
          );
          expect(buttonFinder, findsOneWidget);
          expect(tester.getSize(buttonFinder), const Size(40, 40));
          expect(
            find.descendant(of: buttonFinder, matching: find.byType(Transform)),
            findsNothing,
          );
          final buttonCenter = tester.getCenter(buttonFinder);
          final iconCenter = tester.getCenter(iconFinder);
          expect(iconCenter.dx, closeTo(buttonCenter.dx, 0.01));
          expect(iconCenter.dy, closeTo(buttonCenter.dy, 0.01));
        }

        void expectChatToggleOffset({
          required IconData expectedIcon,
          required Rect expectedButtonRect,
        }) {
          final iconFinder = find.byIcon(expectedIcon);
          expect(iconFinder, findsOneWidget);
          expect(tester.getSize(toggleFinder), const Size(40, 40));
          final buttonRect = tester.getRect(toggleFinder);
          expect(buttonRect, expectedButtonRect);

          final transformFinder = find.descendant(
            of: toggleFinder,
            matching: find.byType(Transform),
          );
          expect(transformFinder, findsOneWidget);
          final transform = tester.widget<Transform>(transformFinder);
          expect(transform.transform, Matrix4.translationValues(0, 1.5, 0));

          final iconCenter = tester.getCenter(iconFinder);
          expect(iconCenter.dx, closeTo(buttonRect.center.dx, 0.01));
          expect(iconCenter.dy, closeTo(buttonRect.center.dy + 1.5, 0.01));
        }

        // Terminal mode (inactive): Icons.forum_outlined translated by Offset(0, 1.5).
        await pumpHeader(active: false);
        final toggleRectTerminal = tester.getRect(toggleFinder);
        expectChatToggleOffset(
          expectedIcon: Icons.forum_outlined,
          expectedButtonRect: toggleRectTerminal,
        );
        expectUnshiftedButton(Icons.arrow_back_rounded);
        expectUnshiftedButton(Icons.fit_screen_rounded);
        expectUnshiftedButton(Icons.edit_note_rounded);
        expectUnshiftedButton(Icons.folder_open_rounded);

        // Chat mode (active): Icons.forum_rounded translated by Offset(0, 1.5)
        // with 0px horizontal shift on the 40x40 button and unshifted neighbors.
        await pumpHeader(active: true);
        expectChatToggleOffset(
          expectedIcon: Icons.forum_rounded,
          expectedButtonRect: toggleRectTerminal,
        );
        expectUnshiftedButton(Icons.arrow_back_rounded);
        expectUnshiftedButton(Icons.folder_open_rounded);
      },
    );
  });

  group('TerminalPage below-header Chat WebView & Offstage preloading', () {
    testWidgets(
      'defers cold Offstage pre-load past first frame so VT terminal paints first, then toggles instantly below TerminalHeader',
      (tester) async {
        addTearDown(installNoopWakelock());
        setTestViewport(tester, const Size(390, 844));
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();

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
              ),
              TerminalTab(
                id: 'pane-2',
                title: 'API tests',
                app: 'codex',
                chat: true,
              ),
            ],
          ),
        );
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(session),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('workstation-a', name: 'workstation-a'),
        );
        await tester.runAsync(controller.connect);

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
              deps: TerminalPageDeps(
                agentWebViewBuilder: (context, request) =>
                    _StatefulMockWebSurface(request: request),
              ),
            ),
          ),
        );

        // First paint: VT terminal renders first before post-frame pre-load.
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsNothing,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 0);

        // Post-frame callback mounts single node-level WebView Offstage.
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=2',
        );

        // Tapping header toggle flips Offstage -> visible instantly with 0 remounts.
        final headerRectBefore = tester.getRect(find.byType(TerminalHeader));
        expect(headerRectBefore.height, 59);
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();

        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        final headerRectAfter = tester.getRect(find.byType(TerminalHeader));
        final overlayRect = tester.getRect(
          find.byKey(TerminalAgentWebOverlay.overlayKey),
        );
        expect(headerRectAfter, headerRectBefore);
        expect(overlayRect.top, closeTo(headerRectAfter.bottom, 0.01));
        expect(overlayRect.bottom, closeTo(844.0, 0.01));

        // TerminalPane underneath is non-interactive and excluded from semantics.
        final ignorePointer = tester.widget<IgnorePointer>(
          find
              .ancestor(
                of: find.byType(TerminalPane),
                matching: find.byType(IgnorePointer),
              )
              .first,
        );
        expect(ignorePointer.ignoring, isTrue);
        final excludeSemantics = tester.widget<ExcludeSemantics>(
          find
              .ancestor(
                of: find.byType(TerminalPane),
                matching: find.byType(ExcludeSemantics),
              )
              .first,
        );
        expect(excludeSemantics.excluding, isTrue);
      },
    );

    testWidgets(
      'header toggle, long-press reload, files, horizontal tab swipe, and Back button all work while Chat is docked below header',
      (tester) async {
        addTearDown(installNoopWakelock());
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
              ),
              TerminalTab(
                id: 'pane-2',
                title: 'API tests',
                app: 'codex',
                chat: true,
              ),
            ],
          ),
        );

        await pumpTerminalPage(
          tester,
          session: session,
          viewportSize: const Size(390, 844),
          connectSynchronously: true,
          deps: TerminalPageDeps(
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

        // Preloaded Offstage on open.
        final toggleFinder = find.byKey(TerminalHeader.agentWebToggleKey);
        final filesFinder = find.ancestor(
          of: find.byIcon(Icons.folder_open_rounded),
          matching: find.byType(IconButton),
        );
        expect(toggleFinder, findsOneWidget);
        expect(filesFinder, findsOneWidget);
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        final toggleRectBefore = tester.getRect(toggleFinder);
        final filesRectBefore = tester.getRect(filesFinder);

        // Long-pressing Chat in Terminal mode does not trigger reload.
        await tester.longPress(toggleFinder);
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.reloadToken,
          0,
        );
        expect(find.text('Reloading chat…'), findsNothing);

        // 1-tap toggle ON shows Chat below header with only [Chat] [Files]
        // (no fit/input/reload), keeping Chat and Files pinned at pixel-identical coordinates.
        await tester.tap(toggleFinder);
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        expect(find.byIcon(Icons.folder_open_rounded), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsNothing);
        expect(find.byIcon(Icons.edit_note_rounded), findsNothing);
        expect(tester.getRect(toggleFinder), toggleRectBefore);
        expect(tester.getRect(filesFinder), filesRectBefore);
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark$_catppuccinDarkPaletteQuery&tabs=2 reload=0',
          ),
          findsOneWidget,
        );

        // Long-pressing active Chat toggle increments reloadToken in-place and shows toast.
        await tester.longPress(toggleFinder);
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark$_catppuccinDarkPaletteQuery&tabs=2 reload=1',
          ),
          findsOneWidget,
        );
        expect(find.text('Reloading chat…'), findsOneWidget);
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Header horizontal swipe switches tabs in Chat mode without remounting!
        await tester.fling(
          find.byType(TerminalHeader),
          const Offset(-260, 0),
          900,
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/?embed=1#/pane/pane-2?theme=dark$_catppuccinDarkPaletteQuery&tabs=2 reload=1',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Header Files button works even while Chat is active.
        await tester.tap(find.byIcon(Icons.folder_open_rounded));
        await pumpTransition(tester);
        expect(find.byType(TerminalFilesPanel), findsOneWidget);
        Navigator.of(tester.element(find.byType(TerminalFilesPanel))).pop();
        await pumpTransition(tester);
        expect(find.byType(TerminalFilesPanel), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // 1-tap header toggle returns to Terminal keeping WebView warm in Offstage,
        // with Chat and Files still at pixel-identical coordinates.
        await tester.tap(toggleFinder);
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsOneWidget,
        );
        expect(find.byIcon(Icons.fit_screen_rounded), findsOneWidget);
        expect(find.byIcon(Icons.edit_note_rounded), findsOneWidget);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        expect(tester.getRect(toggleFinder), toggleRectBefore);
        expect(tester.getRect(filesFinder), filesRectBefore);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Re-enter Chat and tap header Back -> pops back to Room.
        await tester.tap(toggleFinder);
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        await tester.tap(find.byIcon(Icons.arrow_back_rounded));
        await pumpTransition(tester);
        expect(poppedRoute, isTrue);
      },
    );

    testWidgets(
      'switching between chat tabs in Terminal mode updates Offstage hash URL in-place for 0ms instant toggle',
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

        // Preloaded for pane-1 in Offstage.
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=2',
        );

        // Switch to pane-2 while staying in Terminal mode -> updates in-place in Offstage.
        await tester.runAsync(() => harness.controller.selectTab('pane-2'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-2?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=2',
        );

        // Tapping Chat toggle reveals pane-2 immediately with zero widget recreation.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/?embed=1#/pane/pane-2?theme=dark$_catppuccinDarkPaletteQuery&tabs=2 reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
      },
    );

    testWidgets(
      'switching to a plain shell tab exits Chat mode cleanly and clears slot',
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
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsNothing,
        );
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(_StatefulMockWebSurfaceState.disposeCount, 1);
      },
    );

    testWidgets(
      'same-tab agent exit grace keeps active Chat visible with clickable header toggle, then exits cleanly on tap',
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

        // Grace period: Chat stays visible AND header toggle remains clickable.
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(find.byIcon(Icons.forum_rounded), findsOneWidget);
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark$_catppuccinDarkPaletteQuery&tabs=1 reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);

        // Tapping header toggle exits back to Terminal, hides toggle, clears slot.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsNothing,
        );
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

        expect(_StatefulMockWebSurfaceState.initCount, 1);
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
      'dark/light theme brightness changes sync hash ?theme= parameter in-place without remounting',
      (tester) async {
        addTearDown(installNoopWakelock());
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
            'Mock Chat http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark$_catppuccinDarkPaletteQuery&tabs=1 reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);

        // Flip to light mode -> hash URL updates to ?theme=light + light palette in place.
        await tester.runAsync(
          () => themeController.setThemeMode(ThemeMode.light),
        );
        await pumpTransition(tester);

        final catppuccinLightQuery = _paletteQuery(
          AppPalette.catppuccin,
          Brightness.light,
        );
        expect(
          find.text(
            'Mock Chat http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light$catppuccinLightQuery&tabs=1 reload=0',
          ),
          findsOneWidget,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
      },
    );

    testWidgets(
      'changing ThemeController palette updates request.url hash params and canvas background in-place without unmounting',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setThemeMode(ThemeMode.dark);
        await themeController.setPalette(AppPalette.tunn);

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

        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_tunnDarkPaletteQuery&tabs=1',
        );
        expect(
          tester
              .widget<ColoredBox>(
                find.byKey(TerminalAgentWebOverlay.overlayKey),
              )
              .color,
          AppPalette.tunn.canvasFor(Brightness.dark),
        );

        // Live palette switch: Tunn -> Catppuccin (same dark brightness).
        await tester.runAsync(
          () => themeController.setPalette(AppPalette.catppuccin),
        );
        await pumpTransition(tester);

        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=1',
        );
        expect(
          tester
              .widget<ColoredBox>(
                find.byKey(TerminalAgentWebOverlay.overlayKey),
              )
              .color,
          AppPalette.catppuccin.canvasFor(Brightness.dark),
        );

        // Live palette + brightness switch: Catppuccin Dark -> Solarized Light.
        await tester.runAsync(() async {
          await themeController.setPalette(AppPalette.solarized);
          await themeController.setThemeMode(ThemeMode.light);
        });
        await pumpTransition(tester);

        final solarizedLight = terminalChatPaletteFor(
          AppPalette.solarized,
          Brightness.light,
        );
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=light'
          '&bg=${solarizedLight.bg}&panel=${solarizedLight.panel}'
          '&raised=${solarizedLight.raised}&line=${solarizedLight.line}'
          '&fg=${solarizedLight.fg}&dim=${solarizedLight.dim}&tabs=1',
        );
        expect(
          tester
              .widget<ColoredBox>(
                find.byKey(TerminalAgentWebOverlay.overlayKey),
              )
              .color,
          AppPalette.solarized.canvasFor(Brightness.light),
        );
      },
    );
  });

  group('TerminalPage persisted Chat mode preference', () {
    testWidgets(
      'toggling Chat ON persists terminalChatMode and re-entering a warm chat tab from Room opens directly in Chat on frame 0 without VT focus',
      (tester) async {
        addTearDown(installNoopWakelock());
        setTestViewport(tester, const Size(390, 844));
        final storage = MemoryKvStore();
        final repository = ThemePreferencesRepository(storage);
        final themeController = ThemeController(repository);
        addTearDown(themeController.dispose);
        await themeController.load();
        expect(themeController.terminalChatMode, isFalse);

        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev/workspace/app',
            stats: NodeStats(cpu: 12, mem: 34, disk: 50),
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
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(session),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('workstation-a', name: 'workstation-a'),
        );
        await tester.runAsync(controller.connect);

        var activeThemeController = themeController;
        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: Builder(
              builder: (context) => TextButton(
                onPressed: () {
                  unawaited(
                    Navigator.of(context).push<void>(
                      PageRouteBuilder<void>(
                        transitionDuration: Duration.zero,
                        reverseTransitionDuration: Duration.zero,
                        pageBuilder: (_, _, _) => TerminalPage(
                          workspace: workspace,
                          themeController: activeThemeController,
                          sftpRepository: NoNetworkSftpRepository(),
                          deps: TerminalPageDeps(
                            agentWebViewBuilder: (context, request) =>
                                _StatefulMockWebSurface(request: request),
                          ),
                        ),
                      ),
                    ),
                  );
                },
                child: const Text('Open Terminal'),
              ),
            ),
          ),
        );

        // First entry with preference OFF -> TUI first, toggle ON persists true.
        await tester.tap(find.text('Open Terminal'));
        await tester.pump();
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);

        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(themeController.terminalChatMode, isTrue);
        await tester.runAsync(() async {
          expect(await storage.read('tunn.terminal_chat_mode.v1'), 'true');
        });

        // Pop back to Room.
        await tester.tap(find.byIcon(Icons.arrow_back_rounded));
        await tester.pump();
        expect(find.text('Open Terminal'), findsOneWidget);

        // Simulate app restart by hydrating a fresh ThemeController from storage.
        final reloadedTheme = ThemeController(repository);
        addTearDown(reloadedTheme.dispose);
        await tester.runAsync(reloadedTheme.load);
        expect(reloadedTheme.terminalChatMode, isTrue);
        activeThemeController = reloadedTheme;

        final initCountBeforeReentry = _StatefulMockWebSurfaceState.initCount;

        // Re-enter warm chat-enabled tab from Room -> frame 0 is directly in Chat!
        await tester.tap(find.text('Open Terminal'));
        await tester.pump();

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          _StatefulMockWebSurfaceState.initCount,
          initCountBeforeReentry + 1,
        );
        expect(find.byIcon(Icons.forum_rounded), findsOneWidget);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        final excludeFocus = tester.widget<ExcludeFocus>(
          find
              .ancestor(
                of: find.byType(TerminalPane),
                matching: find.byType(ExcludeFocus),
              )
              .first,
        );
        expect(excludeFocus.excluding, isTrue);
        final vtViewFrame0 = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtViewFrame0.focusNode?.hasFocus ?? false, isFalse);

        // Post-frame callback also keeps hidden VT terminal unfocused.
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(vtViewFrame0.focusNode?.hasFocus ?? false, isFalse);
      },
    );

    testWidgets(
      'cold connect without initialTabId and terminalChatMode == true holds cover without VT focus until first live TermState, then opens Chat directly',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final fetchGate = Completer<void>();
        final session = ControllableAuxSession(
          fetchStateGate: fetchGate,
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
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
        );

        // Before TermState arrives: TerminalPane stays covered and VT stays unfocused.
        expect(harness.controller.isConnected, isTrue);
        expect(harness.controller.hasLiveState, isFalse);
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(find.byTooltip('Terminal view'), findsOneWidget);
        expect(find.byIcon(Icons.forum_rounded), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsNothing);
        expect(find.byIcon(Icons.edit_note_rounded), findsNothing);
        expect(_StatefulMockWebSurfaceState.initCount, 0);
        final excludeFocus = tester.widget<ExcludeFocus>(
          find
              .ancestor(
                of: find.byType(TerminalPane),
                matching: find.byType(ExcludeFocus),
              )
              .first,
        );
        expect(excludeFocus.excluding, isTrue);
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // After 180ms grace, calm Connecting indicator appears on the same cover.
        await tester.pump(const Duration(milliseconds: 200));
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsOneWidget,
        );
        expect(find.text('Connecting to workstation-a…'), findsOneWidget);
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // First TermState arrives with chatPort > 0 && activeTab.chat == true.
        await tester.runAsync(() async {
          fetchGate.complete();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();

        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsNothing,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(find.byIcon(Icons.forum_rounded), findsOneWidget);
        expect(find.byIcon(Icons.refresh_rounded), findsNothing);
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=1',
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);
        expect(themeController.terminalChatMode, isTrue);
      },
    );

    testWidgets(
      'cold connect to chat agent via snapshot tab (chat: false) holds cover across connecting -> connected until live TermState resolves Chat',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final connectGate = Completer<SshTerminalSession>();
        final fetchGate = Completer<void>();
        final auxSession = ControllableAuxSession(
          fetchStateGate: fetchGate,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.callback((_, _, _) => connectGate.future),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('workstation-a', name: 'workstation-a'),
          snapshotAgents: const [
            RoomAgent(
              tab: 'pane-1',
              title: 'claude',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        controller.beginTabSwitch('pane-1', title: 'claude');
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.tabs.single.chat, isFalse);

        await pumpTerminalPage(
          tester,
          workspace: workspace,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
        );

        // During connecting: covered on themed canvas, switching overlay suppressed, VT unfocused.
        expect(controller.status, TerminalConnectionStatus.connecting);
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(find.byType(TerminalSwitchingOverlay), findsNothing);
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        await tester.pump(const Duration(milliseconds: 200));
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsOneWidget,
        );
        expect(find.text('Connecting to claude…'), findsOneWidget);

        // SSH connects while TermState is still in flight; snapshot tab chat==false
        // must NOT release cover or flash raw TUI.
        connectGate.complete(auxSession);
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        await tester.pump();
        auxSession.emitStdout('RAW TUI FRAME');
        await tester.pump();

        expect(controller.isConnected, isTrue);
        expect(controller.hasLiveState, isFalse);
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // Live TermState arrives -> transitions straight to Chat with zero TUI flash.
        await tester.runAsync(() async {
          fetchGate.complete();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();

        expect(controller.hasLiveState, isTrue);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsNothing,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=1',
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);
      },
    );

    testWidgets(
      'cold connect to plain-shell node releases cover and focuses VT immediately on live TermState',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        // Case 1: completely empty plain-shell TermState (chatPort == 0, no muxer/tabs/cwd).
        final fetchGate = Completer<void>();
        final session = ControllableAuxSession(
          fetchStateGate: fetchGate,
          state: const TermState(),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
        );

        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        await tester.runAsync(() async {
          fetchGate.complete();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();
        await tester.pump();

        expect(harness.controller.hasLiveState, isTrue);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);
        expect(themeController.terminalChatMode, isTrue);

        // Case 2: chat-capable node (chatPort > 0), but active tab is a plain shell (chat: false).
        final fetchGate2 = Completer<void>();
        final muxerPlainSession = ControllableAuxSession(
          fetchStateGate: fetchGate2,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [TerminalTab(id: 'zsh-1', title: 'zsh', active: true)],
          ),
        );
        final harness2 = await pumpTerminalPage(
          tester,
          session: muxerPlainSession,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
        );
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        final vtView2 = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView2.focusNode?.hasFocus ?? false, isFalse);

        await tester.runAsync(() async {
          fetchGate2.complete();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();
        await tester.pump();

        expect(harness2.controller.hasLiveState, isTrue);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(vtView2.focusNode?.hasFocus ?? false, isTrue);
        expect(themeController.terminalChatMode, isTrue);
      },
    );

    testWidgets(
      'cold connect releases cover and focuses VT immediately when ctrl is degraded (aux == null or fetchState fails)',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        // 1. Session without SshSessionAux -> isCtrlDegraded == true right on connect.
        final noAuxHarness = await pumpTerminalPage(
          tester,
          session: FakeTerminalSession(),
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
        );
        await tester.pump();

        expect(noAuxHarness.controller.isCtrlDegraded, isTrue);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(
          tester
                  .widget<VtTerminalView>(find.byType(VtTerminalView))
                  .focusNode
                  ?.hasFocus ??
              false,
          isTrue,
        );

        // 2. Aux session whose initial fetchState fails -> releases cover immediately.
        final failGate = Completer<void>();
        final failingAux = ControllableAuxSession(
          fetchStateGate: failGate,
          failFetchState: true,
        );
        final failHarness = await pumpTerminalPage(
          tester,
          session: failingAux,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
        );

        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        final failVt = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(failVt.focusNode?.hasFocus ?? false, isFalse);

        await tester.runAsync(() async {
          failGate.complete();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();
        await tester.pump();

        expect(failHarness.controller.isCtrlDegraded, isTrue);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(failVt.focusNode?.hasFocus ?? false, isTrue);
      },
    );

    testWidgets(
      'cold connect holds cover across slow SSH connect and releases after bounded 2s timeout when TermState hangs',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final connectGate = Completer<SshTerminalSession>();
        final hungFetchGate = Completer<void>();
        final auxSession = ControllableAuxSession(
          fetchStateGate: hungFetchGate,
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
          repository: FakeTerminalRepository.callback(
            (_, _, _) => connectGate.future,
          ),
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
        );

        // Slow SSH connect (>2.5s): 2s TermState timeout must NOT fire while connecting.
        await tester.pump(const Duration(milliseconds: 2500));
        expect(harness.controller.status, TerminalConnectionStatus.connecting);
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsOneWidget,
        );
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // SSH connects; now the 2s cold-state safety timeout begins.
        connectGate.complete(auxSession);
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        await tester.pump();
        expect(harness.controller.isConnected, isTrue);
        expect(harness.controller.hasLiveState, isFalse);
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );

        // Still held just before 2s.
        await tester.pump(const Duration(milliseconds: 1900));
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // At 2s timeout: cover releases cleanly and focuses VT.
        await tester.pump(const Duration(milliseconds: 150));
        await tester.pump();
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsNothing,
        );
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);
      },
    );

    testWidgets(
      'cold connect releases cover immediately on toggling terminalChatMode off, disconnect, or switching sessions',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        // 1. Toggling terminalChatMode OFF while covered releases cover & focuses VT.
        final hungGate1 = Completer<void>();
        final aux1 = ControllableAuxSession(fetchStateGate: hungGate1);
        final harness1 = await pumpTerminalPage(
          tester,
          session: aux1,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
        );
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        final vt1 = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
        expect(vt1.focusNode?.hasFocus ?? false, isFalse);

        await tester.runAsync(() => themeController.setTerminalChatMode(false));
        await tester.pump();
        await tester.pump();
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(vt1.focusNode?.hasFocus ?? false, isTrue);

        // 2. Disconnect while covered releases cover & shows disconnect overlay without focusing VT.
        await tester.runAsync(() => themeController.setTerminalChatMode(true));
        await tester.pump();
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );

        await tester.runAsync(harness1.controller.disconnect);
        await tester.pump();
        await tester.pump();
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byType(TerminalDisconnectedOverlay), findsOneWidget);
        expect(vt1.focusNode?.hasFocus ?? false, isFalse);

        // 3. Switching from a cold covered session to a warm plain-shell session releases cover immediately.
        final hungGateA = Completer<void>();
        final coldAuxA = ControllableAuxSession(fetchStateGate: hungGateA);
        final warmPlainB = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            tabs: [TerminalTab(id: 'zsh-1', title: 'zsh', active: true)],
          ),
        );
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.mapped({
            'node-a': coldAuxA,
            'node-b': warmPlainB,
          }),
        );
        addTearDown(workspace.dispose);
        final sessionB = workspace.open(buildHost('node-b', name: 'node-b'));
        await tester.runAsync(sessionB.connect);
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        expect(sessionB.hasLiveState, isTrue);

        workspace.open(buildHost('node-a', name: 'node-a'));
        await pumpTerminalPage(
          tester,
          workspace: workspace,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
        );
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );

        workspace.activate(sessionB);
        await tester.pump();
        await tester.pump();
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(
          tester
                  .widget<VtTerminalView>(find.byType(VtTerminalView))
                  .focusNode
                  ?.hasFocus ??
              false,
          isTrue,
        );
      },
    );

    testWidgets(
      'cold connect with terminalChatMode == false renders TUI immediately with zero cover and focuses VT',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        expect(themeController.terminalChatMode, isFalse);

        final fetchGate = Completer<void>();
        final session = ControllableAuxSession(
          fetchStateGate: fetchGate,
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
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
        );

        expect(harness.controller.isConnected, isTrue);
        expect(harness.controller.hasLiveState, isFalse);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsNothing,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          tester
                  .widget<VtTerminalView>(find.byType(VtTerminalView))
                  .focusNode
                  ?.hasFocus ??
              false,
          isTrue,
        );
      },
    );

    testWidgets(
      'switching to a plain shell tab or non-chat node shows TUI without clearing terminalChatMode and auto-restores Chat on return',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final chatSession = ControllableAuxSession(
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
        final plainNodeSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'hc',
            tabs: [
              TerminalTab(
                id: 'pane-plain',
                title: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.mapped({
            'node-chat': chatSession,
            'node-plain': plainNodeSession,
          }),
        );
        addTearDown(workspace.dispose);
        final chatController = workspace.open(
          buildHost('node-chat', name: 'workstation-a'),
        );
        await tester.runAsync(chatController.connect);

        await pumpTerminalPage(
          tester,
          workspace: workspace,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                _StatefulMockWebSurface(request: request),
          ),
        );

        // Starts in Chat on pane-1.
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(themeController.terminalChatMode, isTrue);

        // Switch to plain shell tab pane-2 -> falls back to TUI, keeps preference true.
        await tester.runAsync(() => chatController.selectTab('pane-2'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsNothing,
        );
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(themeController.terminalChatMode, isTrue);
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);

        // Switch back to chat-enabled tab pane-1 -> automatically re-enters Chat!
        await tester.runAsync(() => chatController.selectTab('pane-1'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=2',
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);
        expect(themeController.terminalChatMode, isTrue);

        // Switch to a node without tunn-sh-chat (chatPort == 0) -> falls back to TUI, keeps preference true.
        final plainController = workspace.open(
          buildHost('node-plain', name: 'workstation-b'),
        );
        await tester.runAsync(plainController.connect);
        workspace.activate(plainController);
        await tester.pump();
        await tester.pump();

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsNothing);
        expect(themeController.terminalChatMode, isTrue);

        // Switch back to chat-enabled node -> automatically re-enters Chat!
        workspace.activate(chatController);
        await tester.pump();

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(themeController.terminalChatMode, isTrue);
      },
    );

    testWidgets(
      'explicitly tapping header Chat toggle OFF sets terminalChatMode == false so re-entering from Room opens in TUI',
      (tester) async {
        addTearDown(installNoopWakelock());
        setTestViewport(tester, const Size(390, 844));
        final storage = MemoryKvStore();
        final repository = ThemePreferencesRepository(storage);
        final themeController = ThemeController(repository);
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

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
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(session),
        );
        addTearDown(workspace.dispose);
        final controller = workspace.open(
          buildHost('workstation-a', name: 'workstation-a'),
        );
        await tester.runAsync(controller.connect);

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: Builder(
              builder: (context) => TextButton(
                onPressed: () {
                  unawaited(
                    Navigator.of(context).push<void>(
                      PageRouteBuilder<void>(
                        transitionDuration: Duration.zero,
                        reverseTransitionDuration: Duration.zero,
                        pageBuilder: (_, _, _) => TerminalPage(
                          workspace: workspace,
                          themeController: themeController,
                          sftpRepository: NoNetworkSftpRepository(),
                          deps: TerminalPageDeps(
                            agentWebViewBuilder: (context, request) =>
                                _StatefulMockWebSurface(request: request),
                          ),
                        ),
                      ),
                    ),
                  );
                },
                child: const Text('Open Terminal'),
              ),
            ),
          ),
        );

        // Enter warm session with terminalChatMode == true -> opens in Chat.
        await tester.tap(find.text('Open Terminal'));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // Explicitly toggle OFF -> returns to TUI, restores VT focus, persists false.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsOneWidget,
        );
        expect(themeController.terminalChatMode, isFalse);
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);
        await tester.runAsync(() async {
          expect(await storage.read('tunn.terminal_chat_mode.v1'), 'false');
        });

        // Pop back to Room and re-enter -> opens in TUI on frame 0 and stays TUI after post-frame preload.
        await tester.tap(find.byIcon(Icons.arrow_back_rounded));
        await tester.pump();
        expect(find.text('Open Terminal'), findsOneWidget);

        await tester.tap(find.text('Open Terminal'));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          find.byKey(TerminalAgentWebOverlay.overlayKey, skipOffstage: false),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'same-tab agent exit grace preserves terminalChatMode on tab switch and clears it on explicit header toggle',
      (tester) async {
        addTearDown(installNoopWakelock());
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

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
              TerminalTab(id: 'pane-3', title: 'codex', chat: true),
            ],
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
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

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // pane-1 flips chat: true -> false -> grace keeps Chat visible & preference true.
        session.state = const TermState(
          muxer: 'hc',
          chatPort: 7318,
          tabs: [
            TerminalTab(id: 'pane-1', title: 'zsh', active: true),
            TerminalTab(id: 'pane-2', title: 'zsh'),
            TerminalTab(id: 'pane-3', title: 'codex', chat: true),
          ],
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(themeController.terminalChatMode, isTrue);

        // Switching to plain shell tab exits grace to TUI while preserving terminalChatMode == true.
        await tester.runAsync(() => harness.controller.selectTab('pane-2'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(themeController.terminalChatMode, isTrue);

        // Switching to chat-enabled pane-3 restores Chat automatically.
        await tester.runAsync(() => harness.controller.selectTab('pane-3'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 200));
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // pane-3 flips chat: true -> false -> tapping header toggle sets terminalChatMode == false.
        session.state = const TermState(
          muxer: 'hc',
          chatPort: 7318,
          tabs: [
            TerminalTab(id: 'pane-1', title: 'zsh'),
            TerminalTab(id: 'pane-2', title: 'zsh'),
            TerminalTab(id: 'pane-3', title: 'zsh', active: true),
          ],
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(themeController.terminalChatMode, isFalse);
      },
    );
  });

  group('Chat link routing and floating dock above Chat WebView', () {
    testWidgets(
      'routes external/localhost Chat links to TerminalUrlSheet and chat-origin /__tunn_file links to TerminalFileSheet -> TerminalFileViewer, while rejecting spoofed/broken sentinels and offstage events',
      (tester) async {
        addTearDown(installNoopWakelock());
        final openedBrowser = <({String url, bool commentMode})>[];
        TerminalAgentWebViewRequest? latestRequest;

        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev/docs': [sftpFile('/home/dev/docs/guide.md', 'guide.md')],
          },
          files: {
            '/home/dev/docs/guide.md': Uint8List.fromList(
              utf8.encode('# Guide From Chat\n\nBody text\n'),
            ),
          },
        );
        final session = ControllableAuxSession(
          sftpSession: sftp,
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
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
          deps: TerminalPageDeps(
            onOpenBrowserUrl: (url, {bool initialCommentMode = false}) {
              openedBrowser.add((url: url, commentMode: initialCommentMode));
            },
            agentWebViewBuilder: (context, request) {
              latestRequest = request;
              return _StatefulMockWebSurface(request: request);
            },
          ),
        );

        // Preloaded Offstage in TUI mode: offstage onOpenLink MUST be ignored.
        expect(latestRequest?.onOpenLink, isNotNull);
        latestRequest!.onOpenLink!('https://ignored-while-offstage.example');
        await pumpTransition(tester);
        expect(find.byType(TerminalUrlSheet), findsNothing);

        // Toggle into Chat mode.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // 1. External https:// link -> TerminalUrlSheet with External + Open.
        latestRequest!.onOpenLink!('https://github.com/wsxiaoys/tunn.sh');
        await pumpTransition(tester);
        expect(find.byType(TerminalUrlSheet), findsOneWidget);
        expect(find.text('External'), findsOneWidget);
        await tester.tap(find.text('Open'));
        await pumpTransition(tester);
        expect(openedBrowser, [
          (url: 'https://github.com/wsxiaoys/tunn.sh', commentMode: false),
        ]);

        // 2. Loopback localhost link -> rewritten to <node>.tunn + Comment mode ON.
        latestRequest!.onOpenLink!('http://localhost:5173/dashboard');
        await pumpTransition(tester);
        expect(find.byType(TerminalUrlSheet), findsOneWidget);
        expect(
          find.text('http://workstation-a.tunn:5173/dashboard'),
          findsOneWidget,
        );
        expect(find.text('External'), findsNothing);
        await tester.tap(find.text('Open'));
        await pumpTransition(tester);
        expect(openedBrowser.last, (
          url: 'http://workstation-a.tunn:5173/dashboard',
          commentMode: true,
        ));

        // 3. Valid chat-origin /__tunn_file -> TerminalFileSheet -> TerminalFileViewer.
        latestRequest!.onOpenLink!(
          'http://workstation-a.tunn:7318/__tunn_file?uri=file%3A%2F%2F%2Fhome%2Fdev%2Fdocs%2Fguide.md%23L12-L20',
        );
        await pumpTransition(tester);
        expect(find.byType(TerminalFileSheet), findsOneWidget);
        expect(find.text('guide.md'), findsOneWidget);
        expect(find.text('/home/dev/docs/guide.md:12'), findsOneWidget);
        await tester.tap(find.text('Open'));
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('Guide From Chat'), findsWidgets);

        // Close viewer back to Chat.
        await tester.tap(find.byTooltip('Back'));
        await pumpTransition(
          tester,
          duration: const Duration(milliseconds: 550),
        );
        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // 4. Broken chat-origin /__tunn_file -> ignored (no URL sheet, no File sheet).
        latestRequest!.onOpenLink!(
          'http://workstation-a.tunn:7318/__tunn_file?uri=',
        );
        await pumpTransition(tester);
        expect(find.byType(TerminalUrlSheet), findsNothing);
        expect(find.byType(TerminalFileSheet), findsNothing);

        latestRequest!.onOpenLink!(
          'http://workstation-a.tunn:7318/__tunn_file?uri=https%3A%2F%2Fevil.example',
        );
        await pumpTransition(tester);
        expect(find.byType(TerminalUrlSheet), findsNothing);
        expect(find.byType(TerminalFileSheet), findsNothing);

        // 5. Wrong-host or wrong-port /__tunn_file -> never opens TerminalFileSheet;
        // falls back to TerminalUrlSheet.
        const wrongPort =
            'http://workstation-a.tunn:9999/__tunn_file?uri=file%3A%2F%2F%2Fhome%2Fdev%2Fdocs%2Fguide.md';
        latestRequest!.onOpenLink!(wrongPort);
        await pumpTransition(tester);
        expect(find.byType(TerminalFileSheet), findsNothing);
        expect(find.byType(TerminalUrlSheet), findsOneWidget);
        Navigator.of(tester.element(find.byType(TerminalUrlSheet))).pop();
        await pumpTransition(tester);

        const wrongHost =
            'http://other-node.tunn:7318/__tunn_file?uri=file%3A%2F%2F%2Fhome%2Fdev%2Fdocs%2Fguide.md';
        latestRequest!.onOpenLink!(wrongHost);
        await pumpTransition(tester);
        expect(find.byType(TerminalFileSheet), findsNothing);
        expect(find.byType(TerminalUrlSheet), findsOneWidget);
        Navigator.of(tester.element(find.byType(TerminalUrlSheet))).pop();
        await pumpTransition(tester);
      },
    );

    testWidgets(
      'renders a single TerminalFloatingDock above Chat WebView with avoidBottomRightButton: true, interactive restore/close, and preserves the exact same dock across Chat <-> TUI toggles',
      (tester) async {
        addTearDown(installNoopWakelock());
        final sftp = FakeSftpSession(
          home: '/home/dev',
          tree: {
            '/home/dev/docs': [sftpFile('/home/dev/docs/notes.md', 'notes.md')],
          },
          files: {
            '/home/dev/docs/notes.md': Uint8List.fromList(
              utf8.encode('# Notes\n\nFloating in Chat mode.\n'),
            ),
          },
        );
        final session = ControllableAuxSession(
          sftpSession: sftp,
          state: const TermState(
            cwd: '/home/dev/docs',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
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

        final floatedFile = TerminalFloatingItem(
          id: TerminalFloatingItem.idFor('/home/dev/docs/notes.md'),
          nodeId: harness.controller.host.id,
          path: '/home/dev/docs/notes.md',
          title: 'notes.md',
          subtitle: '~/docs',
          cachedText: '# Notes\n\nFloating in Chat mode.\n',
          floatedAt: DateTime.utc(2026, 12, 31),
        );
        harness.workspace.floatingWindows
          ..setDockPosition(
            edge: TerminalFloatingDockEdge.right,
            verticalFraction: 1.0,
          )
          ..floatItem(floatedFile);
        await pumpTransition(tester);

        // Exactly ONE TerminalFloatingDock exists in TUI mode.
        expect(
          find.byType(TerminalFloatingDock, skipOffstage: false),
          findsOneWidget,
        );
        final dockStateInTui = tester.state(find.byType(TerminalFloatingDock));
        final dockWidgetInTui = tester.widget<TerminalFloatingDock>(
          find.byType(TerminalFloatingDock),
        );
        expect(dockWidgetInTui.avoidBottomRightButton, isFalse);

        // Toggle into Chat mode: exact same dock State stays mounted above
        // TerminalAgentWebOverlay with avoidBottomRightButton: true and zero duplicates!
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await pumpTransition(tester);

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(
          find.byType(TerminalFloatingDock, skipOffstage: false),
          findsOneWidget,
        );
        expect(
          identical(
            tester.state(find.byType(TerminalFloatingDock)),
            dockStateInTui,
          ),
          isTrue,
        );
        final dockWidgetInChat = tester.widget<TerminalFloatingDock>(
          find.byType(TerminalFloatingDock),
        );
        expect(dockWidgetInChat.avoidBottomRightButton, isTrue);

        // Verify right-edge dock at verticalFraction == 1.0 clears bottom-right Send/Stop corner.
        final overlayRect = tester.getRect(
          find.byKey(TerminalAgentWebOverlay.overlayKey),
        );
        final handleRect = tester.getRect(
          find.byKey(TerminalFloatingDock.edgeHandleKey),
        );
        expect(
          overlayRect.bottom - handleRect.bottom,
          greaterThanOrEqualTo(
            TerminalFloatingDock.scrollButtonBottomClearance - 0.5,
          ),
        );

        // Interactive over Chat WebView: tap edge handle -> expands PiP card -> tap restores viewer.
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await pumpTransition(tester);
        expect(
          find.byKey(TerminalFloatingDock.cardKeyFor(floatedFile.id)),
          findsOneWidget,
        );

        await tester.tap(
          find.byKey(TerminalFloatingDock.cardKeyFor(floatedFile.id)),
        );
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewer), findsOneWidget);
        expect(find.textContaining('Floating in Chat mode'), findsWidgets);

        // Minimize back -> returns directly to Chat with dock still visible & interactive.
        await tester.tap(
          find.byKey(const ValueKey('terminal-file-viewer-minimize')),
        );
        await pumpTransition(tester);
        expect(find.byType(TerminalFileViewer), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(find.byKey(TerminalFloatingDock.edgeHandleKey), findsOneWidget);

        // Toggle back to TUI -> same floating dock State & item stay intact.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await pumpTransition(tester);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(
          find.byType(TerminalFloatingDock, skipOffstage: false),
          findsOneWidget,
        );
        expect(
          identical(
            tester.state(find.byType(TerminalFloatingDock)),
            dockStateInTui,
          ),
          isTrue,
        );
        expect(
          harness.workspace.floatingWindows
              .itemsForNode(harness.controller.host.id)
              .single
              .id,
          floatedFile.id,
        );

        // Toggle back to Chat and close card via X button directly above Chat.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await pumpTransition(tester);
        await tester.tap(find.byKey(TerminalFloatingDock.edgeHandleKey));
        await pumpTransition(tester);
        await tester.tap(
          find.byKey(TerminalFloatingDock.cardCloseKeyFor(floatedFile.id)),
        );
        await pumpTransition(tester);
        expect(
          harness.workspace.floatingWindows.hasItemsForNode(
            harness.controller.host.id,
          ),
          isFalse,
        );
        expect(
          find.byType(TerminalFloatingDock, skipOffstage: false),
          findsNothing,
        );
      },
    );

    testWidgets(
      'updates &tabs=N live in-place when tabs are added/closed, and omits tabs= when !hasMuxer',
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
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=2',
        );

        // Add a 3rd tab -> live in-place hash update to &tabs=3 without remount.
        session.state = const TermState(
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
            TerminalTab(id: 'pane-3', title: 'zsh'),
          ],
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=3',
        );

        // Close tabs down to 1 -> live in-place hash update to &tabs=1.
        session.state = const TermState(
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
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=1',
        );

        // Plain shell (!hasMuxer): tabs= is omitted completely.
        session.state = const TermState(
          chatPort: 7318,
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
        expect(harness.controller.hasMuxer, isFalse);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-1?theme=dark'
          '$_catppuccinDarkPaletteQuery',
        );
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          isNot(contains('&tabs=')),
        );
      },
    );

    testWidgets(
      'chat-origin /__tunn_tabs opens TerminalTabSelectorSheet (not TerminalUrlSheet), switches Chat tab cleanly, and ignores spoofed/offstage/plain-shell triggers',
      (tester) async {
        addTearDown(installNoopWakelock());
        TerminalAgentWebViewRequest? latestRequest;

        final session = ControllableAuxSession(
          state: const TermState(
            cwd: '/home/dev',
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
              TerminalTab(
                id: 'pane-2',
                title: 'codex',
                app: 'codex',
                chat: true,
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
            onOpenBrowserUrl: (url, {bool initialCommentMode = false}) {},
            agentWebViewBuilder: (context, request) {
              latestRequest = request;
              return _StatefulMockWebSurface(request: request);
            },
          ),
        );

        // Offstage (TUI mode): /__tunn_tabs is ignored.
        latestRequest!.onOpenLink!(
          'http://workstation-a.tunn:7318/__tunn_tabs',
        );
        await pumpTransition(tester);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalUrlSheet), findsNothing);

        // Toggle into Chat mode.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // 1. Exact chat-origin /__tunn_tabs opens TerminalTabSelectorSheet (NOT TerminalUrlSheet).
        latestRequest!.onOpenLink!(
          'http://workstation-a.tunn:7318/__tunn_tabs',
        );
        await pumpTransition(tester);
        expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
        expect(find.byType(TerminalTabSelectorSheet), findsOneWidget);
        expect(find.byType(TerminalUrlSheet), findsNothing);

        // 2. Selecting pane-2 from TerminalTabSelectorSheet switches Chat WebView in-place.
        await tester.tap(find.byKey(terminalTabRowKey('pane-2')));
        await pumpTransition(tester);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(_StatefulMockWebSurfaceState.initCount, 1);
        expect(_StatefulMockWebSurfaceState.disposeCount, 0);
        expect(
          _StatefulMockWebSurfaceState.observedRequests.last.url,
          'http://workstation-a.tunn:7318/?embed=1#/pane/pane-2?theme=dark'
          '$_catppuccinDarkPaletteQuery&tabs=2',
        );

        // 3. Spoofed /__tunn_tabs routes to TerminalUrlSheet, never TerminalTabSelectorSheet.
        latestRequest!.onOpenLink!(
          'https://workstation-a.tunn:7318/__tunn_tabs',
        );
        await pumpTransition(tester);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalUrlSheet), findsOneWidget);
        Navigator.of(tester.element(find.byType(TerminalUrlSheet))).pop();
        await pumpTransition(tester);

        // 4. Plain shell (!hasMuxer): exact /__tunn_tabs is safely ignored.
        session.state = const TermState(
          cwd: '/home/dev',
          chatPort: 7318,
          tabs: [
            TerminalTab(
              id: 'pane-2',
              title: 'codex',
              app: 'codex',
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
        expect(harness.controller.hasMuxer, isFalse);

        latestRequest!.onOpenLink!(
          'http://workstation-a.tunn:7318/__tunn_tabs',
        );
        await pumpTransition(tester);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalUrlSheet), findsNothing);
      },
    );
  });
}
