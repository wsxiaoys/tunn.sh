import 'dart:async';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  group('optimistic closeTab', () {
    test('removes the tab before the tab action is answered', () async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = await _connected(session);
      session.holdTabs = true;

      final done = controller.closeTab('@2');
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@3']);
      expect(controller.activeTab?.id, '@1');
      expect(session.pendingTabs, hasLength(1));

      session.releaseTab();
      expect(await done, isTrue);
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@3']);
    });

    test('closing the focused tab focuses its neighbour', () async {
      final session = _GatedAuxSession(
        muxer: 'zellij',
        tabs: _threeTabs(active: '@2'),
      );
      final controller = await _connected(session);
      session.holdTabs = true;

      unawaited(controller.closeTab('@2'));
      // The tab that slid into the closed one's slot takes focus.
      expect(controller.activeTab?.id, '@3');

      unawaited(controller.closeTab('@3'));
      // Closing the last tab focuses the new last one.
      expect(controller.tabs.map((tab) => tab.id), ['@1']);
      expect(controller.activeTab?.id, '@1');
      session.releaseAllTabs();
      await _settle();
    });

    test('a refused close rolls back via a state poll', () async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = await _connected(session);
      session.holdTabs = true;
      final calls = session.stateCalls;

      final done = controller.closeTab('@2');
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@3']);

      session.releaseTab(refuse: true);
      expect(await done, isFalse);
      await _settle();
      expect(session.stateCalls, greaterThan(calls));
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@2', '@3']);
    });

    test('rapid closes do not flicker the second tab back', () async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = await _connected(session);
      session.holdTabs = true;
      unawaited(controller.closeTab('@2'));
      unawaited(controller.closeTab('@3'));
      expect(controller.tabs.map((tab) => tab.id), ['@1']);
      final seen = <List<String>>[];
      controller.addListener(
        () => seen.add([for (final tab in controller.tabs) tab.id]),
      );

      // The first reply only knows about the first close: it still lists @3.
      session.releaseTab();
      await _settle();
      expect(controller.tabs.map((tab) => tab.id), ['@1']);

      session.releaseTab();
      await _settle();
      expect(controller.tabs.map((tab) => tab.id), ['@1']);
      expect(
        seen.where((ids) => ids.contains('@3')),
        isEmpty,
        reason: 'no frame may show the second closed tab again',
      );
    });
  });

  group('optimistic newTab', () {
    test('appends a focused placeholder and reconciles with the reply', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        tabs: const [
          TerminalTab(
            id: '1',
            title: 'agents',
            workspace: 'w1',
            workspaceLabel: 'web',
            active: true,
          ),
          TerminalTab(
            id: '2',
            title: 'api',
            workspace: 'w2',
            workspaceLabel: 'backend',
          ),
        ],
      );
      final controller = await _connected(session);
      session.holdTabs = true;

      final done = controller.newTab(workspace: 'w1', harness: 'claude');
      expect(controller.tabs, hasLength(3));
      final placeholder = controller.tabs[1];
      expect(TerminalSessionController.isPendingTabId(placeholder.id), isTrue);
      expect(placeholder.active, isTrue);
      expect(placeholder.workspace, 'w1');
      expect(placeholder.workspaceLabel, 'web');
      expect(placeholder.title, 'claude');
      expect(controller.activeTab, placeholder);
      expect(controller.tabs.where((tab) => tab.active), hasLength(1));
      expect(
        session.pendingTabs.single.$1,
        TerminalTabAction.newTab,
      );

      session.releaseTab();
      expect(await done, isTrue);
      expect(controller.tabs.map((tab) => tab.id), ['1', '2', '3']);
      expect(
        controller.tabs.any(
          (tab) => TerminalSessionController.isPendingTabId(tab.id),
        ),
        isFalse,
      );
      expect(controller.activeTab?.id, '3');
    });

    test('a plain-shell new tab gets a placeholder title', () async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = await _connected(session);
      session.holdTabs = true;

      unawaited(controller.newTab(harness: ''));
      expect(controller.tabs.last.title, 'New tab');
      expect(controller.tabs.last.workspace, '');
      session.releaseAllTabs();
      await _settle();
    });

    test(
      'newTab placeholder groups by cwd for folder-grouped muxers and by workspace when both are set',
      () async {
        final rexSession = _GatedAuxSession(
          muxer: 'rex',
          tabs: const [
            TerminalTab(
              id: 'b1',
              title: 'zsh',
              workspace: '/work/alpha',
              workspaceLabel: 'alpha',
              active: true,
            ),
            TerminalTab(
              id: 'b2',
              title: 'vim',
              workspace: '/work/beta',
              workspaceLabel: 'beta',
            ),
          ],
        );
        final rexController = await _connected(rexSession);
        rexSession.holdTabs = true;

        final rexDone = rexController.newTab(
          cwd: '/work/alpha',
          harness: 'codex',
        );
        expect(rexController.tabs, hasLength(3));
        expect(rexController.tabs[1].workspace, '/work/alpha');
        expect(rexController.tabs[1].workspaceLabel, 'alpha');
        expect(rexController.tabs[1].title, 'codex');
        expect(rexSession.pendingTabs.single.$3, isNull);
        expect(rexSession.pendingTabs.single.$4, '/work/alpha');
        rexSession.releaseTab();
        expect(await rexDone, isTrue);

        final herdrSession = _GatedAuxSession(
          muxer: 'herdr',
          tabs: const [
            TerminalTab(
              id: '1',
              title: 'a',
              workspace: 'w1',
              workspaceLabel: 'web',
              active: true,
            ),
            TerminalTab(
              id: '2',
              title: 'b',
              workspace: 'w2',
              workspaceLabel: 'api',
            ),
          ],
        );
        final herdrController = await _connected(herdrSession);
        herdrSession.holdTabs = true;

        final herdrDone = herdrController.newTab(
          workspace: 'w1',
          cwd: '/work/alpha',
          harness: 'claude',
        );
        expect(herdrController.tabs, hasLength(3));
        expect(herdrController.tabs[1].workspace, 'w1');
        expect(herdrController.tabs[1].workspaceLabel, 'web');
        expect(herdrSession.pendingTabs.single.$3, 'w1');
        expect(herdrSession.pendingTabs.single.$4, '/work/alpha');
        herdrSession.releaseTab();
        expect(await herdrDone, isTrue);
      },
    );

    test('a refused new tab rolls the placeholder back', () async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = await _connected(session);
      session.holdTabs = true;

      final done = controller.newTab();
      expect(controller.tabs, hasLength(4));

      session.releaseTab(refuse: true);
      expect(await done, isFalse);
      await _settle();
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@2', '@3']);
      expect(controller.activeTab?.id, '@1');
    });

    test('a placeholder cannot be closed or selected', () async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = await _connected(session);
      session.holdTabs = true;

      unawaited(controller.newTab());
      final pending = controller.tabs.last.id;
      expect(await controller.closeTab(pending), isFalse);
      expect(await controller.selectTab(pending), isFalse);
      expect(session.pendingTabs, hasLength(1));
      session.releaseAllTabs();
      await _settle();
    });
  });

  group('a pane switch is not a reconnect', () {
    test('a failed selectTab leaves the session connected and the link up', () async {
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(
          kind: TunnelRouteKind.peerRelay,
          rtt: Duration(milliseconds: 7),
          link: TunnelLink.up,
        ),
      );
      addTearDown(route.dispose);
      final session = _GatedAuxSession(
        muxer: 'herdr',
        tabs: _threeTabs(),
        route: route,
      );
      final controller = await _connected(session);
      expect(controller.linkReconnecting, isFalse);

      // The node drops the select: the pane switch fails but must not read as
      // a reconnect — that banner is for a detached link or a redial only.
      session.failTabs = true;
      final ok = await controller.selectTab('@2');

      expect(ok, isFalse);
      expect(controller.isConnected, isTrue);
      expect(controller.status, TerminalConnectionStatus.connected);
      expect(controller.linkReconnecting, isFalse);
      expect(controller.isReconnecting, isFalse);
    });
  });

  group('stale state polls', () {
    // Each case parks a state poll that left before the tab mutation, lets it
    // resolve while the tab action is still unanswered, and checks the
    // optimistic tab list survives it.
    Future<(TerminalSessionController, _GatedAuxSession)> withStalePoll() async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = await _connected(
        session,
        cpuWarmupDelay: const Duration(milliseconds: 40),
      );
      session.holdState = true;
      await Future<void>.delayed(const Duration(milliseconds: 80));
      expect(session.pendingStates, hasLength(1));
      session.holdTabs = true;
      return (controller, session);
    }

    test('does not revert selectTab', () async {
      final (controller, session) = await withStalePoll();
      unawaited(controller.selectTab('@3'));
      session.releaseState();
      await _settle();
      expect(controller.activeTab?.id, '@3');
      session.releaseAllTabs();
      await _settle();
      expect(controller.activeTab?.id, '@3');
    });

    test('does not revert closeTab', () async {
      final (controller, session) = await withStalePoll();
      unawaited(controller.closeTab('@2'));
      session.releaseState();
      await _settle();
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@3']);
      session.releaseAllTabs();
      await _settle();
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@3']);
    });

    test('does not revert newTab', () async {
      final (controller, session) = await withStalePoll();
      unawaited(controller.newTab());
      session.releaseState();
      await _settle();
      expect(controller.tabs, hasLength(4));
      expect(
        TerminalSessionController.isPendingTabId(controller.activeTab!.id),
        isTrue,
      );
      session.releaseAllTabs();
      await _settle();
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@2', '@3', '4']);
    });

    test('still applies the non-tab fields', () async {
      final (controller, session) = await withStalePoll();
      unawaited(controller.selectTab('@3'));
      session.muxer = 'zellij';
      session.pendingStates.single.$2.complete(
        TermState(cwd: '/srv', muxer: 'zellij', tabs: _threeTabs()),
      );
      session.pendingStates.clear();
      await _settle();
      expect(controller.cwd, '/srv');
      expect(controller.activeTab?.id, '@3');
      session.releaseAllTabs();
      await _settle();
    });

    test('a stale poll after a refusal still reconciles', () async {
      final (controller, session) = await withStalePoll();
      final done = controller.closeTab('@2');
      session.releaseTab(refuse: true);
      expect(await done, isFalse);
      // The poll on the wire left before the close; it must not count as the
      // rollback, and a fresh one follows it.
      session.holdState = false;
      session.releaseState();
      await _settle();
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@2', '@3']);
    });

    test('disconnect clears outstanding tab actions', () async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = await _connected(session);
      session.holdTabs = true;
      unawaited(controller.closeTab('@2'));
      await controller.disconnect();
      expect(controller.tabs, isEmpty);

      session.holdTabs = false;
      await controller.connect();
      await _settle();
      // The orphaned action no longer suppresses the fresh state poll.
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@2', '@3']);
    });
  });

  group('tab selector sheet', () {
    testWidgets('swiping a row away while the close is pending is clean', (
      tester,
    ) async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = TerminalSessionController(
        host: buildHost('tabs'),
        repository: ImmediateTerminalRepository(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
      );
      await controller.connect();
      await tester.pump();
      expect(controller.tabs, hasLength(3));
      session.holdTabs = true;

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalTabSelectorSheet(
              session: controller,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
            ),
          ),
        ),
      );
      await tester.drag(
        find.byKey(terminalTabRowKey('@2')),
        const Offset(-500, 0),
      );
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      expect(session.pendingTabs, hasLength(1));
      expect(find.byKey(terminalTabRowKey('@2')), findsNothing);
      expect(find.text('2 tabs · zellij'), findsOneWidget);

      session.releaseAllTabs();
      await tester.pumpAndSettle();
      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalTabRowKey('@2')), findsNothing);

      await tester.pumpWidget(const SizedBox());
      controller.dispose();
    });

    testWidgets('a pending new tab row offers no close', (tester) async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = TerminalSessionController(
        host: buildHost('tabs'),
        repository: ImmediateTerminalRepository(session),
        statePollInterval: const Duration(hours: 1),
        cpuWarmupDelay: const Duration(hours: 1),
      );
      await controller.connect();
      await tester.pump();
      session.holdTabs = true;
      unawaited(controller.newTab());
      final pending = controller.tabs.last.id;

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalTabSelectorSheet(
              session: controller,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
            ),
          ),
        ),
      );
      expect(find.text('4 tabs · zellij'), findsOneWidget);
      final close = tester.widget<IconButton>(
        find.byKey(terminalTabCloseKey(pending)),
      );
      expect(close.onPressed, isNull);

      session.releaseAllTabs();
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabRowKey(pending)), findsNothing);
      expect(find.byKey(terminalTabRowKey('4')), findsOneWidget);

      await tester.pumpWidget(const SizedBox());
      controller.dispose();
    });
  });
}

