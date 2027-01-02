import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/git_changes.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_files_cache.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_optimistic_cwd_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_overlay_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_deps.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_runner.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_snapshot_helpers.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tap_action_handler.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_agent_web_overlay.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_switching_overlay.dart';
import 'package:vt/vt.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

void main() {
  setUp(() => addTearDown(installNoopWakelock()));

  group('optimistic closeTab', () {
    test('removes the tab before the tab action is answered', () async {
      final (session, c) = await _heldSetup();
      final done = c.closeTab('@2');
      expect(_ids(c), ['@1', '@3']);
      expect(c.activeTab?.id, '@1');
      expect(session.pendingTabRequests, hasLength(1));

      session.releaseNextTabAction();
      expect(await done, isTrue);
      expect(_ids(c), ['@1', '@3']);
    });

    test('closing the focused tab focuses its neighbour', () async {
      final (session, c) = await _heldSetup(tabs: _threeTabs(active: '@2'));
      unawaited(c.closeTab('@2'));
      expect(c.activeTab?.id, '@3');

      unawaited(c.closeTab('@3'));
      expect(_ids(c), ['@1']);
      expect(c.activeTab?.id, '@1');
      session.releaseAllTabActions();
      await _settle();
    });

    test('a refused close rolls back via a state poll', () async {
      final (session, c) = await _heldSetup();
      final calls = session.fetchStateCalls;

      final done = c.closeTab('@2');
      expect(_ids(c), ['@1', '@3']);

      session.releaseNextTabAction(refuse: true);
      expect(await done, isFalse);
      await _settle();
      expect(session.fetchStateCalls, greaterThan(calls));
      expect(_ids(c), ['@1', '@2', '@3']);
    });

    test('rapid closes do not flicker the second tab back', () async {
      final (session, c) = await _heldSetup();
      unawaited(c.closeTab('@2'));
      unawaited(c.closeTab('@3'));
      expect(_ids(c), ['@1']);
      final seen = <List<String>>[];
      c.addListener(() => seen.add(_ids(c)));

      session.releaseNextTabAction();
      await _settle();
      expect(_ids(c), ['@1']);

      session.releaseNextTabAction();
      await _settle();
      expect(_ids(c), ['@1']);
      expect(seen.where((ids) => ids.contains('@3')), isEmpty);
    });

    test(
      'invokes onTabCloseStarted immediately and onTabCloseRolledBack only on failure',
      () async {
        final started = <String>[];
        final rolledBack = <String>[];
        final (session, c) = await _heldSetup(
          onTabCloseStarted: started.add,
          onTabCloseRolledBack: rolledBack.add,
        );

        final ok = c.closeTab('@2');
        expect(started, ['@2']);
        expect(rolledBack, isEmpty);
        session.releaseNextTabAction();
        expect(await ok, isTrue);
        expect(rolledBack, isEmpty);

        final fail = c.closeTab('@3');
        expect(started, ['@2', '@3']);
        expect(rolledBack, isEmpty);
        session.releaseNextTabAction(refuse: true);
        expect(await fail, isFalse);
        expect(rolledBack, ['@3']);
      },
    );

    test(
      'pipelined closeTab partial failure rolls back only surviving closed tabs',
      () async {
        final started = <String>[];
        final rolledBack = <String>[];
        final (session, c) = await _heldSetup(
          onTabCloseStarted: started.add,
          onTabCloseRolledBack: rolledBack.add,
        );

        final closeTwo = c.closeTab('@2');
        final closeThree = c.closeTab('@3');
        expect(started, ['@2', '@3']);
        expect(rolledBack, isEmpty);

        session.releaseNextTabAction(refuse: true);
        expect(await closeTwo, isFalse);
        expect(rolledBack, isEmpty);

        session.releaseNextTabAction();
        expect(await closeThree, isTrue);
        expect(_ids(c), ['@1', '@2']);
        expect(rolledBack, ['@2']);
      },
    );
  });

  group('optimistic newTab', () {
    test(
      'appends a focused placeholder and reconciles with the reply',
      () async {
        final (session, c) = await _heldSetup(
          muxer: 'herdr',
          tabs: [
            _tab('1', 'agents', ws: 'w1', wsLabel: 'web', active: true),
            _tab('2', 'api', ws: 'w2', wsLabel: 'backend'),
          ],
        );

        final done = c.newTab(cwd: '/work/web', harness: 'claude');
        expect(c.tabs, hasLength(3));
        final p = c.tabs[1];
        expect(TerminalSessionController.isPendingTabId(p.id), isTrue);
        expect(
          (p.active, p.workspace, p.workspaceLabel, p.cwd, p.title),
          (true, 'w1', 'web', '/work/web', 'claude'),
        );
        expect(c.activeTab, p);
        expect(c.tabs.where((t) => t.active), hasLength(1));
        expect(session.pendingTabRequests.single.$1, TerminalTabAction.newTab);

        session.releaseNextTabAction();
        expect(await done, isTrue);
        expect(_ids(c), ['1', '2', '3']);
        expect(
          c.tabs.any((t) => TerminalSessionController.isPendingTabId(t.id)),
          isFalse,
        );
        expect(c.activeTab?.id, '3');
      },
    );

    test(
      'plain-shell placeholder title, folder-grouped muxer cwd grouping, and non-interactive placeholder',
      () async {
        final (session, c) = await _heldSetup();
        unawaited(c.newTab(harness: ''));
        final pending = c.tabs.last.id;
        expect(c.tabs.last.title, 'New tab');
        expect(c.tabs.last.workspace, '');
        expect(await c.closeTab(pending), isFalse);
        expect(await c.selectTab(pending), isFalse);
        expect(session.pendingTabRequests, hasLength(1));
        session.releaseAllTabActions();
        await _settle();

        final (rexSession, rex) = await _heldSetup(
          muxer: 'rex',
          tabs: [
            _tab(
              'b1',
              'zsh',
              ws: '/work/alpha',
              wsLabel: 'alpha',
              active: true,
            ),
            _tab('b2', 'vim', ws: '/work/beta', wsLabel: 'beta'),
          ],
        );
        final rexDone = rex.newTab(cwd: '/work/alpha', harness: 'codex');
        expect(rex.tabs, hasLength(3));
        expect(
          (
            rex.tabs[1].workspace,
            rex.tabs[1].workspaceLabel,
            rex.tabs[1].title,
          ),
          ('/work/alpha', 'alpha', 'codex'),
        );
        expect(rexSession.pendingTabRequests.single.$3, '/work/alpha');
        rexSession.releaseNextTabAction();
        expect(await rexDone, isTrue);
      },
    );
  });

  group('a pane switch is not a reconnect', () {
    test(
      'a failed selectTab leaves the session connected and the link up',
      () async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.peerRelay,
            rtt: Duration(milliseconds: 7),
            link: TunnelLink.up,
          ),
        );
        addTearDown(route.dispose);
        final session = _gatedAux(
          muxer: 'herdr',
          tabs: _threeTabs(),
          route: route,
        );
        final c = await _connected(session);
        expect(c.linkReconnecting, isFalse);

        session.failTabActions = true;
        expect(await c.selectTab('@2'), isFalse);
        expect(
          (c.isConnected, c.status, c.linkReconnecting, c.isReconnecting),
          (true, TerminalConnectionStatus.connected, false, false),
        );
      },
    );
  });

  group('stale state polls', () {
    void runWithStalePoll(
      void Function(
        FakeAsync,
        TerminalSessionController,
        ControllableAuxSession,
      )
      body, {
      String cwdValue = '',
    }) {
      fakeAsync((async) {
        final session = _gatedAux(
          muxer: 'zellij',
          cwdValue: cwdValue,
          tabs: _threeTabs(),
        );
        final c = _makeController(
          session,
          cpuWarmupDelay: const Duration(milliseconds: 40),
          registerTearDown: false,
        );
        try {
          unawaited(c.connect());
          async.flushMicrotasks();
          expect(c.tabs, isNotEmpty);
          session.holdFetchState = true;
          async.elapse(const Duration(milliseconds: 40));
          expect(session.pendingStates, hasLength(1));
          session.holdTabActions = true;
          body(async, c, session);
        } finally {
          c.dispose();
        }
      });
    }

    test(
      'does not revert selectTab, closeTab, or newTab optimistic cwd/placeholder',
      () {
        runWithStalePoll((async, c, session) {
          unawaited(c.selectTab('@3'));
          session.releaseNextState();
          async.flushMicrotasks();
          expect(c.activeTab?.id, '@3');
          session.releaseAllTabActions();
          async.flushMicrotasks();
          expect(c.activeTab?.id, '@3');
        });

        runWithStalePoll((async, c, session) {
          unawaited(c.closeTab('@2'));
          session.releaseNextState();
          async.flushMicrotasks();
          expect(_ids(c), ['@1', '@3']);
          session.releaseAllTabActions();
          async.flushMicrotasks();
          expect(_ids(c), ['@1', '@3']);
        });

        runWithStalePoll((async, c, session) {
          unawaited(c.newTab());
          expect((c.cwd, c.cwdPlaceholder), (null, '~'));
          session.releaseNextState();
          async.flushMicrotasks();
          expect(c.tabs, hasLength(4));
          expect(
            TerminalSessionController.isPendingTabId(c.activeTab!.id),
            isTrue,
          );
          expect((c.cwd, c.cwdPlaceholder), (null, '~'));
          session.releaseAllTabActions();
          async.flushMicrotasks();
          expect(_ids(c), ['@1', '@2', '@3', '4']);
        }, cwdValue: '/work/old');
      },
    );

    test(
      'applies non-tab fields without reverting optimistic cwd, and reconciles after refusal',
      () {
        runWithStalePoll((async, c, session) {
          unawaited(c.selectTab('@3'));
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
          expect((c.nodeStats, c.cwd, c.activeTab?.id), (stats, null, '@3'));
          session.releaseAllTabActions();
          async.flushMicrotasks();
        });

        runWithStalePoll((async, c, session) {
          bool? ok;
          unawaited(c.closeTab('@2').then((v) => ok = v));
          session.releaseNextTabAction(refuse: true);
          async.flushMicrotasks();
          expect(ok, isFalse);
          session.holdFetchState = false;
          session.releaseNextState();
          async.flushMicrotasks();
          expect(_ids(c), ['@1', '@2', '@3']);
        });
      },
    );

    test('disconnect clears outstanding tab actions', () async {
      final (session, c) = await _heldSetup();
      unawaited(c.closeTab('@2'));
      await c.disconnect();
      expect(c.tabs, isEmpty);

      session.holdTabActions = false;
      await c.connect();
      await _settle();
      expect(_ids(c), ['@1', '@2', '@3']);
    });
  });

  group('optimistic header cwd and parallel branch lookup', () {
    test(
      'newTab with explicit cwd updates header immediately and resolves branch in parallel without duplicate git exec',
      () async {
        final (session, c) = await _heldSetup(
          muxer: 'herdr',
          cwd: '/work/web',
          tabs: [_tab('1', 'web', ws: '/work/web', active: true)],
          branches: {'/work/web': 'main', '/work/api': 'feat/api'},
        );
        expect((c.cwd, c.gitBranch), ('/work/web', 'main'));
        session.gitStatusCalls.clear();

        final done = c.newTab(cwd: '/work/api/', harness: 'claude');
        expect(
          (c.cwd, c.cwdPlaceholder, c.gitBranch),
          ('/work/api', null, null),
        );
        await _settle();
        expect(session.gitStatusCalls, ['/work/api']);
        expect(c.gitBranch, 'feat/api');

        session.releaseNextTabAction(cwdOverride: '/work/api');
        expect(await done, isTrue);
        await _settle();
        expect((c.cwd, c.gitBranch), ('/work/api', 'feat/api'));
        expect(
          session.gitStatusCalls.where((cwd) => cwd == '/work/api').length,
          1,
        );
      },
    );

    test(
      'newTab in the same cwd keeps branch without flicker or duplicate git exec',
      () async {
        final (session, c) = await _heldSetup(
          muxer: 'herdr',
          cwd: '/work/web',
          tabs: [_tab('1', 'web', ws: '/work/web', active: true)],
          branches: {'/work/web': 'main'},
        );
        expect((c.cwd, c.gitBranch), ('/work/web', 'main'));
        session.gitStatusCalls.clear();

        final done = c.newTab(cwd: '/work/web');
        expect((c.cwd, c.gitBranch), ('/work/web', 'main'));
        expect(session.gitStatusCalls, isEmpty);

        session.releaseNextTabAction(cwdOverride: '/work/web');
        expect(await done, isTrue);
        await _settle();
        expect((c.cwd, c.gitBranch), ('/work/web', 'main'));
        expect(session.gitStatusCalls, isEmpty);
      },
    );

    test(
      'newTab without cwd shows ~ placeholder, skips git, preserves across empty reply, and replaces on live cwd',
      () async {
        final (session, c) = await _heldSetup(
          cwd: '/work/web',
          branches: {'/work/web': 'main', '/home/dev': 'dotfiles'},
        );
        expect((c.cwd, c.gitBranch), ('/work/web', 'main'));
        session.gitStatusCalls.clear();

        final done = c.newTab();
        expect((c.cwd, c.cwdPlaceholder, c.gitBranch), (null, '~', null));
        await _settle();
        expect(session.gitStatusCalls, isEmpty);

        session.releaseNextTabAction(cwdOverride: '');
        expect(await done, isTrue);
        expect((c.cwd, c.cwdPlaceholder), (null, '~'));
        expect(session.gitStatusCalls, isEmpty);

        session.setCwd('/home/dev');
        c.refreshState();
        await _settle();
        expect(
          (c.cwd, c.cwdPlaceholder, c.gitBranch),
          ('/home/dev', null, 'dotfiles'),
        );
      },
    );

    test(
      'newTab with explicit cwd preserves optimistic cwd and branch across empty reply',
      () async {
        final (session, c) = await _heldSetup(
          muxer: 'herdr',
          cwd: '/work/web',
          tabs: [_tab('1', 'web', active: true)],
          branches: {'/work/api': 'develop'},
        );

        final done = c.newTab(cwd: '/work/api');
        await _settle();
        expect((c.cwd, c.gitBranch), ('/work/api', 'develop'));

        session.releaseNextTabAction(cwdOverride: '');
        expect(await done, isTrue);
        expect((c.cwd, c.gitBranch), ('/work/api', 'develop'));

        session.setCwd('/work/actual');
        c.refreshState();
        await _settle();
        expect((c.cwd, c.gitBranch), ('/work/actual', null));
      },
    );

    test(
      'refused newTab rolls back cwd, placeholder, and restores previous branch',
      () async {
        final (session, c) = await _heldSetup(
          cwd: '/work/web',
          branches: {'/work/web': 'main'},
        );
        expect((c.cwd, c.gitBranch), ('/work/web', 'main'));

        final done = c.newTab();
        expect(c.tabs, hasLength(4));
        expect((c.cwd, c.cwdPlaceholder, c.gitBranch), (null, '~', null));

        session.releaseNextTabAction(refuse: true);
        expect(await done, isFalse);
        await _settle();
        expect(_ids(c), ['@1', '@2', '@3']);
        expect(
          (c.activeTab?.id, c.cwd, c.cwdPlaceholder, c.gitBranch),
          ('@1', '/work/web', null, 'main'),
        );
      },
    );

    test(
      'selectTab uses remembered cwd, workspace path, cwdLabel fallback, or clears unknown dir',
      () async {
        final (session, c) = await _heldSetup(
          muxer: 'herdr',
          cwd: '/work/alpha/sub',
          tabs: [
            _tab('t1', 'alpha', ws: 'w1', active: true),
            _tab('t2', 'beta', ws: '/work/beta'),
            _tab('t3', 'gamma', ws: 'w3', cwdLabel: 'gamma-dir'),
            _tab('t4', 'unknown'),
          ],
          branches: {'/work/alpha/sub': 'alpha-br', '/work/beta': 'beta-br'},
        );
        expect((c.cwd, c.gitBranch), ('/work/alpha/sub', 'alpha-br'));

        // 1. Absolute workspace -> immediate cwd + parallel branch.
        final toT2 = c.selectTab('t2');
        expect((c.cwd, c.cwdPlaceholder), ('/work/beta', null));
        await _settle();
        expect(c.gitBranch, 'beta-br');
        session.releaseNextTabAction(cwdOverride: '/work/beta');
        expect(await toT2, isTrue);

        // 2. Non-path workspace 'w1', remembered in _tabCwds.
        final toT1 = c.selectTab('t1');
        expect((c.cwd, c.cwdPlaceholder), ('/work/alpha/sub', null));
        await _settle();
        expect(c.gitBranch, 'alpha-br');
        session.releaseNextTabAction(cwdOverride: '/work/alpha/sub');
        expect(await toT1, isTrue);

        // 3. Only cwdLabel known -> placeholder, no git lookup.
        session.gitStatusCalls.clear();
        final toT3 = c.selectTab('t3');
        expect(
          (c.cwd, c.cwdPlaceholder, c.gitBranch),
          (null, 'gamma-dir', null),
        );
        await _settle();
        expect(session.gitStatusCalls, isEmpty);
        session.releaseNextTabAction(cwdOverride: '/work/gamma-dir');
        expect(await toT3, isTrue);
        expect((c.cwd, c.cwdPlaceholder), ('/work/gamma-dir', null));

        // 4. Unknown dir -> clears stale cwd/branch.
        final toT4 = c.selectTab('t4');
        expect((c.cwd, c.cwdPlaceholder, c.gitBranch), (null, null, null));
        session.releaseNextTabAction(cwdOverride: '/work/t4');
        expect(await toT4, isTrue);
        expect(c.cwd, '/work/t4');
      },
    );

    test(
      'refused selectTab and refused active closeTab roll back cwd and branch',
      () async {
        final tabs = [
          _tab('t1', 'one', ws: '/work/one', active: true),
          _tab('t2', 'two', ws: '/work/two'),
        ];
        final (session, c) = await _heldSetup(
          muxer: 'herdr',
          cwd: '/work/one',
          tabs: tabs,
          branches: {'/work/one': 'br-1', '/work/two': 'br-2'},
        );
        expect((c.cwd, c.gitBranch), ('/work/one', 'br-1'));

        final sel = c.selectTab('t2');
        expect(c.cwd, '/work/two');
        await _settle();
        expect(c.gitBranch, 'br-2');
        session.releaseNextTabAction(refuse: true);
        expect(await sel, isFalse);
        await _settle();
        expect((c.cwd, c.gitBranch), ('/work/one', 'br-1'));

        final cls = c.closeTab('t1');
        expect(c.cwd, '/work/two');
        await _settle();
        expect(c.gitBranch, 'br-2');
        session.releaseNextTabAction(refuse: true);
        expect(await cls, isFalse);
        await _settle();
        expect(
          (c.activeTab?.id, c.cwd, c.gitBranch),
          ('t1', '/work/one', 'br-1'),
        );
      },
    );

    test(
      'closeTab updates header cwd for active tab, clears on last tab, and ignores inactive tab',
      () async {
        final (session, c) = await _heldSetup(
          muxer: 'herdr',
          cwd: '/work/one',
          tabs: [
            _tab('t1', 'one', ws: '/work/one', active: true),
            _tab('t2', 'two', ws: '/work/two'),
            _tab('t3', 'three', cwdLabel: 'three-dir'),
          ],
          branches: {'/work/one': 'br-1', '/work/two': 'br-2'},
        );
        expect((c.cwd, c.gitBranch), ('/work/one', 'br-1'));

        final closeInactive = c.closeTab('t3');
        expect((c.cwd, c.gitBranch), ('/work/one', 'br-1'));
        session.releaseNextTabAction(cwdOverride: '/work/one');
        expect(await closeInactive, isTrue);

        final closeActive = c.closeTab('t1');
        expect((c.activeTab?.id, c.cwd), ('t2', '/work/two'));
        await _settle();
        expect(c.gitBranch, 'br-2');
        session.releaseNextTabAction(cwdOverride: '/work/two');
        expect(await closeActive, isTrue);

        final closeLast = c.closeTab('t2');
        expect((c.cwd, c.cwdPlaceholder, c.gitBranch), (null, null, null));
        session.releaseNextTabAction(cwdOverride: '');
        expect(await closeLast, isTrue);
      },
    );

    test(
      'selectTab uses tab.cwd (absolute path with parallel branch, or tilde basename placeholder)',
      () async {
        final (session, c) = await _heldSetup(
          muxer: 'herdr',
          cwd: '/work/one',
          tabs: [
            _tab('t1', 'one', ws: 'w1', cwd: '/work/one', active: true),
            _tab('t2', 'two', ws: 'w2', cwd: '/work/two'),
            _tab('t3', 'three', ws: 'w3', cwd: '~/Projects/three-app'),
          ],
          branches: {'/work/one': 'main', '/work/two': 'feat/two'},
        );
        expect((c.cwd, c.gitBranch), ('/work/one', 'main'));

        final toTwo = c.selectTab('t2');
        expect((c.cwd, c.cwdPlaceholder), ('/work/two', null));
        await _settle();
        expect(c.gitBranch, 'feat/two');
        session.releaseNextTabAction(cwdOverride: '/work/two');
        expect(await toTwo, isTrue);

        final gitBefore = session.gitStatusCalls.length;
        final toThree = c.selectTab('t3');
        expect(
          (c.cwd, c.cwdPlaceholder, c.gitBranch),
          (null, 'three-app', null),
        );
        await _settle();
        expect(session.gitStatusCalls.length, gitBefore);
        session.releaseNextTabAction(
          cwdOverride: '/home/dev/Projects/three-app',
        );
        expect(await toThree, isTrue);
        expect(
          (c.cwd, c.cwdPlaceholder),
          ('/home/dev/Projects/three-app', null),
        );
      },
    );
  });

  group('tab selector sheet', () {
    Future<TerminalSessionController> connectInWidget(
      WidgetTester tester,
      ControllableAuxSession session, {
      List<RoomAgent> snapshotAgents = const [],
    }) async {
      final c = _makeController(
        session,
        host: 'tabs',
        snapshotAgents: snapshotAgents,
      );
      await c.connect();
      await tester.pump();
      return c;
    }

    testWidgets('swiping a row away while the close is pending is clean', (
      tester,
    ) async {
      final session = _gatedAux(muxer: 'zellij', tabs: _threeTabs());
      final c = await connectInWidget(tester, session);
      expect(c.tabs, hasLength(3));
      session.holdTabActions = true;

      await _pumpSheet(tester, c);
      await tester.drag(
        find.byKey(terminalTabRowKey('@2')),
        const Offset(-500, 0),
      );
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      expect(session.pendingTabRequests, hasLength(1));
      expect(find.byKey(terminalTabRowKey('@2')), findsNothing);
      expect(find.text('2 tabs · zellij'), findsOneWidget);

      session.releaseAllTabActions();
      await tester.pumpAndSettle();
      expect(tester.takeException(), isNull);
      expect(find.byKey(terminalTabRowKey('@2')), findsNothing);
      await tester.pumpWidget(const SizedBox());
    });

    testWidgets('a pending new tab row offers no close', (tester) async {
      final session = _gatedAux(muxer: 'zellij', tabs: _threeTabs());
      final c = await connectInWidget(tester, session);
      session.holdTabActions = true;
      unawaited(c.newTab());
      final pending = c.tabs.last.id;

      await _pumpSheet(tester, c);
      expect(find.text('4 tabs · zellij'), findsOneWidget);
      expect(
        tester
            .widget<IconButton>(find.byKey(terminalTabCloseKey(pending)))
            .onPressed,
        isNull,
      );

      session.releaseAllTabActions();
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabRowKey(pending)), findsNothing);
      expect(find.byKey(terminalTabRowKey('4')), findsOneWidget);
      await tester.pumpWidget(const SizedBox());
    });

    testWidgets(
      'swiping a snapshot tab row during pre-live-state dismisses immediately and restores on refusal',
      (tester) async {
        final session = _gatedAux(muxer: 'herdr', tabs: _threeTabs())
          ..holdFetchState = true
          ..holdTabActions = true;
        final c = await connectInWidget(
          tester,
          session,
          snapshotAgents: _snapshotAgents(),
        );
        expect((c.isUsingSnapshotTabs, c.isCtrlDegraded), (true, false));
        expect(_ids(c), ['@1', '@2', '@3']);

        await _pumpSheet(tester, c);
        await tester.drag(
          find.byKey(terminalTabRowKey('@2')),
          const Offset(-500, 0),
        );
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(session.pendingTabRequests, hasLength(1));
        expect(find.byKey(terminalTabRowKey('@2')), findsNothing);
        expect(find.text('2 tabs'), findsOneWidget);

        session.releaseNextTabAction(refuse: true);
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull);
        expect(find.byKey(terminalTabRowKey('@2')), findsOneWidget);
        expect(find.text('3 tabs'), findsOneWidget);
        expect(c.isUsingSnapshotTabs, isTrue);
        await tester.pumpWidget(const SizedBox());
      },
    );
  });

  group('optimistic snapshot tab mutations (pre-live-state)', () {
    test(
      'selectTab immediately activates snapshot tab and reconciles on reply or rolls back on refusal',
      () async {
        final (session, c) = await _preLiveHeld();
        expect(c.activeTab, isNull);

        final refused = c.selectTab('@2');
        expect(
          (c.activeTab?.id, c.isSwitchingTab, c.switchingTabId),
          ('@2', true, '@2'),
        );
        expect(_ids(c), ['@1', '@2', '@3']);
        expect(c.tabs[1].active, isTrue);

        session.releaseNextTabAction(refuse: true);
        expect(await refused, isFalse);
        expect(
          (c.isUsingSnapshotTabs, c.activeTab, c.isSwitchingTab),
          (true, null, false),
        );
        expect(c.tabs.every((t) => !t.active), isTrue);

        final ok = c.selectTab('@3');
        expect((c.activeTab?.id, c.isSwitchingTab), ('@3', true));

        session.releaseNextTabAction();
        expect(await ok, isTrue);
        expect(
          (c.isUsingSnapshotTabs, c.muxer, c.activeTab?.id),
          (false, 'herdr', '@3'),
        );
        expect(_ids(c), ['@1', '@2', '@3']);
      },
    );

    test(
      'newTab immediately appends pending placeholder during pre-live-state and reconciles or rolls back',
      () async {
        final (session, c) = await _preLiveHeld();

        final refused = c.newTab(harness: 'claude');
        expect(c.tabs, hasLength(4));
        expect(
          TerminalSessionController.isPendingTabId(c.tabs.last.id),
          isTrue,
        );
        expect(
          (c.tabs.last.active, c.tabs.last.title, c.activeTab),
          (true, 'claude', c.tabs.last),
        );

        session.releaseNextTabAction(refuse: true);
        expect(await refused, isFalse);
        expect((c.isUsingSnapshotTabs, c.activeTab), (true, null));
        expect(_ids(c), ['@1', '@2', '@3']);

        final ok = c.newTab(harness: 'codex');
        expect(c.tabs, hasLength(4));
        expect(
          TerminalSessionController.isPendingTabId(c.tabs.last.id),
          isTrue,
        );
        expect(c.tabs.last.title, 'codex');

        session.releaseNextTabAction();
        expect(await ok, isTrue);
        expect((c.isUsingSnapshotTabs, c.activeTab?.id), (false, '4'));
        expect(_ids(c), ['@1', '@2', '@3', '4']);
      },
    );

    test(
      'closeTab removes snapshot tab immediately, fires close callbacks, and restores on refusal',
      () async {
        final started = <String>[];
        final rolledBack = <String>[];
        final (session, c) = await _preLiveHeld(
          onTabCloseStarted: started.add,
          onTabCloseRolledBack: rolledBack.add,
        );

        final refused = c.closeTab('@2');
        expect(_ids(c), ['@1', '@3']);
        expect(started, ['@2']);
        expect(rolledBack, isEmpty);

        session.releaseNextTabAction(refuse: true);
        expect(await refused, isFalse);
        expect(c.isUsingSnapshotTabs, isTrue);
        expect(_ids(c), ['@1', '@2', '@3']);
        expect(rolledBack, ['@2']);

        final ok = c.closeTab('@3');
        expect(_ids(c), ['@1', '@2']);
        expect(started, ['@2', '@3']);

        session.releaseNextTabAction();
        expect(await ok, isTrue);
        expect(c.isUsingSnapshotTabs, isFalse);
        expect(_ids(c), ['@1', '@2']);
        expect(rolledBack, ['@2']);
      },
    );

    test(
      'stale updateSnapshotAgents and stale initial poll do not overwrite in-flight optimistic snapshot tabs',
      () async {
        final (session, c) = await _preLiveHeld();
        expect(session.pendingStates, hasLength(1));

        final closeFuture = c.closeTab('@2');
        expect(_ids(c), ['@1', '@3']);

        c.updateSnapshotAgents(_snapshotAgents(['@1', '@2', '@3', '@4']));
        expect(_ids(c), ['@1', '@3']);

        session.releaseNextState();
        await _settle();
        expect(_ids(c), ['@1', '@3']);

        session.releaseNextTabAction();
        expect(await closeFuture, isTrue);
        expect(c.isUsingSnapshotTabs, isFalse);
        expect(_ids(c), ['@1', '@3']);
      },
    );

    test(
      'stale initial poll landing before refused snapshot closeTab rolls back to live tabs instead of empty',
      () async {
        final (session, c) = await _preLiveHeld();
        final closeFuture = c.closeTab('@2');
        expect(_ids(c), ['@1', '@3']);

        session.releaseNextState();
        await _settle();
        expect(c.isUsingSnapshotTabs, isFalse);
        expect(_ids(c), ['@1', '@3']);

        session.releaseNextTabAction(refuse: true);
        expect(await closeFuture, isFalse);
        expect(_ids(c), ['@1', '@2', '@3']);
      },
    );

    test(
      'closing the last snapshot tab empties tabs immediately and restores on refusal',
      () async {
        final (session, c) = await _preLiveHeld(
          tabs: [_tab('@1', 'tab @1', active: true)],
          snapshotAgents: _snapshotAgents(['@1']),
        );
        final closeFuture = c.closeTab('@1');
        expect(c.tabs, isEmpty);

        session.releaseNextTabAction(refuse: true);
        expect(await closeFuture, isFalse);
        expect(_ids(c), ['@1']);
      },
    );

    testWidgets(
      'swiping a snapshot tab row while disconnected does not crash Dismissible',
      (tester) async {
        final session = _gatedAux(muxer: 'herdr', tabs: _threeTabs());
        final c = _makeController(
          session,
          host: 'disconnected-snapshot',
          snapshotAgents: _snapshotAgents(),
        );
        expect(
          (c.isConnected, c.isCtrlDegraded, c.isUsingSnapshotTabs),
          (false, false, true),
        );

        await _pumpSheet(tester, c);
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

  group('TerminalSessionController last-tab close', () {
    test(
      'closing the last tab with empty TermState reply sets lastTabClosed, disconnects, and does not auto-reconnect',
      () {
        fakeAsync((fake) {
          final (session, repo, c) = _singleTabFakeSetup(fake);
          bool? closeResult;
          unawaited(c.closeTab('t1').then((v) => closeResult = v));
          fake.flushMicrotasks();

          expect(
            (
              closeResult,
              c.lastTabClosed,
              c.isLastTabCloseConfirmed,
              c.shouldConnect,
              c.isConnected,
              c.status,
            ),
            (
              null,
              true,
              false,
              false,
              true,
              TerminalConnectionStatus.connected,
            ),
          );
          expect(c.tabs, isEmpty);

          session.releaseNextTabAction(
            overrideState: const TermState(cwd: '/home/dev', muxer: 'herdr'),
          );
          fake.flushMicrotasks();
          expect(
            (
              closeResult,
              c.lastTabClosed,
              c.isLastTabCloseConfirmed,
              c.status,
              c.isReconnecting,
              c.shouldConnect,
            ),
            (
              true,
              true,
              true,
              TerminalConnectionStatus.disconnected,
              false,
              false,
            ),
          );

          session.triggerDrop();
          fake.elapse(const Duration(seconds: 10));
          expect((repo.connectCount, c.isReconnecting), (1, false));

          unawaited(c.handleAppResumed());
          fake.elapse(const Duration(seconds: 5));
          expect((repo.connectCount, c.isReconnecting), (1, false));
        });
      },
    );

    test(
      'closing the last tab when session.done or a stream error fires in flight sets lastTabClosed and does not auto-reconnect',
      () {
        fakeAsync((fake) {
          final events = <TerminalEvent>[];
          final (session, repo, c) = _singleTabFakeSetup(
            fake,
            eventSink: events.add,
          );

          unawaited(c.closeTab('t1'));
          fake.flushMicrotasks();
          session.triggerDrop();
          fake.flushMicrotasks();

          expect(
            (c.lastTabClosed, c.status, c.isReconnecting),
            (true, TerminalConnectionStatus.disconnected, false),
          );
          expect(
            events.any(
              (e) =>
                  e.kind == 'status' &&
                  e.fields['to'] == 'disconnected' &&
                  e.fields['reason'] == 'last_tab_closed',
            ),
            isTrue,
          );

          session.releaseNextTabAction(refuse: true);
          fake.elapse(const Duration(seconds: 10));
          expect(
            (repo.connectCount, c.isReconnecting, c.lastTabClosed),
            (1, false, true),
          );

          unawaited(c.handleAppResumed());
          fake.elapse(const Duration(seconds: 5));
          expect(repo.connectCount, 1);
        });

        fakeAsync((fake) {
          final (session, repo, c) = _singleTabFakeSetup(fake);
          unawaited(c.closeTab('t1'));
          fake.flushMicrotasks();
          session.emitStdoutError(StateError('EOF'));
          fake.flushMicrotasks();
          expect(
            (c.lastTabClosed, c.status, c.isReconnecting),
            (true, TerminalConnectionStatus.disconnected, false),
          );
          fake.elapse(const Duration(seconds: 10));
          expect((repo.connectCount, c.isReconnecting), (1, false));
        });
      },
    );

    test(
      'refused closeTab on the last tab rolls back, keeps lastTabClosed false, and stays connected',
      () {
        fakeAsync((fake) {
          String? failureAtRollback;
          final (session, _, c) = _singleTabFakeSetup(
            fake,
            onLastTabCloseRolledBack: () => failureAtRollback = 'observed',
          );
          String? observedFailure;
          c.addListener(() => observedFailure ??= c.tabActionFailure);

          bool? closeResult;
          unawaited(c.closeTab('t1').then((v) => closeResult = v));
          fake.flushMicrotasks();
          expect(c.tabs, isEmpty);
          expect(
            (c.lastTabClosed, c.isLastTabCloseConfirmed, c.isConnected),
            (true, false, true),
          );

          session.releaseNextTabAction(refuse: true);
          fake.flushMicrotasks();
          expect(
            (
              closeResult,
              c.lastTabClosed,
              c.isLastTabCloseConfirmed,
              c.isConnected,
            ),
            (false, false, false, true),
          );
          expect(_ids(c), ['t1']);
          expect(
            (failureAtRollback, observedFailure),
            ('observed', 'Could not close tab.'),
          );

          session.emitStdoutError(Exception('stream reset'));
          fake.flushMicrotasks();
          expect(c.isReconnecting, isTrue);
        });
      },
    );

    test('closing a non-last tab keeps lastTabClosed false', () {
      fakeAsync((fake) {
        final (session, _, c) = _singleTabFakeSetup(
          fake,
          applyTabActionOnRelease: true,
          tabs: [_tab('t1', 'one', active: true), _tab('t2', 'two')],
        );
        bool? closeResult;
        unawaited(c.closeTab('t1').then((v) => closeResult = v));
        fake.flushMicrotasks();
        session.releaseNextTabAction();
        fake.flushMicrotasks();

        expect(
          (closeResult, c.lastTabClosed, c.isConnected),
          (true, false, true),
        );
        expect(_ids(c), ['t2']);
      });
    });

    test(
      'unexpected stream error (not closing last tab) still schedules auto-reconnect',
      () async {
        final fake = FakeAsync();
        final first = _singleTabSession();
        final second = _singleTabSession();
        final repo = FakeTerminalRepository.counting(
          (count) => count == 0 ? first : second,
        );
        final c = fake.run(
          (_) => TerminalSessionController(
            host: buildHost('node-a'),
            repository: repo,
            reconnectInitialDelay: const Duration(milliseconds: 50),
          ),
        );
        addTearDown(() => fake.run((_) => c.dispose()));

        fake.run((_) => unawaited(c.connect()));
        await pumpFakeMicrotasks(fake);
        expect(c.isConnected, isTrue);

        fake.run((_) => first.emitStdoutError(Exception('stream reset')));
        await pumpFakeMicrotasks(fake);
        expect(
          (c.lastTabClosed, c.status, c.isReconnecting),
          (false, TerminalConnectionStatus.failed, true),
        );

        fake.run((async) => async.elapse(const Duration(milliseconds: 50)));
        await pumpFakeMicrotasks(fake);
        expect((repo.connectCount, c.isConnected), (2, true));
      },
    );

    test(
      'rapidly closing 2 tabs in sequence sets lastTabClosed cleanly on empty final reply',
      () {
        fakeAsync((fake) {
          final (session, repo, c) = _singleTabFakeSetup(
            fake,
            applyTabActionOnRelease: true,
            tabs: [_tab('t1', 'one', active: true), _tab('t2', 'two')],
          );
          bool? firstResult;
          bool? secondResult;
          unawaited(c.closeTab('t1').then((v) => firstResult = v));
          unawaited(c.closeTab('t2').then((v) => secondResult = v));
          fake.flushMicrotasks();

          session.releaseNextTabAction();
          fake.flushMicrotasks();
          expect(
            (
              firstResult,
              c.lastTabClosed,
              c.isLastTabCloseConfirmed,
              c.isConnected,
            ),
            (true, true, false, true),
          );

          session.releaseNextTabAction();
          fake.flushMicrotasks();
          expect(
            (
              secondResult,
              c.lastTabClosed,
              c.isLastTabCloseConfirmed,
              c.status,
              c.isReconnecting,
            ),
            (true, true, true, TerminalConnectionStatus.disconnected, false),
          );

          fake.elapse(const Duration(seconds: 5));
          expect(repo.connectCount, 1);
        });
      },
    );

    test(
      'closing last tab with latched Ctrl modifier and immediate workspace.close while session.close is pending does not throw',
      () async {
        final closeGate = Completer<void>();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(
            _singleTabSession(closeGate: closeGate),
          ),
        );
        addTearDown(workspace.dispose);

        final c = workspace.open(buildHost('node-a'));
        await c.connect();
        c.keyboard.ctrl = true;
        expect(c.keyboard.ctrl, isTrue);

        workspace.deferCloseUntil(c, Completer<void>().future);
        await c.closeTab('t1');
        expect(c.lastTabClosed, isTrue);

        final closeFuture = workspace.close(c);
        await Future<void>.delayed(Duration.zero);
        closeGate.complete();
        await closeFuture;
        expect(workspace.sessions, isEmpty);
      },
    );
  });

  group('TerminalOverlayState & TerminalWorkspaceController', () {
    test('lastTabClosed resolves to TerminalOverlayLive', () {
      fakeAsync((fake) {
        final (_, _, c) = _singleTabFakeSetup(fake, holdTabActions: false);
        unawaited(c.closeTab('t1'));
        fake.flushMicrotasks();
        expect(
          (c.lastTabClosed, c.status),
          (true, TerminalConnectionStatus.disconnected),
        );
        expect(resolveTerminalOverlayState(c), isA<TerminalOverlayLive>());
      });
    });

    test(
      'open(host) replaces a confirmed lastTabClosed session and preserves an in-flight last-tab close',
      () {
        fakeAsync((fake) {
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.immediate(_singleTabSession()),
          );
          addTearDown(workspace.dispose);

          final host = buildHost('node-a');
          final first = workspace.open(host);
          unawaited(first.connect());
          fake.flushMicrotasks();

          workspace.deferCloseUntil(first, Completer<void>().future);
          unawaited(first.closeTab('t1'));
          fake.flushMicrotasks();
          expect(first.lastTabClosed, isTrue);
          expect(workspace.sessions, [first]);

          final reopened = workspace.open(host);
          fake.flushMicrotasks();
          expect(identical(reopened, first), isFalse);
          expect(
            (reopened.status, reopened.lastTabClosed),
            (TerminalConnectionStatus.idle, false),
          );
          expect(workspace.sessions, [reopened]);
          expect(workspace.activeSession, same(reopened));
        });

        fakeAsync((fake) {
          final session = _singleTabSession(holdTabActions: true);
          final workspace = TerminalWorkspaceController(
            FakeTerminalRepository.immediate(session),
          );
          addTearDown(workspace.dispose);

          final host = buildHost('node-a');
          final first = workspace.open(host);
          unawaited(first.connect());
          fake.flushMicrotasks();

          unawaited(first.closeTab('t1'));
          fake.flushMicrotasks();
          expect(
            (
              first.lastTabClosed,
              first.isLastTabCloseConfirmed,
              first.isConnected,
            ),
            (true, false, true),
          );

          final reopened = workspace.open(host);
          fake.flushMicrotasks();
          expect(identical(reopened, first), isTrue);
          expect(first.isConnected, isTrue);
          expect(workspace.sessions, [first]);

          session.releaseNextTabAction(
            overrideState: const TermState(cwd: '/home/dev', muxer: 'herdr'),
          );
          fake.flushMicrotasks();
          expect(first.isLastTabCloseConfirmed, isTrue);
          expect(workspace.sessions, isEmpty);
        });
      },
    );
  });

  group('TerminalPage & AppShell exit on last tab close', () {
    Future<void> openSheetAndClose(
      WidgetTester tester,
      String tabId, {
      bool settle = true,
    }) async {
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      await tester.tap(find.byKey(terminalTabCloseKey(tabId)));
      if (settle) {
        await tester.pumpAndSettle();
      } else {
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 500));
      }
    }

    testWidgets(
      'closing the last tab from the tab selector pops sheet and TerminalPage back to previous route without reconnecting',
      (tester) async {
        final repo = FakeTerminalRepository.counting(
          (count) => _singleTabSession(id: 't$count', title: 'shell'),
        );
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        await _pumpRoomsHomeLauncher(
          tester,
          workspace: workspace,
          host: buildHost('node-a'),
        );

        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(repo.connectCount, 1);

        await openSheetAndClose(tester, 't0');
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Rooms Home'), findsOneWidget);
        expect(workspace.sessions, isEmpty);
        expect(repo.connectCount, 1);

        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(
          (
            repo.connectCount,
            workspace.activeSession?.isConnected,
            workspace.activeSession?.lastTabClosed,
          ),
          (2, true, false),
        );
      },
    );

    testWidgets(
      'closing the last tab with another node session open returns to previous route instead of switching nodes',
      (tester) async {
        final hostA = buildHost('node-a');
        final hostB = buildHost('node-b');
        final repo = FakeTerminalRepository.mapped({
          hostA.id: _singleTabSession(id: 'a1', title: 'alpha'),
          hostB.id: _singleTabSession(id: 'b1', title: 'beta'),
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);

        final ctrlB = workspace.open(hostB);
        await tester.runAsync(ctrlB.connect);

        await _pumpRoomsHomeLauncher(tester, workspace: workspace, host: hostA);
        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(
          (workspace.sessions.length, workspace.activeSession?.host.id),
          (2, hostA.id),
        );

        await openSheetAndClose(tester, 'a1');
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Rooms Home'), findsOneWidget);
        expect(workspace.sessions, [ctrlB]);
        expect(ctrlB.isConnected, isTrue);
      },
    );

    testWidgets(
      'AppShell returns to Rooms when closing the last tab and starts fresh on reopen',
      (tester) async {
        var connectCalls = 0;
        final repo = FakeTerminalRepository.callback((_, _, index) {
          connectCalls += 1;
          return _singleTabSession(id: 'tab-$index', title: 'shell');
        });
        await _pumpAppShellLaptop(tester, terminalRepo: repo);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(connectCalls, 1);

        await openSheetAndClose(tester, 'tab-0');
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('laptop'), findsOneWidget);
        expect(connectCalls, 1);

        await tester.tap(find.text('laptop'));
        await settleAppShell(tester, frames: 15);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(connectCalls, 2);
      },
    );

    testWidgets(
      'popping TerminalPage manually while closeTab is in flight still removes and disposes the session when closeTab succeeds',
      (tester) async {
        final session = _singleTabSession(
          holdTabActions: true,
          applyTabActionOnRelease: true,
        );
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(session),
        );
        addTearDown(workspace.dispose);
        await _pumpRoomsHomeLauncher(
          tester,
          workspace: workspace,
          host: buildHost('node-a'),
        );

        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(workspace.sessions, hasLength(1));

        final active = workspace.activeSession!;
        unawaited(active.closeTab('t1'));
        await tester.pump();
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsNothing);
        expect((workspace.sessions.length, active.isConnected), (1, true));

        session.releaseNextTabAction();
        await tester.pumpAndSettle();
        expect(
          (active.lastTabClosed, active.isLastTabCloseConfirmed),
          (true, true),
        );
        expect(workspace.sessions, isEmpty);
      },
    );

    testWidgets(
      'closing the last tab from the tab selector pops sheet and TerminalPage immediately before the closeTab reply arrives, then closes session on reply',
      (tester) async {
        final session = _singleTabSession(
          id: 't0',
          title: 'shell',
          holdTabActions: true,
          applyTabActionOnRelease: true,
        );
        final repo = FakeTerminalRepository.counting((_) => session);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        await _pumpRoomsHomeLauncher(
          tester,
          workspace: workspace,
          host: buildHost('node-a'),
        );

        await tester.tap(find.byKey(const Key('open-terminal')));
        await tester.pumpAndSettle();
        expect(find.byType(TerminalPage), findsOneWidget);

        await openSheetAndClose(tester, 't0', settle: false);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.text('Rooms Home'), findsOneWidget);
        expect(workspace.sessions, hasLength(1));
        expect(
          (
            workspace.sessions.single.lastTabClosed,
            workspace.sessions.single.isLastTabCloseConfirmed,
            workspace.sessions.single.isConnected,
          ),
          (true, false, true),
        );

        session.releaseNextTabAction();
        await tester.pumpAndSettle();
        expect(workspace.sessions, isEmpty);
        expect(repo.connectCount, 1);
      },
    );

    testWidgets(
      'AppShell re-pushes TerminalPage with restored tab and failure toast when a held last-tab close is refused',
      (tester) async {
        var connectCalls = 0;
        late ControllableAuxSession auxSession;
        final repo = FakeTerminalRepository.callback((_, _, _) {
          connectCalls += 1;
          return auxSession = _singleTabSession(
            id: 'tab-0',
            title: 'shell',
            holdTabActions: true,
            applyTabActionOnRelease: true,
          );
        });
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        await _pumpAppShellLaptop(
          tester,
          terminalRepo: repo,
          workspace: workspace,
        );

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(connectCalls, 1);
        final sessionCtrl = workspace.activeSession!;

        await openSheetAndClose(tester, 'tab-0', settle: false);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(find.byType(TerminalPage), findsNothing);
        expect(workspace.sessions, [sessionCtrl]);
        expect(
          (sessionCtrl.lastTabClosed, sessionCtrl.isConnected),
          (true, true),
        );

        auxSession.releaseNextTabAction(refuse: true);
        await settleAppShell(tester, frames: 15);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(
          (
            sessionCtrl.lastTabClosed,
            sessionCtrl.isConnected,
            sessionCtrl.isReconnecting,
            connectCalls,
          ),
          (false, true, false, 1),
        );
        expect(_ids(sessionCtrl), ['tab-0']);
        expect(
          find.descendant(
            of: find.byType(TerminalPage),
            matching: find.text('Could not close tab.'),
          ),
          findsOneWidget,
        );
      },
    );
  });

  group('TerminalTabActionRunner', () {
    test(
      'selectTab updates optimistic tabs, notifies status, calls aux.tabAction, and applies returned state without a coordinator',
      () async {
        final replyCompleter = Completer<TermState?>();
        final fakeAux = ControllableAuxSession(
          onTabAction: (action, {id, cwd, harness, prompt}) =>
              replyCompleter.future,
        );
        var liveTabs = [_tab('a', 'alpha', active: true), _tab('b', 'beta')];
        List<TerminalTab>? optimisticSnapshotTabs;
        String? expectedBlockedTabId;
        var notifyCount = 0;
        final appliedStates = <(TermState, bool)>[];
        final emittedEvents = <(String, Map<String, Object?>)>[];

        final cwdTracker = TerminalOptimisticCwdTracker(
          loadGitStatus: (cwd, {bool force = false}) async => CachedGitStatus(
            isRepo: false,
            repo: '',
            branch: null,
            changes: const [],
            message: null,
            fetchedAt: DateTime.now(),
          ),
          onBranchChanged: () {},
          isConnected: () => true,
          getAux: () => fakeAux,
          getStatusEpoch: () => 1,
          isDisposed: () => false,
          onCwdChanged: (_) {},
        );
        final switchTracker = TerminalTabSwitchTracker(
          switchRedrawGrace: const Duration(milliseconds: 50),
          onNotifyStatus: () => notifyCount += 1,
          onCleared: cwdTracker.clearPreSwitchCwd,
        );
        addTearDown(switchTracker.dispose);

        final runner = TerminalTabActionRunner(
          deps: TerminalTabActionDeps(
            cwdTracker: cwdTracker,
            switchTracker: switchTracker,
            session: TerminalTabActionSession(
              isConnected: () => true,
              isDisposed: () => false,
              getAux: () => fakeAux,
              getStatusEpoch: () => 1,
              getMuxer: () => 'herdr',
              isCtrlDegraded: () => false,
            ),
            tabs: TerminalTabActionTabs(
              isUsingSnapshotTabs: () => false,
              getLiveTabs: () => liveTabs,
              getMutableTabs: () => optimisticSnapshotTabs ?? liveTabs,
              getEffectiveTabs: () => liveTabs,
              getActiveTab: () =>
                  activeTabIn(liveTabs) ??
                  (liveTabs.isEmpty ? null : liveTabs.first),
              findTab: (id) {
                for (final t in liveTabs) {
                  if (t.id == id) return t;
                }
                return null;
              },
              setLiveTabs: (next) => liveTabs = next,
              setOptimisticSnapshotTabs: (next) =>
                  optimisticSnapshotTabs = next,
              getExpectedBlockedTabId: () => expectedBlockedTabId,
              setExpectedBlockedTabId: (id) => expectedBlockedTabId = id,
            ),
            hooks: TerminalTabActionHooks(
              applyState: (state, {required bool applyTabs}) {
                appliedStates.add((state, applyTabs));
                if (applyTabs) liveTabs = state.tabs;
              },
              onCancelTabSwitch: () => switchTracker.clear(notify: true),
              onReconcileTabs: () {},
              onNotifyStatus: () => notifyCount += 1,
              emitEvent: (kind, fields) => emittedEvents.add((kind, fields)),
            ),
          ),
        );

        final selectFuture = runner.selectTab('b');
        expect(liveTabs.where((t) => t.active).map((t) => t.id), ['b']);
        expect(notifyCount, greaterThan(0));
        expect(
          (
            fakeAux.tabActionCalls.length,
            fakeAux.tabActionCalls.single.action,
            fakeAux.tabActionCalls.single.id,
          ),
          (1, TerminalTabAction.select, 'b'),
        );

        final returnedState = TermState(
          muxer: 'herdr',
          tabs: [_tab('a', 'alpha'), _tab('b', 'beta', active: true)],
        );
        replyCompleter.complete(returnedState);

        expect(await selectFuture, isTrue);
        expect(appliedStates, hasLength(1));
        expect(appliedStates.single.$1, same(returnedState));
        expect(appliedStates.single.$2, isTrue);
        expect(
          (
            emittedEvents.last.$1,
            emittedEvents.last.$2['ok'],
            emittedEvents.last.$2['active_after'],
          ),
          ('tab_action', true, 'b'),
        );
      },
    );
  });

  group('terminal_tab_snapshot_helpers & bestEffortInitialTerminalPath', () {
    test(
      'isPendingTerminalTabId and formatTabActionFailure cover local pending ids and failure copy',
      () {
        expect(isPendingTerminalTabId('${pendingTabIdPrefix}1'), isTrue);
        expect(isPendingTerminalTabId('tab-1'), isFalse);
        expect(isPendingTerminalTabId(''), isFalse);
        expect(
          formatTabActionFailure(
            TerminalTabAction.select,
            ctrlUnavailable: true,
          ),
          'Could not switch tab: control channel unavailable',
        );
        expect(
          formatTabActionFailure(
            TerminalTabAction.newTab,
            ctrlUnavailable: false,
          ),
          'Could not create tab.',
        );
        expect(
          formatTabActionFailure(
            TerminalTabAction.close,
            ctrlUnavailable: false,
          ),
          'Could not close tab.',
        );
      },
    );

    test('snapshotTabsFromRoomAgents deduplicates and backfills since', () {
      final tabs = snapshotTabsFromRoomAgents(const [
        RoomAgent(
          tab: '',
          title: 'ignored',
          status: AgentStatus(state: AgentState.working),
        ),
        RoomAgent(
          tab: 'tab-1',
          title: 'Claude',
          app: 'claude',
          workspace: '/repo',
          workspaceLabel: 'repo',
          cwd: '/repo',
          cwdLabel: 'repo',
          since: '2026-01-01T00:00:00Z',
          status: AgentStatus(state: AgentState.blocked),
        ),
        RoomAgent(
          tab: 'tab-1',
          title: 'Duplicate',
          status: AgentStatus(state: AgentState.idle),
        ),
      ]);
      expect(tabs, hasLength(1));
      expect(
        (tabs.single.id, tabs.single.title, tabs.single.status?.since),
        ('tab-1', 'Claude', '2026-01-01T00:00:00Z'),
      );
    });

    test(
      'buildOptimisticNewTabList inserts after matching workspace and preserves background labels and single-session cleanliness',
      () {
        final next = buildOptimisticNewTabList(
          [
            _tab('t1', 'a', ws: '/repo', wsLabel: 'repo', active: true),
            _tab('t2', 'b', ws: '/other', wsLabel: 'other'),
          ],
          pendingTabSeq: 3,
          cwd: '/repo',
          harness: 'codex',
        );
        expect(next.map((t) => t.id).toList(), [
          't1',
          '${pendingTabIdPrefix}3',
          't2',
        ]);
        expect(
          (
            next[0].active,
            next[1].active,
            next[1].title,
            next[1].workspaceLabel,
          ),
          (false, true, 'codex', 'repo'),
        );

        final multiNext = buildOptimisticNewTabList(
          [
            _tab(
              'm1',
              'main-shell',
              ws: 'sess-main',
              wsLabel: 'main',
              cwd: '~/Projects/api',
              cwdLabel: 'api',
              active: true,
            ),
            _tab(
              'c1',
              'ci-runner',
              ws: 'sess-ci',
              wsLabel: 'ci-jobs',
              cwd: '~/Projects/api',
              cwdLabel: 'api',
            ),
            _tab(
              'c2',
              'ci-web',
              ws: 'sess-ci',
              wsLabel: 'ci-jobs',
              cwd: '~/Projects/web',
              cwdLabel: 'web',
            ),
          ],
          pendingTabSeq: 7,
          cwd: '/home/dev/Projects/api',
          harness: 'claude',
          workspace: 'sess-ci',
        );
        expect(multiNext.map((t) => t.id).toList(), [
          'm1',
          'c1',
          '${pendingTabIdPrefix}7',
          'c2',
        ]);
        final p = multiNext[2];
        expect(
          (p.workspace, p.workspaceLabel, p.cwd, p.cwdLabel, p.active),
          ('sess-ci', 'ci-jobs', '~/Projects/api', 'api', true),
        );

        final nextSingle = buildOptimisticNewTabList(
          [
            _tab(
              's1',
              'shell',
              cwd: '~/Projects/api',
              cwdLabel: 'api',
              active: true,
            ),
          ],
          pendingTabSeq: 8,
          cwd: '~/Projects/api',
        );
        expect(
          (nextSingle[1].workspace, nextSingle[1].cwd, nextSingle[1].cwdLabel),
          ('', '~/Projects/api', 'api'),
        );
        expect(isNativeTerminalWorkspace('~/Projects/api'), isFalse);
      },
    );

    test(
      'buildOptimisticCloseTabList shifts active focus cleanly and prefers same-workspace neighbour',
      () {
        final res = buildOptimisticCloseTabList([
          _tab('t1', 'one'),
          _tab('t2', 'two', active: true),
          _tab('t3', 'three'),
        ], 1);
        expect(
          (
            res.closedWasActive,
            res.nextActive?.id,
            activeTabIn(res.remaining)?.id,
          ),
          (true, 't3', 't3'),
        );
        expect(res.remaining.map((t) => t.id).toList(), ['t1', 't3']);

        final sameWs = buildOptimisticCloseTabList([
          _tab('a1', 'one', ws: 'sess-a'),
          _tab('a2', 'two', ws: 'sess-a', active: true),
          _tab('b1', 'three', ws: 'sess-b'),
        ], 1);
        expect(sameWs.nextActive?.id, 'a1');
        expect(
          buildOptimisticCloseTabList(sameWs.remaining, 0).nextActive?.id,
          'b1',
        );
      },
    );

    test(
      'bestEffortInitialTerminalPath expands tilde, normalizes absolute, and joins relative paths',
      () {
        expect(
          bestEffortInitialTerminalPath(
            '~/src/app.dart',
            cwd: '/work',
            home: '/Users/dev',
          ),
          '/Users/dev/src/app.dart',
        );
        expect(
          bestEffortInitialTerminalPath(
            '/a/b/../c.txt',
            cwd: '/work',
            home: '/Users/dev',
          ),
          '/a/c.txt',
        );
        expect(
          bestEffortInitialTerminalPath(
            'lib/main.dart',
            cwd: '/work/proj',
            home: '/Users/dev',
          ),
          '/work/proj/lib/main.dart',
        );
        expect(
          bestEffortInitialTerminalPath('relative.txt', cwd: null, home: null),
          'relative.txt',
        );
      },
    );
  });

  group('new harness tab chat-mode canvas hold', () {
    test(
      'isChatHarnessLaunch distinguishes agent harnesses from plain shells',
      () {
        for (final h in [
          'antigravity',
          'claude',
          'codex',
          'opencode',
          'pi',
          ' claude ',
        ]) {
          expect(isChatHarnessLaunch(h), isTrue, reason: 'harness=$h');
        }
        for (final h in [
          null,
          '',
          '   ',
          'shell',
          'sh',
          'bash',
          'ZSH',
          'fish',
          'pwsh',
          'cmd',
        ]) {
          expect(isChatHarnessLaunch(h), isFalse, reason: 'shell=$h');
        }
      },
    );

    test(
      'launchingHarnessTabId lifecycle across updated node, older node, switch, and rollback',
      () async {
        final session = ControllableAuxSession(
          holdTabActions: true,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );
        final c = await _connected(session);

        // 1. Plain shell never sets launchingHarnessTabId.
        final plainDone = c.newTab();
        expect(c.launchingHarnessTabId, isNull);
        session.releaseNextTabAction(
          overrideState: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
              ),
              TerminalTab(id: 'pane-2', title: 'zsh', active: true),
            ],
          ),
        );
        expect(await plainDone, isTrue);
        expect(c.launchingHarnessTabId, isNull);

        // 2. Updated node: harness launch clears immediately when reply has chat: true.
        final updatedDone = c.newTab(harness: 'antigravity');
        expect(
          TerminalSessionController.isPendingTabId(c.launchingHarnessTabId!),
          isTrue,
        );
        session.releaseNextTabAction(
          overrideState: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
              ),
              TerminalTab(id: 'pane-2', title: 'zsh'),
              TerminalTab(id: 'pane-3', title: 'sh', chat: true, active: true),
            ],
          ),
        );
        expect(await updatedDone, isTrue);
        expect(c.launchingHarnessTabId, isNull);

        // 3. Older node: promotes pending ID -> concrete ID when reply has chat: false,
        // then clears once live TermState flips chat: true.
        final olderDone = c.newTab(harness: 'codex');
        expect(
          TerminalSessionController.isPendingTabId(c.launchingHarnessTabId!),
          isTrue,
        );
        session.releaseNextTabAction(
          overrideState: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
              ),
              TerminalTab(id: 'pane-4', title: 'sh', chat: false, active: true),
            ],
          ),
        );
        expect(await olderDone, isTrue);
        expect(c.launchingHarnessTabId, 'pane-4');

        session.state = const TermState(
          muxer: 'hc',
          chatPort: 7318,
          tabs: [
            TerminalTab(
              id: 'pane-1',
              title: 'claude',
              app: 'claude',
              chat: true,
            ),
            TerminalTab(
              id: 'pane-4',
              title: 'codex',
              app: 'codex',
              chat: true,
              active: true,
            ),
          ],
        );
        c.refreshState();
        await _settle();
        expect(c.launchingHarnessTabId, isNull);

        // 4. Refused newTab clears launchingHarnessTabId cleanly.
        final failDone = c.newTab(harness: 'claude');
        expect(
          TerminalSessionController.isPendingTabId(c.launchingHarnessTabId!),
          isTrue,
        );
        session.releaseNextTabAction(refuse: true);
        expect(await failDone, isFalse);
        expect(c.launchingHarnessTabId, isNull);
      },
    );

    testWidgets(
      'launching new harness tab in Chat mode holds themed canvas with zero TUI flash and transitions directly into Chat WebView',
      (tester) async {
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final observedRequests = <TerminalAgentWebViewRequest>[];
        final session = ControllableAuxSession(
          holdTabActions: true,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          connectSynchronously: true,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) {
              observedRequests.add(request);
              return Container(
                key: const Key('mock_chat_web_surface'),
                alignment: Alignment.center,
                child: Text(request.url),
              );
            },
          ),
        );

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // Launch a new Antigravity harness tab while in Chat mode.
        final newTabFuture = harness.controller.newTab(harness: 'antigravity');
        await tester.pump();

        // During pending phase (tunn-pending-tab:N): solid themed canvas holds,
        // TerminalPane stays excluded from focus, no switching overlay or TUI flash.
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byType(TerminalSwitchingOverlay), findsNothing);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(find.byTooltip('Terminal view'), findsOneWidget);
        expect(find.byIcon(Icons.forum_rounded), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsNothing);
        expect(find.byIcon(Icons.edit_note_rounded), findsNothing);
        final excludeFocus = tester.widget<ExcludeFocus>(
          find
              .ancestor(
                of: find.byType(TerminalPane),
                matching: find.byType(ExcludeFocus),
              )
              .first,
        );
        expect(excludeFocus.excluding, isTrue);
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // Emit raw TUI bytes while pending; canvas must remain up with VT unfocused.
        session.emitStdout('RAW TUI STARTUP FRAME');
        await tester.pump();
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // Updated node replies with concrete pane-2 marked chat: true.
        await tester.runAsync(() async {
          session.releaseNextTabAction(
            overrideState: const TermState(
              muxer: 'hc',
              chatPort: 7318,
              tabs: [
                TerminalTab(
                  id: 'pane-1',
                  title: 'claude',
                  app: 'claude',
                  chat: true,
                ),
                TerminalTab(
                  id: 'pane-2',
                  title: 'sh',
                  chat: true,
                  active: true,
                ),
              ],
            ),
          );
          expect(await newTabFuture, isTrue);
        });
        await tester.pump();

        // Frame 0 transitions straight from solid canvas into Chat WebView on pane-2.
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(observedRequests.last.tabId, 'pane-2');
        expect(observedRequests.last.url, contains('#/pane/pane-2'));
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);
      },
    );

    testWidgets(
      'older node concrete tab starting with chat: false holds themed canvas through startup grace then transitions directly into Chat when chat: true arrives',
      (tester) async {
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final observedRequests = <TerminalAgentWebViewRequest>[];
        final session = ControllableAuxSession(
          holdTabActions: true,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          connectSynchronously: true,
          deps: TerminalPageDeps(
            harnessLaunchChatGraceTimeout: const Duration(seconds: 5),
            agentWebViewBuilder: (context, request) {
              observedRequests.add(request);
              return Container(
                key: const Key('mock_chat_web_surface'),
                alignment: Alignment.center,
                child: Text(request.url),
              );
            },
          ),
        );

        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        final newTabFuture = harness.controller.newTab(harness: 'antigravity');
        await tester.pump();
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );

        // Older node replies with concrete pane-2 having chat: false.
        await tester.runAsync(() async {
          session.releaseNextTabAction(
            overrideState: const TermState(
              muxer: 'hc',
              chatPort: 7318,
              tabs: [
                TerminalTab(
                  id: 'pane-1',
                  title: 'claude',
                  app: 'claude',
                  chat: true,
                ),
                TerminalTab(
                  id: 'pane-2',
                  title: 'sh',
                  chat: false,
                  active: true,
                ),
              ],
            ),
          );
          expect(await newTabFuture, isTrue);
        });
        await tester.pump();

        // Even after stdout redraw clears isSwitchingTab, grace window holds canvas.
        session.emitStdout('$terminalSwitchResetMarker booting...');
        await tester.pump();
        expect(harness.controller.isSwitchingTab, isFalse);
        expect(harness.controller.launchingHarnessTabId, 'pane-2');
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // 2s later, live poll reports chat: true -> transitions straight into Chat!
        await tester.pump(const Duration(seconds: 2));
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        session.state = const TermState(
          muxer: 'hc',
          chatPort: 7318,
          tabs: [
            TerminalTab(
              id: 'pane-1',
              title: 'claude',
              app: 'claude',
              chat: true,
            ),
            TerminalTab(
              id: 'pane-2',
              title: 'antigravity',
              app: 'antigravity',
              chat: true,
              active: true,
            ),
          ],
        );
        await tester.runAsync(() async {
          harness.controller.refreshState();
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();

        expect(harness.controller.launchingHarnessTabId, isNull);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);
        expect(observedRequests.last.tabId, 'pane-2');
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);
      },
    );

    testWidgets(
      'fallback grace timer releases to TUI cleanly if chat: true never arrives, and Terminal view toggle cancels grace immediately',
      (tester) async {
        // Case 1: Grace timer expires cleanly.
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final session = ControllableAuxSession(
          holdTabActions: true,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          connectSynchronously: true,
          deps: TerminalPageDeps(
            harnessLaunchChatGraceTimeout: const Duration(seconds: 4),
            agentWebViewBuilder: (context, request) =>
                const SizedBox.expand(key: Key('mock_chat_web_surface')),
          ),
        );

        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        final done = harness.controller.newTab(harness: 'antigravity');
        await tester.pump();
        await tester.runAsync(() async {
          session.releaseNextTabAction(
            overrideState: const TermState(
              muxer: 'hc',
              chatPort: 7318,
              tabs: [
                TerminalTab(
                  id: 'pane-1',
                  title: 'claude',
                  app: 'claude',
                  chat: true,
                ),
                TerminalTab(
                  id: 'pane-2',
                  title: 'zsh',
                  chat: false,
                  active: true,
                ),
              ],
            ),
          );
          expect(await done, isTrue);
        });
        await tester.pump();
        session.emitStdout('$terminalSwitchResetMarker exited');
        await tester.pump();

        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);

        // Advance past the 4s grace timeout -> releases cleanly to TUI and focuses VT.
        await tester.pump(const Duration(seconds: 4));
        await tester.pump();
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);
        // Preserves user's terminalChatMode preference on timeout.
        expect(themeController.terminalChatMode, isTrue);

        // Case 2: Tapping Terminal view header toggle cancels grace immediately.
        final done2 = harness.controller.newTab(harness: 'codex');
        await tester.pump();
        await tester.runAsync(() async {
          session.releaseNextTabAction(
            overrideState: const TermState(
              muxer: 'hc',
              chatPort: 7318,
              tabs: [
                TerminalTab(
                  id: 'pane-1',
                  title: 'claude',
                  app: 'claude',
                  chat: true,
                ),
                TerminalTab(id: 'pane-2', title: 'zsh', chat: false),
                TerminalTab(
                  id: 'pane-3',
                  title: 'sh',
                  chat: false,
                  active: true,
                ),
              ],
            ),
          );
          expect(await done2, isTrue);
        });
        await tester.pump();
        session.emitStdout('$terminalSwitchResetMarker booting');
        await tester.pump();

        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);

        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        await tester.pump();

        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(themeController.terminalChatMode, isFalse);
        expect(harness.controller.launchingHarnessTabId, isNull);
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);
      },
    );

    testWidgets(
      'launching plain shell tab in Chat mode reveals Terminal TUI immediately without holding canvas',
      (tester) async {
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final session = ControllableAuxSession(
          holdTabActions: true,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          connectSynchronously: true,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                const SizedBox.expand(key: Key('mock_chat_web_surface')),
          ),
        );

        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsOneWidget);

        // Launch plain shell (no harness) -> must NOT hold canvas.
        final shellFuture = harness.controller.newTab();
        await tester.pump();
        await tester.pump();

        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);

        await tester.runAsync(() async {
          session.releaseNextTabAction(
            overrideState: const TermState(
              muxer: 'hc',
              chatPort: 7318,
              tabs: [
                TerminalTab(
                  id: 'pane-1',
                  title: 'claude',
                  app: 'claude',
                  chat: true,
                ),
                TerminalTab(
                  id: 'pane-2',
                  title: 'zsh',
                  chat: false,
                  active: true,
                ),
              ],
            ),
          );
          expect(await shellFuture, isTrue);
        });
        await tester.pump();

        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);
      },
    );

    testWidgets(
      'header keeps active Terminal view toggle without flashing Fit width or Input line during pending harness hold, and tapping it exits cleanly to Terminal',
      (tester) async {
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final session = ControllableAuxSession(
          holdTabActions: true,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          connectSynchronously: true,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                const SizedBox.expand(key: Key('mock_chat_web_surface')),
          ),
        );

        // Launch a new harness tab -> pending-tab hold canvas (tunn-pending-tab:N).
        final newTabFuture = harness.controller.newTab(harness: 'antigravity');
        await tester.pump();

        expect(
          TerminalSessionController.isPendingTabId(
            harness.controller.switchingTabId ?? '',
          ),
          isTrue,
        );
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);

        // Header must stay in active Chat mode and never flash Terminal-only buttons.
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(find.byTooltip('Terminal view'), findsOneWidget);
        expect(find.byIcon(Icons.forum_rounded), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsNothing);
        expect(find.byIcon(Icons.edit_note_rounded), findsNothing);

        // Tapping the active Chat toggle during pending hold exits cleanly to Terminal.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        await tester.pump();

        expect(themeController.terminalChatMode, isFalse);
        expect(harness.controller.launchingHarnessTabId, isNull);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byIcon(Icons.fit_screen_rounded), findsOneWidget);
        expect(find.byIcon(Icons.edit_note_rounded), findsOneWidget);

        // When the pending tab creation completes with chat: true, stay in Terminal
        // and offer the inactive Chat view toggle.
        await tester.runAsync(() async {
          session.releaseNextTabAction(
            overrideState: const TermState(
              muxer: 'hc',
              chatPort: 7318,
              tabs: [
                TerminalTab(
                  id: 'pane-1',
                  title: 'claude',
                  app: 'claude',
                  chat: true,
                ),
                TerminalTab(
                  id: 'pane-2',
                  title: 'antigravity',
                  app: 'antigravity',
                  chat: true,
                  active: true,
                ),
              ],
            ),
          );
          expect(await newTabFuture, isTrue);
        });
        await tester.pump();

        expect(themeController.terminalChatMode, isFalse);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byTooltip('Chat view'), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsOneWidget);
        expect(find.byIcon(Icons.edit_note_rounded), findsOneWidget);
      },
    );

    testWidgets(
      'header keeps active Terminal view toggle without flashing Fit width or Input line during T-605 cold-connect hold, and tapping it exits cleanly to Terminal',
      (tester) async {
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        await themeController.load();
        await themeController.setTerminalChatMode(true);

        final fetchGate = Completer<void>();
        final session = ControllableAuxSession(
          fetchStateGate: fetchGate,
          state: const TermState(
            muxer: 'hc',
            chatPort: 7318,
            tabs: [
              TerminalTab(
                id: 'pane-1',
                title: 'claude',
                app: 'claude',
                chat: true,
                active: true,
              ),
            ],
          ),
        );

        final harness = await pumpTerminalPage(
          tester,
          session: session,
          themeController: themeController,
          viewportSize: const Size(390, 844),
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          settleDuration: Duration.zero,
          deps: TerminalPageDeps(
            agentWebViewBuilder: (context, request) =>
                const SizedBox.expand(key: Key('mock_chat_web_surface')),
          ),
        );

        // Cold-connect hold active before first live TermState arrives.
        expect(harness.controller.isConnected, isTrue);
        expect(harness.controller.hasLiveState, isFalse);
        expect(
          find.byKey(TerminalPage.agentWebSwitchCanvasKey),
          findsOneWidget,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byKey(TerminalHeader.agentWebToggleKey), findsOneWidget);
        expect(find.byTooltip('Terminal view'), findsOneWidget);
        expect(find.byIcon(Icons.forum_rounded), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsNothing);
        expect(find.byIcon(Icons.edit_note_rounded), findsNothing);

        // Advance past cold connecting delay and verify header remains stable.
        await tester.pump(const Duration(milliseconds: 200));
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsOneWidget,
        );
        expect(find.byTooltip('Terminal view'), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsNothing);
        expect(find.byIcon(Icons.edit_note_rounded), findsNothing);

        // Tapping the active Chat toggle cancels cold-connect hold cleanly.
        await tester.tap(find.byKey(TerminalHeader.agentWebToggleKey));
        await tester.pump();
        await tester.pump();

        expect(themeController.terminalChatMode, isFalse);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(
          find.byKey(TerminalPage.agentWebColdConnectingKey),
          findsNothing,
        );
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byIcon(Icons.fit_screen_rounded), findsOneWidget);
        expect(find.byIcon(Icons.edit_note_rounded), findsOneWidget);
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus ?? false, isTrue);

        // Once live TermState arrives, remain in Terminal view (do not re-enter Chat).
        await tester.runAsync(() async {
          fetchGate.complete();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);
        });
        await tester.pump();

        expect(harness.controller.hasLiveState, isTrue);
        expect(themeController.terminalChatMode, isFalse);
        expect(find.byKey(TerminalPage.agentWebSwitchCanvasKey), findsNothing);
        expect(find.byKey(TerminalAgentWebOverlay.overlayKey), findsNothing);
        expect(find.byTooltip('Chat view'), findsOneWidget);
        expect(find.byIcon(Icons.fit_screen_rounded), findsOneWidget);
        expect(find.byIcon(Icons.edit_note_rounded), findsOneWidget);
      },
    );
  });
}

