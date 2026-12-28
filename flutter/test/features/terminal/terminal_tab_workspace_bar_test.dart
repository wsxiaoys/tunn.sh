import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

const _multiSessionTabs = <TerminalTab>[
  TerminalTab(
    id: 'b-1',
    title: 'Design session switcher',
    app: 'claude',
    workspace: 'sess-main',
    workspaceLabel: 'main',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    active: true,
    status: AgentStatus(state: AgentState.working, msg: 'Drafting UI mock'),
  ),
  TerminalTab(
    id: 'b-2',
    title: 'Refactor pool tests',
    app: 'codex',
    workspace: 'sess-main',
    workspaceLabel: 'main',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    status: AgentStatus(state: AgentState.done),
  ),
  TerminalTab(
    id: 'b-3',
    title: 'zsh',
    workspace: 'sess-main',
    workspaceLabel: 'main',
    cwd: '~/Projects/web',
    cwdLabel: 'web',
  ),
  TerminalTab(
    id: 'b-4',
    title: 'T-012-reviewer',
    app: 'claude',
    workspace: 'sess-ci',
    workspaceLabel: 'ci-jobs',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    status: AgentStatus(
      state: AgentState.blocked,
      kind: AgentBlockedKind.permission,
      msg: 'Approve git push?',
    ),
  ),
  TerminalTab(
    id: 'b-5',
    title: 'T-014-worker',
    app: 'antigravity',
    workspace: 'sess-ci',
    workspaceLabel: 'ci-jobs',
    cwd: '~/Projects/api.worktrees/T-014',
    cwdLabel: 'T-014',
    status: AgentStatus(state: AgentState.working, msg: 'Running tests'),
  ),
];

const _singleSessionTabs = <TerminalTab>[
  TerminalTab(
    id: 's-1',
    title: 'api',
    workspace: 'sess-main',
    workspaceLabel: 'main',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    active: true,
  ),
  TerminalTab(
    id: 's-2',
    title: 'web',
    workspace: 'sess-main',
    workspaceLabel: 'main',
    cwd: '~/Projects/web',
    cwdLabel: 'web',
  ),
];

const _legacyPathTabs = <TerminalTab>[
  TerminalTab(
    id: 'p-1',
    title: 'api',
    workspace: '/home/dev/Projects/api',
    workspaceLabel: 'api',
    cwd: '~/Projects/api',
    active: true,
  ),
  TerminalTab(
    id: 'p-2',
    title: 'web',
    workspace: '/home/dev/Projects/web',
    workspaceLabel: 'web',
    cwd: '~/Projects/web',
  ),
];

class _WorkspaceTabsController extends TerminalSessionController {
  _WorkspaceTabsController(this._tabsValue)
    : super(
        host: buildHost('workstation-a'),
        repository: FakeTerminalRepository.noNetwork(),
      );

  List<TerminalTab> _tabsValue;
  final List<
    ({String? cwd, String? harness, String? prompt, String? workspace})
  >
  newTabCalls = [];

  @override
  bool get isConnected => true;

  @override
  String get muxer => 'rex';

  @override
  String? get cwd => '/home/dev/Projects/api';

  @override
  List<TerminalTab> get tabs => _tabsValue;

  @override
  bool get hasTabs => _tabsValue.isNotEmpty;

  @override
  TerminalTab? get activeTab => _tabsValue.where((t) => t.active).firstOrNull;

  @override
  Future<bool> selectTab(String id, {bool silentFailure = false}) async {
    _tabsValue = [
      for (final tab in _tabsValue) tab.copyWith(active: tab.id == id),
    ];
    notifyListeners();
    return true;
  }

  void setTabs(List<TerminalTab> next) {
    _tabsValue = List<TerminalTab>.of(next);
    notifyListeners();
  }

