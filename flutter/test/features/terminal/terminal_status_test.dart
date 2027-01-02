import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_io_bridge.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

void main() {
  group('TerminalSessionController status polling', () {
    test('polls cwd and resolves the git branch via /v1/git/status', () {
      final session = _aux(
        cwd: '/home/u/project',
        gitStatuses: {
          '/home/u/project': const NodeGitStatus(
            isRepo: true,
            gitAvailable: true,
            repo: '/home/u/project',
            branch: GitBranch(name: 'main'),
          ),
        },
      );
      _withController(session, (_, c) {
        expect(c.cwd, '/home/u/project');
        expect(c.gitBranch, 'main');
        expect(c.status, TerminalConnectionStatus.connected);
      });
    });

    test('displays detached HEAD short commit from /v1/git/status', () {
      final session = _aux(
        cwd: '/repo',
        gitStatuses: {
          '/repo': const NodeGitStatus(
            isRepo: true,
            gitAvailable: true,
            repo: '/repo',
            branch: GitBranch(name: 'abc1234', detached: true),
          ),
        },
      );
      _withController(session, (_, c) => expect(c.gitBranch, 'abc1234'));
    });

    test('clears the branch silently when not a repository', () {
      final session = _aux(
        cwd: '/tmp',
        gitStatuses: {
          '/tmp': const NodeGitStatus(isRepo: false, gitAvailable: true),
        },
      );
      _withController(session, (_, c) {
        expect(c.cwd, '/tmp');
        expect(c.gitBranch, isNull);
      });
    });

    test(
      'ignores in-flight git status completing after controller dispose',
      () {
        fakeAsync((async) {
          final statusCompleter = Completer<NodeGitStatus?>();
          final session = _aux(
            cwd: '/repo',
            onFetchGitStatus: (_) => statusCompleter.future,
          );
          final controller = _statusController(session);
          var notificationsAfterDispose = 0;
          var disposed = false;
          controller.addListener(() {
            if (disposed) notificationsAfterDispose += 1;
          });

          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.gitBranch, isNull);

          disposed = true;
          controller.dispose();
          async.flushMicrotasks();

          statusCompleter.complete(
            const NodeGitStatus(
              isRepo: true,
              gitAvailable: true,
              repo: '/repo',
              branch: GitBranch(name: 'main'),
            ),
          );
          async.flushMicrotasks();

          expect(controller.gitBranch, isNull);
          expect(notificationsAfterDispose, 0);
        });
      },
    );

    test(
      'parseTerminalPwd normalizes OSC 7 URIs, percent-encoded spaces, Windows drives, and raw paths',
      () {
        expect(
          parseTerminalPwd('file://workstation/home/dev/project'),
          '/home/dev/project',
        );
        expect(
          parseTerminalPwd('file://workstation/home/dev/my%20app'),
          '/home/dev/my app',
        );
        expect(
          parseTerminalPwd('file:///C:/Users/Alice/my%20repo'),
          '/C:/Users/Alice/my repo',
        );
        expect(
          parseTerminalPwd('file://winhost/C:/Users/Alice/repo'),
          '/C:/Users/Alice/repo',
        );
        expect(parseTerminalPwd('/var/log/app'), '/var/log/app');
        expect(
          parseTerminalPwd(r'C:\Users\Alice\repo'),
          '/C:/Users/Alice/repo',
        );
        expect(parseTerminalPwd(''), isNull);
        expect(parseTerminalPwd('relative/path'), isNull);
      },
    );

    test(
      'ghostty_dart onPwdChanged updates bare-shell cwd via OSC 7 / OSC 9 / OSC 1337, clears on RIS reset, and is gated when muxer is active',
      () async {
        final bareSession = _aux(
          cwd: '',
          muxer: '',
          gitStatuses: {
            '/home/dev/my app': const NodeGitStatus(
              isRepo: true,
              gitAvailable: true,
              repo: '/home/dev/my app',
              branch: GitBranch(name: 'dev'),
            ),
          },
        );
        final bareCtrl = _statusController(bareSession, pollMs: 3600000);
        addTearDown(bareCtrl.dispose);
        await bareCtrl.connect();
        await pumpEventQueue();

        // OSC 7 with percent-encoded space updates bare-shell cwd and resolves git branch.
        bareSession.emitStdout('\x1b]7;file://host/home/dev/my%20app\x07');
        await pumpEventQueue();
        expect(bareCtrl.cwd, '/home/dev/my app');
        expect(bareCtrl.gitBranch, 'dev');

        // Periodic empty-cwd poll on bare shell must preserve OSC 7 cwd.
        bareCtrl.refreshState();
        await pumpEventQueue();
        expect(bareCtrl.cwd, '/home/dev/my app');

        // OSC 7 Windows drive path normalizes to canonical SFTP /C:/...
        bareSession.emitStdout('\x1b]7;file://winhost/C:/Users/Alice/repo\x07');
        await pumpEventQueue();
        expect(bareCtrl.cwd, '/C:/Users/Alice/repo');

        // OSC 1337 CurrentDir raw path updates cwd.
        bareSession.emitStdout('\x1b]1337;CurrentDir=/opt/tools\x07');
        await pumpEventQueue();
        expect(bareCtrl.cwd, '/opt/tools');

        // Full reset (RIS, ESC c) invokes terminal.onReset and clears bare-shell cwd.
        bareSession.emitStdout('\x1bc');
        await pumpEventQueue();
        expect(bareCtrl.cwd, isNull);

        // Muxer-active gating: onPwdChanged is ignored while a muxer owns cwd.
        final muxSession = _aux(
          cwd: '/mux/authoritative',
          muxer: 'herdr',
          tabs: const [TerminalTab(id: 't1', title: 'shell', active: true)],
        );
        final muxCtrl = _statusController(muxSession, pollMs: 3600000);
        addTearDown(muxCtrl.dispose);
        await muxCtrl.connect();
        await pumpEventQueue();
        expect(muxCtrl.cwd, '/mux/authoritative');

        muxSession.emitStdout('\x1b]7;file://host/ignored/path\x07');
        await pumpEventQueue();
        expect(muxCtrl.cwd, '/mux/authoritative');
      },
    );

    test('polls node stats', () {
      const stats = NodeStats(cpu: 20, mem: 55, disk: 70);
      final session = _aux(stats: stats);
      _withController(session, (_, c) {
        expect(c.nodeStats, stats);
        expect(session.fetchStateCalls, greaterThanOrEqualTo(1));
      });
    });

    test('polls stats again on the interval', () {
      final session = _aux(stats: const NodeStats(cpu: 5, mem: 5, disk: 5));
      _withController(session, pollMs: 25, (async, _) {
        _tick(async, 120);
        expect(session.fetchStateCalls, greaterThanOrEqualTo(2));
      });
    });

    test('refetches stats once after connect when cpu is unknown', () {
      final session = _aux(stats: const NodeStats(cpu: -1, mem: 30, disk: 40));
      _withController(session, pollMs: 30000, cpuWarmupMs: 30, (async, _) {
        _tick(async, 90);
        expect(session.fetchStateCalls, greaterThanOrEqualTo(2));
      });
    });

    test('clears status and stops polling on disconnect', () {
      final session = _aux(
        cwd: '/home/u',
        stats: const NodeStats(cpu: 10, mem: 20, disk: 30),
      );
      _withController(session, pollMs: 20, (async, c) {
        expect(c.cwd, '/home/u');

        unawaited(c.disconnect());
        async.flushMicrotasks();
        expect(c.cwd, isNull);
        expect(c.gitBranch, isNull);
        expect(c.nodeStats, isNull);

        final calls = session.fetchStateCalls;
        _tick(async, 80);
        expect(session.fetchStateCalls, calls);
      });
    });

    test('a session without aux capabilities polls nothing', () {
      _withController(FakeTerminalSession(), pollMs: 20, (async, c) {
        _tick(async, 60);
        expect(c.cwd, isNull);
        expect(c.nodeStats, isNull);
      });
    });

    test('exposes the muxer and its tabs from the state poll', () {
      final session = _aux(
        muxer: 'zellij',
        tabs: const [
          TerminalTab(id: '@1', title: 'vim', active: true),
          TerminalTab(id: '@2', title: 'zsh'),
        ],
      );
      _withController(session, (_, c) {
        expect(c.muxer, 'zellij');
        expect(c.hasTabs, isTrue);
        expect(c.tabs.map((t) => t.id), ['@1', '@2']);
        expect(c.activeTab?.id, '@1');
      });
    });

    test('a plain shell has no tabs', () {
      _withController(_aux(cwd: '/home/u'), (_, c) {
        expect(c.muxer, isEmpty);
        expect(c.hasTabs, isFalse);
      });
    });

    test('hasBackgroundBlockedTab ignores the active tab', () {
      const blocked = AgentStatus(state: AgentState.blocked);
      final session = _aux(
        muxer: 'herdr',
        tabs: const [
          TerminalTab(id: '1', title: 'a', active: true, status: blocked),
          TerminalTab(
            id: '2',
            title: 'b',
            status: AgentStatus(state: AgentState.working),
          ),
        ],
      );
      _withController(session, pollMs: 30000, (async, c) {
        expect(c.hasBackgroundBlockedTab, isFalse);
        expect(_resolve(async, c.selectTab('2')), isTrue);
        expect(c.tabs.first.status, blocked);
        expect(c.hasBackgroundBlockedTab, isTrue);
      });
    });

    test('selectTab / newTab / closeTab apply the returned state', () {
      final session = _aux(
        muxer: 'herdr',
        tabs: const [
          TerminalTab(id: '1', title: 'agents', workspace: 'web', active: true),
          TerminalTab(id: '2', title: 'logs', workspace: 'web'),
        ],
      );
      _withController(session, pollMs: 30000, (async, c) {
        expect(_resolve(async, c.selectTab('2')), isTrue);
        expect(c.activeTab?.id, '2');

        expect(_resolve(async, c.newTab()), isTrue);
        expect(session.tabCalls.last, (
          TerminalTabAction.newTab,
          null,
          null,
          null,
        ));
        expect(c.tabs.length, 3);
        expect(c.activeTab?.id, '3');

        expect(
          _resolve(async, c.newTab(cwd: '/work/web', harness: 'claude')),
          isTrue,
        );
        expect(session.tabCalls.last, (
          TerminalTabAction.newTab,
          null,
          '/work/web',
          'claude',
        ));

        expect(_resolve(async, c.closeTab('1')), isTrue);
        expect(c.tabs.map((t) => t.id), ['2', '3', '4']);
      });
    });

    test('selectAdjacentTab moves one step and stops at the ends', () {
      final session = _aux(
        muxer: 'zellij',
        tabs: const [
          TerminalTab(id: '0', title: 'a', active: true),
          TerminalTab(id: '1', title: 'b'),
        ],
      );
      _withController(session, pollMs: 30000, (async, c) {
        expect(_resolve(async, c.selectAdjacentTab(-1)), isFalse);
        expect(_resolve(async, c.selectAdjacentTab(1)), isTrue);
        expect(c.activeTab?.id, '1');
        expect(_resolve(async, c.selectAdjacentTab(1)), isFalse);
        expect(session.tabCalls, [(TerminalTabAction.select, '1', null, null)]);
      });
    });

    test('a refused select snaps the optimistic highlight back', () {
      final session = _aux(
        muxer: 'zellij',
        refuseTabs: true,
        tabs: const [
          TerminalTab(id: '@1', title: 'a', active: true),
          TerminalTab(id: '@2', title: 'b'),
        ],
      );
      _withController(session, pollMs: 30000, (async, c) {
        expect(_resolve(async, c.selectTab('@2')), isFalse);
        async.flushMicrotasks();
        expect(c.activeTab?.id, '@1');
      });
    });

    test('openSftp throws when not connected', () {
      final controller = TerminalSessionController(
        host: buildHost('offline'),
        repository: FakeTerminalRepository.noNetwork(),
      );
      addTearDown(controller.dispose);
      expect(controller.openSftp, throwsA(isA<AppFailure>()));
    });
  });

  group('TerminalMetaRow', () {
    Future<void> pumpHeader(
      WidgetTester tester, {
      bool connected = true,
      String? cwd,
      String? cwdPlaceholder,
      String? branch,
      NodeStats? stats,
      bool switchingTab = false,
      Size? viewportSize,
      double devicePixelRatio = 1.0,
    }) {
      final controller = _StubStatusController(
        connected: connected,
        cwdValue: cwd,
        cwdPlaceholderValue: cwdPlaceholder,
        branchValue: branch,
        statsValue: stats,
        switchingTab: switchingTab,
      );
      addTearDown(controller.dispose);
      return pumpTerminalApp(
        tester,
        TerminalHeader(
          session: controller,
          palette: AppPalette.catppuccin,
          brightness: Brightness.dark,
          onBack: () {},
        ),
        viewportSize: viewportSize,
        devicePixelRatio: devicePixelRatio,
      );
    }

    List<MethodCall> mockClipboard(WidgetTester tester) {
      final calls = <MethodCall>[];
      tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform,
        (call) async {
          if (call.method == 'Clipboard.setData') calls.add(call);
          return null;
        },
      );
      addTearDown(
        () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          SystemChannels.platform,
          null,
        ),
      );
      return calls;
    }

    void expectStats(String cpu, String mem, String disk) {
      expect(
        find.textContaining('cpu $cpu', findRichText: true),
        findsOneWidget,
      );
      expect(
        find.textContaining('mem $mem', findRichText: true),
        findsOneWidget,
      );
      expect(
        find.textContaining('disk $disk', findRichText: true),
        findsOneWidget,
      );
    }

    testWidgets(
      'reserves a 59px header (40px primary + 18px meta + 1px hairline) with stat placeholders and no skeletons before and after connect',
      (tester) async {
        final skeleton = find.byWidgetPredicate(
          (w) => w.runtimeType.toString().contains('Skeleton'),
        );

        for (final connected in [false, true]) {
          await pumpHeader(tester, connected: connected);
          expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
          expect(tester.getSize(find.byType(TerminalMetaRow)).height, 18);
          expectStats('—', '—', '—');
          expect(find.byIcon(Icons.folder_outlined), findsNothing);
          expect(find.byIcon(Icons.call_split_rounded), findsNothing);
          expect(skeleton, findsNothing);
        }
      },
    );

    testWidgets('shows the cwd basename, branch and metrics', (tester) async {
      await pumpHeader(
        tester,
        cwd: '/home/user/project',
        branch: 'main',
        stats: const NodeStats(cpu: 23, mem: 61, disk: 44),
      );
      expect(find.text('project'), findsOneWidget);
      expect(find.text('main'), findsOneWidget);
      expectStats('23%', '61%', '44%');
    });

    testWidgets('shows placeholders for metrics the node did not report', (
      tester,
    ) async {
      await pumpHeader(
        tester,
        stats: const NodeStats(cpu: 10, mem: -1, disk: -1),
      );
      expectStats('10%', '—', '—');
    });

    testWidgets('tapping the folder copies the full path', (tester) async {
      final calls = mockClipboard(tester);
      await pumpHeader(tester, cwd: '/home/user/project');

      await tester.tap(find.byIcon(Icons.folder_outlined));
      await tester.pump();

      expect(calls, hasLength(1));
      expect((calls.single.arguments as Map)['text'], '/home/user/project');
      expect(find.text('Copied path'), findsOneWidget);
    });

    testWidgets('renders without overflow at a narrow phone width', (
      tester,
    ) async {
      await pumpHeader(
        tester,
        viewportSize: const Size(320 * 3, 700 * 3),
        devicePixelRatio: 3.0,
        cwd: '/Users/someone/very/long/path/to/a/deeply/nested/project',
        branch: 'feature/very-long-branch-name',
        stats: const NodeStats(cpu: 99, mem: 88, disk: 77),
      );
      expect(tester.takeException(), isNull);
      expect(find.byIcon(Icons.folder_outlined), findsOneWidget);
      expect(find.byIcon(Icons.call_split_rounded), findsOneWidget);
      expect(
        find.textContaining('cpu 99%', findRichText: true),
        findsOneWidget,
      );
    });

    testWidgets(
      'shows cwdPlaceholder without copying on tap and keeps 59px header height',
      (tester) async {
        final calls = mockClipboard(tester);
        await pumpHeader(tester, cwdPlaceholder: '~');

        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
        expect(tester.getSize(find.byType(TerminalMetaRow)).height, 18);
        expect(find.byIcon(Icons.folder_outlined), findsOneWidget);
        expect(find.text('~'), findsOneWidget);
        expect(find.byIcon(Icons.call_split_rounded), findsNothing);

        await tester.tap(find.byIcon(Icons.folder_outlined));
        await tester.pump();
        expect(calls, isEmpty);
        expect(find.text('Copied path'), findsNothing);

        await pumpHeader(
          tester,
          connected: false,
          cwdPlaceholder: 'deploy-job',
        );
        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
        expect(find.text('deploy-job'), findsOneWidget);
        expect(
          find.textContaining('cpu —', findRichText: true),
          findsOneWidget,
        );
        expect(find.byIcon(Icons.call_split_rounded), findsNothing);
      },
    );

    testWidgets('shows target tab cwd and branch while switching tabs', (
      tester,
    ) async {
      await pumpHeader(
        tester,
        cwd: '/home/user/target-repo',
        branch: 'feat/optimistic',
        switchingTab: true,
      );
      expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
      expect(find.text('target-repo'), findsOneWidget);
      expect(find.text('feat/optimistic'), findsOneWidget);
    });

    testWidgets(
      'Windows TerminalHeader shows baseName and copies Win32 path (never /C:/...)',
      (tester) async {
        final calls = mockClipboard(tester);
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalHeader(
                session: _StubStatusController(
                  platform: 'windows/amd64',
                  cwdValue: '/C:/Users/Alice/my-repo',
                  branchValue: 'main',
                ),
                palette: AppPalette.tunn,
                brightness: Brightness.dark,
                onBack: () {},
              ),
            ),
          ),
        );
        await tester.pump();

        expect(find.text('my-repo'), findsOneWidget);
        await tester.tap(find.byIcon(Icons.folder_outlined));
        await tester.pump();

        expect(calls, hasLength(1));
        expect(
          (calls.single.arguments as Map)['text'],
          'C:/Users/Alice/my-repo',
        );
        expect(find.text('Copied path'), findsOneWidget);
      },
    );

    test(
      'Windows session normalizes native C:\\ cwd, handles ~\\ optimistic tab switch, and formats wire newTab cwd',
      () {
        fakeAsync((async) {
          final session = _aux(
            cwd: r'C:\Users\Alice\my-repo',
            muxer: 'herdr',
            tabs: const [
              TerminalTab(
                id: 't1',
                title: 'shell',
                active: true,
                cwd: r'~\my-repo',
              ),
              TerminalTab(id: 't2', title: 'agent', cwd: r'~\other-repo'),
              TerminalTab(id: 't3', title: 'api', cwd: r'D:\work\api'),
            ],
          );
          final c = TerminalSessionController(
            host: buildHost('win-status', platform: 'windows/amd64'),
            repository: FakeTerminalRepository.immediate(session),
            pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
              Duration(milliseconds: 3000),
            ),
          );
          try {
            unawaited(c.connect());
            async.flushMicrotasks();
            expect(c.cwd, '/C:/Users/Alice/my-repo');

            // Optimistic switch to ~\other-repo extracts basename placeholder.
            c.beginTabSwitch('t2');
            expect(c.cwd, isNull);
            expect(c.cwdPlaceholder, 'other-repo');

            // Optimistic switch to native D:\work\api canonicalizes to /D:/work/api.
            c.beginTabSwitch('t3');
            expect(c.cwd, '/D:/work/api');
            expect(c.cwdPlaceholder, isNull);

            // newTab sends backwards-compatible Win32 D:/work/repo on wire.
            unawaited(c.newTab(cwd: '/D:/work/repo', harness: 'claude'));
            async.flushMicrotasks();
            expect(
              session.tabActionCalls.last.action,
              TerminalTabAction.newTab,
            );
            expect(session.tabActionCalls.last.cwd, 'D:/work/repo');
          } finally {
            c.dispose();
            async.flushMicrotasks();
          }
        });
      },
    );

    test('baseName returns the folder name', () {
      expect(baseName('/home/user/project'), 'project');
      expect(baseName('/home/user/project/'), 'project');
      expect(baseName('/'), '/');
      expect(baseName('~'), '~');
    });
  });
}