// ---------------------------------------------------------------------------
// File-local fixtures & harness helpers
// ---------------------------------------------------------------------------

TerminalTab _tab(
  String id,
  String title, {
  String ws = '',
  String wsLabel = '',
  String cwd = '',
  String cwdLabel = '',
  bool active = false,
}) => TerminalTab(
  id: id,
  title: title,
  workspace: ws,
  workspaceLabel: wsLabel,
  cwd: cwd,
  cwdLabel: cwdLabel,
  active: active,
);

List<TerminalTab> _threeTabs({String active = '@1'}) => [
  for (final id in const ['@1', '@2', '@3'])
    _tab(id, 'tab $id', active: id == active),
];

List<RoomAgent> _snapshotAgents([
  List<String> ids = const ['@1', '@2', '@3'],
]) => [
  for (final id in ids)
    RoomAgent(
      tab: id,
      title: 'tab $id',
      status: const AgentStatus(state: AgentState.working),
    ),
];

List<String> _ids(TerminalSessionController c) => [
  for (final t in c.tabs) t.id,
];
Future<void> _settle() => pumpEventQueue();

ControllableAuxSession _gatedAux({
  required String muxer,
  required List<TerminalTab> tabs,
  String cwdValue = '',
  ValueListenable<TunnelRoute?>? route,
}) => ControllableAuxSession(
  state: TermState(cwd: cwdValue, muxer: muxer, tabs: List.of(tabs)),
  route: route,
  applyTabActionOnRelease: true,
  completeOnClose: false,
);

