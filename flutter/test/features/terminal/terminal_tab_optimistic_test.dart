import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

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

    test(
      'invokes onTabCloseStarted immediately and onTabCloseRolledBack only on failure',
      () async {
        final started = <String>[];
        final rolledBack = <String>[];
        final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
        final controller = await _connected(
          session,
          onTabCloseStarted: started.add,
          onTabCloseRolledBack: rolledBack.add,
        );
        session.holdTabs = true;

        // 1. Successful close fires onTabCloseStarted, never onTabCloseRolledBack.
        final okFuture = controller.closeTab('@2');
        expect(started, ['@2']);
        expect(rolledBack, isEmpty);

        session.releaseTab();
        expect(await okFuture, isTrue);
        expect(rolledBack, isEmpty);

        // 2. Refused close fires onTabCloseStarted then onTabCloseRolledBack.
        final failFuture = controller.closeTab('@3');
        expect(started, ['@2', '@3']);
        expect(rolledBack, isEmpty);

        session.releaseTab(refuse: true);
        expect(await failFuture, isFalse);
        expect(rolledBack, ['@3']);
      },
    );

    test(
      'pipelined closeTab partial failure rolls back only surviving closed tabs',
      () async {
        final started = <String>[];
        final rolledBack = <String>[];
        final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
        final controller = await _connected(
          session,
          onTabCloseStarted: started.add,
          onTabCloseRolledBack: rolledBack.add,
        );
        session.holdTabs = true;

        final closeTwo = controller.closeTab('@2');
        final closeThree = controller.closeTab('@3');
        expect(started, ['@2', '@3']);
        expect(rolledBack, isEmpty);

        // First close fails (not last); second close succeeds with @2 still live.
        session.releaseTab(refuse: true);
        expect(await closeTwo, isFalse);
        expect(rolledBack, isEmpty);

        session.releaseTab();
        expect(await closeThree, isTrue);
        expect(controller.tabs.map((t) => t.id), ['@1', '@2']);
        expect(rolledBack, ['@2']);
      },
    );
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

      final done = controller.newTab(cwd: '/work/web', harness: 'claude');
      expect(controller.tabs, hasLength(3));
      final placeholder = controller.tabs[2];
      expect(TerminalSessionController.isPendingTabId(placeholder.id), isTrue);
      expect(placeholder.active, isTrue);
      expect(placeholder.workspace, '/work/web');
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
      'newTab placeholder groups by cwd for folder-grouped muxers',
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
        expect(rexSession.pendingTabs.single.$3, '/work/alpha');
        rexSession.releaseTab();
        expect(await rexDone, isTrue);
      },
    );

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
    (TerminalSessionController, _GatedAuxSession) withStalePoll(
      FakeAsync async, {
      String cwdValue = '',
    }) {
      final session = _GatedAuxSession(
        muxer: 'zellij',
        cwdValue: cwdValue,
        tabs: _threeTabs(),
      );
      final controller = _connectedSync(
        async,
        session,
        cpuWarmupDelay: const Duration(milliseconds: 40),
      );
      session.holdState = true;
      async.elapse(const Duration(milliseconds: 40));
      expect(session.pendingStates, hasLength(1));
      session.holdTabs = true;
      return (controller, session);
    }

    test('does not revert selectTab', () {
      fakeAsync((async) {
        final (controller, session) = withStalePoll(async);
        try {
          unawaited(controller.selectTab('@3'));
          session.releaseState();
          async.flushMicrotasks();
          expect(controller.activeTab?.id, '@3');
          session.releaseAllTabs();
          async.flushMicrotasks();
          expect(controller.activeTab?.id, '@3');
        } finally {
          controller.dispose();
        }
      });
    });

    test('does not revert closeTab', () {
      fakeAsync((async) {
        final (controller, session) = withStalePoll(async);
        try {
          unawaited(controller.closeTab('@2'));
          session.releaseState();
          async.flushMicrotasks();
          expect(controller.tabs.map((tab) => tab.id), ['@1', '@3']);
          session.releaseAllTabs();
          async.flushMicrotasks();
          expect(controller.tabs.map((tab) => tab.id), ['@1', '@3']);
        } finally {
          controller.dispose();
        }
      });
    });

    test('does not revert newTab or optimistic cwd/placeholder', () {
      fakeAsync((async) {
        final (controller, session) = withStalePoll(
          async,
          cwdValue: '/work/old',
        );
        try {
          unawaited(controller.newTab());
          expect(controller.cwd, isNull);
          expect(controller.cwdPlaceholder, '~');
          session.releaseState();
          async.flushMicrotasks();
          expect(controller.tabs, hasLength(4));
          expect(
            TerminalSessionController.isPendingTabId(controller.activeTab!.id),
            isTrue,
          );
          expect(controller.cwd, isNull);
          expect(controller.cwdPlaceholder, '~');
          session.releaseAllTabs();
          async.flushMicrotasks();
          expect(controller.tabs.map((tab) => tab.id), ['@1', '@2', '@3', '4']);
        } finally {
          controller.dispose();
        }
      });
    });

    test('still applies the non-tab fields without reverting optimistic cwd', () {
      fakeAsync((async) {
        final (controller, session) = withStalePoll(async);
        try {
          unawaited(controller.selectTab('@3'));
          session.muxer = 'zellij';
          const stats = NodeStats(cpu: 42, mem: 55, disk: 66);
          session.pendingStates.single.$2.complete(
            TermState(
              cwd: '/srv',
              stats: stats,
              muxer: 'zellij',
              tabs: _threeTabs(),
            ),
          );
          session.pendingStates.clear();
          async.flushMicrotasks();
          expect(controller.nodeStats, stats);
          expect(controller.cwd, isNull);
          expect(controller.activeTab?.id, '@3');
          session.releaseAllTabs();
          async.flushMicrotasks();
        } finally {
          controller.dispose();
        }
      });
    });

    test('a stale poll after a refusal still reconciles', () {
      fakeAsync((async) {
        final (controller, session) = withStalePoll(async);
        try {
          bool? ok;
          unawaited(controller.closeTab('@2').then((v) => ok = v));
          session.releaseTab(refuse: true);
          async.flushMicrotasks();
          expect(ok, isFalse);
          // The poll on the wire left before the close; it must not count as
          // the rollback, and a fresh one follows it.
          session.holdState = false;
          session.releaseState();
          async.flushMicrotasks();
          expect(controller.tabs.map((tab) => tab.id), ['@1', '@2', '@3']);
        } finally {
          controller.dispose();
        }
      });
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

  group('optimistic header cwd and parallel branch lookup', () {
    test('newTab with explicit cwd updates header immediately and resolves branch in parallel without duplicate git exec', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        cwdValue: '/work/web',
        tabs: const [
          TerminalTab(
            id: '1',
            title: 'web',
            workspace: '/work/web',
            active: true,
          ),
        ],
      );
      session.execResults[gitCmd('/work/web', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'main\n', stderr: '', exitCode: 0);
      session.execResults[gitCmd('/work/api', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'feat/api\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      expect(controller.cwd, '/work/web');
      expect(controller.gitBranch, 'main');
      session.commands.clear();
      session.holdTabs = true;

      final done = controller.newTab(cwd: '/work/api/', harness: 'claude');
      // Immediately reflects normalized cwd and clears old branch.
      expect(controller.cwd, '/work/api');
      expect(controller.cwdPlaceholder, isNull);
      expect(controller.gitBranch, isNull);
      // Git lookup started in parallel before tabAction replied.
      await _settle();
      expect(
        session.commands,
        [gitCmd('/work/api', 'rev-parse --abbrev-ref HEAD')],
      );
      expect(controller.gitBranch, 'feat/api');

      // Reply arrives with matching cwd: keeps branch and does not re-run git.
      session.releaseTab(cwdOverride: '/work/api');
      expect(await done, isTrue);
      await _settle();
      expect(controller.cwd, '/work/api');
      expect(controller.gitBranch, 'feat/api');
      expect(
        session.commands
            .where((c) => c == gitCmd('/work/api', 'rev-parse --abbrev-ref HEAD'))
            .length,
        1,
      );
    });

    test('newTab in the same cwd keeps branch without flicker or duplicate git exec', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        cwdValue: '/work/web',
        tabs: const [
          TerminalTab(
            id: '1',
            title: 'web',
            workspace: '/work/web',
            active: true,
          ),
        ],
      );
      session.execResults[gitCmd('/work/web', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'main\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      expect(controller.cwd, '/work/web');
      expect(controller.gitBranch, 'main');
      session.commands.clear();
      session.holdTabs = true;

      final done = controller.newTab(cwd: '/work/web');
      expect(controller.cwd, '/work/web');
      expect(controller.gitBranch, 'main');
      expect(session.commands, isEmpty);

      session.releaseTab(cwdOverride: '/work/web');
      expect(await done, isTrue);
      await _settle();
      expect(controller.cwd, '/work/web');
      expect(controller.gitBranch, 'main');
      expect(session.commands, isEmpty);
    });

    test('newTab without cwd shows ~ placeholder, skips git, preserves across empty reply, and replaces on live cwd', () async {
      final session = _GatedAuxSession(
        muxer: 'zellij',
        cwdValue: '/work/web',
        tabs: _threeTabs(),
      );
      session.execResults[gitCmd('/work/web', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'main\n', stderr: '', exitCode: 0);
      session.execResults[gitCmd('/home/dev', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'dotfiles\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      expect(controller.cwd, '/work/web');
      expect(controller.gitBranch, 'main');
      session.commands.clear();
      session.holdTabs = true;

      final done = controller.newTab();
      expect(controller.cwd, isNull);
      expect(controller.cwdPlaceholder, '~');
      expect(controller.gitBranch, isNull);
      await _settle();
      expect(session.commands, isEmpty);

      // Node's newTab reply reports empty cwd while shell spawns -> keep '~'.
      session.releaseTab(cwdOverride: '');
      expect(await done, isTrue);
      expect(controller.cwd, isNull);
      expect(controller.cwdPlaceholder, '~');
      expect(session.commands, isEmpty);

      // Subsequent live poll reports the real home directory.
      session.cwdValue = '/home/dev';
      controller.refreshState();
      await _settle();
      expect(controller.cwd, '/home/dev');
      expect(controller.cwdPlaceholder, isNull);
      expect(controller.gitBranch, 'dotfiles');
    });

    test('newTab with explicit cwd preserves optimistic cwd and branch across empty reply', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        cwdValue: '/work/web',
        tabs: const [
          TerminalTab(id: '1', title: 'web', active: true),
        ],
      );
      session.execResults[gitCmd('/work/api', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'develop\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      session.holdTabs = true;

      final done = controller.newTab(cwd: '/work/api');
      await _settle();
      expect(controller.cwd, '/work/api');
      expect(controller.gitBranch, 'develop');

      // Shell hasn't reported cwd yet in the newTab reply.
      session.releaseTab(cwdOverride: '');
      expect(await done, isTrue);
      expect(controller.cwd, '/work/api');
      expect(controller.gitBranch, 'develop');

      // Live poll later reports a different actual cwd -> updates cleanly.
      session.cwdValue = '/work/actual';
      controller.refreshState();
      await _settle();
      expect(controller.cwd, '/work/actual');
      expect(controller.gitBranch, isNull);
    });

    test('refused newTab rolls back cwd, placeholder, and restores previous branch', () async {
      final session = _GatedAuxSession(
        muxer: 'zellij',
        cwdValue: '/work/web',
        tabs: _threeTabs(),
      );
      session.execResults[gitCmd('/work/web', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'main\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      expect(controller.cwd, '/work/web');
      expect(controller.gitBranch, 'main');
      session.holdTabs = true;

      final done = controller.newTab();
      expect(controller.tabs, hasLength(4));
      expect(controller.cwd, isNull);
      expect(controller.cwdPlaceholder, '~');
      expect(controller.gitBranch, isNull);

      session.releaseTab(refuse: true);
      expect(await done, isFalse);
      await _settle();
      expect(controller.tabs.map((tab) => tab.id), ['@1', '@2', '@3']);
      expect(controller.activeTab?.id, '@1');
      expect(controller.cwd, '/work/web');
      expect(controller.cwdPlaceholder, isNull);
      expect(controller.gitBranch, 'main');
    });

    test('selectTab uses remembered cwd, workspace path, cwdLabel fallback, or clears unknown dir', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        cwdValue: '/work/alpha/sub',
        tabs: const [
          TerminalTab(
            id: 't1',
            title: 'alpha',
            workspace: 'w1',
            active: true,
          ),
          TerminalTab(
            id: 't2',
            title: 'beta',
            workspace: '/work/beta',
          ),
          TerminalTab(
            id: 't3',
            title: 'gamma',
            workspace: 'w3',
            cwdLabel: 'gamma-dir',
          ),
          TerminalTab(
            id: 't4',
            title: 'unknown',
          ),
        ],
      );
      session.execResults[gitCmd('/work/alpha/sub', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'alpha-br\n', stderr: '', exitCode: 0);
      session.execResults[gitCmd('/work/beta', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'beta-br\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      expect(controller.cwd, '/work/alpha/sub');
      expect(controller.gitBranch, 'alpha-br');
      session.holdTabs = true;

      // 1. Switch to t2 (absolute workspace) -> immediate cwd + parallel branch.
      final toT2 = controller.selectTab('t2');
      expect(controller.cwd, '/work/beta');
      expect(controller.cwdPlaceholder, isNull);
      await _settle();
      expect(controller.gitBranch, 'beta-br');
      session.releaseTab(cwdOverride: '/work/beta');
      expect(await toT2, isTrue);

      // 2. Switch back to t1 (non-path workspace 'w1', but remembered in _tabCwds).
      final toT1 = controller.selectTab('t1');
      expect(controller.cwd, '/work/alpha/sub');
      expect(controller.cwdPlaceholder, isNull);
      await _settle();
      expect(controller.gitBranch, 'alpha-br');
      session.releaseTab(cwdOverride: '/work/alpha/sub');
      expect(await toT1, isTrue);

      // 3. Switch to t3 (only cwdLabel known) -> placeholder, no git lookup.
      session.commands.clear();
      final toT3 = controller.selectTab('t3');
      expect(controller.cwd, isNull);
      expect(controller.cwdPlaceholder, 'gamma-dir');
      expect(controller.gitBranch, isNull);
      await _settle();
      expect(session.commands, isEmpty);
      session.releaseTab(cwdOverride: '/work/gamma-dir');
      expect(await toT3, isTrue);
      expect(controller.cwd, '/work/gamma-dir');
      expect(controller.cwdPlaceholder, isNull);

      // 4. Switch to t4 (completely unknown dir) -> clears stale cwd/branch.
      final toT4 = controller.selectTab('t4');
      expect(controller.cwd, isNull);
      expect(controller.cwdPlaceholder, isNull);
      expect(controller.gitBranch, isNull);
      session.releaseTab(cwdOverride: '/work/t4');
      expect(await toT4, isTrue);
      expect(controller.cwd, '/work/t4');
    });

    test('refused selectTab rolls back cwd and branch', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        cwdValue: '/work/alpha',
        tabs: const [
          TerminalTab(
            id: 't1',
            title: 'alpha',
            workspace: '/work/alpha',
            active: true,
          ),
          TerminalTab(
            id: 't2',
            title: 'beta',
            workspace: '/work/beta',
          ),
        ],
      );
      session.execResults[gitCmd('/work/alpha', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'main\n', stderr: '', exitCode: 0);
      session.execResults[gitCmd('/work/beta', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'feat\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      expect(controller.cwd, '/work/alpha');
      expect(controller.gitBranch, 'main');
      session.holdTabs = true;

      final done = controller.selectTab('t2');
      expect(controller.cwd, '/work/beta');
      await _settle();
      expect(controller.gitBranch, 'feat');

      session.releaseTab(refuse: true);
      expect(await done, isFalse);
      await _settle();
      expect(controller.cwd, '/work/alpha');
      expect(controller.gitBranch, 'main');
    });

    test('closeTab updates header cwd for active tab, clears on last tab, and ignores inactive tab', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        cwdValue: '/work/one',
        tabs: const [
          TerminalTab(
            id: 't1',
            title: 'one',
            workspace: '/work/one',
            active: true,
          ),
          TerminalTab(
            id: 't2',
            title: 'two',
            workspace: '/work/two',
          ),
          TerminalTab(
            id: 't3',
            title: 'three',
            cwdLabel: 'three-dir',
          ),
        ],
      );
      session.execResults[gitCmd('/work/one', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'br-1\n', stderr: '', exitCode: 0);
      session.execResults[gitCmd('/work/two', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'br-2\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      expect(controller.cwd, '/work/one');
      expect(controller.gitBranch, 'br-1');
      session.holdTabs = true;

      // Closing inactive t3 does NOT touch cwd or branch.
      final closeInactive = controller.closeTab('t3');
      expect(controller.cwd, '/work/one');
      expect(controller.gitBranch, 'br-1');
      session.releaseTab(cwdOverride: '/work/one');
      expect(await closeInactive, isTrue);

      // Closing active t1 focuses t2 -> immediately updates cwd and resolves branch.
      final closeActive = controller.closeTab('t1');
      expect(controller.activeTab?.id, 't2');
      expect(controller.cwd, '/work/two');
      await _settle();
      expect(controller.gitBranch, 'br-2');
      session.releaseTab(cwdOverride: '/work/two');
      expect(await closeActive, isTrue);

      // Closing the last active tab clears cwd, placeholder, and branch.
      final closeLast = controller.closeTab('t2');
      expect(controller.cwd, isNull);
      expect(controller.cwdPlaceholder, isNull);
      expect(controller.gitBranch, isNull);
      session.releaseTab(cwdOverride: '');
      expect(await closeLast, isTrue);
    });

    test('refused active closeTab rolls back cwd and branch', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        cwdValue: '/work/one',
        tabs: const [
          TerminalTab(
            id: 't1',
            title: 'one',
            workspace: '/work/one',
            active: true,
          ),
          TerminalTab(
            id: 't2',
            title: 'two',
            workspace: '/work/two',
          ),
        ],
      );
      session.execResults[gitCmd('/work/one', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'br-1\n', stderr: '', exitCode: 0);
      session.execResults[gitCmd('/work/two', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'br-2\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      session.holdTabs = true;

      final done = controller.closeTab('t1');
      expect(controller.cwd, '/work/two');
      await _settle();
      expect(controller.gitBranch, 'br-2');

      session.releaseTab(refuse: true);
      expect(await done, isFalse);
      await _settle();
      expect(controller.activeTab?.id, 't1');
      expect(controller.cwd, '/work/one');
      expect(controller.gitBranch, 'br-1');
    });

    test('selectTab uses tab.cwd (absolute path with parallel branch, or tilde basename placeholder)', () async {
      final session = _GatedAuxSession(
        muxer: 'herdr',
        cwdValue: '/work/one',
        tabs: const [
          TerminalTab(
            id: 't1',
            title: 'one',
            workspace: 'w1',
            cwd: '/work/one',
            active: true,
          ),
          TerminalTab(
            id: 't2',
            title: 'two',
            workspace: 'w2',
            cwd: '/work/two',
          ),
          TerminalTab(
            id: 't3',
            title: 'three',
            workspace: 'w3',
            cwd: '~/Projects/three-app',
          ),
        ],
      );
      session.execResults[gitCmd('/work/one', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'main\n', stderr: '', exitCode: 0);
      session.execResults[gitCmd('/work/two', 'rev-parse --abbrev-ref HEAD')] =
          const ExecOutput(stdout: 'feat/two\n', stderr: '', exitCode: 0);

      final controller = await _connected(session);
      expect(controller.cwd, '/work/one');
      expect(controller.gitBranch, 'main');
      session.holdTabs = true;

      // Absolute tab.cwd sets full cwd and starts branch resolution immediately.
      final toTwo = controller.selectTab('t2');
      expect(controller.cwd, '/work/two');
      expect(controller.cwdPlaceholder, isNull);
      await _settle();
      expect(controller.gitBranch, 'feat/two');
      session.releaseTab(cwdOverride: '/work/two');
      expect(await toTwo, isTrue);

      // Tilde-collapsed tab.cwd sets its basename as cwdPlaceholder without
      // polluting cwd or issuing git commands.
      final execBefore = session.commands.length;
      final toThree = controller.selectTab('t3');
      expect(controller.cwd, isNull);
      expect(controller.cwdPlaceholder, 'three-app');
      expect(controller.gitBranch, isNull);
      await _settle();
      expect(session.commands.length, execBefore);
      session.releaseTab(cwdOverride: '/home/dev/Projects/three-app');
      expect(await toThree, isTrue);
      expect(controller.cwd, '/home/dev/Projects/three-app');
      expect(controller.cwdPlaceholder, isNull);
    });
  });

  group('tab selector sheet', () {
    testWidgets('swiping a row away while the close is pending is clean', (
      tester,
    ) async {
      final session = _GatedAuxSession(muxer: 'zellij', tabs: _threeTabs());
      final controller = TerminalSessionController(
        host: buildHost('tabs'),
        repository: FakeTerminalRepository.immediate(session),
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
        repository: FakeTerminalRepository.immediate(session),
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

    testWidgets(
      'swiping a snapshot tab row during pre-live-state dismisses immediately and restores on refusal',
      (tester) async {
        final session = _GatedAuxSession(
          muxer: 'herdr',
          tabs: _threeTabs(),
        )
          ..holdState = true
          ..holdTabs = true;
        final controller = TerminalSessionController(
          host: buildHost('snapshot-swipe'),
          repository: FakeTerminalRepository.immediate(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
          snapshotAgents: _snapshotAgents(),
        );
        await controller.connect();
        await tester.pump();
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.isCtrlDegraded, isFalse);
        expect(controller.tabs.map((t) => t.id), ['@1', '@2', '@3']);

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

        // Swipe @2 away while initial live poll has not landed yet: must
        // dismiss immediately without waiting for RPC or throwing a Dismissible
        // assertion error.
        await tester.drag(
          find.byKey(terminalTabRowKey('@2')),
          const Offset(-500, 0),
        );
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(session.pendingTabs, hasLength(1));
        expect(find.byKey(terminalTabRowKey('@2')), findsNothing);
        expect(find.text('2 tabs'), findsOneWidget);

        // Refusing the close restores the snapshot tab row cleanly.
        session.releaseTab(refuse: true);
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(find.byKey(terminalTabRowKey('@2')), findsOneWidget);
        expect(find.text('3 tabs'), findsOneWidget);
        expect(controller.isUsingSnapshotTabs, isTrue);

        await tester.pumpWidget(const SizedBox());
        controller.dispose();
      },
    );
  });

  group('optimistic snapshot tab mutations (pre-live-state)', () {
    test(
      'selectTab immediately activates snapshot tab and reconciles on reply or rolls back on refusal',
      () async {
        final session = _GatedAuxSession(
          muxer: 'herdr',
          tabs: _threeTabs(),
        )
          ..holdState = true
          ..holdTabs = true;
        final controller = await _connectedPreLive(session);

        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.isCtrlDegraded, isFalse);
        expect(controller.activeTab, isNull);

        // 1. Refused selectTab activates optimistically, then rolls back cleanly
        // without polluting live _tabs.
        final refused = controller.selectTab('@2');
        expect(controller.activeTab?.id, '@2');
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.switchingTabId, '@2');
        expect(controller.tabs.map((t) => t.id), ['@1', '@2', '@3']);
        expect(controller.tabs[1].active, isTrue);

        session.releaseTab(refuse: true);
        expect(await refused, isFalse);
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.activeTab, isNull);
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.tabs.every((t) => !t.active), isTrue);

        // 2. Successful selectTab activates optimistically, then reconciles to
        // live TermState on reply.
        final ok = controller.selectTab('@3');
        expect(controller.activeTab?.id, '@3');
        expect(controller.isSwitchingTab, isTrue);

        session.releaseTab();
        expect(await ok, isTrue);
        expect(controller.isUsingSnapshotTabs, isFalse);
        expect(controller.muxer, 'herdr');
        expect(controller.activeTab?.id, '@3');
        expect(controller.tabs.map((t) => t.id), ['@1', '@2', '@3']);
      },
    );

    test(
      'newTab immediately appends pending placeholder during pre-live-state and reconciles or rolls back',
      () async {
        final session = _GatedAuxSession(
          muxer: 'herdr',
          tabs: _threeTabs(),
        )
          ..holdState = true
          ..holdTabs = true;
        final controller = await _connectedPreLive(session);

        // 1. Refused newTab inserts pending tab then rolls back cleanly.
        final refused = controller.newTab(harness: 'claude');
        expect(controller.tabs, hasLength(4));
        expect(
          TerminalSessionController.isPendingTabId(controller.tabs.last.id),
          isTrue,
        );
        expect(controller.tabs.last.active, isTrue);
        expect(controller.tabs.last.title, 'claude');
        expect(controller.activeTab, controller.tabs.last);

        session.releaseTab(refuse: true);
        expect(await refused, isFalse);
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.tabs.map((t) => t.id), ['@1', '@2', '@3']);
        expect(controller.activeTab, isNull);

        // 2. Successful newTab inserts pending tab then reconciles with reply.
        final ok = controller.newTab(harness: 'codex');
        expect(controller.tabs, hasLength(4));
        expect(
          TerminalSessionController.isPendingTabId(controller.tabs.last.id),
          isTrue,
        );
        expect(controller.tabs.last.title, 'codex');

        session.releaseTab();
        expect(await ok, isTrue);
        expect(controller.isUsingSnapshotTabs, isFalse);
        expect(controller.tabs.map((t) => t.id), ['@1', '@2', '@3', '4']);
        expect(controller.activeTab?.id, '4');
      },
    );

    test(
      'closeTab removes snapshot tab immediately, fires close callbacks, and restores on refusal',
      () async {
        final started = <String>[];
        final rolledBack = <String>[];
        final session = _GatedAuxSession(
          muxer: 'herdr',
          tabs: _threeTabs(),
        )
          ..holdState = true
          ..holdTabs = true;
        final controller = await _connectedPreLive(
          session,
          onTabCloseStarted: started.add,
          onTabCloseRolledBack: rolledBack.add,
        );

        // 1. Refused close removes optimistically and fires onTabCloseStarted;
        // refusal restores _snapshotTabs and fires onTabCloseRolledBack.
        final refused = controller.closeTab('@2');
        expect(controller.tabs.map((t) => t.id), ['@1', '@3']);
        expect(started, ['@2']);
        expect(rolledBack, isEmpty);

        session.releaseTab(refuse: true);
        expect(await refused, isFalse);
        expect(controller.isUsingSnapshotTabs, isTrue);
        expect(controller.tabs.map((t) => t.id), ['@1', '@2', '@3']);
        expect(rolledBack, ['@2']);

        // 2. Successful close removes optimistically and reconciles with reply
        // without firing onTabCloseRolledBack.
        final ok = controller.closeTab('@3');
        expect(controller.tabs.map((t) => t.id), ['@1', '@2']);
        expect(started, ['@2', '@3']);

        session.releaseTab();
        expect(await ok, isTrue);
        expect(controller.isUsingSnapshotTabs, isFalse);
        expect(controller.tabs.map((t) => t.id), ['@1', '@2']);
        expect(rolledBack, ['@2']);
      },
    );

    test(
      'stale updateSnapshotAgents and stale initial poll do not overwrite in-flight optimistic snapshot tabs',
      () async {
        final session = _GatedAuxSession(
          muxer: 'herdr',
          tabs: _threeTabs(),
        )
          ..holdState = true
          ..holdTabs = true;
        final controller = await _connectedPreLive(session);
        expect(session.pendingStates, hasLength(1));

        // Close @2 optimistically while initial poll is still in flight.
        final closeFuture = controller.closeTab('@2');
        expect(controller.tabs.map((t) => t.id), ['@1', '@3']);

        // A stale room_watch snapshot update arrives with @2 still present
        // (and a new @4). It must NOT overwrite the in-flight optimistic list.
        controller.updateSnapshotAgents(const [
          RoomAgent(
            tab: '@1',
            title: 'tab @1',
            status: AgentStatus(state: AgentState.working),
          ),
          RoomAgent(
            tab: '@2',
            title: 'tab @2',
            status: AgentStatus(state: AgentState.working),
          ),
          RoomAgent(
            tab: '@3',
            title: 'tab @3',
            status: AgentStatus(state: AgentState.working),
          ),
          RoomAgent(
            tab: '@4',
            title: 'tab @4',
            status: AgentStatus(state: AgentState.working),
          ),
        ]);
        expect(controller.tabs.map((t) => t.id), ['@1', '@3']);

        // Even if the initial stale state poll lands before closeTab replies,
        // tabs must NOT flicker to empty or revert @2.
        session.releaseState();
        await _settle();
        expect(controller.tabs.map((t) => t.id), ['@1', '@3']);

        // Once closeTab replies, live state takes over cleanly.
        session.releaseTab();
        expect(await closeFuture, isTrue);
        expect(controller.isUsingSnapshotTabs, isFalse);
        expect(controller.tabs.map((t) => t.id), ['@1', '@3']);
      },
    );

    test(
      'stale initial poll landing before refused snapshot closeTab rolls back to live tabs instead of empty',
      () async {
        final session = _GatedAuxSession(muxer: 'herdr', tabs: _threeTabs())
          ..holdState = true
          ..holdTabs = true;
        final controller = await _connectedPreLive(session);

        final closeFuture = controller.closeTab('@2');
        expect(controller.tabs.map((t) => t.id), ['@1', '@3']);

        // Initial poll lands while closeTab is still in flight (applyTabs == false),
        // flipping isUsingSnapshotTabs to false.
        session.releaseState();
        await _settle();
        expect(controller.isUsingSnapshotTabs, isFalse);
        expect(controller.tabs.map((t) => t.id), ['@1', '@3']);

        // Now closeTab is refused and rolls back: live tabs must remain visible,
        // never dropping to [].
        session.releaseTab(refuse: true);
        expect(await closeFuture, isFalse);
        expect(controller.tabs.map((t) => t.id), ['@1', '@2', '@3']);
      },
    );

    test(
      'closing the last snapshot tab empties tabs immediately and restores on refusal',
      () async {
        final session = _GatedAuxSession(
          muxer: 'herdr',
          tabs: const [TerminalTab(id: '@1', title: 'tab @1', active: true)],
        )
          ..holdState = true
          ..holdTabs = true;
        final controller = TerminalSessionController(
          host: buildHost('optimistic-last-snapshot'),
          repository: FakeTerminalRepository.immediate(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
          snapshotAgents: const [
            RoomAgent(
              tab: '@1',
              title: 'tab @1',
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        );
        addTearDown(controller.dispose);
        await controller.connect();
        await _settle();
        expect(controller.isUsingSnapshotTabs, isTrue);

        final closeFuture = controller.closeTab('@1');
        expect(controller.tabs, isEmpty);

        session.releaseTab(refuse: true);
        expect(await closeFuture, isFalse);
        expect(controller.tabs.map((t) => t.id), ['@1']);
      },
    );

    testWidgets(
      'swiping a snapshot tab row while disconnected does not crash Dismissible',
      (tester) async {
        final session = _GatedAuxSession(muxer: 'herdr', tabs: _threeTabs());
        final controller = TerminalSessionController(
          host: buildHost('disconnected-snapshot'),
          repository: FakeTerminalRepository.immediate(session),
          statePollInterval: const Duration(hours: 1),
          cpuWarmupDelay: const Duration(hours: 1),
          snapshotAgents: _snapshotAgents(),
        );
        addTearDown(controller.dispose);
        // Never connected: isConnected == false, isCtrlDegraded == false,
        // isUsingSnapshotTabs == true.
        expect(controller.isConnected, isFalse);
        expect(controller.isCtrlDegraded, isFalse);
        expect(controller.isUsingSnapshotTabs, isTrue);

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
        expect(find.byKey(terminalTabRowKey('@2')), findsOneWidget);
      },
    );
  });
}

List<TerminalTab> _threeTabs({String active = '@1'}) => [
  for (final id in const ['@1', '@2', '@3'])
    TerminalTab(id: id, title: 'tab $id', active: id == active),
];

List<RoomAgent> _snapshotAgents() => const [
  RoomAgent(
    tab: '@1',
    title: 'tab @1',
    status: AgentStatus(state: AgentState.working),
  ),
  RoomAgent(
    tab: '@2',
    title: 'tab @2',
    status: AgentStatus(state: AgentState.working),
  ),
  RoomAgent(
    tab: '@3',
    title: 'tab @3',
    status: AgentStatus(state: AgentState.working),
  ),
];

Future<TerminalSessionController> _connectedPreLive(
  _GatedAuxSession session, {
  void Function(String tabId)? onTabCloseStarted,
  void Function(String tabId)? onTabCloseRolledBack,
}) async {
  final controller = TerminalSessionController(
    host: buildHost('optimistic-snapshot'),
    repository: FakeTerminalRepository.immediate(session),
    statePollInterval: const Duration(hours: 1),
    cpuWarmupDelay: const Duration(hours: 1),
    snapshotAgents: _snapshotAgents(),
    onTabCloseStarted: onTabCloseStarted,
    onTabCloseRolledBack: onTabCloseRolledBack,
  );
  addTearDown(controller.dispose);
  await controller.connect();
  await _settle();
  expect(controller.isUsingSnapshotTabs, isTrue);
  expect(controller.isCtrlDegraded, isFalse);
  return controller;
}

Future<TerminalSessionController> _connected(
  _GatedAuxSession session, {
  Duration cpuWarmupDelay = const Duration(hours: 1),
  void Function(String tabId)? onTabCloseStarted,
  void Function(String tabId)? onTabCloseRolledBack,
}) async {
  final controller = TerminalSessionController(
    host: buildHost('optimistic'),
    repository: FakeTerminalRepository.immediate(session),
    statePollInterval: const Duration(hours: 1),
    cpuWarmupDelay: cpuWarmupDelay,
    onTabCloseStarted: onTabCloseStarted,
    onTabCloseRolledBack: onTabCloseRolledBack,
  );
  addTearDown(controller.dispose);
  await controller.connect();
  await _settle();
  expect(controller.tabs, isNotEmpty);
  return controller;
}

TerminalSessionController _connectedSync(
  FakeAsync async,
  _GatedAuxSession session, {
  Duration cpuWarmupDelay = const Duration(hours: 1),
}) {
  final controller = TerminalSessionController(
    host: buildHost('optimistic'),
    repository: FakeTerminalRepository.immediate(session),
    statePollInterval: const Duration(hours: 1),
    cpuWarmupDelay: cpuWarmupDelay,
  );
  unawaited(controller.connect());
  async.flushMicrotasks();
  expect(controller.tabs, isNotEmpty);
  return controller;
}

Future<void> _settle() => pumpEventQueue();

/// A node whose state polls and tab actions can be parked and released one by
/// one, to stage the races between them. A parked poll answers with the
/// snapshot taken when it was asked (what the node saw then); a parked tab
/// action is applied to the node's tabs when it is released.
class _GatedAuxSession implements SshTerminalSession, SshSessionAux {
  _GatedAuxSession({
    required this.muxer,
    required List<TerminalTab> tabs,
    this.cwdValue = '',
    this.route,
  }) : tabs = List.of(tabs);

  String muxer;
  List<TerminalTab> tabs;
  String cwdValue;
  final Map<String, ExecOutput> execResults = <String, ExecOutput>{};
  final List<String> commands = <String>[];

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
      Completer<TermState?>,
    )
  >
  pendingTabs = [];

  TermState get _state =>
      TermState(cwd: cwdValue, muxer: muxer, tabs: List.of(tabs));

  void releaseState() {
    final (snapshot, completer) = pendingStates.removeAt(0);
    completer.complete(snapshot);
  }

  void releaseTab({bool refuse = false, String? cwdOverride}) {
    final (action, id, cwd, harness, completer) = pendingTabs.removeAt(0);
    if (refuse) {
      completer.complete(null);
      return;
    }
    _apply(action, id, cwd, harness);
    if (cwdOverride != null) {
      cwdValue = cwdOverride;
    }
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
    String? cwd,
    String? harness,
  ) {
    switch (action) {
      case TerminalTabAction.select:
        tabs = [for (final tab in tabs) tab.copyWith(active: tab.id == id)];
      case TerminalTabAction.newTab:
        final space = cwd ?? '';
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
    String? cwd,
    String? harness,
    String? prompt,
  }) {
    if (failTabs) {
      throw StateError('the node dropped the tab action');
    }
    if (!holdTabs) {
      _apply(action, id, cwd, harness);
      return Future.value(_state);
    }
    final completer = Completer<TermState?>();
    pendingTabs.add((action, id, cwd, harness, completer));
    return completer.future;
  }

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  Future<void> releaseSize() async {}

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
