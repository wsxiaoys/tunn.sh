import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

void main() {
  const palette = AppPalette.catppuccin;
  const brightness = Brightness.dark;

  Widget page(
    _TabsController session, {
    VoidCallback? onOpenTabs,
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

  _TabsController ctrl({
    String muxer = 'zellij',
    List<TerminalTab> tabs = _zellijTabs,
    List<TermHarness> availableHarnesses = const [],
    String? cwd,
    SftpSession? sftp,
  }) {
    final session = _TabsController(
      muxer: muxer,
      tabs: tabs,
      availableHarnesses: availableHarnesses,
      cwd: cwd,
      sftp: sftp,
    );
    addTearDown(session.dispose);
    return session;
  }

  Future<void> tapKey(WidgetTester tester, Key key) async {
    await tester.tap(find.byKey(key));
    await pumpTransition(tester);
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
    final session = ctrl(
      muxer: muxer,
      tabs: tabs,
      availableHarnesses: availableHarnesses,
      cwd: cwd,
      sftp: sftp,
    );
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
    await tapKey(tester, terminalTabCountButtonKey);
    return session;
  }

  Future<void> pumpHeader(
    WidgetTester tester,
    _TabsController session, {
    VoidCallback? onOpenTabs,
  }) => pumpTerminalApp(
    tester,
    ListenableBuilder(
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
  );

  group('[N] tab button in the key bar', () {
    testWidgets('is hidden on a plain shell, shown on a muxer with zero tabs', (tester) async {
      await tester.pumpWidget(page(ctrl(muxer: '')));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);

      await tester.pumpWidget(page(ctrl(tabs: const [])));
      final button = find.byKey(terminalTabCountButtonKey);
      expect(button, findsOneWidget);
      expect(find.descendant(of: button, matching: find.text('Tabs')), findsOneWidget);
      expect(find.descendant(of: button, matching: find.text('0')), findsNothing);
      final tooltip = tester.widget<Tooltip>(
        find.ancestor(of: button, matching: find.byType(Tooltip)).first,
      );
      expect(tooltip.message, 'Tabs');
      final semantics = tester.widget<Semantics>(
        find.ancestor(of: button, matching: find.byType(Semantics)).first,
      );
      expect(semantics.properties.label, 'Tabs');

      await tester.pumpWidget(page(ctrl(), tabsInBar: false));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);
    });

    testWidgets('hc muxer with zero tabs opens the empty sheet and creates a new tab', (tester) async {
      final session = ctrl(muxer: 'hc', tabs: const []);
      await tester.pumpWidget(page(session));

      final button = find.byKey(terminalTabCountButtonKey);
      expect(button, findsOneWidget);
      expect(find.descendant(of: button, matching: find.text('Tabs')), findsOneWidget);
      expect(find.descendant(of: button, matching: find.text('0')), findsNothing);

      await tapKey(tester, terminalTabCountButtonKey);
      final sheet = find.byKey(terminalTabSelectorKey);
      expect(sheet, findsOneWidget);
      expect(find.descendant(of: sheet, matching: find.text('No tabs')), findsOneWidget);
      expect(find.byKey(terminalTabSelectorNewTabKey), findsOneWidget);

      await tapKey(tester, terminalTabSelectorNewTabKey);
      expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
      await tapKey(tester, terminalNewTabSubmitKey);

      expect(session.calls, [(TerminalTabAction.newTab, null, null, '')]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('shows a corner dot only for a blocked background tab', (tester) async {
      await tester.pumpWidget(page(ctrl(muxer: 'herdr', tabs: _quietTabs)));
      expect(find.byKey(terminalTabCountButtonKey), findsOneWidget);
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);

      await tester.pumpWidget(
        page(
          ctrl(
            muxer: 'herdr',
            tabs: [
              _tab('1', 'a', active: true, status: _blocked),
              _tab('2', 'b', status: _working),
            ],
          ),
        ),
      );
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);

      await tester.pumpWidget(page(ctrl(muxer: 'herdr', tabs: _agentTabs)));
      final dot = find.byKey(terminalTabAlertDotKey);
      expect(dot, findsOneWidget);
      expect(find.descendant(of: find.byKey(terminalTabCountButtonKey), matching: dot), findsOneWidget);
      final button = tester.getRect(find.byKey(terminalTabCountButtonKey));
      final dotRect = tester.getRect(dot);
      expect(dotRect.center.dx, greaterThan(button.center.dx));
      expect(dotRect.center.dy, lessThan(button.center.dy));
      expect(button.contains(dotRect.center), isTrue);
    });
  });

  group('Tab selector sheet', () {
    testWidgets('a flat list highlights the active tab; tap selects + closes', (tester) async {
      final session = await openSheet(tester);
      final sheet = find.byKey(terminalTabSelectorKey);
      expect(sheet, findsOneWidget);
      expect(find.text('3 tabs · zellij'), findsOneWidget);
      for (final title in const ['vim', 'zsh', 'logs']) {
        expect(find.descendant(of: sheet, matching: find.text(title)), findsOneWidget);
      }

      final activeIcon = tester.widget<AgentHarnessIcon>(
        find.descendant(of: find.byKey(terminalTabRowKey('@2')), matching: find.byType(AgentHarnessIcon)),
      );
      expect(activeIcon.color, palette.foregroundFor(brightness));
      final inactiveIcon = tester.widget<AgentHarnessIcon>(
        find.descendant(of: find.byKey(terminalTabRowKey('@1')), matching: find.byType(AgentHarnessIcon)),
      );
      expect(inactiveIcon.color, palette.mutedForegroundFor(brightness));

      await tapKey(tester, terminalTabRowKey('@3'));
      expect(session.calls, [(TerminalTabAction.select, '@3', null, null)]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('herdr multi-workspace tabs render in the top underline bar and show labels not opaque ids', (tester) async {
      await openSheet(tester, muxer: 'herdr', tabs: _herdrTabs);
      expect(find.byKey(terminalTabWorkspaceBarKey), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceTabKey('webapp')), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceTabKey('infra')), findsOneWidget);
      expect(find.text('deploy'), findsOneWidget);
      expect(find.text('agents'), findsNothing);

      await tapKey(tester, terminalTabWorkspaceTabKey('webapp'));
      expect(tester.getRect(find.text('agents')).top, lessThan(tester.getRect(find.text('shell')).top));
      expect(find.text('deploy'), findsNothing);

      Navigator.of(tester.element(find.byKey(terminalTabSelectorKey))).pop();
      await pumpTransition(tester);

      await openSheet(tester, muxer: 'herdr', tabs: _labelledHerdrTabs);
      expect(find.text('Web App'), findsOneWidget);
      expect(find.text('Infra'), findsOneWidget);
      expect(find.text('w1F'), findsNothing);
      expect(find.text('w2F'), findsNothing);
      expect(find.text('w3F'), findsOneWidget);
    });

    testWidgets('switching workspace tab and tapping New in… scopes New tab to that workspace', (tester) async {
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

      await tapKey(tester, terminalTabWorkspaceTabKey('webapp'));
      await tapKey(tester, terminalTabSelectorNewTabKey);

      expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
      expect(find.byKey(terminalNewTabHarnessKey('')), findsOneWidget);
      expect(find.byKey(terminalNewTabHarnessKey('claude')), findsOneWidget);
      expect(find.byKey(terminalNewTabHarnessKey('codex')), findsOneWidget);
      expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
      expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
      expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
      expect(session.calls, isEmpty);

      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, '/home/u/Projects/tunn.sh', 'claude')]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('footer quick button opens default Agent in 1 tap', (tester) async {
      var lastHarness = 'codex';
      final recordedDirs = <String>[];
      final session = await openSheet(
        tester,
        muxer: 'rex',
        cwd: '/home/u/Projects/tunn.sh',
        availableHarnesses: _sampleHarnesses,
        tabs: [_tab('b1', 'claude', ws: '/home/u/Projects/tunn.sh', wsLabel: 'tunn.sh', active: true)],
        lastUsedHarness: () => lastHarness,
        onHarnessSelected: (h) => lastHarness = h,
        onDirectorySelected: recordedDirs.add,
      );

      await tapKey(tester, terminalTabSelectorQuickAgentKey);
      expect(session.calls.last, (TerminalTabAction.newTab, null, '/home/u/Projects/tunn.sh', 'codex'));
      expect(recordedDirs, ['/home/u/Projects/tunn.sh']);
    });

    testWidgets('the footer New in… opens flat chips and starts picked agent', (tester) async {
      final session = await openSheet(tester, availableHarnesses: _sampleHarnesses);
      expect(find.byKey(terminalTabSelectorNewTabKey), findsOneWidget);
      expect(find.byKey(terminalTabSelectorGroupNewTabKey('')), findsNothing);

      await tapKey(tester, terminalTabSelectorNewTabKey);
      expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
      await tapKey(tester, terminalNewTabHarnessKey('codex'));
      await tapKey(tester, terminalNewTabSubmitKey);

      expect(session.calls, [(TerminalTabAction.newTab, null, null, 'codex')]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('Shell chip sits last after agents and updates CTA label', (tester) async {
      final session = await openSheet(tester, availableHarnesses: _sampleHarnesses);
      await tapKey(tester, terminalTabSelectorNewTabKey);
      expect(find.text('Start Claude Code'), findsOneWidget);

      final piX = tester.getTopLeft(find.byKey(terminalNewTabHarnessKey('pi'))).dx;
      final shellX = tester.getTopLeft(find.byKey(terminalNewTabHarnessKey(''))).dx;
      expect(piX, lessThan(shellX));

      await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
      await tapKey(tester, terminalNewTabHarnessKey(''));
      expect(find.text('Open Shell'), findsOneWidget);

      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, null, '')]);
    });

    testWidgets('back button returns from New tab to tab list without creating', (tester) async {
      final session = await openSheet(tester);
      await tapKey(tester, terminalTabSelectorNewTabKey);
      expect(find.byKey(terminalNewTabViewKey), findsOneWidget);

      await tapKey(tester, terminalNewTabBackKey);
      expect(session.calls, isEmpty);
      expect(find.byKey(terminalNewTabViewKey), findsNothing);
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      expect(find.text('3 tabs · zellij'), findsOneWidget);
    });

    testWidgets('recent folder chips pick another directory and expand ~ via SFTP home', (tester) async {
      final sftp = FakeSftpSession(
        addCreatedDirsToParent: true,
        home: '/home/u',
        tree: {
          '/home/u': [sftpDir('/home/u/Projects', 'Projects')],
          '/home/u/Projects': [
            sftpDir('/home/u/Projects/tunn.sh', 'tunn.sh'),
            sftpDir('/home/u/Projects/zealt', 'zealt'),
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
        tabs: [_tab('b1', 'claude', ws: '/home/u/Projects/tunn.sh', wsLabel: 'tunn.sh', active: true)],
        recentFolders: () => const ['/home/u/Projects/zealt', '/home/u/work/app', '/home/u/personal/app'],
        onDirectorySelected: recordedDirs.add,
      );

      await tapKey(tester, terminalTabSelectorNewTabKey);
      expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
      expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
      expect(find.text('work/app'), findsOneWidget);
      expect(find.text('personal/app'), findsOneWidget);

      await tapKey(tester, terminalNewTabRecentDirKey('/home/u/Projects/zealt'));
      expect(
        find.descendant(of: find.byKey(terminalNewTabDirectoryPillKey), matching: find.text('~/Projects/zealt')),
        findsOneWidget,
      );

      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, '/home/u/Projects/zealt', 'claude')]);
      expect(recordedDirs, ['/home/u/Projects/zealt']);
    });

    testWidgets('in-sheet folder browser navigates, creates a subfolder, and selects it', (tester) async {
      final sftp = FakeSftpSession(
        addCreatedDirsToParent: true,
        home: '/home/u',
        tree: {
          '/home/u': [sftpDir('/home/u/Projects', 'Projects'), sftpFile('/home/u/notes.txt', 'notes.txt')],
          '/home/u/Projects': [sftpDir('/home/u/Projects/zealt', 'zealt')],
          '/home/u/Projects/zealt': const [],
        },
      );
      final session = await openSheet(
        tester,
        muxer: 'rex',
        cwd: '/home/u/Projects',
        availableHarnesses: _sampleHarnesses,
        sftp: sftp,
        tabs: [_tab('b1', 'zsh', ws: '/home/u/Projects', wsLabel: 'Projects', active: true)],
      );

      await tapKey(tester, terminalTabSelectorNewTabKey);
      await tapKey(tester, terminalNewTabBrowseKey);
      expect(find.byKey(terminalFolderBrowserViewKey), findsOneWidget);

      await tapKey(tester, terminalFolderBrowserParentKey);
      expect(find.text('notes.txt'), findsNothing);
      expect(find.byKey(terminalFolderBrowserRowKey('/home/u/Projects')), findsOneWidget);

      await tapKey(tester, terminalFolderBrowserRowKey('/home/u/Projects'));
      await tapKey(tester, terminalFolderBrowserMkdirKey);
      await tester.enterText(find.byKey(terminalFolderBrowserMkdirFieldKey), 'sandbox');
      await tapKey(tester, terminalFolderBrowserMkdirConfirmKey);

      expect(sftp.madeDirectories, ['/home/u/Projects/sandbox']);
      expect(find.text('Use "~/Projects/sandbox"'), findsOneWidget);

      await tapKey(tester, terminalFolderBrowserSelectKey);
      expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, '/home/u/Projects/sandbox', 'claude')]);
    });

    testWidgets('the close button closes a tab and keeps sheet open; swiping away also closes', (tester) async {
      final session = await openSheet(tester);

      await tapKey(tester, terminalTabCloseKey('@1'));
      expect(session.calls, [(TerminalTabAction.close, '@1', null, null)]);
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('@1')), findsNothing);
      expect(find.text('2 tabs · zellij'), findsOneWidget);

      await tester.drag(find.byKey(terminalTabRowKey('@3')), const Offset(-500, 0));
      await tester.pumpAndSettle();
      expect(session.calls.last, (TerminalTabAction.close, '@3', null, null));
    });
  });

  group('bottom safe area (iOS home indicator)', () {
    testWidgets('grouped herdr footer, flat zellij footer, and New tab CTA clear the 34pt inset', (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(800, 600);
      tester.view.padding = const FakeViewPadding(bottom: 34);
      addTearDown(tester.view.reset);
      double bottomGap(Key key) => 600.0 - tester.getRect(find.byKey(key)).bottom;

      // Flat zellij footer clears the inset exactly once.
      await openSheet(tester);
      final zellijGap = bottomGap(terminalTabSelectorNewTabKey);
      expect(zellijGap, greaterThanOrEqualTo(34));
      expect(zellijGap, lessThan(34 + 16));
      Navigator.of(tester.element(find.byKey(terminalTabSelectorKey))).pop();
      await pumpTransition(tester);

      // Grouped herdr footer and its New tab CTA both clear the inset.
      await openSheet(tester, muxer: 'herdr', tabs: _herdrTabs);
      expect(bottomGap(terminalTabSelectorQuickAgentKey), greaterThanOrEqualTo(34));
      await tapKey(tester, terminalTabSelectorNewTabKey);
      expect(bottomGap(terminalNewTabSubmitKey), greaterThanOrEqualTo(34));
    });
  });

  group('header swipe', () {
    testWidgets('swipes left / right to the next / previous tab and ignores single tab', (tester) async {
      final session = ctrl();
      await pumpHeader(tester, session, onOpenTabs: () {});

      await tester.fling(find.byType(TerminalHeader), const Offset(-200, 0), 1000);
      await pumpTransition(tester);
      expect(session.calls.last, (TerminalTabAction.select, '@3', null, null));

      await tester.fling(find.byType(TerminalHeader), const Offset(200, 0), 1000);
      await pumpTransition(tester);
      expect(session.calls.last, (TerminalTabAction.select, '@2', null, null));

      final single = ctrl(tabs: [_tab('@1', 'only', active: true)]);
      await pumpHeader(tester, single, onOpenTabs: () {});
      expect(find.byType(TerminalTabSwipeDetector), findsOneWidget);
      await tester.fling(find.byType(TerminalHeader), const Offset(-200, 0), 1000);
      await pumpTransition(tester);
      expect(single.calls, isEmpty);
    });
  });

  group('defaultNewTabHarness', () {
    test('returns Shell when empty, first advertised harness, and respects lastUsedHarness preference', () {
      for (final s in [ctrl(muxer: '', tabs: const []), ctrl()]) {
        expect(terminalHarnessChoices(s), isEmpty);
        expect(defaultNewTabHarness(s).harness, '');
        expect(defaultNewTabHarness(s).label, 'Shell');
      }
      expect(defaultNewTabHarness(ctrl(), lastUsedHarness: 'claude').harness, '');
      expect(defaultNewTabHarness(ctrl(), lastUsedHarness: 'claude').label, 'Shell');

      final advertised = ctrl(
        availableHarnesses: const [
          TermHarness(id: 'codex', label: 'Codex'),
          TermHarness(id: 'pi', label: 'Pi'),
        ],
      );
      expect(defaultNewTabHarness(advertised).harness, 'codex');
      expect(defaultNewTabHarness(advertised).label, 'Codex');

      final three = ctrl(
        availableHarnesses: const [
          TermHarness(id: 'claude', label: 'Claude Code'),
          TermHarness(id: 'codex', label: 'Codex'),
          TermHarness(id: 'pi', label: 'Pi'),
        ],
      );
      expect(defaultNewTabHarness(three, lastUsedHarness: 'pi').harness, 'pi');
      expect(defaultNewTabHarness(three, lastUsedHarness: 'opencode').harness, 'claude');
      expect(defaultNewTabHarness(three, lastUsedHarness: '').harness, 'claude');
    });

    testWidgets('remembers the last launched agent harness and ignores plain shell', (tester) async {
      var lastHarness = '';
      final session = await openSheet(
        tester,
        availableHarnesses: const [
          TermHarness(id: 'claude', label: 'Claude Code'),
          TermHarness(id: 'codex', label: 'Codex'),
          TermHarness(id: 'pi', label: 'Pi'),
        ],
        lastUsedHarness: () => lastHarness,
        onHarnessSelected: (h) => lastHarness = h,
      );
      await tapKey(tester, terminalTabSelectorNewTabKey);
      await tapKey(tester, terminalNewTabHarnessKey('codex'));
      await tapKey(tester, terminalNewTabSubmitKey);
      expect(lastHarness, 'codex');
      expect(session.calls.last, (TerminalTabAction.newTab, null, null, 'codex'));

      await tapKey(tester, terminalTabCountButtonKey);
      expect(
        find.descendant(of: find.byKey(terminalTabSelectorQuickAgentKey), matching: find.text('Codex')),
        findsOneWidget,
      );
      await tapKey(tester, terminalTabSelectorQuickAgentKey);
      expect(session.calls.last, (TerminalTabAction.newTab, null, null, 'codex'));

      await tapKey(tester, terminalTabCountButtonKey);
      await tapKey(tester, terminalTabSelectorNewTabKey);
      await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
      await tapKey(tester, terminalNewTabHarnessKey(''));
      await tapKey(tester, terminalNewTabSubmitKey);
      expect(lastHarness, 'codex');
      expect(session.calls.last, (TerminalTabAction.newTab, null, null, ''));
    });

    testWidgets('new-tab view renders node availableHarnesses when non-empty', (tester) async {
      final session = await openSheet(
        tester,
        availableHarnesses: const [
          TermHarness(id: 'codex', label: 'Codex'),
          TermHarness(id: 'pi', label: 'Pi'),
        ],
      );
      await tapKey(tester, terminalTabSelectorNewTabKey);

      expect(find.byKey(terminalNewTabHarnessKey('codex')), findsOneWidget);
      expect(find.byKey(terminalNewTabHarnessKey('pi')), findsOneWidget);
      for (final absent in const ['claude', 'opencode', 'antigravity']) {
        expect(find.byKey(terminalNewTabHarnessKey(absent)), findsNothing);
      }

      await tapKey(tester, terminalNewTabHarnessKey('pi'));
      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, null, 'pi')]);
    });

    testWidgets('shows only Shell in new-tab view and quick-launch footer when availableHarnesses is empty', (tester) async {
      var lastHarness = 'claude';
      final session = await openSheet(
        tester,
        lastUsedHarness: () => lastHarness,
        onHarnessSelected: (h) => lastHarness = h,
      );

      final quickButton = find.byKey(terminalTabSelectorQuickAgentKey);
      expect(quickButton, findsOneWidget);
      expect(find.descendant(of: quickButton, matching: find.text('Shell')), findsOneWidget);
      final quickIcon = tester.widget<AgentHarnessIcon>(
        find.descendant(of: quickButton, matching: find.byType(AgentHarnessIcon)),
      );
      expect(quickIcon.harness, '');

      await tapKey(tester, terminalTabSelectorQuickAgentKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, null, '')]);
      expect(lastHarness, 'claude');

      await tapKey(tester, terminalTabCountButtonKey);
      await tapKey(tester, terminalTabSelectorNewTabKey);
      expect(find.byKey(terminalNewTabHarnessKey('')), findsOneWidget);
      for (final id in const ['claude', 'antigravity', 'codex', 'opencode', 'pi']) {
        expect(find.byKey(terminalNewTabHarnessKey(id)), findsNothing);
      }
      expect(find.byKey(terminalNewTabPromptFieldKey), findsNothing);
      expect(find.text('Open Shell'), findsOneWidget);

      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls.last, (TerminalTabAction.newTab, null, null, ''));
      expect(session.newTabPrompts.last, isNull);
      expect(lastHarness, 'claude');
    });

    testWidgets('new-tab view safely falls back to Shell if availableHarnesses becomes empty live', (tester) async {
      final session = await openSheet(
        tester,
        availableHarnesses: const [TermHarness(id: 'claude', label: 'Claude Code')],
      );
      await tapKey(tester, terminalTabSelectorNewTabKey);
      expect(find.text('Start Claude Code'), findsOneWidget);
      expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);

      session.setAvailableHarnesses(const []);
      await pumpTransition(tester);
      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalNewTabHarnessKey('claude')), findsNothing);
      expect(find.byKey(terminalNewTabHarnessKey('')), findsOneWidget);
      expect(find.byKey(terminalNewTabPromptFieldKey), findsNothing);
      expect(find.text('Open Shell'), findsOneWidget);

      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, null, '')]);
    });

    testWidgets('compact directory pill edits inline on tap, exits on unfocus/recent chip, and opens Browse in 1 tap', (tester) async {
      final sftp = FakeSftpSession(
        addCreatedDirsToParent: true,
        home: '/home/u',
        tree: {
          '/home/u': [sftpDir('/home/u/app', 'app'), sftpDir('/home/u/other', 'other')],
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
        tabs: [_tab('b1', 'claude', ws: '/home/u/app', wsLabel: 'app', active: true)],
      );
      await tapKey(tester, terminalTabSelectorNewTabKey);

      final newTabView = find.byKey(terminalNewTabViewKey);
      final folderIcon = find.descendant(of: newTabView, matching: find.byIcon(Icons.folder_outlined));

      expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
      expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
      expect(folderIcon, findsOneWidget);
      expect(find.descendant(of: newTabView, matching: find.byIcon(Icons.expand_more_rounded)), findsNothing);
      expect(find.byKey(terminalNewTabBrowseKey), findsOneWidget);
      expect(find.text('Browse'), findsOneWidget);
      expect(find.text('~/app'), findsOneWidget);

      await tapKey(tester, terminalNewTabDirectoryPillKey);
      expect(find.byKey(terminalNewTabDirectoryFieldKey), findsOneWidget);
      expect(find.byKey(terminalNewTabDirectoryPillKey), findsNothing);
      expect(folderIcon, findsNothing);
      expect(find.byKey(terminalNewTabBrowseKey), findsOneWidget);

      await tester.enterText(find.byKey(terminalNewTabDirectoryFieldKey), '~/custom');
      await pumpTransition(tester);
      await tapKey(tester, terminalNewTabPromptFieldKey);
      expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
      expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
      expect(folderIcon, findsOneWidget);
      expect(find.text('~/custom'), findsOneWidget);

      await tapKey(tester, terminalNewTabDirectoryPillKey);
      expect(tester.widget<TextField>(find.byKey(terminalNewTabDirectoryFieldKey)).focusNode?.hasFocus, isTrue);
      await tapKey(tester, terminalNewTabRecentDirKey('/home/u/other'));
      expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
      expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
      expect(folderIcon, findsOneWidget);
      expect(find.text('~/other'), findsOneWidget);

      await tapKey(tester, terminalNewTabBrowseKey);
      expect(find.byKey(terminalFolderBrowserViewKey), findsOneWidget);
    });

    testWidgets('prompt composer visibility, consistent directory pill on Shell, CTA label, and draft preservation', (tester) async {
      final sftp = FakeSftpSession(
        addCreatedDirsToParent: true,
        home: '/home/u',
        tree: {
          '/home/u': [sftpDir('/home/u/repo', 'repo')],
          '/home/u/repo': const [],
        },
      );
      final session = await openSheet(
        tester,
        muxer: 'rex',
        cwd: '/home/u/repo',
        availableHarnesses: _sampleHarnesses,
        sftp: sftp,
        tabs: [_tab('b1', 'claude', ws: '/home/u/repo', wsLabel: 'repo', active: true)],
      );
      await tapKey(tester, terminalTabSelectorNewTabKey);

      expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
      expect(find.text('Start Claude Code'), findsOneWidget);
      expect(find.text('Start Claude Code & Send'), findsNothing);

      await tester.enterText(find.byKey(terminalNewTabPromptFieldKey), '   \n  ');
      await pumpTransition(tester);
      expect(find.text('Start Claude Code'), findsOneWidget);
      expect(find.text('Start Claude Code & Send'), findsNothing);

      const draft = '  fix the failing test  ';
      await tester.enterText(find.byKey(terminalNewTabPromptFieldKey), draft);
      await pumpTransition(tester);
      expect(find.text('Start Claude Code & Send'), findsOneWidget);
      expect(
        find.descendant(of: find.byKey(terminalNewTabSubmitKey), matching: find.byIcon(Icons.arrow_upward_rounded)),
        findsOneWidget,
      );

      String? promptText() =>
          tester.widget<TextField>(find.byKey(terminalNewTabPromptFieldKey)).controller?.text;

      await tapKey(tester, terminalNewTabHarnessKey('codex'));
      expect(find.text('Start Codex & Send'), findsOneWidget);
      expect(promptText(), draft);

      await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
      await tapKey(tester, terminalNewTabHarnessKey(''));
      expect(find.byKey(terminalNewTabPromptFieldKey), findsNothing);
      expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
      expect(find.byKey(terminalNewTabDirectoryFieldKey), findsNothing);
      expect(find.byKey(terminalNewTabRecentDirKey('/home/u/repo')), findsOneWidget);
      expect(find.text('Open Shell'), findsOneWidget);

      await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('claude')));
      await tapKey(tester, terminalNewTabHarnessKey('claude'));
      expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
      expect(promptText(), draft);

      await tapKey(tester, terminalNewTabBrowseKey);
      expect(find.byKey(terminalFolderBrowserViewKey), findsOneWidget);
      await tapKey(tester, terminalFolderBrowserSelectKey);
      expect(promptText(), draft);

      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, '/home/u/repo', 'claude')]);
      expect(session.newTabPrompts, ['fix the failing test']);
    });

    testWidgets('blank prompt and Shell submit null prompt', (tester) async {
      final session = await openSheet(tester, availableHarnesses: _sampleHarnesses);
      await tapKey(tester, terminalTabSelectorNewTabKey);
      await tester.enterText(find.byKey(terminalNewTabPromptFieldKey), '   \t\n ');
      await pumpTransition(tester);
      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls.last, (TerminalTabAction.newTab, null, null, 'claude'));
      expect(session.newTabPrompts.last, isNull);

      await tapKey(tester, terminalTabCountButtonKey);
      await tapKey(tester, terminalTabSelectorNewTabKey);
      await tester.enterText(find.byKey(terminalNewTabPromptFieldKey), 'ignored for shell');
      await pumpTransition(tester);
      await tester.ensureVisible(find.byKey(terminalNewTabHarnessKey('')));
      await tapKey(tester, terminalNewTabHarnessKey(''));
      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls.last, (TerminalTabAction.newTab, null, null, ''));
      expect(session.newTabPrompts.last, isNull);
    });

    testWidgets('New tab sheet renders with zero overflow at 390x844 and 375x667 with keyboard insets', (tester) async {
      Future<void> verifyViewport(Size viewport, double keyboardBottom) async {
        final session = ctrl(
          muxer: 'herdr',
          cwd: '/home/u/Projects/very-long-workspace-folder-name',
          tabs: _herdrTabs,
          availableHarnesses: _sampleHarnesses,
        );
        Future<void> pumpWithInset(double inset) => pumpTerminalApp(
          tester,
          Align(
            alignment: Alignment.bottomCenter,
            child: Material(
              color: palette.panelFor(Brightness.dark),
              child: TerminalTabSelectorSheet(
                session: session,
                palette: palette,
                brightness: Brightness.dark,
                startOnNewTab: true,
                recentFolders: const ['/home/u/Projects/alpha', '/home/u/Projects/beta'],
              ),
            ),
          ),
          viewportSize: viewport,
          bottomInset: inset,
          theme: ThemeData.dark(),
          pumpDuration: const Duration(milliseconds: 350),
        );

        await pumpWithInset(0);
        expect(tester.takeException(), isNull);
        expect(find.byKey(terminalNewTabDirectoryPillKey), findsOneWidget);
        expect(find.byKey(terminalNewTabRecentDirKey('/home/u/Projects/alpha')), findsOneWidget);
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
        expect(find.byKey(terminalNewTabSubmitKey), findsOneWidget);
        expect(find.text('WORKSPACE'), findsNothing);

        await pumpWithInset(keyboardBottom);
        expect(tester.takeException(), isNull);
        expect(find.byKey(terminalNewTabPromptFieldKey), findsOneWidget);
        expect(find.byKey(terminalNewTabSubmitKey), findsOneWidget);

        await tapKey(tester, terminalNewTabDirectoryPillKey);
        expect(find.byKey(terminalNewTabDirectoryFieldKey), findsOneWidget);
        expect(tester.takeException(), isNull);

        await tester.enterText(find.byKey(terminalNewTabPromptFieldKey), 'line 1\nline 2\nline 3\nline 4');
        await pumpTransition(tester);
        expect(tester.takeException(), isNull);
      }

      await verifyViewport(const Size(390, 844), 310);
      await verifyViewport(const Size(375, 667), 290);
    });
  });

  group('agent status', () {
    testWidgets('renders harness icon, promoted msg, status dots, progress, elapsed time, and quiet idle', (tester) async {
      final fixedNow = DateTime.utc(2026, 12, 6, 8, 4);
      await openSheet(
        tester,
        muxer: 'herdr',
        tabs: [
          _tab(
            't1', 'Antigravity', app: 'antigravity', ws: 'ws-main', wsLabel: 'main', cwdLabel: 'app', active: true,
            status: const AgentStatus(
              state: AgentState.working, msg: 'Investigating socket reconnect', prevMsg: true, progress: 45, since: '2026-12-06T08:01:00Z',
            ),
          ),
          _tab(
            't2', 'Fix OAuth token refresh', app: 'claude', ws: 'ws-main', wsLabel: 'main', cwdLabel: 'auth-svc',
            status: const AgentStatus(
              state: AgentState.blocked, kind: AgentBlockedKind.permission, msg: 'Approve git push', since: '2026-12-06T07:59:00Z',
            ),
          ),
          _tab(
            't-done', 'Finish migration', app: 'claude', ws: 'ws-main', wsLabel: 'main',
            status: const AgentStatus(state: AgentState.done, msg: 'All checks green'),
          ),
          _tab(
            't-idle', 'idle-shell', ws: 'ws-main', wsLabel: 'main',
            status: const AgentStatus(state: AgentState.idle, msg: 'napping'),
          ),
        ],
        clock: () => fixedNow,
      );

      final r1 = find.byKey(terminalTabRowKey('t1'));
      expect(
        tester.widget<AgentHarnessIcon>(find.descendant(of: r1, matching: find.byType(AgentHarnessIcon))).harness,
        'antigravity',
      );
      expect(find.descendant(of: r1, matching: find.text('Investigating socket reconnect')), findsOneWidget);
      expect(find.descendant(of: r1, matching: find.text('45% · 3m')), findsOneWidget);
      expect(find.byKey(terminalTabStatusDotKey('t1')), findsOneWidget);

      final r2 = find.byKey(terminalTabRowKey('t2'));
      expect(find.descendant(of: r2, matching: find.text('Fix OAuth token refresh')), findsOneWidget);
      expect(find.descendant(of: r2, matching: find.textContaining('auth-svc · Approve git push')), findsOneWidget);
      expect(find.byKey(terminalTabStatusDotKey('t2')), findsOneWidget);

      final doneDot = tester.widget<AgentStatusDot>(find.byKey(terminalTabStatusDotKey('t-done')));
      expect(doneDot.color, palette.success.withValues(alpha: 0.5));

      expect(find.byKey(terminalTabStatusDotKey('t-idle')), findsNothing);
      expect(find.text('napping'), findsNothing);
      expect(tester.takeException(), isNull);
    });
  });

  test('groupTerminalTabs keeps first-seen workspace order and resolves labels', () {
    final groups = groupTerminalTabs(_herdrTabs);
    expect(groups.map((g) => g.workspace), ['webapp', 'infra']);
    expect(groups.first.tabs.map((t) => t.id), ['1', '2']);
    expect(groupTerminalTabs(const []).single.tabs, isEmpty);

    expect(groupTerminalTabs(_labelledHerdrTabs).map((g) => (g.workspace, g.label)), [
      ('w1F', 'Web App'),
      ('w2F', 'Infra'),
      ('w3F', ''),
    ]);
    final mixed = groupTerminalTabs([
      _tab('1', 'a', ws: 'w1F'),
      _tab('2', 'b', ws: 'w1F', wsLabel: 'later'),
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
        {'id': 't2', 'title': 'Shell', 'status': {'state': 'working', 'msg': '', 'prev_msg': true, 'progress': 101}},
        {'id': 't3', 'title': 'Bad progress', 'status': {'state': 'working', 'progress': -5}},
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
    expect(state.tabs[1].status?.prevMsg, isFalse);
    expect(state.tabs[1].status?.progress, isNull);
    expect(state.tabs[2].status?.progress, isNull);
  });

  group('workspace underline bar', () {
    Future<_TabsController> openRexSheet(WidgetTester tester, List<TerminalTab> tabs) =>
        openSheet(tester, muxer: 'rex', cwd: '/home/dev/Projects/api', tabs: tabs);

    test('tabsInActiveWorkspace scopes only for 2+ native workspaces', () {
      expect(tabsInActiveWorkspace(_multiSessionTabs).map((t) => t.id), ['b-1', 'b-2', 'b-3']);
      expect(tabsInActiveWorkspace(_singleSessionTabs).map((t) => t.id), ['s-1', 's-2']);
      expect(tabsInActiveWorkspace(_legacyPathTabs).map((t) => t.id), ['p-1', 'p-2']);
    });

    testWidgets('single session and legacy path fallback hide underline bar', (tester) async {
      await openRexSheet(tester, _singleSessionTabs);
      expect(find.byKey(terminalTabWorkspaceBarKey), findsNothing);
      expect(find.text('2 tabs · rex'), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('s-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('s-2')), findsOneWidget);
    });

    testWidgets('multi-session replaces title row with horizontal underline tabs, keeps cwd + routing, and scopes [N]', (tester) async {
      final session = ctrl(muxer: 'rex', cwd: '/home/dev/Projects/api', tabs: _multiSessionTabs);
      await tester.pumpWidget(page(session));

      final badge = find.byKey(terminalTabCountButtonKey);
      expect(find.descendant(of: badge, matching: find.text('3')), findsOneWidget);
      expect(find.byKey(terminalTabAlertDotKey), findsOneWidget);

      await tapKey(tester, terminalTabCountButtonKey);

      expect(find.byKey(terminalTabWorkspaceBarKey), findsOneWidget);
      expect(find.text('5 tabs · rex'), findsNothing);
      expect(find.byKey(terminalTabWorkspaceTabKey('sess-main')), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceTabKey('sess-ci')), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceAlertDotKey('sess-ci')), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceAlertDotKey('sess-main')), findsNothing);

      expect(find.byKey(terminalTabRowKey('b-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-3')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-4')), findsNothing);

      await tapKey(tester, terminalTabWorkspaceTabKey('sess-ci'));
      expect(find.byKey(terminalTabRowKey('b-4')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-5')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-1')), findsNothing);

      await tapKey(tester, terminalTabSelectorGroupNewTabKey('~/Projects/api'));
      expect(find.byKey(terminalNewTabWorkspaceBadgeKey), findsOneWidget);
      expect(find.text('ci-jobs'), findsOneWidget);

      await tapKey(tester, terminalNewTabSubmitKey);
      expect(session.calls, [(TerminalTabAction.newTab, null, '~/Projects/api', '')]);
      expect(session.newTabWorkspaces, ['sess-ci']);
    });

    testWidgets('row subtitle deduplicates fish-shortened cwd against folder group label', (tester) async {
      await openRexSheet(tester, _multiSessionTabs);
      final sheet = find.byKey(terminalTabSelectorKey);
      expect(find.descendant(of: sheet, matching: find.text('api')), findsOneWidget);
      expect(find.descendant(of: sheet, matching: find.textContaining('~/P/api')), findsNothing);
      expect(find.descendant(of: sheet, matching: find.text('Drafting UI mock')), findsOneWidget);
    });

    testWidgets('collapses gracefully when viewed workspace loses its last tab', (tester) async {
      final session = await openRexSheet(tester, _multiSessionTabs);
      await tapKey(tester, terminalTabWorkspaceTabKey('sess-ci'));
      expect(find.byKey(terminalTabRowKey('b-4')), findsOneWidget);

      session.setTabs(_multiSessionTabs.where((t) => t.workspace == 'sess-main').toList());
      await pumpTransition(tester);

      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalTabWorkspaceBarKey), findsNothing);
      expect(find.text('3 tabs · rex'), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-1')), findsOneWidget);
    });

    testWidgets('locks sheet height and workspace bar Y to tallest workspace across asymmetric workspaces', (tester) async {
      setTestViewport(tester, const Size(390, 844));
      final asymmetricTabs = [
        _tab('m-1', 'Design switcher', app: 'claude', ws: 'sess-main', wsLabel: 'main', cwd: '~/Projects/api', cwdLabel: 'api', active: true),
        _tab('m-2', 'zsh', ws: 'sess-main', wsLabel: 'main', cwd: '~/Projects/api', cwdLabel: 'api'),
        _tab('f-1', 'T-040-reviewer', app: 'claude', ws: 'sess-fct', wsLabel: 'fct-jobs', cwd: '~/Projects/api', cwdLabel: 'api'),
        _tab('f-2', 'T-041-worker', app: 'codex', ws: 'sess-fct', wsLabel: 'fct-jobs', cwd: '~/Projects/api', cwdLabel: 'api'),
        _tab('f-3', 'T-042-worker', app: 'antigravity', ws: 'sess-fct', wsLabel: 'fct-jobs', cwd: '~/Projects/api.worktrees/T-042', cwdLabel: 'T-042'),
        _tab('f-4', 'T-043-worker', app: 'claude', ws: 'sess-fct', wsLabel: 'fct-jobs', cwd: '~/Projects/api.worktrees/T-042', cwdLabel: 'T-042'),
        _tab('f-5', 'logs', ws: 'sess-fct', wsLabel: 'fct-jobs', cwd: '~/Projects/api.worktrees/T-042', cwdLabel: 'T-042'),
      ];
      await openRexSheet(tester, asymmetricTabs);

      expect(find.byKey(terminalTabRowKey('m-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('m-2')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('f-1')), findsNothing);

      final mainHeight = tester.getSize(find.byKey(terminalTabSelectorKey)).height;
      final mainBarRect = tester.getRect(find.byKey(terminalTabWorkspaceBarKey));
      final mainFirstTop = tester.getTopLeft(find.byKey(terminalTabRowKey('m-1'))).dy;
      final mainLastBottom = tester.getBottomLeft(find.byKey(terminalTabRowKey('m-2'))).dy;
      final footerTop = tester.getTopLeft(find.byKey(terminalTabSelectorQuickAgentKey)).dy;
      expect(footerTop - mainLastBottom, greaterThan(mainFirstTop - mainBarRect.bottom));

      await tapKey(tester, terminalTabWorkspaceTabKey('sess-fct'));
      expect(find.byKey(terminalTabRowKey('f-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('f-5')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('m-1')), findsNothing);
      expect(tester.getSize(find.byKey(terminalTabSelectorKey)).height, mainHeight);
      expect(tester.getTopLeft(find.byKey(terminalTabWorkspaceBarKey)).dy, mainBarRect.top);
      expect(mainFirstTop, tester.getTopLeft(find.byKey(terminalTabRowKey('f-1'))).dy);

      await tapKey(tester, terminalTabWorkspaceTabKey('sess-main'));
      expect(tester.getSize(find.byKey(terminalTabSelectorKey)).height, mainHeight);
      expect(tester.getTopLeft(find.byKey(terminalTabWorkspaceBarKey)).dy, mainBarRect.top);
    });

    testWidgets('clamps tall scrollable workspace to maxHeight with primary: false and preserves scroll offset', (tester) async {
      setTestViewport(tester, const Size(390, 844));
      final scrollableTabs = [
        _tab('short-1', 'shell', ws: 'sess-short', wsLabel: 'short', cwd: '~/Projects/api', cwdLabel: 'api', active: true),
        for (var i = 1; i <= 15; i += 1)
          _tab(
            'long-$i', 'worker-$i', app: 'claude', ws: 'sess-long', wsLabel: 'long-jobs',
            cwd: i <= 7 ? '~/Projects/api' : '~/Projects/web',
            cwdLabel: i <= 7 ? 'api' : 'web',
          ),
      ];
      await openRexSheet(tester, scrollableTabs);

      final shortHeight = tester.getSize(find.byKey(terminalTabSelectorKey)).height;
      final shortBarY = tester.getTopLeft(find.byKey(terminalTabWorkspaceBarKey)).dy;
      expect(shortHeight, closeTo(844 * 0.78, 0.5));

      final listViews = tester
          .widgetList<ListView>(
            find.descendant(
              of: find.byKey(terminalTabSelectorKey),
              matching: find.byType(ListView, skipOffstage: false),
              skipOffstage: false,
            ),
          )
          .toList();
      expect(listViews, hasLength(2));
      for (final lv in listViews) {
        expect(lv.primary, isFalse);
      }

      await tapKey(tester, terminalTabWorkspaceTabKey('sess-long'));
      expect(tester.getSize(find.byKey(terminalTabSelectorKey)).height, shortHeight);
      expect(tester.getTopLeft(find.byKey(terminalTabWorkspaceBarKey)).dy, shortBarY);

      final longList = find.byKey(const ValueKey('workspace-list:sess-long'));
      await tester.drag(longList, const Offset(0, -320));
      await pumpTransition(tester);
      expect(tester.takeException(), isNull);

      final scrollable = find.descendant(of: longList, matching: find.byType(Scrollable));
      final scrolledOffset = tester.state<ScrollableState>(scrollable).position.pixels;
      expect(scrolledOffset, greaterThan(0));

      await tapKey(tester, terminalTabWorkspaceTabKey('sess-short'));
      await tapKey(tester, terminalTabWorkspaceTabKey('sess-long'));
      expect(tester.takeException(), isNull);
      expect(tester.state<ScrollableState>(scrollable).position.pixels, closeTo(scrolledOffset, 0.5));
    });

    testWidgets('single-workspace and all-short multi-workspace sheets stay compact', (tester) async {
      setTestViewport(tester, const Size(390, 844));
      await openRexSheet(tester, _singleSessionTabs);
      expect(tester.getSize(find.byKey(terminalTabSelectorKey)).height, lessThan(844 * 0.5));

      Navigator.of(tester.element(find.byKey(terminalTabSelectorKey))).pop();
      await pumpTransition(tester);

      await openRexSheet(tester, [
        _tab('a-1', 'alpha', ws: 'ws-a', wsLabel: 'alpha', cwd: '~/Projects/api', cwdLabel: 'api', active: true),
        _tab('b-1', 'beta', ws: 'ws-b', wsLabel: 'beta', cwd: '~/Projects/web', cwdLabel: 'web'),
      ]);
      expect(tester.getSize(find.byKey(terminalTabSelectorKey)).height, lessThan(844 * 0.5));
    });

    testWidgets('clamps selectedIndex safely when an earlier workspace closes while viewing the last workspace', (tester) async {
      final threeWs = [
        _tab('w1-1', 'one', ws: 'ws-1', wsLabel: 'one', active: true),
        _tab('w2-1', 'two', ws: 'ws-2', wsLabel: 'two'),
        _tab('w3-1', 'three', ws: 'ws-3', wsLabel: 'three'),
      ];
      final session = await openRexSheet(tester, threeWs);

      await tapKey(tester, terminalTabWorkspaceTabKey('ws-3'));
      expect(find.byKey(terminalTabRowKey('w3-1')), findsOneWidget);

      session.setTabs(threeWs.where((t) => t.workspace != 'ws-1').toList());
      await pumpTransition(tester);

      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalTabWorkspaceBarKey), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('w3-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('w2-1')), findsNothing);
    });

    testWidgets(
      'Windows native C:\\ cwd and ~\\ tab cwds populate Quick Launch, New Tab prefill, and recent folder chips',
      (tester) async {
        final sftp = FakeSftpSession(
          home: '/C:/Users/Alice',
          tree: {
            '/C:/Users/Alice': [
              sftpDir('/C:/Users/Alice/my-repo', 'my-repo'),
              sftpDir('/C:/Users/Alice/other-repo', 'other-repo'),
            ],
            '/C:/Users/Alice/my-repo': const [],
          },
        );
        final recordedDirs = <String>[];
        final session = _TabsController(
          muxer: 'herdr',
          platform: 'windows/amd64',
          cwd: r'C:\Users\Alice\my-repo',
          availableHarnesses: _sampleHarnesses,
          sftp: sftp,
          tabs: [
            _tab('t1', 'claude', cwd: r'~\my-repo', active: true),
            _tab('t2', 'codex', cwd: r'~\other-repo'),
          ],
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => TextButton(
                  onPressed: () => showTerminalTabSelector(
                    context: context,
                    session: session,
                    palette: AppPalette.tunn,
                    brightness: Brightness.dark,
                    recentFolders: const [r'D:\work\api'],
                    onDirectorySelected: recordedDirs.add,
                  ),
                  child: const Text('Open'),
                ),
              ),
            ),
          ),
        );
        await tester.tap(find.text('Open'));
        await pumpTransition(tester);

        // Tab list renders basename 'my-repo' and 'other-repo', never raw ~\ paths.
        expect(find.text('my-repo'), findsWidgets);
        expect(find.text('other-repo'), findsWidgets);

        await tapKey(tester, terminalTabSelectorQuickAgentKey);
        expect(session.calls.single, (
          TerminalTabAction.newTab,
          null,
          '/C:/Users/Alice/my-repo',
          'claude',
        ));
        expect(recordedDirs, ['/C:/Users/Alice/my-repo']);

        // Open New Tab view and verify normalized recent chips for D:\work\api and ~\other-repo.
        await tester.tap(find.text('Open'));
        await pumpTransition(tester);
        await tapKey(tester, terminalTabSelectorNewTabKey);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        expect(
          find.byKey(terminalNewTabRecentDirKey('/D:/work/api')),
          findsOneWidget,
        );
        expect(
          find.byKey(terminalNewTabRecentDirKey('/C:/Users/Alice/my-repo')),
          findsOneWidget,
        );
        expect(
          find.byKey(terminalNewTabRecentDirKey('/C:/Users/Alice/other-repo')),
          findsOneWidget,
        );
      },
    );
  });
}

// ---------------------------------------------------------------------------
// File-local fixtures & test double
// ---------------------------------------------------------------------------

TerminalTab _tab(
  String id,
  String title, {
  String app = '',
  String ws = '',
  String wsLabel = '',
  String cwd = '',
  String cwdLabel = '',
  bool active = false,
  AgentStatus? status,
}) => TerminalTab(
  id: id,
  title: title,
  app: app,
  workspace: ws,
  workspaceLabel: wsLabel,
  cwd: cwd,
  cwdLabel: cwdLabel,
  active: active,
  status: status,
);

const _working = AgentStatus(state: AgentState.working, msg: 'Running tests');
const _blocked = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  msg: 'Allow git push?',
);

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

const _labelledHerdrTabs = [
  TerminalTab(id: 'w1:t1', title: 'agents', workspace: 'w1F', workspaceLabel: 'Web App', active: true),
  TerminalTab(id: 'w2:t1', title: 'deploy', workspace: 'w2F', workspaceLabel: 'Infra'),
  TerminalTab(id: 'w1:t2', title: 'shell', workspace: 'w1F'),
  TerminalTab(id: 'w3:t1', title: 'scratch', workspace: 'w3F'),
];

const _agentTabs = [
  TerminalTab(id: 'w', title: 'claude', active: true, status: _working),
  TerminalTab(id: 'b', title: 'codex', status: _blocked),
  TerminalTab(id: 'q', title: 'amp', status: AgentStatus(state: AgentState.blocked, kind: AgentBlockedKind.question)),
  TerminalTab(id: 'd', title: 'docs', status: AgentStatus(state: AgentState.done)),
  TerminalTab(id: 'e', title: 'ci', status: AgentStatus(state: AgentState.error, msg: 'Build failed')),
  TerminalTab(id: 'i', title: 'idle', status: AgentStatus(state: AgentState.idle, msg: 'napping')),
  TerminalTab(id: 'n', title: 'shell'),
];

const _quietTabs = [
  TerminalTab(id: '1', title: 'a', active: true),
  TerminalTab(id: '2', title: 'b', status: _working),
  TerminalTab(id: '3', title: 'c', status: AgentStatus(state: AgentState.done)),
];

const _multiSessionTabs = <TerminalTab>[
  TerminalTab(
    id: 'b-1', title: 'Design session switcher', app: 'claude', workspace: 'sess-main', workspaceLabel: 'main',
    cwd: '~/Projects/api', cwdLabel: 'api', active: true,
    status: AgentStatus(state: AgentState.working, msg: 'Drafting UI mock'),
  ),
  TerminalTab(
    id: 'b-2', title: 'Refactor pool tests', app: 'codex', workspace: 'sess-main', workspaceLabel: 'main',
    cwd: '~/Projects/api', cwdLabel: 'api', status: AgentStatus(state: AgentState.done),
  ),
  TerminalTab(id: 'b-3', title: 'zsh', workspace: 'sess-main', workspaceLabel: 'main', cwd: '~/Projects/web', cwdLabel: 'web'),
  TerminalTab(
    id: 'b-4', title: 'T-012-reviewer', app: 'claude', workspace: 'sess-ci', workspaceLabel: 'ci-jobs',
    cwd: '~/Projects/api', cwdLabel: 'api',
    status: AgentStatus(state: AgentState.blocked, kind: AgentBlockedKind.permission, msg: 'Approve git push?'),
  ),
  TerminalTab(
    id: 'b-5', title: 'T-014-worker', app: 'antigravity', workspace: 'sess-ci', workspaceLabel: 'ci-jobs',
    cwd: '~/Projects/api.worktrees/T-014', cwdLabel: 'T-014',
    status: AgentStatus(state: AgentState.working, msg: 'Running tests'),
  ),
];

const _singleSessionTabs = <TerminalTab>[
  TerminalTab(id: 's-1', title: 'api', workspace: 'sess-main', workspaceLabel: 'main', cwd: '~/Projects/api', cwdLabel: 'api', active: true),
  TerminalTab(id: 's-2', title: 'web', workspace: 'sess-main', workspaceLabel: 'main', cwd: '~/Projects/web', cwdLabel: 'web'),
];

const _legacyPathTabs = <TerminalTab>[
  TerminalTab(id: 'p-1', title: 'api', workspace: '/home/dev/Projects/api', workspaceLabel: 'api', cwd: '~/Projects/api', active: true),
  TerminalTab(id: 'p-2', title: 'web', workspace: '/home/dev/Projects/web', workspaceLabel: 'web', cwd: '~/Projects/web'),
];

class _TabsController extends TerminalSessionController {
  _TabsController({
    required String muxer,
    required List<TerminalTab> tabs,
    List<TermHarness> availableHarnesses = const [],
    String? cwd,
    SftpSession? sftp,
    String platform = '',
  }) : _muxerValue = muxer,
       _tabsValue = tabs,
       _availableHarnessesValue = availableHarnesses,
       _cwdValue = cwd,
       _sftpValue = sftp,
       super(
         host: buildHost('tabs', platform: platform),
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
  bool get hasTabs => _muxerValue.isNotEmpty && _tabsValue.isNotEmpty;

  @override
  Future<SftpSession> openSftp() async =>
      _sftpValue ?? (throw StateError('SFTP not configured in test'));

  @override
  TerminalTab? get activeTab {
    for (final tab in _tabsValue) {
      if (tab.active) return tab;
    }
    return null;
  }

  void setTabs(List<TerminalTab> tabs) {
    _tabsValue = tabs;
    notifyListeners();
  }

  void setAvailableHarnesses(List<TermHarness> harnesses) {
    _availableHarnessesValue = harnesses;
    notifyListeners();
  }

  @override
  Future<bool> selectTab(String id, {bool silentFailure = false}) async {
    calls.add((TerminalTabAction.select, id, null, null));
    _tabsValue = [for (final tab in _tabsValue) tab.copyWith(active: tab.id == id)];
    notifyListeners();
    return true;
  }

  @override
  Future<bool> newTab({String? cwd, String? harness, String? prompt, String? workspace}) async {
    calls.add((TerminalTabAction.newTab, null, cwd, harness));
    newTabPrompts.add(prompt);
    newTabWorkspaces.add(workspace);
    return true;
  }

  @override
  Future<bool> closeTab(String id) async {
    calls.add((TerminalTabAction.close, id, null, null));
    _tabsValue = [for (final tab in _tabsValue) if (tab.id != id) tab];
    notifyListeners();
    return true;
  }

  @override
  Future<bool> selectAdjacentTab(int offset) async {
    final index = _tabsValue.indexWhere((tab) => tab.active);
    final target = (index + offset).clamp(0, _tabsValue.length - 1);
    return target == index ? false : selectTab(_tabsValue[target].id);
  }
}