ControllableAuxSession _singleTabSession({
  String id = 't1',
  String title = 'only',
  bool holdTabActions = false,
  bool applyTabActionOnRelease = false,
  Completer<void>? closeGate,
  List<TerminalTab>? tabs,
}) => ControllableAuxSession(
  holdTabActions: holdTabActions,
  applyTabActionOnRelease: applyTabActionOnRelease,
  closeGate: closeGate,
  state: TermState(
    cwd: '/home/dev',
    muxer: 'herdr',
    tabs: tabs ?? [_tab(id, title, active: true)],
  ),
);

TerminalSessionController _makeController(
  ControllableAuxSession session, {
  String host = 'optimistic',
  Duration cpuWarmupDelay = const Duration(hours: 1),
  List<RoomAgent> snapshotAgents = const [],
  void Function(String tabId)? onTabCloseStarted,
  void Function(String tabId)? onTabCloseRolledBack,
  bool registerTearDown = true,
}) {
  final c = TerminalSessionController(
    host: buildHost(host),
    repository: FakeTerminalRepository.immediate(session),
    pollingPolicy: TerminalCtrlPollingPolicy.fixed(
      const Duration(hours: 1),
      cpuWarmupDelay: cpuWarmupDelay,
    ),
    snapshotAgents: snapshotAgents,
    onTabCloseStarted: onTabCloseStarted,
    onTabCloseRolledBack: onTabCloseRolledBack,
  );
  if (registerTearDown) addTearDown(c.dispose);
  return c;
}