ControllableAuxSession _aux({
  String? cwd,
  NodeStats? stats,
  String muxer = '',
  List<TerminalTab> tabs = const [],
  bool refuseTabs = false,
  Map<String, NodeGitStatus>? gitStatuses,
  FutureOr<NodeGitStatus?> Function(String)? onFetchGitStatus,
}) => ControllableAuxSession(
  state: TermState(cwd: cwd ?? '', stats: stats, muxer: muxer, tabs: tabs),
  refuseTabActions: refuseTabs,
  gitStatuses: gitStatuses,
  onFetchGitStatus: onFetchGitStatus,
);

TerminalSessionController _statusController(
  SshTerminalSession session, {
  int pollMs = 3000,
  int cpuWarmupMs = 1200,
}) => TerminalSessionController(
  host: buildHost('status'),
  repository: FakeTerminalRepository.immediate(session),
  pollingPolicy: TerminalCtrlPollingPolicy.fixed(
    Duration(milliseconds: pollMs),
    cpuWarmupDelay: Duration(milliseconds: cpuWarmupMs),
  ),
);

void _withController(
  SshTerminalSession session,
  void Function(FakeAsync async, TerminalSessionController controller) body, {
  int pollMs = 3000,
  int cpuWarmupMs = 1200,
}) {
  fakeAsync((async) {
    final c = _statusController(
      session,
      pollMs: pollMs,
      cpuWarmupMs: cpuWarmupMs,
    );
    try {
      unawaited(c.connect());
      async.flushMicrotasks();
      body(async, c);
    } finally {
      c.dispose();
      async.flushMicrotasks();
    }
  });
}

