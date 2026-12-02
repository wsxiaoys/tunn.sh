import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  Widget header(_TabsController session, {VoidCallback? onOpenTabs}) =>
      MaterialApp(
        home: Scaffold(
          body: ListenableBuilder(
            listenable: session,
            builder: (context, _) => TerminalHeader(
              session: session,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              onBack: () {},
              onOpenFiles: () {},
              onOpenTabs:
                  onOpenTabs ??
                  () => showTerminalTabSelector(
                    context: context,
                    session: session,
                    palette: AppPalette.catppuccin,
                    brightness: Brightness.dark,
                  ),
            ),
          ),
        ),
      );

  group('[N] tab button', () {
    testWidgets('shows the tab count when the muxer reports tabs', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'tmux', tabs: _tmuxTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(header(session));

      final button = find.byKey(terminalTabCountButtonKey);
      expect(button, findsOneWidget);
      expect(
        find.descendant(of: button, matching: find.text('3')),
        findsOneWidget,
      );
      // It sits in the header's 40px action row, beside Files: no extra row.
      final files = tester.getRect(find.byTooltip('Files'));
      expect((tester.getCenter(button).dy - files.center.dy).abs(), 0);
    });

    testWidgets('is hidden on a plain shell and on a muxer with no tabs', (
      tester,
    ) async {
      final plain = _TabsController(muxer: '', tabs: _tmuxTabs);
      addTearDown(plain.dispose);
      await tester.pumpWidget(header(plain));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);

      final empty = _TabsController(muxer: 'zellij', tabs: const []);
      addTearDown(empty.dispose);
      await tester.pumpWidget(header(empty));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);
    });

    testWidgets('the header is no taller with tabs than without', (
      tester,
    ) async {
      final plain = _TabsController(muxer: '', tabs: const []);
      addTearDown(plain.dispose);
      await tester.pumpWidget(header(plain));
      final plainHeight = tester.getSize(find.byType(TerminalHeader)).height;

      final tabbed = _TabsController(muxer: 'tmux', tabs: _tmuxTabs);
      addTearDown(tabbed.dispose);
      await tester.pumpWidget(header(tabbed));
      expect(tester.getSize(find.byType(TerminalHeader)).height, plainHeight);
    });
  });

  group('Tab selector sheet', () {
    testWidgets('a flat list highlights the active tab; tap selects + closes', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'tmux', tabs: _tmuxTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final sheet = find.byKey(terminalTabSelectorKey);
      expect(sheet, findsOneWidget);
      expect(find.text('3 tabs · tmux'), findsOneWidget);
      for (final title in const ['vim', 'zsh', 'logs']) {
        expect(
          find.descendant(of: sheet, matching: find.text(title)),
          findsOneWidget,
        );
      }
      // No workspace headers in a flat list.
      expect(find.text('Other'), findsNothing);
      // The active tab is marked.
      expect(
        find.descendant(
          of: find.byKey(terminalTabRowKey('@2')),
          matching: find.byIcon(Icons.radio_button_checked_rounded),
        ),
        findsOneWidget,
      );

      await tester.tap(find.byKey(terminalTabRowKey('@3')));
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.select, '@3', null)]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('herdr tabs group under workspace headers', (tester) async {
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session));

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

    testWidgets('New tab passes the active tab\'s herdr workspace', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.newTab, null, 'infra')]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('the close button closes a tab and the sheet stays open', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'tmux', tabs: _tmuxTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabCloseKey('@1')));
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.close, '@1', null)]);
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('@1')), findsNothing);
      expect(find.text('2 tabs · tmux'), findsOneWidget);
    });

    testWidgets('swiping a tab away closes it', (tester) async {
      final session = _TabsController(muxer: 'tmux', tabs: _tmuxTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.drag(
        find.byKey(terminalTabRowKey('@3')),
        const Offset(-500, 0),
      );
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.close, '@3', null)]);
    });
  });

  group('header swipe', () {
    testWidgets('swipes left / right to the next / previous tab', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'tmux', tabs: _tmuxTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session, onOpenTabs: () {}));

      await tester.fling(
        find.byType(TerminalHeader),
        const Offset(-200, 0),
        1000,
      );
      await tester.pumpAndSettle();
      expect(session.calls.last, (TerminalTabAction.select, '@3', null));

      await tester.fling(
        find.byType(TerminalHeader),
        const Offset(200, 0),
        1000,
      );
      await tester.pumpAndSettle();
      expect(session.calls.last, (TerminalTabAction.select, '@2', null));
    });

    testWidgets('does nothing with a single tab', (tester) async {
      final session = _TabsController(
        muxer: 'tmux',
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

  group('agent status', () {
    testWidgets('[N] shows a corner dot only for a blocked background tab', (
      tester,
    ) async {
      final quiet = _TabsController(muxer: 'herdr', tabs: _quietTabs);
      addTearDown(quiet.dispose);
      await tester.pumpWidget(header(quiet));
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
      await tester.pumpWidget(header(activeBlocked));
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);

      final alert = _TabsController(muxer: 'herdr', tabs: _agentTabs);
      addTearDown(alert.dispose);
      await tester.pumpWidget(header(alert));
      final dot = find.byKey(terminalTabAlertDotKey);
      expect(dot, findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(terminalTabCountButtonKey),
          matching: dot,
        ),
        findsOneWidget,
      );
      // The dot sits at the badge's top-right corner, inside the 40px button.
      final button = tester.getRect(find.byKey(terminalTabCountButtonKey));
      final dotRect = tester.getRect(dot);
      expect(dotRect.center.dx, greaterThan(button.center.dx));
      expect(dotRect.center.dy, lessThan(button.center.dy));
      expect(button.contains(dotRect.center), isTrue);
      expect(button.size, const Size(40, 40));
    });

    testWidgets('sheet rows: state dots, msg / kind subtitles, quiet idle', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'herdr', tabs: _agentTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      Color dotColor(String id) {
        final dot = tester.widget<AgentStatusDot>(
          find.byKey(terminalTabStatusDotKey(id)),
        );
        return dot.color;
      }

      const palette = AppPalette.catppuccin;
      const b = Brightness.dark;
      expect(dotColor('w'), agentStatusColor(AgentState.working, palette, b));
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

    testWidgets('tmux tabs without status render exactly as before', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'tmux', tabs: _tmuxTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session));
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
    });
  });

  test('groupTerminalTabs keeps first-seen workspace order', () {
    final groups = groupTerminalTabs(_herdrTabs);
    expect(groups.map((group) => group.workspace), ['webapp', 'infra']);
    expect(groups.first.tabs.map((tab) => tab.id), ['1', '2']);
    expect(groupTerminalTabs(const []).single.tabs, isEmpty);
  });
}