Future<TerminalSessionController> _connected(
  ControllableAuxSession session, {
  String host = 'optimistic',
  List<RoomAgent> snapshotAgents = const [],
  void Function(String tabId)? onTabCloseStarted,
  void Function(String tabId)? onTabCloseRolledBack,
}) async {
  final c = _makeController(
    session,
    host: host,
    snapshotAgents: snapshotAgents,
    onTabCloseStarted: onTabCloseStarted,
    onTabCloseRolledBack: onTabCloseRolledBack,
  );
  await c.connect();
  await _settle();
  expect(c.tabs, isNotEmpty);
  return c;
}

Future<(ControllableAuxSession, TerminalSessionController)> _heldSetup({
  String muxer = 'zellij',
  List<TerminalTab>? tabs,
  String cwd = '',
  Map<String, String> branches = const {},
  void Function(String tabId)? onTabCloseStarted,
  void Function(String tabId)? onTabCloseRolledBack,
}) async {
  final session = _gatedAux(
    muxer: muxer,
    cwdValue: cwd,
    tabs: tabs ?? _threeTabs(),
  );
  for (final e in branches.entries) {
    session.gitStatuses[e.key] = NodeGitStatus(
      isRepo: true,
      gitAvailable: true,
      repo: e.key,
      branch: GitBranch(name: e.value),
    );
  }
  final c = await _connected(
    session,
    onTabCloseStarted: onTabCloseStarted,
    onTabCloseRolledBack: onTabCloseRolledBack,
  );
  session.holdTabActions = true;
  return (session, c);
}

