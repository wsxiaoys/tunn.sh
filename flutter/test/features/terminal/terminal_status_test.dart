import 'dart:async';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  group('TerminalSessionController status polling', () {
    test('polls cwd and resolves the git branch', () async {
      final session = _FakeAuxSession()..cwdValue = '/home/u/project';
      session.execResults[gitCmd('/home/u/project', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'main\n', stderr: '', exitCode: 0);
      final controller = _controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await _settle();

      expect(controller.cwd, '/home/u/project');
      expect(controller.gitBranch, 'main');
      expect(controller.status, TerminalConnectionStatus.connected);
    });

    test('resolves a detached HEAD to its short commit', () async {
      final session = _FakeAuxSession()..cwdValue = '/repo';
      session.execResults[gitCmd('/repo', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'HEAD\n', stderr: '', exitCode: 0);
      session.execResults[gitCmd('/repo', 'rev-parse --short HEAD')] =
          const ExecOutput(stdout: 'abc1234\n', stderr: '', exitCode: 0);
      final controller = _controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await _settle();

      expect(controller.gitBranch, 'abc1234');
    });

    test('clears the branch silently when git fails', () async {
      final session = _FakeAuxSession()..cwdValue = '/tmp';
      session.execResults[gitCmd('/tmp', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(
            stdout: '',
            stderr: 'fatal: not a git repository',
            exitCode: 128,
          );
      final controller = _controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await _settle();

      expect(controller.cwd, '/tmp');
      expect(controller.gitBranch, isNull);
    });

    test('polls node stats', () async {
      final session = _FakeAuxSession()
        ..statsValue = const NodeStats(cpu: 20, mem: 55, disk: 70);
      final controller = _controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await _settle();

      expect(controller.nodeStats, const NodeStats(cpu: 20, mem: 55, disk: 70));
      expect(session.stateCalls, greaterThanOrEqualTo(1));
    });

    test('polls stats again on the interval', () async {
      final session = _FakeAuxSession()
        ..statsValue = const NodeStats(cpu: 5, mem: 5, disk: 5);
      final controller = _controllerFor(
        session,
        statePollInterval: const Duration(milliseconds: 25),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(const Duration(milliseconds: 120));

      expect(session.stateCalls, greaterThanOrEqualTo(2));
    });

    test('refetches stats once after connect when cpu is unknown', () async {
      final session = _FakeAuxSession()
        ..statsValue = const NodeStats(cpu: -1, mem: 30, disk: 40);
      final controller = _controllerFor(
        session,
        statePollInterval: const Duration(seconds: 30),
        cpuWarmupDelay: const Duration(milliseconds: 30),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(const Duration(milliseconds: 90));

      expect(session.stateCalls, greaterThanOrEqualTo(2));
    });

    test('clears status and stops polling on disconnect', () async {
      final session = _FakeAuxSession()
        ..cwdValue = '/home/u'
        ..statsValue = const NodeStats(cpu: 10, mem: 20, disk: 30);
      final controller = _controllerFor(
        session,
        statePollInterval: const Duration(milliseconds: 20),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await _settle();
      expect(controller.cwd, '/home/u');

      await controller.disconnect();
      expect(controller.cwd, isNull);
      expect(controller.gitBranch, isNull);
      expect(controller.nodeStats, isNull);

      final stateCalls = session.stateCalls;
      await Future<void>.delayed(const Duration(milliseconds: 80));
      expect(session.stateCalls, stateCalls);
    });

    test('a session without aux capabilities polls nothing', () async {
      final controller = TerminalSessionController(
        host: buildHost('plain'),
        repository: ImmediateTerminalRepository(TrackableTerminalSession()),
        statePollInterval: const Duration(milliseconds: 20),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await Future<void>.delayed(const Duration(milliseconds: 60));

      expect(controller.cwd, isNull);
      expect(controller.nodeStats, isNull);
    });

    test('exposes the muxer and its tabs from the state poll', () async {
      final session = _FakeAuxSession()
        ..muxer = 'zellij'
        ..tabs = const [
          TerminalTab(id: '@1', title: 'vim', active: true),
          TerminalTab(id: '@2', title: 'zsh'),
        ];
      final controller = _controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await _settle();

      expect(controller.muxer, 'zellij');
      expect(controller.hasTabs, isTrue);
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@2']);
      expect(controller.activeTab?.id, '@1');
    });

    test('a plain shell has no tabs', () async {
      final session = _FakeAuxSession()..cwdValue = '/home/u';
      final controller = _controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await _settle();

      expect(controller.muxer, isEmpty);
      expect(controller.hasTabs, isFalse);
    });

    test('exposes a plain shell\'s agent status from the state poll', () async {
      const blocked = AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.question,
      );
      final session = _FakeAuxSession()
        ..cwdValue = '/home/u'
        ..agentStatus = blocked;
      final controller = _controllerFor(
        session,
        statePollInterval: const Duration(milliseconds: 30),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await _settle();
      expect(controller.agentStatus, blocked);
      expect(controller.hasBackgroundBlockedTab, isFalse);

      var notified = 0;
      controller.addListener(() => notified++);
      session.agentStatus = const AgentStatus(state: AgentState.done);
      await Future<void>.delayed(const Duration(milliseconds: 80));
      expect(controller.agentStatus, const AgentStatus(state: AgentState.done));
      expect(notified, greaterThan(0));

      await controller.disconnect();
      expect(controller.agentStatus, isNull);
    });

    test('hasBackgroundBlockedTab ignores the active tab', () async {
      const blocked = AgentStatus(state: AgentState.blocked);
      final session = _FakeAuxSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(id: '1', title: 'a', active: true, status: blocked),
          TerminalTab(
            id: '2',
            title: 'b',
            status: AgentStatus(state: AgentState.working),
          ),
        ];
      final controller = _controllerFor(
        session,
        statePollInterval: const Duration(seconds: 30),
      );
      addTearDown(controller.dispose);
      await controller.connect();
      await _settle();

      expect(controller.hasBackgroundBlockedTab, isFalse);
      // Focusing the other tab leaves the blocked one in the background.
      expect(await controller.selectTab('2'), isTrue);
      expect(controller.tabs.first.status, blocked);
      expect(controller.hasBackgroundBlockedTab, isTrue);
    });

    test('selectTab / newTab / closeTab apply the returned state', () async {
      final session = _FakeAuxSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(id: '1', title: 'agents', workspace: 'web', active: true),
          TerminalTab(id: '2', title: 'logs', workspace: 'web'),
        ];
      final controller = _controllerFor(
        session,
        statePollInterval: const Duration(seconds: 30),
      );
      addTearDown(controller.dispose);
      await controller.connect();
      await _settle();

      expect(await controller.selectTab('2'), isTrue);
      expect(controller.activeTab?.id, '2');

      expect(await controller.newTab(workspace: 'web'), isTrue);
      expect(
        session.tabCalls.last,
        (TerminalTabAction.newTab, null, 'web', null),
      );
      expect(controller.tabs.length, 3);
      expect(controller.activeTab?.id, '3');

      // A harness rides the same request; the node starts it in the new tab.
      expect(await controller.newTab(harness: 'claude'), isTrue);
      expect(
        session.tabCalls.last,
        (TerminalTabAction.newTab, null, null, 'claude'),
      );
      expect(controller.tabs.last.harness, 'claude');

      expect(await controller.closeTab('1'), isTrue);
      expect(controller.tabs.map((tab) => tab.id), ['2', '3', '4']);
    });

    test('selectAdjacentTab moves one step and stops at the ends', () async {
      final session = _FakeAuxSession()
        ..muxer = 'zellij'
        ..tabs = const [
          TerminalTab(id: '0', title: 'a', active: true),
          TerminalTab(id: '1', title: 'b'),
        ];
      final controller = _controllerFor(
        session,
        statePollInterval: const Duration(seconds: 30),
      );
      addTearDown(controller.dispose);
      await controller.connect();
      await _settle();

      expect(await controller.selectAdjacentTab(-1), isFalse);
      expect(await controller.selectAdjacentTab(1), isTrue);
      expect(controller.activeTab?.id, '1');
      expect(await controller.selectAdjacentTab(1), isFalse);
      expect(session.tabCalls, [(TerminalTabAction.select, '1', null, null)]);
    });

    test('a refused select snaps the optimistic highlight back', () async {
      final session = _FakeAuxSession()
        ..muxer = 'zellij'
        ..refuseTabs = true
        ..tabs = const [
          TerminalTab(id: '@1', title: 'a', active: true),
          TerminalTab(id: '@2', title: 'b'),
        ];
      final controller = _controllerFor(
        session,
        statePollInterval: const Duration(seconds: 30),
      );
      addTearDown(controller.dispose);
      await controller.connect();
      await _settle();

      expect(await controller.selectTab('@2'), isFalse);
      await _settle();
      expect(controller.activeTab?.id, '@1');
    });

    test('exec and openSftp throw when not connected', () {
      final controller = TerminalSessionController(
        host: buildHost('offline'),
        repository: NoNetworkTerminalRepository(),
      );
      addTearDown(controller.dispose);

      expect(() => controller.exec('ls'), throwsA(isA<AppFailure>()));
      expect(controller.openSftp, throwsA(isA<AppFailure>()));
    });
  });

  group('TerminalMetaRow', () {
    // The meta row now lives inside the header, sharing its single bottom
    // hairline (web's `termbar` + `termmeta`); pump the header and target the
    // row.
    Widget wrap(TerminalSessionController session) => MaterialApp(
      home: Scaffold(
        body: TerminalHeader(
          session: session,
          palette: AppPalette.catppuccin,
          brightness: Brightness.dark,
          onBack: () {},
        ),
      ),
    );

    testWidgets('reserves the meta row and shows the stat labels while not '
        'connected', (tester) async {
      final controller = _StubStatusController(connected: false);
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      // The slot is reserved (18px) and shows the stat labels with unknown
      // values, not live numbers and not a skeleton.
      expect(tester.getSize(find.byType(TerminalMetaRow)).height, 18);
      expect(find.textContaining('cpu —', findRichText: true), findsOneWidget);
      expect(find.textContaining('mem —', findRichText: true), findsOneWidget);
      expect(find.textContaining('disk —', findRichText: true), findsOneWidget);
      // Nothing on the left: the cwd and branch are unknown while connecting.
      expect(find.byIcon(Icons.folder_outlined), findsNothing);
      expect(find.byIcon(Icons.call_split_rounded), findsNothing);
      // No skeleton of any kind exists in the tree.
      expect(
        find.byWidgetPredicate(
          (widget) => widget.runtimeType.toString().contains('Skeleton'),
        ),
        findsNothing,
      );
    });

    testWidgets('stays compact: a 40px primary row plus an 18px meta row', (
      tester,
    ) async {
      // Web parity, tightened for the operator: 40px primary + 18px meta (13px
      // content + 5px resting space) + the 1px hairline. The old 8px container
      // padding must not creep back up. The meta slot is reserved in EVERY
      // state, so the header height must not move on connect.
      final disconnected = _StubStatusController(connected: false);
      addTearDown(disconnected.dispose);
      await tester.pumpWidget(wrap(disconnected));
      final disconnectedHeight = tester
          .getSize(find.byType(TerminalHeader))
          .height;
      expect(disconnectedHeight, 59);

      final connected = _StubStatusController();
      addTearDown(connected.dispose);
      await tester.pumpWidget(wrap(connected));
      final connectedHeight = tester.getSize(find.byType(TerminalHeader)).height;
      expect(connectedHeight, 59);

      // The regression guard for the connecting -> connected jump: identical.
      expect(disconnectedHeight, connectedHeight);
      // The connecting labels are replaced by the live row on connect; no
      // skeleton exists in either state.
      expect(
        find.byWidgetPredicate(
          (widget) => widget.runtimeType.toString().contains('Skeleton'),
        ),
        findsNothing,
      );
    });

    testWidgets('shows stat placeholders once connected before samples arrive', (
      tester,
    ) async {
      final controller = _StubStatusController();
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      expect(tester.getSize(find.byType(TerminalMetaRow)).height, 18);
      expect(find.byIcon(Icons.folder_outlined), findsNothing);
      expect(find.byIcon(Icons.call_split_rounded), findsNothing);
      expect(find.textContaining('cpu —', findRichText: true), findsOneWidget);
      expect(find.textContaining('mem —', findRichText: true), findsOneWidget);
      expect(find.textContaining('disk —', findRichText: true), findsOneWidget);
    });

    testWidgets('shows the cwd basename, branch and metrics', (tester) async {
      final controller = _StubStatusController(
        cwdValue: '/home/user/project',
        branchValue: 'main',
        statsValue: const NodeStats(cpu: 23, mem: 61, disk: 44),
      );
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      expect(find.text('project'), findsOneWidget);
      expect(find.text('main'), findsOneWidget);
      expect(find.textContaining('cpu 23%', findRichText: true), findsOneWidget);
      expect(find.textContaining('mem 61%', findRichText: true), findsOneWidget);
      expect(find.textContaining('disk 44%', findRichText: true), findsOneWidget);
    });

    testWidgets('shows placeholders for metrics the node did not report', (
      tester,
    ) async {
      final controller = _StubStatusController(
        statsValue: const NodeStats(cpu: 10, mem: -1, disk: -1),
      );
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      expect(find.textContaining('cpu 10%', findRichText: true), findsOneWidget);
      expect(find.textContaining('mem —', findRichText: true), findsOneWidget);
      expect(find.textContaining('disk —', findRichText: true), findsOneWidget);
    });

    testWidgets('tapping the folder copies the full path', (tester) async {
      final calls = <MethodCall>[];
      tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform,
        (call) async {
          if (call.method == 'Clipboard.setData') {
            calls.add(call);
          }
          return null;
        },
      );
      addTearDown(
        () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          SystemChannels.platform,
          null,
        ),
      );

      final controller = _StubStatusController(cwdValue: '/home/user/project');
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      await tester.tap(find.byIcon(Icons.folder_outlined));
      await tester.pump();

      expect(calls, hasLength(1));
      final args = calls.single.arguments as Map<Object?, Object?>;
      expect(args['text'], '/home/user/project');
      expect(find.text('Copied path'), findsOneWidget);
    });

    testWidgets('renders without overflow at a narrow phone width', (
      tester,
    ) async {
      tester.view.physicalSize = const Size(320 * 3, 700 * 3);
      tester.view.devicePixelRatio = 3.0;
      addTearDown(tester.view.reset);

      final controller = _StubStatusController(
        cwdValue: '/Users/someone/very/long/path/to/a/deeply/nested/project',
        branchValue: 'feature/very-long-branch-name',
        statsValue: const NodeStats(cpu: 99, mem: 88, disk: 77),
      );
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      expect(tester.takeException(), isNull);
      expect(find.byIcon(Icons.folder_outlined), findsOneWidget);
      expect(find.byIcon(Icons.call_split_rounded), findsOneWidget);
      expect(find.textContaining('cpu 99%', findRichText: true), findsOneWidget);
    });

    testWidgets('a plain shell shows its agent status inline, no new row', (
      tester,
    ) async {
      final controller = _StubStatusController(
        cwdValue: '/home/user/project',
        agentStatusValue: const AgentStatus(
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
          msg: 'Allow git push?',
        ),
      );
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      final item = find.byKey(terminalAgentStatusKey);
      expect(item, findsOneWidget);
      expect(
        find.descendant(of: item, matching: find.text('Allow git push?')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: item, matching: find.byType(AgentStatusDot)),
        findsOneWidget,
      );
      expect(find.text('project'), findsOneWidget);
      expect(tester.getSize(find.byType(TerminalMetaRow)).height, 18);
      expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
    });

    testWidgets('a blocked plain shell without msg falls back to its kind', (
      tester,
    ) async {
      final controller = _StubStatusController(
        agentStatusValue: const AgentStatus(
          state: AgentState.blocked,
          kind: AgentBlockedKind.auth,
        ),
      );
      addTearDown(controller.dispose);
      await tester.pumpWidget(wrap(controller));
      expect(find.text('Needs sign-in'), findsOneWidget);
    });

    testWidgets('a working plain shell without msg is labelled Working', (
      tester,
    ) async {
      final controller = _StubStatusController(
        agentStatusValue: const AgentStatus(state: AgentState.working),
      );
      addTearDown(controller.dispose);
      await tester.pumpWidget(wrap(controller));
      expect(
        find.descendant(
          of: find.byKey(terminalAgentStatusKey),
          matching: find.text('Working'),
        ),
        findsOneWidget,
      );
    });

    testWidgets('an idle or absent status draws nothing', (tester) async {
      final idle = _StubStatusController(
        cwdValue: '/home/user/project',
        agentStatusValue: const AgentStatus(state: AgentState.idle, msg: 'zzz'),
      );
      addTearDown(idle.dispose);
      await tester.pumpWidget(wrap(idle));
      expect(find.byKey(terminalAgentStatusKey), findsNothing);
      expect(find.byType(AgentStatusDot), findsNothing);
      expect(find.text('zzz'), findsNothing);

      final none = _StubStatusController(cwdValue: '/home/user/project');
      addTearDown(none.dispose);
      await tester.pumpWidget(wrap(none));
      expect(find.byKey(terminalAgentStatusKey), findsNothing);
    });

    testWidgets('with muxer tabs the meta row leaves status to the tabs', (
      tester,
    ) async {
      final controller = _StubStatusController(
        agentStatusValue: const AgentStatus(state: AgentState.working),
        muxerValue: 'herdr',
        tabsValue: const [TerminalTab(id: '1', title: 'a', active: true)],
      );
      addTearDown(controller.dispose);
      await tester.pumpWidget(wrap(controller));
      expect(find.byKey(terminalAgentStatusKey), findsNothing);
    });

    testWidgets('a long status message ellipsizes at a narrow phone width', (
      tester,
    ) async {
      tester.view.physicalSize = const Size(320 * 3, 700 * 3);
      tester.view.devicePixelRatio = 3.0;
      addTearDown(tester.view.reset);

      final controller = _StubStatusController(
        cwdValue: '/Users/someone/very/long/path/to/a/deeply/nested/project',
        branchValue: 'feature/very-long-branch-name',
        statsValue: const NodeStats(cpu: 99, mem: 88, disk: 77),
        agentStatusValue: const AgentStatus(
          state: AgentState.working,
          msg: 'Refactoring the entire authentication module across services',
        ),
      );
      addTearDown(controller.dispose);
      await tester.pumpWidget(wrap(controller));
      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalAgentStatusKey), findsOneWidget);
      // The branch steps aside for the agent's line; the folder stays.
      expect(find.byIcon(Icons.call_split_rounded), findsNothing);
      expect(find.byIcon(Icons.folder_outlined), findsOneWidget);
    });

    test('statusBarBaseName returns the folder name', () {
      expect(statusBarBaseName('/home/user/project'), 'project');
      expect(statusBarBaseName('/home/user/project/'), 'project');
      expect(statusBarBaseName('/'), '/');
      expect(statusBarBaseName('~'), '~');
    });
  });
}

TerminalSessionController _controllerFor(
  _FakeAuxSession session, {
  Duration statePollInterval = const Duration(seconds: 3),
  Duration cpuWarmupDelay = const Duration(milliseconds: 1200),
}) {
  return TerminalSessionController(
    host: buildHost('status'),
    repository: ImmediateTerminalRepository(session),
    statePollInterval: statePollInterval,
    cpuWarmupDelay: cpuWarmupDelay,
  );
}

Future<void> _settle() =>
    Future<void>.delayed(const Duration(milliseconds: 20));

class _FakeAuxSession implements SshTerminalSession, SshSessionAux {
  String? cwdValue;
  NodeStats? statsValue;
  String muxer = '';
  List<TerminalTab> tabs = const [];
  AgentStatus? agentStatus;

  /// Whether the node refuses every tab action (`{"error":...}`).
  bool refuseTabs = false;
  final List<(TerminalTabAction, String?, String?, String?)> tabCalls = [];
  final Map<String, ExecOutput> execResults = <String, ExecOutput>{};
  final List<String> commands = <String>[];
  int stateCalls = 0;

  TermState get _state => TermState(
    cwd: cwdValue ?? '',
    stats: statsValue,
    muxer: muxer,
    tabs: tabs,
    status: agentStatus,
  );
  final Completer<void> _done = Completer<void>();

  @override
  Stream<List<int>> get stdout => const Stream.empty();

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> close() async {
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  Future<TermState?> fetchState() async {
    stateCalls += 1;
    return _state;
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? harness,
  }) async {
    tabCalls.add((action, id, workspace, harness));
    if (refuseTabs) {
      return null;
    }
    switch (action) {
      case TerminalTabAction.select:
        tabs = [for (final tab in tabs) tab.copyWith(active: tab.id == id)];
      case TerminalTabAction.newTab:
        final next = '${tabs.length + 1}';
        tabs = [
          for (final tab in tabs) tab.copyWith(active: false),
          TerminalTab(
            id: next,
            title: 'new',
            workspace: workspace ?? '',
            active: true,
            harness: harness ?? '',
          ),
        ];
      case TerminalTabAction.close:
        tabs = [
          for (final tab in tabs)
            if (tab.id != id) tab,
        ];
    }
    return _state;
  }

  @override
  Future<ConversationSnapshot?> fetchConversation({
    String? tabId,
    String? cursor,
    String? sessionId,
  }) async => null;

  @override
  Future<ConversationSendResult> sendConversationPrompt(
    String text, {
    String? tabId,
  }) async => const ConversationSendResult.refused('unsupported');

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async {
    commands.add(command);
    return execResults[command] ??
        const ExecOutput(stdout: '', stderr: '', exitCode: 1);
  }

  @override
  Future<SftpSession> openSftp() async {
    throw UnimplementedError();
  }
}

class _StubStatusController extends TerminalSessionController {
  _StubStatusController({
    this.connected = true,
    this.cwdValue,
    this.branchValue,
    this.statsValue,
    this.agentStatusValue,
    this.muxerValue = '',
    this.tabsValue = const [],
  }) : super(host: buildHost('stub'), repository: NoNetworkTerminalRepository());

  final bool connected;
  final String? cwdValue;
  final String? branchValue;
  final NodeStats? statsValue;
  final AgentStatus? agentStatusValue;
  final String muxerValue;
  final List<TerminalTab> tabsValue;

  @override
  AgentStatus? get agentStatus => agentStatusValue;

  @override
  String get muxer => muxerValue;

  @override
  List<TerminalTab> get tabs => tabsValue;

  @override
  bool get hasTabs => muxerValue.isNotEmpty && tabsValue.isNotEmpty;

  @override
  bool get isConnected => connected;

  @override
  String? get cwd => cwdValue;

  @override
  String? get gitBranch => branchValue;

  @override
  NodeStats? get nodeStats => statsValue;
}
