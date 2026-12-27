import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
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

List<TerminalTab> _manySessionTabs({String activeId = 'm-1'}) => [
  TerminalTab(
    id: 'm-1',
    title: 'Design anchor tags',
    app: 'claude',
    workspace: 'sess-main',
    workspaceLabel: 'main',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    active: activeId == 'm-1',
    status: const AgentStatus(state: AgentState.working, msg: 'Drafting spec'),
  ),
  TerminalTab(
    id: 'm-2',
    title: 'zsh',
    workspace: 'sess-main',
    workspaceLabel: 'main',
    cwd: '~/Projects/web',
    cwdLabel: 'web',
    active: activeId == 'm-2',
  ),
  TerminalTab(
    id: 'm-3',
    title: 'logs',
    workspace: 'sess-main',
    workspaceLabel: 'main',
    cwd: '~/Projects/web',
    cwdLabel: 'web',
    active: activeId == 'm-3',
  ),
  TerminalTab(
    id: 'f-1',
    title: 'T-041-worker',
    app: 'antigravity',
    workspace: 'sess-fct',
    workspaceLabel: 'fct-jobs',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    active: activeId == 'f-1',
    status: const AgentStatus(state: AgentState.working, msg: 'Editing sheet'),
  ),
  TerminalTab(
    id: 'f-2',
    title: 'T-038-reviewer',
    app: 'codex',
    workspace: 'sess-fct',
    workspaceLabel: 'fct-jobs',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    active: activeId == 'f-2',
  ),
  TerminalTab(
    id: 'f-3',
    title: 'T-039-qa',
    app: 'claude',
    workspace: 'sess-fct',
    workspaceLabel: 'fct-jobs',
    cwd: '~/Projects/docs',
    cwdLabel: 'docs',
    active: activeId == 'f-3',
  ),
  TerminalTab(
    id: 'i-1',
    title: 'terraform plan',
    app: 'codex',
    workspace: 'sess-infra',
    workspaceLabel: 'infra',
    cwd: '~/Projects/infra',
    cwdLabel: 'infra',
    active: activeId == 'i-1',
  ),
  TerminalTab(
    id: 'i-2',
    title: 'caddy logs',
    workspace: 'sess-infra',
    workspaceLabel: 'infra',
    cwd: '~/Projects/infra',
    cwdLabel: 'infra',
    active: activeId == 'i-2',
  ),
  TerminalTab(
    id: 'i-3',
    title: 'dns check',
    workspace: 'sess-infra',
    workspaceLabel: 'infra',
    cwd: '~/Projects/infra',
    cwdLabel: 'infra',
    active: activeId == 'i-3',
  ),
  TerminalTab(
    id: 'c-1',
    title: 'release-gate',
    app: 'claude',
    workspace: 'sess-ci',
    workspaceLabel: 'ci-jobs',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    active: activeId == 'c-1',
    status: const AgentStatus(
      state: AgentState.blocked,
      kind: AgentBlockedKind.permission,
      msg: 'Approve deploy?',
    ),
  ),
  TerminalTab(
    id: 'c-2',
    title: 'lint-matrix',
    app: 'codex',
    workspace: 'sess-ci',
    workspaceLabel: 'ci-jobs',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    active: activeId == 'c-2',
  ),
  TerminalTab(
    id: 'c-3',
    title: 'e2e-runner',
    workspace: 'sess-ci',
    workspaceLabel: 'ci-jobs',
    cwd: '~/Projects/api',
    cwdLabel: 'api',
    active: activeId == 'c-3',
  ),
  TerminalTab(
    id: 'd-1',
    title: 'release-notes',
    app: 'claude',
    workspace: 'sess-docs',
    workspaceLabel: 'docs',
    cwd: '~/Projects/docs',
    cwdLabel: 'docs',
    active: activeId == 'd-1',
  ),
  TerminalTab(
    id: 'd-2',
    title: 'site-preview',
    workspace: 'sess-docs',
    workspaceLabel: 'docs',
    cwd: '~/Projects/docs',
    cwdLabel: 'docs',
    active: activeId == 'd-2',
  ),
];

const _flatMultiWorkspaceTabs = <TerminalTab>[
  TerminalTab(
    id: 'h-1',
    title: 'agents',
    workspace: 'ws-web',
    workspaceLabel: 'web',
    active: true,
  ),
  TerminalTab(
    id: 'h-2',
    title: 'deploy',
    workspace: 'ws-ops',
    workspaceLabel: 'ops',
  ),
];

class _WorkspaceTabsController extends TerminalSessionController {
  _WorkspaceTabsController(this._tabsValue, {String? cwd = '/home/dev/Projects/api'})
    : _cwdValue = cwd,
      super(
        host: buildHost('workstation-a'),
        repository: FakeTerminalRepository.noNetwork(),
      );

  List<TerminalTab> _tabsValue;
  final String? _cwdValue;
  final List<
    ({String? cwd, String? harness, String? prompt, String? workspace})
  >
  newTabCalls = [];

