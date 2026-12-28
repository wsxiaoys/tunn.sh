import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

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

  Future<_TabsController> openSheet(
    WidgetTester tester, {
    String muxer = 'zellij',
    List<TerminalTab> tabs = _zellijTabs,
    List<TermHarness> availableHarnesses = const [],
    String? cwd,
    SftpSession? sftp,
    String? Function()? lastUsedHarness,
    ValueChanged<String>? onHarnessSelected,
    List<String> Function()? recentFolders,
    ValueChanged<String>? onDirectorySelected,
    DateTime Function() clock = DateTime.now,
  }) async {
    final session = _TabsController(
      muxer: muxer,
      tabs: tabs,
      availableHarnesses: availableHarnesses,
      cwd: cwd,
      sftp: sftp,
    );
    addTearDown(session.dispose);
    await tester.pumpWidget(
      page(
        session,
        lastUsedHarness: lastUsedHarness,
        onHarnessSelected: onHarnessSelected,
        recentFolders: recentFolders,
        onDirectorySelected: onDirectorySelected,
        clock: clock,
      ),
    );
    await tester.tap(find.byKey(terminalTabCountButtonKey));
    await tester.pumpAndSettle();
    return session;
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
          (TerminalTabAction.newTab, null, null, ''),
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

  group('Tab selector sheet', () {
    testWidgets('a flat list highlights the active tab; tap selects + closes', (
      tester,
    ) async {
      final session = await openSheet(tester);

      final sheet = find.byKey(terminalTabSelectorKey);
      expect(sheet, findsOneWidget);
      expect(find.text('3 tabs · zellij'), findsOneWidget);
      for (final title in const ['vim', 'zsh', 'logs']) {
        expect(
          find.descendant(of: sheet, matching: find.text(title)),
          findsOneWidget,
        );
      }
      // The active tab is highlighted with full foreground icon.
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

    testWidgets('herdr multi-workspace tabs render in the top underline bar', (
      tester,
    ) async {
      await openSheet(tester, muxer: 'herdr', tabs: _herdrTabs);

      expect(find.byKey(terminalTabWorkspaceBarKey), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceTabKey('webapp')), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceTabKey('infra')), findsOneWidget);
      // Active tab (`deploy`) lives in `infra`, so `infra` is selected first.
      expect(find.text('deploy'), findsOneWidget);
      expect(find.text('agents'), findsNothing);

      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('webapp')));
      await tester.pumpAndSettle();
      final agents = tester.getRect(find.text('agents'));
      final shell = tester.getRect(find.text('shell'));
      expect(agents.top, lessThan(shell.top));
      expect(find.text('deploy'), findsNothing);
    });

    testWidgets('workspace underline tabs show labels, not opaque ids', (
      tester,
    ) async {
      await openSheet(tester, muxer: 'herdr', tabs: _labelledHerdrTabs);

      expect(find.text('Web App'), findsOneWidget);
      expect(find.text('Infra'), findsOneWidget);
      // The opaque ids never reach the tab labels.
      expect(find.text('w1F'), findsNothing);
      expect(find.text('w2F'), findsNothing);
      // A workspace whose tabs carry no label falls back to its id.
      expect(find.text('w3F'), findsOneWidget);
    });

    testWidgets(
      'switching workspace tab and tapping New in… scopes New tab to that workspace',
      (tester) async {
        final session = await openSheet(
          tester,
          muxer: 'herdr',
          cwd: '/home/u/Projects/tunn.sh',
          tabs: _herdrTabs,
          availableHarnesses: _sampleHarnesses,
        );

        expect(find.byKey(terminalTabSelectorQuickAgentKey), findsOneWidget);
        expect(find.byKey(terminalTabSelectorNewTabKey), findsOneWidget);
        expect(find.text('New in…'), findsOneWidget);

        await tester.tap(find.byKey(terminalTabWorkspaceTabKey('webapp')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('')), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('claude')), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('codex')), findsOneWidget);
        expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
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

    testWidgets('footer quick button opens default Agent in 1 tap', (
      tester,
    ) async {
      var lastHarness = 'codex';
      final recordedDirs = <String>[];
      final session = await openSheet(
        tester,
        muxer: 'rex',
        cwd: '/home/u/Projects/tunn.sh',
        availableHarnesses: _sampleHarnesses,
        tabs: const [
          TerminalTab(
            id: 'b1',
            title: 'claude',
            workspace: '/home/u/Projects/tunn.sh',
            workspaceLabel: 'tunn.sh',
            active: true,
          ),
        ],
        lastUsedHarness: () => lastHarness,
        onHarnessSelected: (h) => lastHarness = h,
        onDirectorySelected: recordedDirs.add,
      );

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
      final session = await openSheet(
        tester,
        availableHarnesses: _sampleHarnesses,
      );

      expect(find.byKey(terminalTabSelectorNewTabKey), findsOneWidget);
      expect(find.byKey(terminalTabSelectorGroupNewTabKey('')), findsNothing);

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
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
      final session = await openSheet(
        tester,
        availableHarnesses: _sampleHarnesses,
      );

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

    testWidgets('back button returns from New tab to tab list without creating', (
      tester,
    ) async {
      final session = await openSheet(tester);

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
        final sftp = FakeSftpSession(
          addCreatedDirsToParent: true,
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
        final recordedDirs = <String>[];
        final session = await openSheet(
          tester,
          muxer: 'rex',
          cwd: '/home/u/Projects/tunn.sh',
          availableHarnesses: _sampleHarnesses,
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
          recentFolders: () => const [
            '/home/u/Projects/zealt',
            '/home/u/work/app',
            '/home/u/personal/app',
          ],
          onDirectorySelected: recordedDirs.add,
        );

        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        // Compact directory pill + recent chips are visible immediately (no expand tap).
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);

        // Colliding basenames are disambiguated.
        expect(find.text('work/app'), findsOneWidget);
        expect(find.text('personal/app'), findsOneWidget);

        await tester.tap(
          find.byKey(terminalNewTabRecentDirKey('/home/u/Projects/zealt')),
        );
        await tester.pumpAndSettle();

        expect(
          find.descendant(
            of: find.byKey(terminalNewTabDirectoryPillKey),
            matching: find.text('~/Projects/zealt'),
          ),
          findsOneWidget,
        );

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
        final sftp = FakeSftpSession(
          addCreatedDirsToParent: true,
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
        final session = await openSheet(
          tester,
          muxer: 'rex',
          cwd: '/home/u/Projects',
          availableHarnesses: _sampleHarnesses,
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

        expect(sftp.madeDirectories, ['/home/u/Projects/sandbox']);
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
      final session = await openSheet(tester);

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
      final session = await openSheet(tester);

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
      await openSheet(tester, muxer: 'herdr', tabs: _herdrTabs);

      final button = tester.getRect(find.byKey(terminalTabSelectorQuickAgentKey));
      expect(viewportBottom(tester) - button.bottom, greaterThanOrEqualTo(34));
    });

    testWidgets('the flat zellij footer clears the inset exactly once', (
      tester,
    ) async {
      iosBottomInset(tester);
      await openSheet(tester);

      final button = tester.getRect(find.byKey(terminalTabSelectorNewTabKey));
      final gap = viewportBottom(tester) - button.bottom;
      expect(gap, greaterThanOrEqualTo(34));
      expect(gap, lessThan(34 + 16));
    });

    testWidgets('the New tab CTA clears the inset', (tester) async {
      iosBottomInset(tester);
      await openSheet(tester, muxer: 'herdr', tabs: _herdrTabs);

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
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
    test('returns Shell when no availableHarnesses are advertised', () {
      final shell = _TabsController(muxer: '', tabs: const []);
      addTearDown(shell.dispose);
      expect(terminalHarnessChoices(shell), isEmpty);
      expect(defaultNewTabHarness(shell).harness, '');
      expect(defaultNewTabHarness(shell).label, 'Shell');

      final none = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(none.dispose);
      expect(terminalHarnessChoices(none), isEmpty);
      expect(defaultNewTabHarness(none).harness, '');
      expect(defaultNewTabHarness(none).label, 'Shell');
      expect(
        defaultNewTabHarness(none, lastUsedHarness: 'claude').harness,
        '',
      );
      expect(
        defaultNewTabHarness(none, lastUsedHarness: 'claude').label,
        'Shell',
      );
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
        var lastHarness = '';
        // First launch: pick Codex from the flat chips.
        final session = await openSheet(
          tester,
          availableHarnesses: const [
            TermHarness(id: 'claude', label: 'Claude Code'),
            TermHarness(id: 'codex', label: 'Codex'),
            TermHarness(id: 'pi', label: 'Pi'),
          ],
          lastUsedHarness: () => lastHarness,
          onHarnessSelected: (harness) => lastHarness = harness,
        );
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
        final session = await openSheet(
          tester,
          availableHarnesses: const [
            TermHarness(id: 'codex', label: 'Codex'),
            TermHarness(id: 'pi', label: 'Pi'),
          ],
        );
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
      'shows only Shell in new-tab view and quick-launch footer when availableHarnesses is empty',
      (tester) async {
        var lastHarness = 'claude';
        final session = await openSheet(
          tester,
          lastUsedHarness: () => lastHarness,
          onHarnessSelected: (h) => lastHarness = h,
        );

        // Tabs footer quick-launch defaults to Shell and launches harness: ''.
        final quickButton = find.byKey(terminalTabSelectorQuickAgentKey);
        expect(quickButton, findsOneWidget);
        expect(
          find.descendant(of: quickButton, matching: find.text('Shell')),
          findsOneWidget,
        );
        final quickIcon = tester.widget<AgentHarnessIcon>(
          find.descendant(
            of: quickButton,
            matching: find.byType(AgentHarnessIcon),
          ),
        );
        expect(quickIcon.harness, '');

        await tester.tap(quickButton);
        await tester.pumpAndSettle();
        expect(session.calls, [
          (TerminalTabAction.newTab, null, null, ''),
        ]);
        expect(lastHarness, 'claude');

        // Reopen sheet and inspect New tab view.
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        expect(find.byKey(terminalNewTabHarnessKey('')), findsOneWidget);
        for (final id in const [
          'claude',
          'antigravity',
          'codex',
          'opencode',
          'pi',
        ]) {
          expect(find.byKey(terminalNewTabHarnessKey(id)), findsNothing);
        }
        expect(find.byKey(terminalNewTabPromptFieldKey), findsNothing);
        expect(find.text('Open Shell'), findsOneWidget);

        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(session.calls.last, (
          TerminalTabAction.newTab,
          null,
          null,
          '',
        ));
        expect(session.newTabPrompts.last, isNull);
        expect(lastHarness, 'claude');
      },
    );

    testWidgets(
      'new-tab view safely falls back to Shell if availableHarnesses becomes empty live',
      (tester) async {
        final session = await openSheet(
          tester,
          availableHarnesses: const [
            TermHarness(id: 'claude', label: 'Claude Code'),
          ],
        );
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        expect(find.text('Start Claude Code'), findsOneWidget);
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);

        // Live TermState clears availableHarnesses while sheet is open.
        session.setAvailableHarnesses(const []);
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull);
        expect(find.byKey(terminalNewTabHarnessKey('claude')), findsNothing);
        expect(find.byKey(terminalNewTabHarnessKey('')), findsOneWidget);
        expect(find.byKey(terminalNewTabPromptFieldKey), findsNothing);
        expect(find.text('Open Shell'), findsOneWidget);

        await tester.tap(find.byKey(terminalNewTabSubmitKey));
        await tester.pumpAndSettle();
        expect(session.calls, [
          (TerminalTabAction.newTab, null, null, ''),
        ]);
      },
    );

    testWidgets(
      'compact directory pill edits inline on tap, exits on unfocus/recent chip, and opens Browse in 1 tap',
      (tester) async {
        final sftp = FakeSftpSession(
          addCreatedDirsToParent: true,
          home: '/home/u',
          tree: {
            '/home/u': [
              const SftpEntry(
                name: 'app',
                path: '/home/u/app',
                kind: SftpEntryKind.directory,
              ),
              const SftpEntry(
                name: 'other',
                path: '/home/u/other',
                kind: SftpEntryKind.directory,
              ),
            ],
            '/home/u/app': const [],
            '/home/u/other': const [],
          },
        );
        await openSheet(
          tester,
          muxer: 'rex',
          cwd: '/home/u/app',
          availableHarnesses: _sampleHarnesses,
          sftp: sftp,
          recentFolders: () => const ['/home/u/other'],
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
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();

        final newTabView = find.byKey(terminalNewTabViewKey);
        final folderIconInView = find.descendant(
          of: newTabView,
          matching: find.byIcon(Icons.folder_outlined),
        );

        // Compact display pill shows folder icon, tilde-shortened path, and Browse (no chevron).
        expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(folderIconInView, findsOneWidget);
        expect(
          find.descendant(
            of: newTabView,
            matching: find.byIcon(Icons.expand_more_rounded),
          ),
          findsNothing,
        );
        expect(find.byKey(terminalNewTabBrowseKey), findsOneWidget);
        expect(find.text('Browse'), findsOneWidget);
        expect(find.text('~/app'), findsOneWidget);

        // Tapping the pill enters inline edit mode and hides the folder icon.
        await tester.tap(find.byKey(terminalNewTabDirectoryPillKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsOneWidget);
        expect(find.byKey(terminalNewTabDirectoryPillKey), findsNothing);
        expect(folderIconInView, findsNothing);
        expect(find.byKey(terminalNewTabBrowseKey), findsOneWidget);

        // Typing updates the directory; tapping Prompt unfocuses and restores the display pill.
        await tester.enterText(
          find.byKey(terminalNewTabDirectoryFieldKey),
          '~/custom',
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabPromptFieldKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
        expect(folderIconInView, findsOneWidget);
        expect(find.text('~/custom'), findsOneWidget);

        // Tapping the pill while Prompt is focused moves focus to the directory TextField,
        // and tapping a recent dir chip exits edit mode and selects that folder.
        await tester.tap(find.byKey(terminalNewTabDirectoryPillKey));
        await tester.pumpAndSettle();
        final dirField = tester.widget<TextField>(
          find.byKey(terminalNewTabDirectoryFieldKey),
        );
        expect(dirField.focusNode?.hasFocus, isTrue);
        await tester.tap(find.byKey(terminalNewTabRecentDirKey('/home/u/other')));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
        expect(folderIconInView, findsOneWidget);
        expect(find.text('~/other'), findsOneWidget);

        // 1-tap Browse opens the folder browser directly.
        await tester.tap(find.byKey(terminalNewTabBrowseKey));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalFolderBrowserViewKey), findsOneWidget);
      },
    );

    testWidgets(
      'prompt composer visibility, consistent directory pill on Shell, CTA label, and draft preservation',
      (tester) async {
        final sftp = FakeSftpSession(
          addCreatedDirsToParent: true,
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
        final session = await openSheet(
          tester,
          muxer: 'rex',
          cwd: '/home/u/repo',
          availableHarnesses: _sampleHarnesses,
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

        // Switching to Shell hides prompt composer while keeping compact directory pill + recent chips.
        await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
        await tester.tap(find.byKey(terminalNewTabHarnessKey('')));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalNewTabPromptFieldKey), findsNothing);
        expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
        expect(
          find.byKey(terminalNewTabRecentDirKey('/home/u/repo')),
          findsOneWidget,
        );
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
        // 1. Agent with whitespace-only prompt sends prompt: null.
        final session = await openSheet(
          tester,
          availableHarnesses: _sampleHarnesses,
        );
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
      'New tab sheet renders with zero overflow at 390x844 and 375x667 with keyboard insets',
      (tester) async {
        Future<void> verifyViewport(Size viewport, double keyboardBottom) async {
          tester.view.physicalSize = viewport;
          tester.view.devicePixelRatio = 1.0;

          final session = _TabsController(
            muxer: 'herdr',
            cwd: '/home/u/Projects/very-long-workspace-folder-name',
            tabs: _herdrTabs,
            availableHarnesses: _sampleHarnesses,
          );
          addTearDown(session.dispose);

          Widget buildSheet(double insetsBottom) => MaterialApp(
            theme: ThemeData.dark(),
            home: MediaQuery(
              data: MediaQueryData(
                size: viewport,
                viewInsets: EdgeInsets.only(bottom: insetsBottom),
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
          expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
          expect(
            find.byKey(terminalNewTabRecentDirKey('/home/u/Projects/alpha')),
            findsOneWidget,
          );
          expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
          expect(find.byKey(terminalNewTabSubmitKey), findsOneWidget);
          expect(find.text('WORKSPACE'), findsNothing);

          await tester.pumpWidget(buildSheet(keyboardBottom));
          await tester.pumpAndSettle();
          expect(tester.takeException(), isNull);
          expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
          expect(find.byKey(terminalNewTabSubmitKey), findsOneWidget);

          // Inline edit directory while keyboard is up: zero overflow.
          await tester.tap(find.byKey(terminalNewTabDirectoryPillKey));
          await tester.pumpAndSettle();
          expect(find.byKey(terminalNewTabDirectoryFieldKey), findsOneWidget);
          expect(tester.takeException(), isNull);

          // Type a multiline prompt while keyboard is up: zero overflow.
          await tester.enterText(
            find.byKey(terminalNewTabPromptFieldKey),
            'line 1\nline 2\nline 3\nline 4',
          );
          await tester.pumpAndSettle();
          expect(tester.takeException(), isNull);
        }

        addTearDown(tester.view.reset);
        await verifyViewport(const Size(390, 844), 310);
        await verifyViewport(const Size(375, 667), 290);
      },
    );
  });

  group('agent status', () {
    testWidgets(
      'renders harness icon, promoted msg, status dots, progress, elapsed time, and quiet idle',
      (tester) async {
        final fixedNow = DateTime.utc(2026, 12, 6, 8, 4);
        await openSheet(
          tester,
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
              id: 't-done',
              title: 'Finish migration',
              app: 'claude',
              workspace: 'ws-main',
              workspaceLabel: 'main',
              status: AgentStatus(
                state: AgentState.done,
                msg: 'All checks green',
              ),
            ),
            TerminalTab(
              id: 't-idle',
              title: 'idle-shell',
              workspace: 'ws-main',
              workspaceLabel: 'main',
              status: AgentStatus(state: AgentState.idle, msg: 'napping'),
            ),
          ],
          clock: () => fixedNow,
        );

        final r1 = find.byKey(terminalTabRowKey('t1'));
        expect(
          tester
              .widget<AgentHarnessIcon>(
                find.descendant(
                  of: r1,
                  matching: find.byType(AgentHarnessIcon),
                ),
              )
              .harness,
          'antigravity',
        );
        expect(
          find.descendant(
            of: r1,
            matching: find.text('Investigating socket reconnect'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: r1, matching: find.text('45% · 3m')),
          findsOneWidget,
        );
        expect(find.byKey(terminalTabStatusDotKey('t1')), findsOneWidget);

        final r2 = find.byKey(terminalTabRowKey('t2'));
        expect(
          find.descendant(
            of: r2,
            matching: find.text('Fix OAuth token refresh'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: r2,
            matching: find.textContaining('auth-svc · Approve git push'),
          ),
          findsOneWidget,
        );
        expect(find.byKey(terminalTabStatusDotKey('t2')), findsOneWidget);

        final doneDot = tester.widget<AgentStatusDot>(
          find.byKey(terminalTabStatusDotKey('t-done')),
        );
        expect(doneDot.color, palette.success.withValues(alpha: 0.5));

        // Idle row stays calm: no status dot, no subtitle.
        expect(find.byKey(terminalTabStatusDotKey('t-idle')), findsNothing);
        expect(find.text('napping'), findsNothing);
        expect(tester.takeException(), isNull);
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

    // Empty msg normalizes prevMsg to false; out-of-range progress is ignored.
    expect(state.tabs[1].status?.prevMsg, isFalse);
    expect(state.tabs[1].status?.progress, isNull);
    expect(state.tabs[2].status?.progress, isNull);
  });
}

const _sampleHarnesses = <TermHarness>[
  TermHarness(id: 'claude', label: 'Claude Code'),
  TermHarness(id: 'antigravity', label: 'Antigravity'),
  TermHarness(id: 'codex', label: 'Codex'),
  TermHarness(id: 'opencode', label: 'OpenCode'),
  TermHarness(id: 'pi', label: 'Pi'),
];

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
         repository: FakeTerminalRepository.noNetwork(),
       );

  final String _muxerValue;
  List<TerminalTab> _tabsValue;
  List<TermHarness> _availableHarnessesValue;
  final String? _cwdValue;
  final SftpSession? _sftpValue;
  final List<(TerminalTabAction, String?, String?, String?)> calls = [];
  final List<String?> newTabPrompts = [];
  final List<String?> newTabWorkspaces = [];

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

  /// Replaces the advertised harnesses the way a `TermState` update would.
  void setAvailableHarnesses(List<TermHarness> harnesses) {
    _availableHarnessesValue = harnesses;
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
    String? workspace,
  }) async {
    calls.add((TerminalTabAction.newTab, null, cwd, harness));
    newTabPrompts.add(prompt);
    newTabWorkspaces.add(workspace);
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