Future<(ControllableAuxSession, TerminalSessionController)> _preLiveHeld({
  List<TerminalTab>? tabs,
  List<RoomAgent>? snapshotAgents,
  void Function(String tabId)? onTabCloseStarted,
  void Function(String tabId)? onTabCloseRolledBack,
}) async {
  final session = _gatedAux(muxer: 'herdr', tabs: tabs ?? _threeTabs())
    ..holdFetchState = true
    ..holdTabActions = true;
  final c = await _connected(
    session,
    host: 'optimistic-snapshot',
    snapshotAgents: snapshotAgents ?? _snapshotAgents(),
    onTabCloseStarted: onTabCloseStarted,
    onTabCloseRolledBack: onTabCloseRolledBack,
  );
  expect((c.isUsingSnapshotTabs, c.isCtrlDegraded), (true, false));
  return (session, c);
}

(ControllableAuxSession, FakeTerminalRepository, TerminalSessionController)
_singleTabFakeSetup(
  FakeAsync fake, {
  bool holdTabActions = true,
  bool applyTabActionOnRelease = false,
  List<TerminalTab>? tabs,
  ValueChanged<TerminalEvent>? eventSink,
  VoidCallback? onLastTabCloseRolledBack,
}) {
  final session = _singleTabSession(
    holdTabActions: holdTabActions,
    applyTabActionOnRelease: applyTabActionOnRelease,
    tabs: tabs,
  );
  final repo = FakeTerminalRepository.counting((_) => session);
  final c = TerminalSessionController(
    host: buildHost('node-a'),
    repository: repo,
    reconnectInitialDelay: const Duration(milliseconds: 100),
    eventSink: eventSink,
    onLastTabCloseRolledBack: onLastTabCloseRolledBack,
  );
  addTearDown(c.dispose);
  unawaited(c.connect());
  fake.flushMicrotasks();
  expect((c.isConnected, c.tabs.length), (true, tabs?.length ?? 1));
  return (session, repo, c);
}

