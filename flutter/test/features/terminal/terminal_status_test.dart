import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  group('TerminalSessionController status polling', () {
    test('polls cwd and resolves the git branch', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()..cwdValue = '/home/u/project';
        session.execResults[gitCmd(
          '/home/u/project',
          'rev-parse --abbrev-ref HEAD',
        )] = const ExecOutput(
          stdout: 'main\n',
          stderr: '',
          exitCode: 0,
        );
        final controller = _controllerFor(session);
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(controller.cwd, '/home/u/project');
          expect(controller.gitBranch, 'main');
          expect(controller.status, TerminalConnectionStatus.connected);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('resolves a detached HEAD to its short commit', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()..cwdValue = '/repo';
        session.execResults[gitCmd('/repo', 'rev-parse --abbrev-ref HEAD')] =
            const ExecOutput(stdout: 'HEAD\n', stderr: '', exitCode: 0);
        session.execResults[gitCmd('/repo', 'rev-parse --short HEAD')] =
            const ExecOutput(stdout: 'abc1234\n', stderr: '', exitCode: 0);
        final controller = _controllerFor(session);
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(controller.gitBranch, 'abc1234');
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('clears the branch silently when git fails', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()..cwdValue = '/tmp';
        session.execResults[gitCmd(
          '/tmp',
          'rev-parse --abbrev-ref HEAD',
        )] = const ExecOutput(
          stdout: '',
          stderr: 'fatal: not a git repository',
          exitCode: 128,
        );
        final controller = _controllerFor(session);
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(controller.cwd, '/tmp');
          expect(controller.gitBranch, isNull);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test(
      'disposes branch resolver so in-flight git resolution completing after dispose is ignored',
      () {
        fakeAsync((async) {
          final branchCompleter = Completer<ExecOutput>();
          final shortHeadCalls = <String>[];
          final session = _FakeAuxSession(
            onExec: (cmd) {
              if (cmd.contains('rev-parse --abbrev-ref HEAD')) {
                return branchCompleter.future;
              }
              if (cmd.contains('rev-parse --short HEAD')) {
                shortHeadCalls.add(cmd);
              }
              return Future.value(
                const ExecOutput(stdout: '', stderr: '', exitCode: 1),
              );
            },
          )..cwdValue = '/repo';
          final controller = _controllerFor(session);
          var notificationsAfterDispose = 0;
          var disposed = false;
          controller.addListener(() {
            if (disposed) {
              notificationsAfterDispose += 1;
            }
          });

          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.gitBranch, isNull);

          disposed = true;
          controller.dispose();
          async.flushMicrotasks();

          // Completing the in-flight rev-parse after dispose must neither
          // mutate gitBranch, notify listeners, nor trigger detached-HEAD
          // follow-up execs.
          branchCompleter.complete(
            const ExecOutput(stdout: 'HEAD\n', stderr: '', exitCode: 0),
          );
          async.flushMicrotasks();

          expect(controller.gitBranch, isNull);
          expect(notificationsAfterDispose, 0);
          expect(shortHeadCalls, isEmpty);
        });
      },
    );

    test('polls node stats', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()
          ..statsValue = const NodeStats(cpu: 20, mem: 55, disk: 70);
        final controller = _controllerFor(session);
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(
            controller.nodeStats,
            const NodeStats(cpu: 20, mem: 55, disk: 70),
          );
          expect(session.stateCalls, greaterThanOrEqualTo(1));
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('polls stats again on the interval', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()
          ..statsValue = const NodeStats(cpu: 5, mem: 5, disk: 5);
        final controller = _controllerFor(
          session,
          statePollInterval: const Duration(milliseconds: 25),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();
          async.elapse(const Duration(milliseconds: 120));
          async.flushMicrotasks();

          expect(session.stateCalls, greaterThanOrEqualTo(2));
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('refetches stats once after connect when cpu is unknown', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()
          ..statsValue = const NodeStats(cpu: -1, mem: 30, disk: 40);
        final controller = _controllerFor(
          session,
          statePollInterval: const Duration(seconds: 30),
          cpuWarmupDelay: const Duration(milliseconds: 30),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();
          async.elapse(const Duration(milliseconds: 90));
          async.flushMicrotasks();

          expect(session.stateCalls, greaterThanOrEqualTo(2));
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('clears status and stops polling on disconnect', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()
          ..cwdValue = '/home/u'
          ..statsValue = const NodeStats(cpu: 10, mem: 20, disk: 30);
        final controller = _controllerFor(
          session,
          statePollInterval: const Duration(milliseconds: 20),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();
          expect(controller.cwd, '/home/u');

          unawaited(controller.disconnect());
          async.flushMicrotasks();
          expect(controller.cwd, isNull);
          expect(controller.gitBranch, isNull);
          expect(controller.nodeStats, isNull);

          final stateCalls = session.stateCalls;
          async.elapse(const Duration(milliseconds: 80));
          async.flushMicrotasks();
          expect(session.stateCalls, stateCalls);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('a session without aux capabilities polls nothing', () {
      fakeAsync((async) {
        final controller = TerminalSessionController(
          host: buildHost('plain'),
          repository: FakeTerminalRepository.immediate(FakeTerminalSession()),
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(milliseconds: 20),
          ),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();
          async.elapse(const Duration(milliseconds: 60));
          async.flushMicrotasks();

          expect(controller.cwd, isNull);
          expect(controller.nodeStats, isNull);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('exposes the muxer and its tabs from the state poll', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()
          ..muxer = 'zellij'
          ..tabs = const [
            TerminalTab(id: '@1', title: 'vim', active: true),
            TerminalTab(id: '@2', title: 'zsh'),
          ];
        final controller = _controllerFor(session);
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(controller.muxer, 'zellij');
          expect(controller.hasTabs, isTrue);
          expect(controller.tabs.map((tab) => tab.id), ['@1', '@2']);
          expect(controller.activeTab?.id, '@1');
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('a plain shell has no tabs', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()..cwdValue = '/home/u';
        final controller = _controllerFor(session);
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(controller.muxer, isEmpty);
          expect(controller.hasTabs, isFalse);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('hasBackgroundBlockedTab ignores the active tab', () {
      fakeAsync((async) {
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
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(controller.hasBackgroundBlockedTab, isFalse);
          // Focusing the other tab leaves the blocked one in the background.
          expect(_resolve(async, controller.selectTab('2')), isTrue);
          expect(controller.tabs.first.status, blocked);
          expect(controller.hasBackgroundBlockedTab, isTrue);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('selectTab / newTab / closeTab apply the returned state', () {
      fakeAsync((async) {
        final session = _FakeAuxSession()
          ..muxer = 'herdr'
          ..tabs = const [
            TerminalTab(
              id: '1',
              title: 'agents',
              workspace: 'web',
              active: true,
            ),
            TerminalTab(id: '2', title: 'logs', workspace: 'web'),
          ];
        final controller = _controllerFor(
          session,
          statePollInterval: const Duration(seconds: 30),
        );
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(_resolve(async, controller.selectTab('2')), isTrue);
          expect(controller.activeTab?.id, '2');

          expect(_resolve(async, controller.newTab()), isTrue);
          expect(session.tabCalls.last, (
            TerminalTabAction.newTab,
            null,
            null,
            null,
          ));
          expect(controller.tabs.length, 3);
          expect(controller.activeTab?.id, '3');

          // A harness and cwd ride the same request.
          expect(
            _resolve(
              async,
              controller.newTab(cwd: '/work/web', harness: 'claude'),
            ),
            isTrue,
          );
          expect(session.tabCalls.last, (
            TerminalTabAction.newTab,
            null,
            '/work/web',
            'claude',
          ));

          expect(_resolve(async, controller.closeTab('1')), isTrue);
          expect(controller.tabs.map((tab) => tab.id), ['2', '3', '4']);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('selectAdjacentTab moves one step and stops at the ends', () {
      fakeAsync((async) {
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
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(_resolve(async, controller.selectAdjacentTab(-1)), isFalse);
          expect(_resolve(async, controller.selectAdjacentTab(1)), isTrue);
          expect(controller.activeTab?.id, '1');
          expect(_resolve(async, controller.selectAdjacentTab(1)), isFalse);
          expect(session.tabCalls, [
            (TerminalTabAction.select, '1', null, null),
          ]);
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('a refused select snaps the optimistic highlight back', () {
      fakeAsync((async) {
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
        try {
          unawaited(controller.connect());
          async.flushMicrotasks();

          expect(_resolve(async, controller.selectTab('@2')), isFalse);
          async.flushMicrotasks();
          expect(controller.activeTab?.id, '@1');
        } finally {
          controller.dispose();
          async.flushMicrotasks();
        }
      });
    });

    test('exec and openSftp throw when not connected', () {
      final controller = TerminalSessionController(
        host: buildHost('offline'),
        repository: FakeTerminalRepository.noNetwork(),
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
      final connectedHeight = tester
          .getSize(find.byType(TerminalHeader))
          .height;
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

    testWidgets(
      'shows stat placeholders once connected before samples arrive',
      (tester) async {
        final controller = _StubStatusController();
        addTearDown(controller.dispose);

        await tester.pumpWidget(wrap(controller));

        expect(tester.getSize(find.byType(TerminalMetaRow)).height, 18);
        expect(find.byIcon(Icons.folder_outlined), findsNothing);
        expect(find.byIcon(Icons.call_split_rounded), findsNothing);
        expect(
          find.textContaining('cpu —', findRichText: true),
          findsOneWidget,
        );
        expect(
          find.textContaining('mem —', findRichText: true),
          findsOneWidget,
        );
        expect(
          find.textContaining('disk —', findRichText: true),
          findsOneWidget,
        );
      },
    );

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
      expect(
        find.textContaining('cpu 23%', findRichText: true),
        findsOneWidget,
      );
      expect(
        find.textContaining('mem 61%', findRichText: true),
        findsOneWidget,
      );
      expect(
        find.textContaining('disk 44%', findRichText: true),
        findsOneWidget,
      );
    });

    testWidgets('shows placeholders for metrics the node did not report', (
      tester,
    ) async {
      final controller = _StubStatusController(
        statsValue: const NodeStats(cpu: 10, mem: -1, disk: -1),
      );
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      expect(
        find.textContaining('cpu 10%', findRichText: true),
        findsOneWidget,
      );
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
      expect(
        find.textContaining('cpu 99%', findRichText: true),
        findsOneWidget,
      );
    });

    testWidgets(
      'shows cwdPlaceholder without copying on tap and keeps 59px header height',
      (tester) async {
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

        final connectedPlaceholder = _StubStatusController(
          cwdPlaceholderValue: '~',
        );
        addTearDown(connectedPlaceholder.dispose);

        await tester.pumpWidget(wrap(connectedPlaceholder));

        expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
        expect(tester.getSize(find.byType(TerminalMetaRow)).height, 18);
        expect(find.byIcon(Icons.folder_outlined), findsOneWidget);
        expect(find.text('~'), findsOneWidget);
        expect(find.byIcon(Icons.call_split_rounded), findsNothing);

        await tester.tap(find.byIcon(Icons.folder_outlined));
        await tester.pump();
        expect(calls, isEmpty);
        expect(find.text('Copied path'), findsNothing);

        // Connecting with a known target tab placeholder (e.g. from Room/Inbox)
        // shows the folder label while keeping stats as placeholders and 59px height.
        final connectingPlaceholder = _StubStatusController(
          connected: false,
          cwdPlaceholderValue: 'deploy-job',
        );
        addTearDown(connectingPlaceholder.dispose);

        await tester.pumpWidget(wrap(connectingPlaceholder));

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
      final controller = _StubStatusController(
        cwdValue: '/home/user/target-repo',
        branchValue: 'feat/optimistic',
        switchingTab: true,
      );
      addTearDown(controller.dispose);

      await tester.pumpWidget(wrap(controller));

      expect(tester.getSize(find.byType(TerminalHeader)).height, 59);
      expect(find.text('target-repo'), findsOneWidget);
      expect(find.text('feat/optimistic'), findsOneWidget);
    });

    test('baseName returns the folder name', () {
      expect(baseName('/home/user/project'), 'project');
      expect(baseName('/home/user/project/'), 'project');
      expect(baseName('/'), '/');
      expect(baseName('~'), '~');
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
    repository: FakeTerminalRepository.immediate(session),
    pollingPolicy: TerminalCtrlPollingPolicy.fixed(
      statePollInterval,
      cpuWarmupDelay: cpuWarmupDelay,
    ),
  );
}

T _resolve<T>(FakeAsync async, Future<T> future) {
  late T value;
  Object? error;
  StackTrace? stack;
  var done = false;
  unawaited(
    future.then(
      (v) {
        value = v;
        done = true;
      },
      onError: (Object e, StackTrace s) {
        error = e;
        stack = s;
        done = true;
      },
    ),
  );
  async.flushMicrotasks();
  if (!done) {
    fail('Expected future to complete after flushing microtasks');
  }
  if (error != null) {
    Error.throwWithStackTrace(error!, stack!);
  }
  return value;
}

class _FakeAuxSession extends ControllableAuxSession {
  _FakeAuxSession({super.onExec})
    : super(
        defaultExecOutput: const ExecOutput(
          stdout: '',
          stderr: '',
          exitCode: 1,
        ),
      );

  String? cwdValue;
  NodeStats? statsValue;
  String muxer = '';
  List<TerminalTab> tabs = const [];

  /// Whether the node refuses every tab action (`{"error":...}`).
  bool refuseTabs = false;

  int get stateCalls => fetchStateCalls;

  TermState get _state => TermState(
    cwd: cwdValue ?? '',
    stats: statsValue,
    muxer: muxer,
    tabs: tabs,
  );

  @override
  Future<TermState?> fetchState() async {
    state = _state;
    return super.fetchState();
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
    String? workspace,
  }) async {
    tabCalls.add((action, id, cwd, harness));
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
            workspace: cwd ?? '',
            active: true,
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
}

class _StubStatusController extends TerminalSessionController {
  _StubStatusController({
    this.connected = true,
    this.cwdValue,
    this.cwdPlaceholderValue,
    this.branchValue,
    this.statsValue,
    this.switchingTab = false,
  }) : super(
         host: buildHost('stub'),
         repository: FakeTerminalRepository.noNetwork(),
       );

  final bool connected;
  final String? cwdValue;
  final String? cwdPlaceholderValue;
  final String? branchValue;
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