void _tick(FakeAsync async, int ms) {
  async.elapse(Duration(milliseconds: ms));
  async.flushMicrotasks();
}

T _resolve<T>(FakeAsync async, Future<T> future) {
  T? value;
  var done = false;
  unawaited(
    future.then((v) {
      value = v;
      done = true;
    }),
  );
  async.flushMicrotasks();
  expect(
    done,
    isTrue,
    reason: 'Expected future to complete on flushMicrotasks',
  );
  return value as T;
}

class _StubStatusController extends TerminalSessionController {
  _StubStatusController({
    this.connected = true,
    this.cwdValue,
    this.cwdPlaceholderValue,
    this.branchValue,
    this.statsValue,
    this.switchingTab = false,
    String platform = '',
  }) : super(
         host: buildHost('stub', platform: platform),
         repository: FakeTerminalRepository.noNetwork(),
       );

  final bool connected;
  final String? cwdValue, cwdPlaceholderValue, branchValue;
  final NodeStats? statsValue;
  final bool switchingTab;

  @override
  bool get isConnected => connected;
  @override
  String? get cwd => cwdValue;
  @override
  String? get cwdPlaceholder => cwdPlaceholderValue;
  @override
  String? get gitBranch => branchValue;
  @override
  NodeStats? get nodeStats => statsValue;
  @override
  bool get isSwitchingTab => switchingTab;
}