Future<void> _pumpSheet(WidgetTester tester, TerminalSessionController c) =>
    pumpTerminalApp(
      tester,
      TerminalTabSelectorSheet(
        session: c,
        palette: AppPalette.catppuccin,
        brightness: Brightness.dark,
      ),
    );

Future<void> _pumpRoomsHomeLauncher(
  WidgetTester tester, {
  required TerminalWorkspaceController workspace,
  required RoomTarget host,
}) async {
  final theme = ThemeController(InMemoryThemePreferences());
  await theme.load();
  await pumpTerminalApp(
    tester,
    Builder(
      builder: (context) => Center(
        child: ElevatedButton(
          key: const Key('open-terminal'),
          onPressed: () {
            workspace.open(host);
            unawaited(
              Navigator.of(context).push(
                MaterialPageRoute<void>(
                  builder: (_) => TerminalPage(
                    workspace: workspace,
                    themeController: theme,
                    sftpRepository: NoNetworkSftpRepository(),
                  ),
                ),
              ),
            );
          },
          child: const Text('Rooms Home'),
        ),
      ),
    ),
  );
}

Future<void> _pumpAppShellLaptop(
  WidgetTester tester, {
  required FakeTerminalRepository terminalRepo,
  TerminalWorkspaceController? workspace,
}) async {
  setTestViewport(tester, const Size(800, 1400));
  final roomController = RoomController(
    InMemoryRoomRepository(paired: true),
    FakeRoomClient(
      info: const RoomInfo(
        room: 'ab12',
        self: 'dev',
        nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
      ),
    ),
  );
  addTearDown(roomController.dispose);
  await tester.pumpWidget(
    buildAppShell(
      roomController: roomController,
      workspaceController: workspace,
      terminalRepository: terminalRepo,
      inboxRepository: KvInboxRepository(MemoryKvStore()),
      clock: () => DateTime.utc(2026, 12, 15, 10),
    ),
  );
  await settleAppShell(tester, frames: 15);
  await tester.tap(find.text('Room'));
  await settleAppShell(tester, frames: 10);
  await tester.tap(find.text('laptop'));
  await settleAppShell(tester, frames: 15);
}
