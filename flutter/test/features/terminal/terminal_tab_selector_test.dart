import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_paths.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../../support/test_doubles.dart';

void main() {
  const palette = AppPalette.catppuccin;
  const brightness = Brightness.dark;

  /// The `[N]` button now lives in the bottom key bar, so the harness stacks the
  /// header above it: the header keeps its swipe, the bar carries the button.
  Widget page(
    _TabsController session, {
    VoidCallback? onOpenTabs,
    VoidCallback? onToggleKeyboardCompose,
    bool tabsInBar = true,
    String? Function()? lastUsedHarness,
    ValueChanged<String>? onHarnessSelected,
    List<String> Function()? recentFolders,
    ValueChanged<String>? onDirectorySelected,
    DateTime Function() clock = DateTime.now,
  }) {
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    return MaterialApp(
      home: Scaffold(
        body: Builder(
          builder: (context) {
            final open =
                onOpenTabs ??
                () => showTerminalTabSelector(
                  context: context,
                  session: session,
                  palette: palette,
                  brightness: brightness,
                  lastUsedHarness: lastUsedHarness?.call(),
                  onHarnessSelected: onHarnessSelected,
                  recentFolders: recentFolders?.call() ?? const [],
                  onDirectorySelected: onDirectorySelected,
                  clock: clock,
                );
            return Column(
              children: [
                TerminalHeader(
                  session: session,
                  palette: palette,
                  brightness: brightness,
                  onBack: () {},
                  onOpenFiles: () {},
                  onOpenTabs: open,
                  onToggleKeyboardCompose: onToggleKeyboardCompose,
                ),
                const Spacer(),
                TerminalKeyboardBar(
                  controller: session,
                  focusNode: focusNode,
                  palette: palette,
                  brightness: brightness,
                  rows: defaultTerminalKeyboardRows,
                  onOpenTabs: tabsInBar ? open : null,
                ),
              ],
            );
          },
        ),
      ),
    );
  }

  /// The header on its own, for the swipe and "no longer carries it" tests.
  Widget header(_TabsController session, {VoidCallback? onOpenTabs}) =>
      MaterialApp(
        home: Scaffold(
          body: ListenableBuilder(
            listenable: session,
            builder: (context, _) => TerminalHeader(
              session: session,
              palette: palette,
              brightness: brightness,
              onBack: () {},
              onOpenFiles: () {},
              onToggleKeyboardCompose: () {},
              onOpenTabs: onOpenTabs,
            ),
          ),
        ),
      );

  group('[N] tab button in the key bar', () {
    testWidgets('is hidden on a plain shell, shown on a muxer with zero tabs', (
      tester,
    ) async {
      final plain = _TabsController(muxer: '', tabs: _zellijTabs);
      addTearDown(plain.dispose);
      await tester.pumpWidget(page(plain));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);

      final empty = _TabsController(muxer: 'zellij', tabs: const []);
      addTearDown(empty.dispose);
      await tester.pumpWidget(page(empty));
      final button = find.byKey(terminalTabCountButtonKey);
      expect(button, findsOneWidget);
      expect(
        find.descendant(of: button, matching: find.text('Tabs')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: button, matching: find.text('0')),
        findsNothing,
      );
      final tooltip = tester.widget<Tooltip>(
        find.ancestor(of: button, matching: find.byType(Tooltip)).first,
      );
      expect(tooltip.message, 'Tabs');
      final semantics = tester.widget<Semantics>(
        find.ancestor(of: button, matching: find.byType(Semantics)).first,
      );
      expect(semantics.properties.label, 'Tabs');

      // No `onOpenTabs` at all: the bar renders nothing even with tabs.
      final unbounded = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(unbounded.dispose);
      await tester.pumpWidget(page(unbounded, tabsInBar: false));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);
    });

    testWidgets(
      'hc muxer with zero tabs opens the empty sheet and creates a new tab',
      (tester) async {
        final session = _TabsController(muxer: 'hc', tabs: const []);
        addTearDown(session.dispose);
        await tester.pumpWidget(page(session));

        final button = find.byKey(terminalTabCountButtonKey);
        expect(button, findsOneWidget);
        expect(
          find.descendant(of: button, matching: find.text('Tabs')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: button, matching: find.text('0')),
          findsNothing,
        );

        await tester.tap(button);
        await tester.pumpAndSettle();

        final sheet = find.byKey(terminalTabSelectorKey);
        expect(sheet, findsOneWidget);
        expect(
          find.descendant(of: sheet, matching: find.text('No tabs')),
          findsOneWidget,
        );
        expect(find.byKey(terminalTabSelectorNewTabKey), findsOneWidget);

        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();

        expect(session.calls, [
          (TerminalTabAction.newTab, null, null, 'claude'),
        ]);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
      },
    );

    testWidgets('shows a corner dot only for a blocked background tab', (
      tester,
    ) async {
      final quiet = _TabsController(muxer: 'herdr', tabs: _quietTabs);
      addTearDown(quiet.dispose);
      await tester.pumpWidget(page(quiet));
      expect(find.byKey(terminalTabCountButtonKey), findsOneWidget);
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);

      // A blocked tab that is the focused one is already in view: no dot.
      final activeBlocked = _TabsController(
        muxer: 'herdr',
        tabs: const [
          TerminalTab(id: '1', title: 'a', active: true, status: _blocked),
          TerminalTab(id: '2', title: 'b', status: _working),
        ],
      );
      addTearDown(activeBlocked.dispose);
      await tester.pumpWidget(page(activeBlocked));
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);

      final alert = _TabsController(muxer: 'herdr', tabs: _agentTabs);
      addTearDown(alert.dispose);
      await tester.pumpWidget(page(alert));
      final dot = find.byKey(terminalTabAlertDotKey);
      expect(dot, findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(terminalTabCountButtonKey),
          matching: dot,
        ),
        findsOneWidget,
      );
      // The dot sits at the badge's top-right corner, inside the button.
      final button = tester.getRect(find.byKey(terminalTabCountButtonKey));
      final dotRect = tester.getRect(dot);
      expect(dotRect.center.dx, greaterThan(button.center.dx));
      expect(dotRect.center.dy, lessThan(button.center.dy));
      expect(button.contains(dotRect.center), isTrue);
    });
  });

  group('header', () {
    testWidgets('no longer carries [N] or a keyboard-hide glyph', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session, onOpenTabs: () {}));

      expect(find.byKey(terminalTabCountButtonKey), findsNothing);
      expect(find.byIcon(Icons.keyboard_hide_rounded), findsNothing);
      // The Input line toggle stays in the header.
      expect(find.byIcon(Icons.edit_note_rounded), findsOneWidget);
    });
  });

  group('Tab selector sheet', () {
    testWidgets('a flat list highlights the active tab; tap selects + closes', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final sheet = find.byKey(terminalTabSelectorKey);
      expect(sheet, findsOneWidget);
      expect(find.text('3 tabs · zellij'), findsOneWidget);
      for (final title in const ['vim', 'zsh', 'logs']) {
        expect(
          find.descendant(of: sheet, matching: find.text(title)),
          findsOneWidget,
        );
      }
      // No workspace headers in a flat list.
      expect(find.text('Other'), findsNothing);
      // The active tab is highlighted with full foreground icon & bold label.
      final activeRow = find.byKey(terminalTabRowKey('@2'));
      final activeIcon = tester.widget<AgentHarnessIcon>(
        find.descendant(
          of: activeRow,
          matching: find.byType(AgentHarnessIcon),
        ),
      );
      expect(activeIcon.color, palette.foregroundFor(brightness));
      final inactiveIcon = tester.widget<AgentHarnessIcon>(
        find.descendant(
          of: find.byKey(terminalTabRowKey('@1')),
          matching: find.byType(AgentHarnessIcon),
        ),
      );
      expect(inactiveIcon.color, palette.mutedForegroundFor(brightness));

      await tester.tap(find.byKey(terminalTabRowKey('@3')));
      await tester.pumpAndSettle();

      expect(session.calls, [
        (TerminalTabAction.select, '@3', null, null),
      ]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('herdr tabs group under workspace headers', (tester) async {
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final webapp = tester.getRect(find.text('webapp'));
      final infra = tester.getRect(find.text('infra'));
      final agents = tester.getRect(find.text('agents'));
      final shell = tester.getRect(find.text('shell'));
      final deploy = tester.getRect(find.text('deploy'));
      // webapp: agents, shell — then infra: deploy.
      expect(webapp.top, lessThan(agents.top));
      expect(agents.top, lessThan(shell.top));
      expect(shell.top, lessThan(infra.top));
      expect(infra.top, lessThan(deploy.top));
    });

    testWidgets('a workspace header shows the label, not the opaque id', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'herdr', tabs: _labelledHerdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      expect(find.text('Web App'), findsOneWidget);
      expect(find.text('Infra'), findsOneWidget);
      // The opaque ids never reach the header.
      expect(find.text('w1F'), findsNothing);
      expect(find.text('w2F'), findsNothing);
      // A group whose tabs carry no label falls back to its id.
      expect(find.text('w3F'), findsOneWidget);
      expect(find.text('Other'), findsNothing);
    });

    testWidgets(
      'a group\'s + opens in-sheet New tab scoped to that workspace with orthogonal directory',
      (tester) async {
        final session = _TabsController(
          muxer: 'herdr',
          cwd: '/home/u/Projects/tunn.sh',
          tabs: _herdrTabs,
        );
        addTearDown(session.dispose);
        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();

        // The footer quick-launch bar stays visible and offers `New in…` on herdr.
        expect(find.byKey(terminalTabSelectorQuickAgentKey), findsOneWidget);
        expect(find.byKey(terminalTabSelectorNewTabKey), findsOneWidget);
        expect(find.text('New in…'), findsOneWidget);
        expect(find.text('Shell'), findsNothing);

        await tester.tap(
          find.byKey(terminalTabSelectorGroupNewTabKey('webapp')),
        );
        await tester.pumpAndSettle();

        // Switched in-place to the New tab view with flat launch chips,
        // compact directory pill, and prompt field (no WORKSPACE chips).
        expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('')), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('claude')), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('codex')), findsOneWidget);
        expect(find.byKey(terminalNewTabDirectoryToggleKey), findsOneWidget);
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
        expect(find.text('WORKSPACE'), findsNothing);
        expect(session.calls, isEmpty);

        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();

        expect(session.calls, [
          (
            TerminalTabAction.newTab,
            null,
            '/home/u/Projects/tunn.sh',
            'claude',
          ),
        ]);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
      },
    );

    testWidgets(
      'herdr allows picking a recent folder or browsing before launching',
      (tester) async {
        final sftp = _FakeSelectorSftp(
          home: '/home/u',
          tree: {
            '/home/u': [
              const SftpEntry(
                name: 'Projects',
                path: '/home/u/Projects',
                kind: SftpEntryKind.directory,
              ),
            ],
            '/home/u/Projects': [
              const SftpEntry(
                name: 'api',
                path: '/home/u/Projects/api',
                kind: SftpEntryKind.directory,
              ),
              const SftpEntry(
                name: 'zealt',
                path: '/home/u/Projects/zealt',
                kind: SftpEntryKind.directory,
              ),
            ],
            '/home/u/Projects/api': const [],
            '/home/u/Projects/zealt': const [],
          },
        );
        final session = _TabsController(
          muxer: 'herdr',
          cwd: '/home/u/Projects',
          sftp: sftp,
          tabs: _herdrTabs,
        );
        addTearDown(session.dispose);
        final recordedDirs = <String>[];
        await tester.pumpWidget(
          page(
            session,
            recentFolders: () => const ['/home/u/Projects/zealt'],
            onDirectorySelected: recordedDirs.add,
          ),
        );

        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        // Expand directory to pick a recent folder, then browse to another folder.
        await tester.tap(find.byKey(terminalNewTabDirectoryToggleKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(terminalNewTabRecentDirKey('/home/u/Projects/zealt')),
        );
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(terminalNewTabBrowseKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalFolderBrowserParentKey));
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(terminalFolderBrowserRowKey('/home/u/Projects/api')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalFolderBrowserSelectKey));
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();

        expect(session.calls, [
          (
            TerminalTabAction.newTab,
            null,
            '/home/u/Projects/api',
            'claude',
          ),
        ]);
        expect(recordedDirs, ['/home/u/Projects/api']);
      },
    );

    testWidgets(
      'tuios shows New in… and DIRECTORY (no WORKSPACE) and submits cwd + harness',
      (tester) async {
        final session = _TabsController(
          muxer: 'tuios',
          cwd: '/home/u/work',
          tabs: const [
            TerminalTab(id: 'w1', title: 'zsh', workspace: '1', active: true),
            TerminalTab(id: 'w2', title: 'codex', workspace: '2'),
          ],
        );
        addTearDown(session.dispose);
        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();

        expect(find.text('New in…'), findsOneWidget);
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        expect(find.byKey(terminalNewTabDirectoryToggleKey), findsOneWidget);
        expect(find.text('WORKSPACE'), findsNothing);
        await tester.tap(find.byKey(terminalNewTabDirectoryToggleKey));
        await tester.pumpAndSettle();
        expect(find.text('DIRECTORY'), findsOneWidget);
        await tester.enterText(
          find.byKey(terminalNewTabDirectoryFieldKey),
          '/home/u/other',
        );
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();

        expect(session.calls, [
          (TerminalTabAction.newTab, null, '/home/u/other', 'claude'),
        ]);
      },
    );

    testWidgets(
      'any non-empty muxer shows New in… and DIRECTORY (no WORKSPACE)',
      (tester) async {
        final session = _TabsController(
          muxer: 'screen',
          cwd: '/home/u/work',
          tabs: const [
            TerminalTab(id: '0', title: 'zsh', workspace: 'ws1', active: true),
          ],
        );
        addTearDown(session.dispose);
        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();

        expect(find.text('New in…'), findsOneWidget);
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        expect(find.byKey(terminalNewTabDirectoryToggleKey), findsOneWidget);
        expect(find.text('WORKSPACE'), findsNothing);

        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(session.calls, [
          (TerminalTabAction.newTab, null, '/home/u/work', 'claude'),
        ]);
      },
    );

    testWidgets('footer quick button opens default Agent in 1 tap (no Shell)', (
      tester,
    ) async {
      final session = _TabsController(
        muxer: 'rex',
        cwd: '/home/u/Projects/tunn.sh',
        tabs: const [
          TerminalTab(
            id: 'b1',
            title: 'claude',
            workspace: '/home/u/Projects/tunn.sh',
            workspaceLabel: 'tunn.sh',
            active: true,
          ),
        ],
      );
      addTearDown(session.dispose);
      var lastHarness = 'codex';
      final recordedDirs = <String>[];
      await tester.pumpWidget(
        page(
          session,
          lastUsedHarness: () => lastHarness,
          onHarnessSelected: (h) => lastHarness = h,
          onDirectorySelected: recordedDirs.add,
        ),
      );

      // 1-tap default Agent (Codex) in current folder; Shell is not in the tab list footer.
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();
      expect(find.text('Shell'), findsNothing);
      await tester.tap(find.byKey(terminalTabSelectorQuickAgentKey));
      await tester.pumpAndSettle();
      expect(session.calls.last, (
        TerminalTabAction.newTab,
        null,
        '/home/u/Projects/tunn.sh',
        'codex',
      ));
      expect(recordedDirs, ['/home/u/Projects/tunn.sh']);
    });

    testWidgets('the footer New in… opens flat chips and starts picked agent', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      expect(find.byKey(terminalTabSelectorNewTabKey), findsOneWidget);
      expect(find.byKey(terminalTabSelectorGroupNewTabKey('')), findsNothing);
      expect(find.text('Other'), findsNothing);

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalNewTabDirectoryToggleKey), findsOneWidget);
      expect(find.text('WORKSPACE'), findsNothing);
      await tester.tap(find.byKey(terminalNewTabHarnessKey('codex')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalNewTabSubmitKey));
      await tester.pumpAndSettle();

      expect(session.calls, [
        (TerminalTabAction.newTab, null, null, 'codex'),
      ]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('Shell chip sits last after agents and updates CTA label', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();
      expect(find.text('Start Claude Code'), findsOneWidget);

      // Agents lead the launch chips; Shell sits at the end.
      final piX = tester
          .getTopLeft(find.byKey(terminalNewTabHarnessKey('pi')))
          .dx;
      final shellX = tester
          .getTopLeft(find.byKey(terminalNewTabHarnessKey('')))
          .dx;
      expect(piX, lessThan(shellX));

      await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
      await tester.tap(find.byKey(terminalNewTabHarnessKey('')));
      await tester.pumpAndSettle();
      expect(find.text('Open Shell'), findsOneWidget);

      await tester.tap(find.byKey(terminalNewTabSubmitKey));
      await tester.pumpAndSettle();

      expect(session.calls, [
        (TerminalTabAction.newTab, null, null, ''),
      ]);
    });

    testWidgets('Antigravity starts its agy wire value', (tester) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();

      expect(
        find.byKey(terminalNewTabHarnessKey('antigravity')),
        findsOneWidget,
      );
      await tester.tap(find.byKey(terminalNewTabHarnessKey('antigravity')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalNewTabSubmitKey));
      await tester.pumpAndSettle();

      expect(session.calls, [
        (TerminalTabAction.newTab, null, null, 'antigravity'),
      ]);
    });

    testWidgets('back button returns from New tab to tab list without creating', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalNewTabViewKey), findsOneWidget);

      await tester.tap(find.byKey(terminalNewTabBackKey));
      await tester.pumpAndSettle();

      expect(session.calls, isEmpty);
      expect(find.byKey(terminalNewTabViewKey), findsNothing);
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      expect(find.text('3 tabs · zellij'), findsOneWidget);
    });

    testWidgets(
      'recent folder chips pick another directory and expand ~ via SFTP home',
      (tester) async {
        final sftp = _FakeSelectorSftp(
          home: '/home/u',
          tree: {
            '/home/u': [
              const SftpEntry(
                name: 'Projects',
                path: '/home/u/Projects',
                kind: SftpEntryKind.directory,
              ),
            ],
            '/home/u/Projects': [
              const SftpEntry(
                name: 'tunn.sh',
                path: '/home/u/Projects/tunn.sh',
                kind: SftpEntryKind.directory,
              ),
              const SftpEntry(
                name: 'zealt',
                path: '/home/u/Projects/zealt',
                kind: SftpEntryKind.directory,
              ),
            ],
          },
        );
        final session = _TabsController(
          muxer: 'rex',
          cwd: '/home/u/Projects/tunn.sh',
          sftp: sftp,
          tabs: const [
            TerminalTab(
              id: 'b1',
              title: 'claude',
              workspace: '/home/u/Projects/tunn.sh',
              workspaceLabel: 'tunn.sh',
              active: true,
            ),
          ],
        );
        addTearDown(session.dispose);

        final recordedDirs = <String>[];
        await tester.pumpWidget(
          page(
            session,
            recentFolders: () => const [
              '/home/u/Projects/zealt',
              '/home/u/work/app',
              '/home/u/personal/app',
            ],
            onDirectorySelected: recordedDirs.add,
          ),
        );

        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        // Directory starts collapsed for agents; expand to edit and pick recent chips.
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabDirectoryToggleKey), findsOneWidget);
        await tester.tap(find.byKey(terminalNewTabDirectoryToggleKey));
        await tester.pumpAndSettle();

        // Colliding basenames are disambiguated, and folder-grouped rex has no WORKSPACE section.
        expect(find.text('WORKSPACE'), findsNothing);
        expect(find.text('work/app'), findsOneWidget);
        expect(find.text('personal/app'), findsOneWidget);

        await tester.tap(
          find.byKey(terminalNewTabRecentDirKey('/home/u/Projects/zealt')),
        );
        await tester.pumpAndSettle();

        final field = tester.widget<TextField>(
          find.byKey(terminalNewTabDirectoryFieldKey),
        );
        expect(field.controller?.text, '~/Projects/zealt');

        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();

        // `~` is expanded back to the absolute path the node expects, sent as cwd.
        expect(session.calls, [
          (
            TerminalTabAction.newTab,
            null,
            '/home/u/Projects/zealt',
            'claude',
          ),
        ]);
        expect(recordedDirs, ['/home/u/Projects/zealt']);
      },
    );

    testWidgets(
      'in-sheet folder browser navigates, creates a subfolder, and selects it',
      (tester) async {
        final sftp = _FakeSelectorSftp(
          home: '/home/u',
          tree: {
            '/home/u': [
              const SftpEntry(
                name: 'Projects',
                path: '/home/u/Projects',
                kind: SftpEntryKind.directory,
              ),
              const SftpEntry(
                name: 'notes.txt',
                path: '/home/u/notes.txt',
                kind: SftpEntryKind.file,
              ),
            ],
            '/home/u/Projects': [
              const SftpEntry(
                name: 'zealt',
                path: '/home/u/Projects/zealt',
                kind: SftpEntryKind.directory,
              ),
            ],
            '/home/u/Projects/zealt': const [],
          },
        );
        final session = _TabsController(
          muxer: 'rex',
          cwd: '/home/u/Projects',
          sftp: sftp,
          tabs: const [
            TerminalTab(
              id: 'b1',
              title: 'zsh',
              workspace: '/home/u/Projects',
              workspaceLabel: 'Projects',
              active: true,
            ),
          ],
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(terminalNewTabBrowseKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalFolderBrowserViewKey), findsOneWidget);

        // Navigate up to /home/u: files are hidden, folders remain visible.
        await tester.tap(find.byKey(terminalFolderBrowserParentKey));
        await tester.pumpAndSettle();
        expect(find.text('notes.txt'), findsNothing);
        expect(
          find.byKey(terminalFolderBrowserRowKey('/home/u/Projects')),
          findsOneWidget,
        );

        // Enter Projects and create a new folder inline.
        await tester.tap(
          find.byKey(terminalFolderBrowserRowKey('/home/u/Projects')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalFolderBrowserMkdirKey));
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(terminalFolderBrowserMkdirFieldKey),
          'sandbox',
        );
        await tester.tap(find.byKey(terminalFolderBrowserMkdirConfirmKey));
        await tester.pumpAndSettle();

        expect(sftp.createdDirs, ['/home/u/Projects/sandbox']);
        expect(find.text('Use "~/Projects/sandbox"'), findsOneWidget);

        // Confirm selection back to New tab and launch.
        await tester.tap(find.byKey(terminalFolderBrowserSelectKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabViewKey), findsOneWidget);

        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(session.calls, [
          (
            TerminalTabAction.newTab,
            null,
            '/home/u/Projects/sandbox',
            'claude',
          ),
        ]);
      },
    );

    testWidgets('the close button closes a tab and the sheet stays open', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabCloseKey('@1')));
      await tester.pumpAndSettle();

      expect(session.calls, [
        (TerminalTabAction.close, '@1', null, null),
      ]);
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('@1')), findsNothing);
      expect(find.text('2 tabs · zellij'), findsOneWidget);
    });

    testWidgets('swiping a tab away closes it', (tester) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.drag(
        find.byKey(terminalTabRowKey('@3')),
        const Offset(-500, 0),
      );
      await tester.pumpAndSettle();

      expect(session.calls, [
        (TerminalTabAction.close, '@3', null, null),
      ]);
    });
  });

  group('bottom safe area (iOS home indicator)', () {
    // A Face ID iPhone reserves a 34pt bottom inset for the home indicator.
    // The test view is put at a 1:1 ratio so the physical padding is the
    // logical 34 the widgets see through MediaQuery.paddingOf.
    void iosBottomInset(WidgetTester tester, {double bottom = 34}) {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(800, 600);
      tester.view.padding = FakeViewPadding(bottom: bottom);
      addTearDown(tester.view.reset);
    }

    double viewportBottom(WidgetTester tester) =>
        tester.view.physicalSize.height / tester.view.devicePixelRatio;

    testWidgets('the grouped herdr footer clears the inset', (tester) async {
      iosBottomInset(tester);
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final button = tester.getRect(find.byKey(terminalTabSelectorQuickAgentKey));
      expect(viewportBottom(tester) - button.bottom, greaterThanOrEqualTo(34));
    });

    testWidgets('the flat zellij footer clears the inset exactly once', (
      tester,
    ) async {
      iosBottomInset(tester);
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final button = tester.getRect(find.byKey(terminalTabSelectorNewTabKey));
      final gap = viewportBottom(tester) - button.bottom;
      expect(gap, greaterThanOrEqualTo(34));
      expect(gap, lessThan(34 + 16));
    });

    testWidgets('the New tab CTA clears the inset', (tester) async {
      iosBottomInset(tester);
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorGroupNewTabKey('webapp')));
      await tester.pumpAndSettle();

      final submit = tester.getRect(find.byKey(terminalNewTabSubmitKey));
      expect(viewportBottom(tester) - submit.bottom, greaterThanOrEqualTo(34));
    });
  });

  group('header swipe', () {
    testWidgets('swipes left / right to the next / previous tab', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session, onOpenTabs: () {}));

      await tester.fling(
        find.byType(TerminalHeader),
        const Offset(-200, 0),
        1000,
      );
      await tester.pumpAndSettle();
      expect(session.calls.last, (
        TerminalTabAction.select,
        '@3',
        null,
        null,
      ));

      await tester.fling(
        find.byType(TerminalHeader),
        const Offset(200, 0),
        1000,
      );
      await tester.pumpAndSettle();
      expect(session.calls.last, (
        TerminalTabAction.select,
        '@2',
        null,
        null,
      ));
    });

    testWidgets('does nothing with a single tab', (tester) async {
      final session = _TabsController(
        muxer: 'zellij',
        tabs: const [TerminalTab(id: '@1', title: 'only', active: true)],
      );
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session, onOpenTabs: () {}));

      expect(find.byType(TerminalTabSwipeDetector), findsOneWidget);
      await tester.fling(
        find.byType(TerminalHeader),
        const Offset(-200, 0),
        1000,
      );
      await tester.pumpAndSettle();
      expect(session.calls, isEmpty);
    });
  });

  group('defaultNewTabHarness', () {
    test('falls back to claude when no availableHarnesses are advertised', () {
      final shell = _TabsController(muxer: '', tabs: const []);
      addTearDown(shell.dispose);
      expect(defaultNewTabHarness(shell).harness, 'claude');

      final none = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(none.dispose);
      expect(defaultNewTabHarness(none).harness, 'claude');
    });

    test('uses the first node-advertised availableHarnesses entry when present', () {
      final advertised = _TabsController(
        muxer: 'zellij',
        tabs: _zellijTabs,
        availableHarnesses: const [
          TermHarness(id: 'codex', label: 'Codex'),
          TermHarness(id: 'pi', label: 'Pi'),
        ],
      );
      addTearDown(advertised.dispose);
      expect(defaultNewTabHarness(advertised).harness, 'codex');
      expect(defaultNewTabHarness(advertised).label, 'Codex');
    });

    test('prefers lastUsedHarness when available, else falls back to first', () {
      final advertised = _TabsController(
        muxer: 'zellij',
        tabs: _zellijTabs,
        availableHarnesses: const [
          TermHarness(id: 'claude', label: 'Claude Code'),
          TermHarness(id: 'codex', label: 'Codex'),
          TermHarness(id: 'pi', label: 'Pi'),
        ],
      );
      addTearDown(advertised.dispose);

      expect(
        defaultNewTabHarness(advertised, lastUsedHarness: 'pi').harness,
        'pi',
      );
      expect(
        defaultNewTabHarness(advertised, lastUsedHarness: 'opencode').harness,
        'claude',
      );
      expect(
        defaultNewTabHarness(advertised, lastUsedHarness: '').harness,
        'claude',
      );
    });

    testWidgets(
      'remembers the last launched agent harness and ignores plain shell',
      (tester) async {
        final session = _TabsController(
          muxer: 'zellij',
          tabs: _zellijTabs,
          availableHarnesses: const [
            TermHarness(id: 'claude', label: 'Claude Code'),
            TermHarness(id: 'codex', label: 'Codex'),
            TermHarness(id: 'pi', label: 'Pi'),
          ],
        );
        addTearDown(session.dispose);

        var lastHarness = '';
        await tester.pumpWidget(
          page(
            session,
            lastUsedHarness: () => lastHarness,
            onHarnessSelected: (harness) => lastHarness = harness,
          ),
        );

        // First launch: pick Codex from the flat chips.
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabHarnessKey('codex')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(lastHarness, 'codex');
        expect(session.calls.last, (
          TerminalTabAction.newTab,
          null,
          null,
          'codex',
        ));

        // Next open: footer quick-agent button and New tab CTA default to Codex.
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        expect(
          find.descendant(
            of: find.byKey(terminalTabSelectorQuickAgentKey),
            matching: find.text('Codex'),
          ),
          findsOneWidget,
        );
        await tester.tap(find.byKey(terminalTabSelectorQuickAgentKey));
        await tester.pumpAndSettle();
        expect(session.calls.last, (
          TerminalTabAction.newTab,
          null,
          null,
          'codex',
        ));

        // Opening a plain shell from New tab does not overwrite the remembered agent.
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
        await tester.tap(find.byKey(terminalNewTabHarnessKey('')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(lastHarness, 'codex');
        expect(session.calls.last, (
          TerminalTabAction.newTab,
          null,
          null,
          '',
        ));
      },
    );

    testWidgets(
      'new-tab view renders node availableHarnesses when non-empty',
      (tester) async {
        final session = _TabsController(
          muxer: 'zellij',
          tabs: _zellijTabs,
          availableHarnesses: const [
            TermHarness(id: 'codex', label: 'Codex'),
            TermHarness(id: 'pi', label: 'Pi'),
          ],
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        expect(find.byKey(terminalNewTabHarnessKey('codex')), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('pi')), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('claude')), findsNothing);
        expect(find.byKey(terminalNewTabHarnessKey('opencode')), findsNothing);
        expect(
          find.byKey(terminalNewTabHarnessKey('antigravity')),
          findsNothing,
        );

        await tester.tap(find.byKey(terminalNewTabHarnessKey('pi')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(session.calls, [
          (TerminalTabAction.newTab, null, null, 'pi'),
        ]);
      },
    );

    testWidgets(
      'new-tab view falls back to static 5-item list when availableHarnesses is empty',
      (tester) async {
        final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        for (final choice in terminalNewTabHarnesses) {
          expect(
            find.byKey(terminalNewTabHarnessKey(choice.harness)),
            findsOneWidget,
          );
        }
      },
    );

    testWidgets(
      'compact directory pill expands, collapses, and opens Browse in 1 tap',
      (tester) async {
        final sftp = _FakeSelectorSftp(
          home: '/home/u',
          tree: {
            '/home/u': [
              const SftpEntry(
                name: 'app',
                path: '/home/u/app',
                kind: SftpEntryKind.directory,
              ),
            ],
            '/home/u/app': const [],
          },
        );
        final session = _TabsController(
          muxer: 'rex',
          cwd: '/home/u/app',
          sftp: sftp,
          tabs: const [
            TerminalTab(
              id: 'b1',
              title: 'claude',
              workspace: '/home/u/app',
              workspaceLabel: 'app',
              active: true,
            ),
          ],
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        // Collapsed by default for agents, showing tilde-shortened path and 1-tap Browse label.
        expect(find.byKey(terminalNewTabDirectoryToggleKey), findsOneWidget);
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabBrowseKey), findsOneWidget);
        expect(find.text('Browse'), findsOneWidget);
        expect(find.text('~/app'), findsOneWidget);

        // Expand shows DIRECTORY field, Browse button, and collapse toggle.
        await tester.tap(find.byKey(terminalNewTabDirectoryToggleKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsOneWidget);
        expect(find.text('DIRECTORY'), findsOneWidget);
        expect(find.text('Done'), findsOneWidget);

        // Collapse returns to the 1-row pill.
        await tester.tap(find.byKey(terminalNewTabDirectoryToggleKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabDirectoryToggleKey), findsOneWidget);

        // 1-tap Browse from collapsed bar opens the folder browser directly.
        await tester.tap(find.byKey(terminalNewTabBrowseKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalFolderBrowserViewKey), findsOneWidget);
      },
    );

    testWidgets(
      'prompt composer visibility, Shell auto-expand, CTA label, and draft preservation',
      (tester) async {
        final sftp = _FakeSelectorSftp(
          home: '/home/u',
          tree: {
            '/home/u': [
              const SftpEntry(
                name: 'repo',
                path: '/home/u/repo',
                kind: SftpEntryKind.directory,
              ),
            ],
            '/home/u/repo': const [],
          },
        );
        final session = _TabsController(
          muxer: 'rex',
          cwd: '/home/u/repo',
          sftp: sftp,
          tabs: const [
            TerminalTab(
              id: 'b1',
              title: 'claude',
              workspace: '/home/u/repo',
              workspaceLabel: 'repo',
              active: true,
            ),
          ],
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        // Agent selected: prompt composer visible, CTA is Start Claude Code.
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
        expect(find.text('Start Claude Code'), findsOneWidget);
        expect(find.text('Start Claude Code & Send'), findsNothing);

        // Whitespace-only keeps CTA as Start Claude Code.
        await tester.enterText(
          find.byKey(terminalNewTabPromptFieldKey),
          '   \n  ',
        );
        await tester.pumpAndSettle();
        expect(find.text('Start Claude Code'), findsOneWidget);
        expect(find.text('Start Claude Code & Send'), findsNothing);

        // Non-empty prompt flips CTA to Start Claude Code & Send with arrow icon.
        await tester.enterText(
          find.byKey(terminalNewTabPromptFieldKey),
          '  fix the failing test  ',
        );
        await tester.pumpAndSettle();
        expect(find.text('Start Claude Code & Send'), findsOneWidget);
        expect(
          find.descendant(
            of: find.byKey(terminalNewTabSubmitKey),
            matching: find.byIcon(Icons.arrow_upward_rounded),
          ),
          findsOneWidget,
        );

        // Switching agent preserves draft and updates CTA label.
        await tester.tap(find.byKey(terminalNewTabHarnessKey('codex')));
        await tester.pumpAndSettle();
        expect(find.text('Start Codex & Send'), findsOneWidget);
        expect(
          tester
              .widget<TextField>(find.byKey(terminalNewTabPromptFieldKey))
              .controller
              ?.text,
          '  fix the failing test  ',
        );

        // Switching to Shell hides prompt composer and expands Directory automatically.
        await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
        await tester.tap(find.byKey(terminalNewTabHarnessKey('')));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabPromptFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsOneWidget);
        expect(find.text('Open Shell'), findsOneWidget);

        // Switching back to an agent restores prompt composer with draft intact.
        await tester.ensureVisible(
          find.byKey(terminalNewTabHarnessKey('claude')),
        );
        await tester.tap(find.byKey(terminalNewTabHarnessKey('claude')));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
        expect(
          tester
              .widget<TextField>(find.byKey(terminalNewTabPromptFieldKey))
              .controller
              ?.text,
          '  fix the failing test  ',
        );

        // Round-tripping through folder browser preserves draft too.
        await tester.tap(find.byKey(terminalNewTabBrowseKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalFolderBrowserViewKey), findsOneWidget);
        await tester.tap(find.byKey(terminalFolderBrowserSelectKey));
        await tester.pumpAndSettle();
        expect(
          tester
              .widget<TextField>(find.byKey(terminalNewTabPromptFieldKey))
              .controller
              ?.text,
          '  fix the failing test  ',
        );

        // Submitting passes trimmed prompt to session.newTab.
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(session.calls, [
          (TerminalTabAction.newTab, null, '/home/u/repo', 'claude'),
        ]);
        expect(session.newTabPrompts, ['fix the failing test']);
      },
    );

    testWidgets(
      'blank prompt and Shell submit null prompt',
      (tester) async {
        final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));

        // 1. Agent with whitespace-only prompt sends prompt: null.
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(terminalNewTabPromptFieldKey),
          '   \t\n ',
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(session.calls.last, (
          TerminalTabAction.newTab,
          null,
          null,
          'claude',
        ));
        expect(session.newTabPrompts.last, isNull);

        // 2. Typing a prompt then switching to Shell sends prompt: null.
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(terminalNewTabPromptFieldKey),
          'ignored for shell',
        );
        await tester.pumpAndSettle();
        await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
        await tester.tap(find.byKey(terminalNewTabHarnessKey('')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(session.calls.last, (
          TerminalTabAction.newTab,
          null,
          null,
          '',
        ));
        expect(session.newTabPrompts.last, isNull);
      },
    );

    testWidgets(
      'New tab sheet renders with zero overflow at 390x844 with keyboard insets',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final session = _TabsController(
          muxer: 'herdr',
          cwd: '/home/u/Projects/very-long-workspace-folder-name',
          tabs: _herdrTabs,
        );
        addTearDown(session.dispose);

        Widget buildSheet(double keyboardBottom) => MaterialApp(
          theme: ThemeData.dark(),
          home: MediaQuery(
            data: MediaQueryData(
              size: const Size(390, 844),
              viewInsets: EdgeInsets.only(bottom: keyboardBottom),
            ),
            child: Scaffold(
              body: Align(
                alignment: Alignment.bottomCenter,
                child: Material(
                  color: palette.panelFor(Brightness.dark),
                  child: TerminalTabSelectorSheet(
                    session: session,
                    palette: palette,
                    brightness: Brightness.dark,
                    startOnNewTab: true,
                    recentFolders: const [
                      '/home/u/Projects/alpha',
                      '/home/u/Projects/beta',
                    ],
                  ),
                ),
              ),
            ),
          ),
        );

        await tester.pumpWidget(buildSheet(0));
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull);
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
        expect(find.byKey(terminalNewTabSubmitKey), findsOneWidget);
        expect(find.text('WORKSPACE'), findsNothing);

        await tester.pumpWidget(buildSheet(310));
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull);
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
        expect(find.byKey(terminalNewTabSubmitKey), findsOneWidget);

        // Expand directory while keyboard is up and type a multiline prompt: still zero overflow.
        await tester.tap(find.byKey(terminalNewTabDirectoryToggleKey));
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(terminalNewTabPromptFieldKey),
          'line 1\nline 2\nline 3\nline 4',
        );
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull);
      },
    );
  });

  group('agent status', () {
    testWidgets('sheet rows: state dots, msg / kind subtitles, quiet idle', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'herdr', tabs: _agentTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      Color dotColor(String id) {
        final dot = tester.widget<AgentStatusDot>(
          find.byKey(terminalTabStatusDotKey(id)),
        );
        return dot.color;
      }

      const b = Brightness.dark;
      expect(dotColor('w'), agentStatusDotColor(AgentState.working, palette, b));
      expect(dotColor('w'), isNot(palette.terminalThemeFor(b).cyan));
      expect(dotColor('b'), agentStatusColor(AgentState.blocked, palette, b));
      expect(dotColor('q'), agentStatusColor(AgentState.blocked, palette, b));
      expect(dotColor('d'), agentStatusColor(AgentState.done, palette, b));
      expect(dotColor('e'), agentStatusColor(AgentState.error, palette, b));
      // Idle and status-less rows stay calm: no dot, no subtitle.
      expect(find.byKey(terminalTabStatusDotKey('i')), findsNothing);
      expect(find.byKey(terminalTabStatusDotKey('n')), findsNothing);
      expect(find.text('napping'), findsNothing);

      Finder inRow(String id, String text) => find.descendant(
        of: find.byKey(terminalTabRowKey(id)),
        matching: find.text(text),
      );
      expect(inRow('w', 'Running tests'), findsOneWidget);
      expect(inRow('b', 'Allow git push?'), findsOneWidget);
      expect(inRow('q', 'Needs answer'), findsOneWidget);
      expect(inRow('e', 'Build failed'), findsOneWidget);
      // done without a msg: a dot and no subtitle.
      expect(
        find.descendant(
          of: find.byKey(terminalTabRowKey('d')),
          matching: find.byType(Text),
        ),
        findsOneWidget,
      );

      // A plain row keeps its 48px height; a subtitle row grows only a little.
      expect(tester.getSize(find.byKey(terminalTabRowKey('n'))).height, 48);
      expect(tester.getSize(find.byKey(terminalTabRowKey('i'))).height, 48);
      expect(
        tester.getSize(find.byKey(terminalTabRowKey('b'))).height,
        inInclusiveRange(48, 56),
      );
      expect(tester.takeException(), isNull);
    });

    testWidgets('zellij tabs without status render exactly as before', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();
      expect(find.byType(AgentStatusDot), findsNothing);
      for (final id in const ['@1', '@2', '@3']) {
        expect(tester.getSize(find.byKey(terminalTabRowKey(id))).height, 48);
      }
    });

    test('agentStatusSubtitle fallbacks by kind', () {
      expect(agentStatusSubtitle(null), isNull);
      expect(
        agentStatusSubtitle(
          const AgentStatus(state: AgentState.idle, msg: 'x'),
        ),
        isNull,
      );
      expect(
        agentStatusSubtitle(const AgentStatus(state: AgentState.done)),
        isNull,
      );
      expect(
        agentStatusSubtitle(
          const AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.permission,
          ),
        ),
        'Needs permission',
      );
      expect(
        agentStatusSubtitle(
          const AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.auth,
          ),
        ),
        'Needs sign-in',
      );
      expect(
        agentStatusSubtitle(const AgentStatus(state: AgentState.blocked)),
        'Needs input',
      );
      expect(
        agentStatusColor(AgentState.idle, AppPalette.tunn, Brightness.dark),
        isNull,
      );
      expect(
        agentStatusColor(AgentState.working, AppPalette.tunn, Brightness.dark),
        isNull,
      );
      expect(
        agentStatusDotColor(AgentState.idle, AppPalette.tunn, Brightness.dark),
        isNull,
      );
      expect(
        agentStatusDotColor(
          AgentState.working,
          AppPalette.tunn,
          Brightness.dark,
        ),
        AppPalette.tunn.foregroundFor(Brightness.dark).withValues(alpha: 0.45),
      );
    });
  });

  group('rich tab display (4-slot model)', () {
    test('TermState.fromJson parses app, cwd_label, prev_msg, progress, since', () {
      final state = TermState.fromJson({
        'muxer': 'rex',
        'tabs': [
          {
            'id': 't1',
            'title': 'Antigravity',
            'app': 'antigravity',
            'workspace': '/home/dev/app',
            'workspace_label': 'app',
            'cwd_label': 'app',
            'active': true,
            'status': {
              'state': 'working',
              'msg': '  Running tests  ',
              'prev_msg': true,
              'progress': 45,
              'since': '2026-12-06T07:50:00Z',
            },
          },
          {
            'id': 't2',
            'title': 'Shell',
            'status': {
              'state': 'working',
              'msg': '',
              'prev_msg': true,
              'progress': 101,
            },
          },
          {
            'id': 't3',
            'title': 'Bad progress',
            'status': {
              'state': 'working',
              'progress': -5,
            },
          },
        ],
      });

      expect(state.tabs, hasLength(3));
      final t1 = state.tabs[0];
      expect(t1.app, 'antigravity');
      expect(t1.cwdLabel, 'app');
      expect(t1.status?.msg, 'Running tests');
      expect(t1.status?.prevMsg, isTrue);
      expect(t1.status?.progress, 45);
      expect(t1.status?.since, '2026-12-06T07:50:00Z');

      // Empty msg normalizes prevMsg to false; out-of-range progress ignored.
      final t2 = state.tabs[1];
      expect(t2.status?.prevMsg, isFalse);
      expect(t2.status?.progress, isNull);

      final t3 = state.tabs[2];
      expect(t3.status?.progress, isNull);
    });

    test('resolveAgentRowDisplay promotes msg for generic titles and keeps explicit titles', () {
      // Generic app title + working prev_msg -> promoted with primaryIsPrevMsg.
      final promotedPrev = resolveAgentRowDisplay(
        title: 'Antigravity',
        app: 'antigravity',
        status: const AgentStatus(
          state: AgentState.working,
          msg: 'Refactoring auth',
          prevMsg: true,
        ),
        fallbackId: 't1',
      );
      expect(promotedPrev.primaryText, 'Refactoring auth');
      expect(promotedPrev.primaryIsPrevMsg, isTrue);
      expect(promotedPrev.secondaryMsg, isNull);

      // Bare herdr numbered tab + app + done msg -> promoted cleanly.
      final promotedNumbered = resolveAgentRowDisplay(
        title: '1 · 2',
        app: 'claude',
        status: const AgentStatus(
          state: AgentState.done,
          msg: 'All checks green',
        ),
        fallbackId: 'p2',
      );
      expect(promotedNumbered.primaryText, 'All checks green');
      expect(promotedNumbered.primaryIsPrevMsg, isFalse);
      expect(promotedNumbered.secondaryMsg, isNull);

      // Explicit task title + app -> keeps title on line 1, msg on line 2.
      final explicit = resolveAgentRowDisplay(
        title: 'Fix OAuth token refresh',
        app: 'claude',
        status: const AgentStatus(
          state: AgentState.working,
          msg: 'Running auth_test.go',
        ),
        fallbackId: 't6',
      );
      expect(explicit.primaryText, 'Fix OAuth token refresh');
      expect(explicit.primaryIsPrevMsg, isFalse);
      expect(explicit.secondaryMsg, 'Running auth_test.go');
      expect(explicit.secondaryIsPrevMsg, isFalse);

      // Unknown app ('') never treats title as generic.
      final noApp = resolveAgentRowDisplay(
        title: 'Antigravity',
        app: '',
        status: const AgentStatus(
          state: AgentState.done,
          msg: 'Finished build',
        ),
        fallbackId: 't7',
      );
      expect(noApp.primaryText, 'Antigravity');
      expect(noApp.secondaryMsg, 'Finished build');
    });

    testWidgets(
      'renders harness icons, promoted msg, softer prev_msg, elapsed time + progress, and cwd_label',
      (tester) async {
        final fixedNow = DateTime.utc(2026, 12, 6, 8, 4);
        final session = _TabsController(
          muxer: 'herdr',
          tabs: const [
            TerminalTab(
              id: 't1',
              title: 'Antigravity',
              app: 'antigravity',
              workspace: 'ws-main',
              workspaceLabel: 'main',
              cwdLabel: 'app',
              active: true,
              status: AgentStatus(
                state: AgentState.working,
                msg: 'Investigating socket reconnect',
                prevMsg: true,
                progress: 45,
                since: '2026-12-06T08:01:00Z',
              ),
            ),
            TerminalTab(
              id: 't2',
              title: 'Fix OAuth token refresh',
              app: 'claude',
              workspace: 'ws-main',
              workspaceLabel: 'main',
              cwdLabel: 'auth-svc',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Approve git push',
                since: '2026-12-06T07:59:00Z',
              ),
            ),
            TerminalTab(
              id: 't3',
              title: 'Antigravity',
              app: 'antigravity',
              workspace: 'ws-main',
              workspaceLabel: 'main',
              cwdLabel: 'main',
              status: AgentStatus(
                state: AgentState.done,
                msg: 'Migrated webhooks',
                since: '2026-12-06T07:45:00Z',
              ),
            ),
          ],
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session, clock: () => fixedNow));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();

        // Row 1: Antigravity icon, promoted prev_msg, softer weight/alpha,
        // distinct cwd_label on line 2, and "45% · 3m" beside status dot.
        final r1 = find.byKey(terminalTabRowKey('t1'));
        final r1Icon = tester.widget<AgentHarnessIcon>(
          find.descendant(of: r1, matching: find.byType(AgentHarnessIcon)),
        );
        expect(r1Icon.harness, 'antigravity');
        expect(
          find.descendant(of: r1, matching: find.text('Antigravity')),
          findsNothing,
        );
        final r1Title = tester.widget<Text>(
          find.descendant(
            of: r1,
            matching: find.text('Investigating socket reconnect'),
          ),
        );
        expect(r1Title.style?.fontWeight, FontWeight.w500);
        expect(
          find.descendant(of: r1, matching: find.text('app')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: r1, matching: find.text('45% · 3m')),
          findsOneWidget,
        );

        // Row 2: Claude icon, explicit title kept, cwd_label + blocked msg on
        // line 2, and "5m" beside coral dot.
        final r2 = find.byKey(terminalTabRowKey('t2'));
        final r2Icon = tester.widget<AgentHarnessIcon>(
          find.descendant(of: r2, matching: find.byType(AgentHarnessIcon)),
        );
        expect(r2Icon.harness, 'claude');
        expect(
          find.descendant(of: r2, matching: find.text('Fix OAuth token refresh')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: r2,
            matching: find.textContaining('auth-svc · Approve git push'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: r2, matching: find.text('5m')),
          findsOneWidget,
        );

        // Row 3: cwd_label ('main') matches group header ('main'), so omitted.
        final r3 = find.byKey(terminalTabRowKey('t3'));
        expect(
          find.descendant(of: r3, matching: find.text('Migrated webhooks')),
          findsOneWidget,
        );
        expect(find.descendant(of: r3, matching: find.text('main')), findsNothing);
        expect(
          find.descendant(of: r3, matching: find.text('19m')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'replaces generic harness title with cwd basename and renders Fish-shortened cwd',
      (tester) async {
        final session = _TabsController(
          muxer: 'rex',
          tabs: const [
            TerminalTab(
              id: 't-short',
              title: 'Antigravity',
              app: 'antigravity',
              workspace: '/home/dev/Projects/tunn.sh',
              workspaceLabel: 'tunn.sh',
              cwd: '~/Projects/tunn.sh',
              status: AgentStatus(state: AgentState.idle),
            ),
            TerminalTab(
              id: 't-long',
              title: 'Claude Code',
              app: 'claude',
              workspace: '/home/dev/Projects/tunn.sh.worktrees/agent-cwd-fallback',
              workspaceLabel: 'agent-cwd-fallback',
              cwd: '~/Projects/tunn.sh.worktrees/agent-cwd-fallback',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();

        final shortRow = find.byKey(terminalTabRowKey('t-short'));
        expect(
          find.descendant(of: shortRow, matching: find.text('tunn.sh')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: shortRow,
            matching: find.text('~/P/tunn.sh'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: shortRow, matching: find.text('Antigravity')),
          findsNothing,
        );

        final longRow = find.byKey(terminalTabRowKey('t-long'));
        expect(
          find.descendant(
            of: longRow,
            matching: find.text('agent-cwd-fallback'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: longRow,
            matching: find.text('~/P/t/agent-cwd-fallback'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: longRow, matching: find.text('Claude Code')),
          findsNothing,
        );
      },
    );
  });

  test('groupTerminalTabs keeps first-seen workspace order', () {
    final groups = groupTerminalTabs(_herdrTabs);
    expect(groups.map((group) => group.workspace), ['webapp', 'infra']);
    expect(groups.first.tabs.map((tab) => tab.id), ['1', '2']);
    expect(groupTerminalTabs(const []).single.tabs, isEmpty);
  });

  test('groupTerminalTabs takes the workspace label from its tabs', () {
    final groups = groupTerminalTabs(_labelledHerdrTabs);
    expect(groups.map((group) => (group.workspace, group.label)), [
      ('w1F', 'Web App'),
      ('w2F', 'Infra'),
      ('w3F', ''),
    ]);
    // The first tab that carries a label wins.
    final mixed = groupTerminalTabs(const [
      TerminalTab(id: '1', title: 'a', workspace: 'w1F'),
      TerminalTab(
        id: '2',
        title: 'b',
        workspace: 'w1F',
        workspaceLabel: 'later',
      ),
    ]);
    expect(mixed.single.label, 'later');
  });
}

const _zellijTabs = [
  TerminalTab(id: '@1', title: 'vim'),
  TerminalTab(id: '@2', title: 'zsh', active: true),
  TerminalTab(id: '@3', title: 'logs'),
];

const _herdrTabs = [
  TerminalTab(id: '1', title: 'agents', workspace: 'webapp'),
  TerminalTab(id: '3', title: 'deploy', workspace: 'infra', active: true),
  TerminalTab(id: '2', title: 'shell', workspace: 'webapp'),
];

/// herdr tabs whose workspaces carry human labels; `w3F` carries none, so its
/// header falls back to the opaque id.
const _labelledHerdrTabs = [
  TerminalTab(
    id: 'w1:t1',
    title: 'agents',
    workspace: 'w1F',
    workspaceLabel: 'Web App',
    active: true,
  ),
  TerminalTab(
    id: 'w2:t1',
    title: 'deploy',
    workspace: 'w2F',
    workspaceLabel: 'Infra',
  ),
  TerminalTab(id: 'w1:t2', title: 'shell', workspace: 'w1F'),
  TerminalTab(id: 'w3:t1', title: 'scratch', workspace: 'w3F'),
];

const _working = AgentStatus(state: AgentState.working, msg: 'Running tests');
const _blocked = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  msg: 'Allow git push?',
);

/// A herdr session with every agent state across its tabs; `b` is blocked in
/// the background.
const _agentTabs = [
  TerminalTab(id: 'w', title: 'claude', active: true, status: _working),
  TerminalTab(id: 'b', title: 'codex', status: _blocked),
  TerminalTab(
    id: 'q',
    title: 'amp',
    status: AgentStatus(
      state: AgentState.blocked,
      kind: AgentBlockedKind.question,
    ),
  ),
  TerminalTab(
    id: 'd',
    title: 'docs',
    status: AgentStatus(state: AgentState.done),
  ),
  TerminalTab(
    id: 'e',
    title: 'ci',
    status: AgentStatus(state: AgentState.error, msg: 'Build failed'),
  ),
  TerminalTab(
    id: 'i',
    title: 'idle',
    status: AgentStatus(state: AgentState.idle, msg: 'napping'),
  ),
  TerminalTab(id: 'n', title: 'shell'),
];

/// Working / done / idle only: nothing waits on the user.
const _quietTabs = [
  TerminalTab(id: '1', title: 'a', active: true),
  TerminalTab(id: '2', title: 'b', status: _working),
  TerminalTab(
    id: '3',
    title: 'c',
    status: AgentStatus(state: AgentState.done),
  ),
];

/// A controller whose muxer state the test sets directly; tab actions are
/// recorded and applied locally the way the node would.
class _TabsController extends TerminalSessionController {
  _TabsController({
    required String muxer,
    required List<TerminalTab> tabs,
    List<TermHarness> availableHarnesses = const [],
    String? cwd,
    SftpSession? sftp,
  }) : _muxerValue = muxer,
       _tabsValue = tabs,
       _availableHarnessesValue = availableHarnesses,
       _cwdValue = cwd,
       _sftpValue = sftp,
       super(
         host: buildHost('tabs'),
         repository: NoNetworkTerminalRepository(),
       );

  final String _muxerValue;
  List<TerminalTab> _tabsValue;
  final List<TermHarness> _availableHarnessesValue;
  final String? _cwdValue;
  final SftpSession? _sftpValue;
  final List<(TerminalTabAction, String?, String?, String?)> calls = [];
  final List<String?> newTabPrompts = [];

  @override
  bool get isConnected => true;

  @override
  String? get cwd => _cwdValue;

  @override
  String get muxer => _muxerValue;

  @override
  List<TerminalTab> get tabs => _tabsValue;

  @override
  List<TermHarness> get availableHarnesses => _availableHarnessesValue;

  @override
  Future<SftpSession> openSftp() async {
    final sftp = _sftpValue;
    if (sftp == null) {
      throw StateError('SFTP not configured in test');
    }
    return sftp;
  }

  @override
  bool get hasTabs => _muxerValue.isNotEmpty && _tabsValue.isNotEmpty;

  @override
  TerminalTab? get activeTab {
    for (final tab in _tabsValue) {
      if (tab.active) {
        return tab;
      }
    }
    return null;
  }

  /// Replaces the tab list the way a `TermState` update would, then notifies.
  void setTabs(List<TerminalTab> tabs) {
    _tabsValue = tabs;
    notifyListeners();
  }

  @override
  Future<bool> selectTab(String id, {bool silentFailure = false}) async {
    calls.add((TerminalTabAction.select, id, null, null));
    _tabsValue = [
      for (final tab in _tabsValue) tab.copyWith(active: tab.id == id),
    ];
    notifyListeners();
    return true;
  }

  @override
  Future<bool> newTab({
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    calls.add((TerminalTabAction.newTab, null, cwd, harness));
    newTabPrompts.add(prompt);
    return true;
  }

  @override
  Future<bool> closeTab(String id) async {
    calls.add((TerminalTabAction.close, id, null, null));
    _tabsValue = [
      for (final tab in _tabsValue)
        if (tab.id != id) tab,
    ];
    notifyListeners();
    return true;
  }

  @override
  Future<bool> selectAdjacentTab(int offset) async {
    final index = _tabsValue.indexWhere((tab) => tab.active);
    final target = (index + offset).clamp(0, _tabsValue.length - 1);
    if (target == index) {
      return false;
    }
    return selectTab(_tabsValue[target].id);
  }
}

class _FakeSelectorSftp implements SftpSession {
  _FakeSelectorSftp({required this.home, required Map<String, List<SftpEntry>> tree})
    : _tree = {
        for (final entry in tree.entries) entry.key: List.of(entry.value),
      };

  final String home;
  final Map<String, List<SftpEntry>> _tree;
  final List<String> createdDirs = <String>[];

  @override
  Future<List<SftpEntry>> list(String path) async {
    final entries = _tree[path];
    if (entries == null) {
      throw StateError('No such directory: $path');
    }
    return List.of(entries);
  }

  @override
  Future<SftpEntry?> stat(String path) async {
    if (_tree.containsKey(path)) {
      return SftpEntry(
        name: baseName(path),
        path: path,
        kind: SftpEntryKind.directory,
      );
    }
    for (final entries in _tree.values) {
      for (final entry in entries) {
        if (entry.path == path) {
          return entry;
        }
      }
    }
    return null;
  }

  @override
  Future<String> resolve(String path) async => path == '.' ? home : path;

  @override
  Future<void> makeDirectory(String path) async {
    createdDirs.add(path);
    final parent = parentPath(path);
    final name = baseName(path);
    _tree.putIfAbsent(path, () => <SftpEntry>[]);
    final parentEntries = _tree.putIfAbsent(parent, () => <SftpEntry>[]);
    parentEntries.add(
      SftpEntry(name: name, path: path, kind: SftpEntryKind.directory),
    );
  }

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) async => Uint8List(0);

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {}

  @override
  Future<void> rename(String from, String to) async {}

  @override
  Future<void> delete(SftpEntry entry) async {}

  @override
  Future<void> close() async {}
}