  @override
  Future<bool> newTab({
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async {
    newTabCalls.add((
      cwd: cwd,
      harness: harness,
      prompt: prompt,
      workspace: workspace,
    ));
    return true;
  }
}

void main() {
  const palette = AppPalette.catppuccin;
  const brightness = Brightness.dark;

  Widget buildHost(_WorkspaceTabsController session) {
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    return MaterialApp(
      home: Scaffold(
        body: Builder(
          builder: (context) {
            void open() => showTerminalTabSelector(
              context: context,
              session: session,
              palette: palette,
              brightness: brightness,
            );
            return Column(
              children: [
                TerminalHeader(
                  session: session,
                  palette: palette,
                  brightness: brightness,
                  onBack: () {},
                  onOpenTabs: open,
                ),
                const Spacer(),
                TerminalKeyboardBar(
                  controller: session,
                  focusNode: focusNode,
                  palette: palette,
                  brightness: brightness,
                  rows: defaultTerminalKeyboardRows,
                  onOpenTabs: open,
                ),
              ],
            );
          },
        ),
      ),
    );
  }

  test('tabsInActiveWorkspace scopes only for 2+ native workspaces', () {
    expect(
      tabsInActiveWorkspace(_multiSessionTabs).map((t) => t.id),
      ['b-1', 'b-2', 'b-3'],
    );
    expect(
      tabsInActiveWorkspace(_singleSessionTabs).map((t) => t.id),
      ['s-1', 's-2'],
    );
    expect(
      tabsInActiveWorkspace(_legacyPathTabs).map((t) => t.id),
      ['p-1', 'p-2'],
    );
  });

  testWidgets('single session and legacy path fallback hide underline bar', (
    tester,
  ) async {
    final single = _WorkspaceTabsController(_singleSessionTabs);
    addTearDown(single.dispose);

    await tester.pumpWidget(buildHost(single));
    await tester.tap(find.byKey(terminalTabCountButtonKey));
    await tester.pumpAndSettle();

    expect(find.byKey(terminalTabWorkspaceBarKey), findsNothing);
    expect(find.text('2 tabs · rex'), findsOneWidget);
    expect(find.byKey(terminalTabRowKey('s-1')), findsOneWidget);
    expect(find.byKey(terminalTabRowKey('s-2')), findsOneWidget);
  });

  testWidgets(
    'multi-session replaces title row with horizontal underline tabs, keeps cwd + routing, and scopes [N]',
    (tester) async {
      final session = _WorkspaceTabsController(_multiSessionTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));

      // Badge shows active workspace count (3), while corner dot still reflects
      // the blocked agent in background `ci-jobs`.
      final badge = find.byKey(terminalTabCountButtonKey);
      expect(find.descendant(of: badge, matching: find.text('3')), findsOneWidget);
      expect(find.byKey(terminalTabAlertDotKey), findsOneWidget);

      await tester.tap(badge);
      await tester.pumpAndSettle();

      // Zero extra row: underline bar replaces the `5 tabs · rex` title row.
      expect(find.byKey(terminalTabWorkspaceBarKey), findsOneWidget);
      expect(find.text('5 tabs · rex'), findsNothing);
      expect(find.byKey(terminalTabWorkspaceTabKey('sess-main')), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceTabKey('sess-ci')), findsOneWidget);
      expect(
        find.byKey(terminalTabWorkspaceAlertDotKey('sess-ci')),
        findsOneWidget,
      );
      expect(
        find.byKey(terminalTabWorkspaceAlertDotKey('sess-main')),
        findsNothing,
      );

      // Default view shows `main` tabs grouped by `cwd`.
      expect(find.byKey(terminalTabRowKey('b-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-3')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-4')), findsNothing);

      // Switch to `ci-jobs` underline tab.
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-ci')));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabRowKey('b-4')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-5')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-1')), findsNothing);

      // Folder header `+` inside `ci-jobs` prefills `~/Projects/api` and keeps
      // target workspace `sess-ci`.
      await tester.tap(
        find.byKey(terminalTabSelectorGroupNewTabKey('~/Projects/api')),
      );
      await tester.pumpAndSettle();

      expect(find.byKey(terminalNewTabWorkspaceBadgeKey), findsOneWidget);
      expect(find.text('ci-jobs'), findsOneWidget);

      await tester.tap(find.byKey(terminalNewTabSubmitKey));
      await tester.pumpAndSettle();

      expect(session.newTabCalls, hasLength(1));
      expect(session.newTabCalls.single.workspace, 'sess-ci');
      expect(session.newTabCalls.single.cwd, '~/Projects/api');
    },
  );

  testWidgets(
    'row subtitle deduplicates fish-shortened cwd against folder group label',
    (tester) async {
      final session = _WorkspaceTabsController(_multiSessionTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      // Folder header shows `api`, so rows inside `~/Projects/api` must not
      // repeat `~/P/api` in their subtitle.
      final sheet = find.byKey(terminalTabSelectorKey);
      expect(find.descendant(of: sheet, matching: find.text('api')), findsOneWidget);
      expect(find.descendant(of: sheet, matching: find.textContaining('~/P/api')), findsNothing);
      expect(find.descendant(of: sheet, matching: find.text('Drafting UI mock')), findsOneWidget);
    },
  );

  testWidgets(
    'collapses gracefully when viewed workspace loses its last tab',
    (tester) async {
      final session = _WorkspaceTabsController(_multiSessionTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      // View background `ci-jobs` workspace.
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-ci')));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabRowKey('b-4')), findsOneWidget);

      // Simulate both `ci-jobs` tabs closing live so only `main` remains.
      session.setTabs(_multiSessionTabs.where((t) => t.workspace == 'sess-main').toList());
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalTabWorkspaceBarKey), findsNothing);
      expect(find.text('3 tabs · rex'), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-1')), findsOneWidget);
    },
  );

  testWidgets(
    'locks sheet height and workspace bar Y to tallest workspace across asymmetric workspaces',
    (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(390, 844);
      addTearDown(tester.view.reset);

      const asymmetricTabs = <TerminalTab>[
        TerminalTab(
          id: 'm-1',
          title: 'Design switcher',
          app: 'claude',
          workspace: 'sess-main',
          workspaceLabel: 'main',
          cwd: '~/Projects/api',
          cwdLabel: 'api',
          active: true,
        ),
        TerminalTab(
          id: 'm-2',
          title: 'zsh',
          workspace: 'sess-main',
          workspaceLabel: 'main',
          cwd: '~/Projects/api',
          cwdLabel: 'api',
        ),
        TerminalTab(
          id: 'f-1',
          title: 'T-040-reviewer',
          app: 'claude',
          workspace: 'sess-fct',
          workspaceLabel: 'fct-jobs',
          cwd: '~/Projects/api',
          cwdLabel: 'api',
        ),
        TerminalTab(
          id: 'f-2',
          title: 'T-041-worker',
          app: 'codex',
          workspace: 'sess-fct',
          workspaceLabel: 'fct-jobs',
          cwd: '~/Projects/api',
          cwdLabel: 'api',
        ),
        TerminalTab(
          id: 'f-3',
          title: 'T-042-worker',
          app: 'antigravity',
          workspace: 'sess-fct',
          workspaceLabel: 'fct-jobs',
          cwd: '~/Projects/api.worktrees/T-042',
          cwdLabel: 'T-042',
        ),
        TerminalTab(
          id: 'f-4',
          title: 'T-043-worker',
          app: 'claude',
          workspace: 'sess-fct',
          workspaceLabel: 'fct-jobs',
          cwd: '~/Projects/api.worktrees/T-042',
          cwdLabel: 'T-042',
        ),
        TerminalTab(
          id: 'f-5',
          title: 'logs',
          workspace: 'sess-fct',
          workspaceLabel: 'fct-jobs',
          cwd: '~/Projects/api.worktrees/T-042',
          cwdLabel: 'T-042',
        ),
      ];

      final session = _WorkspaceTabsController(asymmetricTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      // Starts on shorter workspace `main` (2 tabs in 1 folder).
      expect(find.byKey(terminalTabRowKey('m-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('m-2')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('f-1')), findsNothing);

      final mainSheetHeight = tester
          .getSize(find.byKey(terminalTabSelectorKey))
          .height;
      final mainBarRect = tester.getRect(
        find.byKey(terminalTabWorkspaceBarKey),
      );

      // Shorter workspace stays top-aligned directly below the underline bar
      // (not vertically centered inside the taller IndexedStack).
      final mainFirstRowTop = tester
          .getTopLeft(find.byKey(terminalTabRowKey('m-1')))
          .dy;
      final mainLastRowBottom = tester
          .getBottomLeft(find.byKey(terminalTabRowKey('m-2')))
          .dy;
      final footerTop = tester
          .getTopLeft(find.byKey(terminalTabSelectorQuickAgentKey))
          .dy;
      expect(
        footerTop - mainLastRowBottom,
        greaterThan(mainFirstRowTop - mainBarRect.bottom),
      );

      // Switch to taller workspace `fct-jobs` (5 tabs across 2 folders):
      // 0 px change in sheet height, workspace bar top Y, and first row top Y.
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-fct')));
      await tester.pumpAndSettle();

      expect(find.byKey(terminalTabRowKey('f-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('f-5')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('m-1')), findsNothing);

      final fctSheetHeight = tester
          .getSize(find.byKey(terminalTabSelectorKey))
          .height;
      final fctBarTop = tester
          .getTopLeft(find.byKey(terminalTabWorkspaceBarKey))
          .dy;
      final fctFirstRowTop = tester
          .getTopLeft(find.byKey(terminalTabRowKey('f-1')))
          .dy;
      expect(fctSheetHeight, mainSheetHeight);
      expect(fctBarTop, mainBarRect.top);
      expect(mainFirstRowTop, fctFirstRowTop);

      // Switch back to `main` and confirm zero vertical drift.
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-main')));
      await tester.pumpAndSettle();
      expect(
        tester.getSize(find.byKey(terminalTabSelectorKey)).height,
        mainSheetHeight,
      );
      expect(
        tester.getTopLeft(find.byKey(terminalTabWorkspaceBarKey)).dy,
        mainBarRect.top,
      );
    },
  );

  testWidgets(
    'clamps tall scrollable workspace to maxHeight with primary: false and preserves scroll offset',
    (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(390, 844);
      addTearDown(tester.view.reset);

      final scrollableTabs = <TerminalTab>[
        const TerminalTab(
          id: 'short-1',
          title: 'shell',
          workspace: 'sess-short',
          workspaceLabel: 'short',
          cwd: '~/Projects/api',
          cwdLabel: 'api',
          active: true,
        ),
        for (var i = 1; i <= 15; i += 1)
          TerminalTab(
            id: 'long-$i',
            title: 'worker-$i',
            app: 'claude',
            workspace: 'sess-long',
            workspaceLabel: 'long-jobs',
            cwd: i <= 7 ? '~/Projects/api' : '~/Projects/web',
            cwdLabel: i <= 7 ? 'api' : 'web',
          ),
      ];

      final session = _WorkspaceTabsController(scrollableTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      const maxSheetHeight = 844 * 0.78;
      final shortHeight = tester
          .getSize(find.byKey(terminalTabSelectorKey))
          .height;
      final shortBarY = tester
          .getTopLeft(find.byKey(terminalTabWorkspaceBarKey))
          .dy;
      expect(shortHeight, closeTo(maxSheetHeight, 0.5));

      // Verify every mounted ListView inside the IndexedStack has primary: false.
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

      // Switch to tall scrollable workspace: height & bar Y stay strictly locked.
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-long')));
      await tester.pumpAndSettle();

      expect(
        tester.getSize(find.byKey(terminalTabSelectorKey)).height,
        shortHeight,
      );
      expect(
        tester.getTopLeft(find.byKey(terminalTabWorkspaceBarKey)).dy,
        shortBarY,
      );

      // Scroll down inside `long-jobs` with zero PrimaryScrollController errors.
      final longListFinder = find.byKey(
        const ValueKey('workspace-list:sess-long'),
      );
      await tester.drag(longListFinder, const Offset(0, -320));
      await tester.pumpAndSettle();
      expect(tester.takeException(), isNull);

      final scrollableFinder = find.descendant(
        of: longListFinder,
        matching: find.byType(Scrollable),
      );
      final scrolledOffset = tester
          .state<ScrollableState>(scrollableFinder)
          .position
          .pixels;
      expect(scrolledOffset, greaterThan(0));

      // Switch away to `short` and back to `long-jobs`: scroll offset preserved.
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-short')));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-long')));
      await tester.pumpAndSettle();
      expect(tester.takeException(), isNull);

      final restoredOffset = tester
          .state<ScrollableState>(scrollableFinder)
          .position
          .pixels;
      expect(restoredOffset, closeTo(scrolledOffset, 0.5));
    },
  );

  testWidgets(
    'single-workspace and all-short multi-workspace sheets stay compact',
    (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(390, 844);
      addTearDown(tester.view.reset);

      // Single workspace wraps compactly (well below 0.78 * 844).
      final single = _WorkspaceTabsController(_singleSessionTabs);
      addTearDown(single.dispose);
      await tester.pumpWidget(buildHost(single));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final singleHeight = tester
          .getSize(find.byKey(terminalTabSelectorKey))
          .height;
      expect(singleHeight, lessThan(844 * 0.5));

      Navigator.of(tester.element(find.byKey(terminalTabSelectorKey))).pop();
      await tester.pumpAndSettle();

      // All-short multi-workspace (1 tab per workspace) also stays compact.
      const shortMultiTabs = <TerminalTab>[
        TerminalTab(
          id: 'a-1',
          title: 'alpha',
          workspace: 'ws-a',
          workspaceLabel: 'alpha',
          cwd: '~/Projects/api',
          cwdLabel: 'api',
          active: true,
        ),
        TerminalTab(
          id: 'b-1',
          title: 'beta',
          workspace: 'ws-b',
          workspaceLabel: 'beta',
          cwd: '~/Projects/web',
          cwdLabel: 'web',
        ),
      ];
      final shortMulti = _WorkspaceTabsController(shortMultiTabs);
      addTearDown(shortMulti.dispose);
      await tester.pumpWidget(buildHost(shortMulti));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final shortMultiHeight = tester
          .getSize(find.byKey(terminalTabSelectorKey))
          .height;
      expect(shortMultiHeight, lessThan(844 * 0.5));
    },
  );

  testWidgets(
    'clamps selectedIndex safely when an earlier workspace closes while viewing the last workspace',
    (tester) async {
      const threeWorkspaceTabs = <TerminalTab>[
        TerminalTab(
          id: 'w1-1',
          title: 'one',
          workspace: 'ws-1',
          workspaceLabel: 'one',
          active: true,
        ),
        TerminalTab(
          id: 'w2-1',
          title: 'two',
          workspace: 'ws-2',
          workspaceLabel: 'two',
        ),
        TerminalTab(
          id: 'w3-1',
          title: 'three',
          workspace: 'ws-3',
          workspaceLabel: 'three',
        ),
      ];
      final session = _WorkspaceTabsController(threeWorkspaceTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      // View the last workspace (index 2).
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('ws-3')));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabRowKey('w3-1')), findsOneWidget);

      // Remove `ws-1` live so only 2 workspaces remain; `ws-3` moves to index 1.
      session.setTabs(
        threeWorkspaceTabs.where((t) => t.workspace != 'ws-1').toList(),
      );
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalTabWorkspaceBarKey), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('w3-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('w2-1')), findsNothing);
    },
  );
}