List<TerminalTab> _threeTabs({String active = '@1'}) => [
  for (final id in const ['@1', '@2', '@3'])
    TerminalTab(id: id, title: 'tab $id', active: id == active),
];

Future<TerminalSessionController> _connected(
  _GatedAuxSession session, {
  Duration cpuWarmupDelay = const Duration(hours: 1),
}) async {
  final controller = TerminalSessionController(
    host: buildHost('optimistic'),
    repository: ImmediateTerminalRepository(session),
    statePollInterval: const Duration(hours: 1),
    cpuWarmupDelay: cpuWarmupDelay,
  );
  addTearDown(controller.dispose);
  await controller.connect();
  await _settle();
  expect(controller.tabs, isNotEmpty);
  return controller;
}

Future<void> _settle() =>
    Future<void>.delayed(const Duration(milliseconds: 20));

/// A node whose state polls and tab actions can be parked and released one by
/// one, to stage the races between them. A parked poll answers with the
/// snapshot taken when it was asked (what the node saw then); a parked tab
/// action is applied to the node's tabs when it is released.
class _GatedAuxSession implements SshTerminalSession, SshSessionAux {
  _GatedAuxSession({
    required this.muxer,
    required List<TerminalTab> tabs,
    this.route,
  }) : tabs = List.of(tabs);