const _tmuxTabs = [
  TerminalTab(id: '@1', title: 'vim'),
  TerminalTab(id: '@2', title: 'zsh', active: true),
  TerminalTab(id: '@3', title: 'logs'),
];

const _herdrTabs = [
  TerminalTab(id: '1', title: 'agents', workspace: 'webapp'),
  TerminalTab(id: '3', title: 'deploy', workspace: 'infra', active: true),
  TerminalTab(id: '2', title: 'shell', workspace: 'webapp'),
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
  _TabsController({required String muxer, required List<TerminalTab> tabs})
    : _muxerValue = muxer,
      _tabsValue = tabs,
      super(host: buildHost('tabs'), repository: NoNetworkTerminalRepository());

  final String _muxerValue;
  List<TerminalTab> _tabsValue;
  final List<(TerminalTabAction, String?, String?)> calls = [];

  @override
  bool get isConnected => true;

  @override
  String get muxer => _muxerValue;

  @override
  List<TerminalTab> get tabs => _tabsValue;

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

  @override
  Future<bool> selectTab(String id) async {
    calls.add((TerminalTabAction.select, id, null));
    _tabsValue = [
      for (final tab in _tabsValue) tab.copyWith(active: tab.id == id),
    ];
    notifyListeners();
    return true;
  }

  @override
  Future<bool> newTab({String? workspace}) async {
    calls.add((TerminalTabAction.newTab, null, workspace));
    return true;
  }

  @override
  Future<bool> closeTab(String id) async {
    calls.add((TerminalTabAction.close, id, null));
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