  @override
  bool get isConnected => true;

  @override
  String get muxer => 'rex';

  @override
  String? get cwd => _cwdValue;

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

  String selectedWorkspaceId(WidgetTester tester) {
    final bar = tester.widget<TerminalTabWorkspaceBar>(
      find.byType(TerminalTabWorkspaceBar),
    );
    return bar.selectedWorkspaceId;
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

  testWidgets('single session and legacy path fallback hide anchor tag bar', (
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
    'multi-session renders unified list with pill anchor tags, 0px height delta, disambiguated folder +, and [N] scoping',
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

      // Zero extra row: anchor tag bar replaces the `5 tabs · rex` title row.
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

      // All workspaces render together in one unified list.
      expect(find.byKey(terminalTabWorkspaceSectionKey('sess-main')), findsOneWidget);
      expect(find.byKey(terminalTabWorkspaceSectionKey('sess-ci')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-1')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-3')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-4')), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-5')), findsOneWidget);

      // Both workspaces have `~/Projects/api` with distinct, collision-free `+` keys.
      expect(
        find.byKey(
          terminalTabSelectorGroupNewTabKey(
            '~/Projects/api',
            workspaceId: 'sess-main',
          ),
        ),
        findsOneWidget,
      );
      expect(
        find.byKey(
          terminalTabSelectorGroupNewTabKey(
            '~/Projects/api',
            workspaceId: 'sess-ci',
          ),
        ),
        findsOneWidget,
      );

      // Tapping any workspace tag causes 0 px change in sheet height.
      final initialHeight =
          tester.getSize(find.byKey(terminalTabSelectorKey)).height;
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-ci')));
      await tester.pumpAndSettle();
      expect(selectedWorkspaceId(tester), 'sess-ci');
      expect(
        tester.getSize(find.byKey(terminalTabSelectorKey)).height,
        initialHeight,
      );

      // Tap back to `main` — still 0 px height change, and tap `ci-jobs` folder `+`
      // directly while `main` is highlighted to confirm it targets `sess-ci`.
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-main')));
      await tester.pumpAndSettle();
      expect(selectedWorkspaceId(tester), 'sess-main');
      expect(
        tester.getSize(find.byKey(terminalTabSelectorKey)).height,
        initialHeight,
      );

      final ciApiPlus = find.byKey(
        terminalTabSelectorGroupNewTabKey(
          '~/Projects/api',
          workspaceId: 'sess-ci',
        ),
      );
      await tester.ensureVisible(ciApiPlus);
      await tester.tap(ciApiPlus);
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
    'flat multi-workspace places + on workspace section header and routes workspace with null cwd',
    (tester) async {
      final session = _WorkspaceTabsController(_flatMultiWorkspaceTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final opsPlus = find.byKey(
        terminalTabSelectorGroupNewTabKey('', workspaceId: 'ws-ops'),
      );
      expect(opsPlus, findsOneWidget);
      await tester.tap(opsPlus);
      await tester.pumpAndSettle();

      expect(find.byKey(terminalNewTabWorkspaceBadgeKey), findsOneWidget);
      expect(find.text('ops'), findsOneWidget);

      await tester.tap(find.byKey(terminalNewTabSubmitKey));
      await tester.pumpAndSettle();

      expect(session.newTabCalls, hasLength(1));
      expect(session.newTabCalls.single.workspace, 'ws-ops');
      expect(session.newTabCalls.single.cwd, isNull);
    },
  );

  testWidgets(
    'tall multi-workspace list jumps on tag tap with 0px height delta and updates via scroll-spy',
    (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(390, 844);
      addTearDown(tester.view.reset);

      final session = _WorkspaceTabsController(_manySessionTabs());
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final sheetFinder = find.byKey(terminalTabSelectorKey);
      final sheetRect = tester.getRect(sheetFinder);
      final initialHeight = sheetRect.height;
      expect(selectedWorkspaceId(tester), 'sess-main');

      // `ci-jobs` starts below the fold of the 78% viewport.
      final ciSectionFinder = find.byKey(terminalTabWorkspaceSectionKey('sess-ci'));
      expect(tester.getTopLeft(ciSectionFinder).dy, greaterThan(sheetRect.bottom));

      // Tap `ci-jobs` anchor tag: smoothly scrolls section into view, 0px height change.
      final ciTag = find.byKey(terminalTabWorkspaceTabKey('sess-ci'));
      await tester.ensureVisible(ciTag);
      await tester.tap(ciTag);
      await tester.pumpAndSettle();

      expect(selectedWorkspaceId(tester), 'sess-ci');
      expect(tester.getSize(sheetFinder).height, initialHeight);
      final ciSectionTopAfter = tester.getTopLeft(ciSectionFinder).dy;
      expect(ciSectionTopAfter, greaterThanOrEqualTo(sheetRect.top));
      expect(ciSectionTopAfter, lessThan(sheetRect.bottom - 120));

      // Tap `main` tag: scrolls back to the top, 0px height change.
      final mainTag = find.byKey(terminalTabWorkspaceTabKey('sess-main'));
      await tester.ensureVisible(mainTag);
      await tester.tap(mainTag);
      await tester.pumpAndSettle();

      expect(selectedWorkspaceId(tester), 'sess-main');
      expect(tester.getSize(sheetFinder).height, initialHeight);

      // Manual drag down updates the highlighted workspace tag via scroll-spy.
      final verticalScroll = find.descendant(
        of: sheetFinder,
        matching: find.byWidgetPredicate(
          (w) =>
              w is SingleChildScrollView &&
              w.scrollDirection == Axis.vertical,
        ),
      );
      await tester.drag(verticalScroll, const Offset(0, -420));
      await tester.pumpAndSettle();
      expect(selectedWorkspaceId(tester), isNot('sess-main'));

      // Drag all the way to the bottom: highlights the last workspace (`sess-docs`).
      await tester.drag(verticalScroll, const Offset(0, -1200));
      await tester.pumpAndSettle();
      expect(selectedWorkspaceId(tester), 'sess-docs');
    },
  );

  testWidgets(
    'initial open aligns to active workspace when active tab is below the fold',
    (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(390, 844);
      addTearDown(tester.view.reset);

      final session = _WorkspaceTabsController(_manySessionTabs(activeId: 'c-2'));
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final sheetRect = tester.getRect(find.byKey(terminalTabSelectorKey));
      final ciSectionTop = tester
          .getTopLeft(find.byKey(terminalTabWorkspaceSectionKey('sess-ci')))
          .dy;
      expect(selectedWorkspaceId(tester), 'sess-ci');
      expect(ciSectionTop, greaterThanOrEqualTo(sheetRect.top));
      expect(ciSectionTop, lessThan(sheetRect.bottom - 120));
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

      // Both `main` and `ci-jobs` have an `api` folder header, and rows inside
      // `~/Projects/api` must not repeat `~/P/api` in their subtitle.
      final sheet = find.byKey(terminalTabSelectorKey);
      expect(
        find.descendant(of: sheet, matching: find.text('api')),
        findsNWidgets(2),
      );
      expect(
        find.descendant(of: sheet, matching: find.textContaining('~/P/api')),
        findsNothing,
      );
      expect(
        find.descendant(of: sheet, matching: find.text('Drafting UI mock')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'workspace section headers fuse label and inline divider cleanly including flat workspaces',
    (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(390, 844);
      addTearDown(tester.view.reset);

      final tabs = <TerminalTab>[
        const TerminalTab(
          id: 'l-1',
          title: 'agents',
          workspace: 'ws-long',
          workspaceLabel: 'very-long-workspace-session-name-that-truncates',
          active: true,
        ),
        const TerminalTab(
          id: 'l-2',
          title: 'deploy',
          workspace: 'ws-scratch',
          workspaceLabel: 'scratch',
        ),
      ];
      final session = _WorkspaceTabsController(tabs, cwd: null);
      addTearDown(session.dispose);

      await tester.pumpWidget(buildHost(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      for (final wsId in ['ws-long', 'ws-scratch']) {
        final section = find.byKey(terminalTabWorkspaceSectionKey(wsId));
        expect(section, findsOneWidget);
        // Each section header fuses an inline hairline Divider inside the row.
        expect(
          find.descendant(of: section, matching: find.byType(Divider)),
          findsOneWidget,
        );
        // Flat workspace renders its inline `+` inside the same fused row.
        expect(
          find.descendant(
            of: section,
            matching: find.byKey(
              terminalTabSelectorGroupNewTabKey('', workspaceId: wsId),
            ),
          ),
          findsOneWidget,
        );
      }
      // Inside the scrollable multi-workspace list, the only Dividers are the
      // fused inline dividers inside the two workspace section headers (no
      // separate standalone inter-section Divider).
      final listScroll = find.descendant(
        of: find.byKey(terminalTabSelectorKey),
        matching: find.byWidgetPredicate(
          (w) =>
              w is SingleChildScrollView &&
              w.scrollDirection == Axis.vertical,
        ),
      );
      expect(
        find.descendant(of: listScroll, matching: find.byType(Divider)),
        findsNWidgets(2),
      );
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

      // Focus background `ci-jobs` workspace tag.
      await tester.tap(find.byKey(terminalTabWorkspaceTabKey('sess-ci')));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabRowKey('b-4')), findsOneWidget);

      // Simulate both `ci-jobs` tabs closing live so only `main` remains.
      session.setTabs(
        _multiSessionTabs.where((t) => t.workspace == 'sess-main').toList(),
      );
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalTabWorkspaceBarKey), findsNothing);
      expect(find.text('3 tabs · rex'), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('b-1')), findsOneWidget);
    },
  );
}