  String muxer;
  List<TerminalTab> tabs;

  /// The resume-link route the session reports, when a test cares about the
  /// link state (a pane switch must never touch it).
  final ValueListenable<TunnelRoute?>? route;

  /// When set, every tab action throws instead of answering: the node dropped
  /// the request. A pane switch failing this way must not read as a reconnect.
  bool failTabs = false;
  bool holdState = false;
  bool holdTabs = false;
  int stateCalls = 0;

  final List<(TermState, Completer<TermState?>)> pendingStates = [];
  final List<
    (
      TerminalTabAction,
      String?,
      String?,
      String?,
      String?,
      Completer<TermState?>,
    )
  >
  pendingTabs = [];

  TermState get _state => TermState(muxer: muxer, tabs: List.of(tabs));

  void releaseState() {
    final (snapshot, completer) = pendingStates.removeAt(0);
    completer.complete(snapshot);
  }

  void releaseTab({bool refuse = false}) {
    final (action, id, workspace, cwd, harness, completer) = pendingTabs
        .removeAt(0);
    if (refuse) {
      completer.complete(null);
      return;
    }
    _apply(action, id, workspace, cwd, harness);
    completer.complete(_state);
  }

  void releaseAllTabs() {
    while (pendingTabs.isNotEmpty) {
      releaseTab();
    }
  }

