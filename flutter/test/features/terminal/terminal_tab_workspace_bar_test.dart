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
}