  void _apply(
    TerminalTabAction action,
    String? id,
    String? workspace,
    String? cwd,
    String? harness,
  ) {
    switch (action) {
      case TerminalTabAction.select:
        tabs = [for (final tab in tabs) tab.copyWith(active: tab.id == id)];
      case TerminalTabAction.newTab:
        final space = (workspace != null && workspace.isNotEmpty)
            ? workspace
            : (cwd ?? '');
        final label = space.isEmpty
            ? ''
            : tabs
                  .firstWhere(
                    (tab) => tab.workspace == space,
                    orElse: () => const TerminalTab(id: '', title: ''),
                  )
                  .workspaceLabel;
        tabs = [
          for (final tab in tabs) tab.copyWith(active: false),
          TerminalTab(
            id: '${tabs.length + 1}',
            title: 'new',
            workspace: space,
            workspaceLabel: label,
            active: true,
          ),
        ];
      case TerminalTabAction.close:
        final index = tabs.indexWhere((tab) => tab.id == id);
        if (index < 0) {
          return;
        }
        final wasActive = tabs[index].active;
        tabs = [...tabs]..removeAt(index);
        if (wasActive && tabs.isNotEmpty) {
          final next = index < tabs.length ? index : tabs.length - 1;
          tabs[next] = tabs[next].copyWith(active: true);
        }
    }
  }

  @override
  Future<TermState?> fetchState() {
    stateCalls += 1;
    if (!holdState) {
      return Future.value(_state);
    }
    final completer = Completer<TermState?>();
    pendingStates.add((_state, completer));
    return completer.future;
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? cwd,
    String? harness,
    String? prompt,
  }) {
    if (failTabs) {
      throw StateError('the node dropped the tab action');
    }
    if (!holdTabs) {
      _apply(action, id, workspace, cwd, harness);
      return Future.value(_state);
    }
    final completer = Completer<TermState?>();
    pendingTabs.add((action, id, workspace, cwd, harness, completer));
    return completer.future;
  }

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  void resetCtrlBackoff() {}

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
  ValueListenable<TunnelRoute?>? get tunnelRoute => route;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> close() async {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1);

  @override
  Future<SftpSession> openSftp() async {
    throw UnimplementedError();
  }
}
