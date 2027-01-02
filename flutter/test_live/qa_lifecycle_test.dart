import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import 'qa_harness.dart';

const qaLifecycleScenarios = <String>[
  'attach',
  'ext-app-git-and-stats',
  'bare-node-and-ext-degradation',
  'new-tab',
  'switch-tab-replay',
  'close-active-tab',
  'ctrl-recover',
  'inflight-tab-op-during-roam',
  'dual-client-same-muxer',
];

void main() {
  qaMain(<String, Future<void> Function(QaEnv env)>{
    // Scenario 1: attach
    'attach': (env) => qaRunScenario(
      env,
      scenario: 'attach',
      body: (harness) async {
        final session = harness.session;
        final log = harness.log;
        final budget = env.responseBudget;
        final t0 = DateTime.now();
        final deadline = t0.add(budget);
        await qaEchoAndWait(
          harness,
          'ATTACH_OK',
          deadline: deadline,
          guard: () => harness.disconnectCount > 0 || !session.isConnected,
          description: 'ATTACH_OK in vt within $budget',
        );
        log.dumpVt('1_attach_ok', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[attach] disconnectCount=${harness.disconnectCount} '
              'has_attach_ok=${qaVtHasMarker(screen, 'ATTACH_OK')}',
          extra: {
            'scenario': 'attach',
            'disconnect_count': harness.disconnectCount,
            'has_attach_ok': qaVtHasMarker(screen, 'ATTACH_OK'),
          },
        );

        expect(
          harness.disconnectCount,
          0,
          reason: 'expected zero disconnects during attach',
        );
        expect(
          session.status,
          TerminalConnectionStatus.connected,
          reason: 'session must remain connected',
        );
        expect(
          qaVtHasMarker(screen, 'ATTACH_OK'),
          isTrue,
          reason: 'ATTACH_OK must appear in active vt screen',
        );
      },
    ),

    // Scenario 1b: ext-app-git-and-stats
    'ext-app-git-and-stats': (env) => qaRunScenario(
      env,
      scenario: 'ext-app-git-and-stats',
      body: (harness) async {
        final session = harness.session;
        final log = harness.log;

        // 1. Host stats from GET /v1/status alongside extensions.app muxer state.
        expect(session.muxer, env.muxer);
        expect(session.tabs, isNotEmpty);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          session.nodeStats?.hasAny == true,
          isTrue,
          reason:
              'GET /v1/status must report host stats alongside extensions.app',
        );

        // 2. Create a local temp git repo on disk and exercise /ext/app/v1/git/{status,diff,docs}
        // over live tunn_ssh_unix_http.
        final repoDir = Directory.systemTemp.createTempSync('tunn-qa-git-');
        try {
          final gitEnv = <String, String>{
            ...Platform.environment,
            'GIT_AUTHOR_NAME': 'QA',
            'GIT_AUTHOR_EMAIL': 'qa@example.com',
            'GIT_COMMITTER_NAME': 'QA',
            'GIT_COMMITTER_EMAIL': 'qa@example.com',
          };
          void runGit(List<String> args) {
            final r = Process.runSync(
              'git',
              args,
              workingDirectory: repoDir.path,
              environment: gitEnv,
            );
            expect(
              r.exitCode,
              0,
              reason: 'git ${args.join(' ')} failed: ${r.stderr}',
            );
          }

          runGit(['init', '-b', 'main']);
          File('${repoDir.path}/README.md').writeAsStringSync('# QA\nline1\n');
          runGit(['add', 'README.md']);
          runGit(['commit', '-m', 'init']);
          File(
            '${repoDir.path}/README.md',
          ).writeAsStringSync('# QA\nline1\nline2-qa-diff\n');

          final gitStatus = await session.filesCache.loadGitStatus(
            repoDir.path,
            force: true,
          );
          expect(
            gitStatus.isRepo,
            isTrue,
            reason: '/ext/app/v1/git/status must see repo',
          );
          expect(gitStatus.branch?.name, 'main');
          expect(
            gitStatus.changes.any((c) => c.path == 'README.md'),
            isTrue,
            reason: '/ext/app/v1/git/status must include dirty README.md',
          );

          final gitDiff = await session.filesCache.diff(
            gitStatus.repo,
            'README.md',
          );
          expect(
            gitDiff,
            contains('line2-qa-diff'),
            reason: '/ext/app/v1/git/diff must return dirty hunk',
          );

          final gitDocs = await session.filesCache.loadDocs(
            repoDir.path,
            force: true,
          );
          expect(
            gitDocs.docs.any((d) => d.name == 'README.md'),
            isTrue,
            reason: '/ext/app/v1/git/docs must discover README.md',
          );

          log.log(
            'summary',
            '[ext-app-git-and-stats] muxer=${session.muxer} '
                'cpu=${session.nodeStats?.cpu} branch=${gitStatus.branch?.name} '
                'docs=${gitDocs.docs.length}',
            extra: {
              'scenario': 'ext-app-git-and-stats',
              'muxer': session.muxer,
              'branch': gitStatus.branch?.name,
              'docs': gitDocs.docs.length,
            },
          );
        } finally {
          repoDir.deleteSync(recursive: true);
        }
      },
    ),

    // Scenario 1c: bare-node-and-ext-degradation
    'bare-node-and-ext-degradation': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for bare-node-and-ext-degradation',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );

      // Part 1: Dedicated bare node (no tunn-app running at all).
      final bareInfo = await qaPostFaultJson(
        env.faultCtrlUrl,
        '/bare_node/start',
      );
      final bareName = bareInfo['node_name'] as String;
      final bareHostKey = (bareInfo['node_host_key'] as String?) ?? '';
      final bareEvents = <TerminalEvent>[];
      final bareHarness = await QaSessionHarness.open(
        env,
        scenario: 'bare-node-and-ext-degradation',
        nodeName: bareName,
        nodeHostKey: bareHostKey,
        expectMuxer: false,
        onEvent: bareEvents.add,
      );
      try {
        final bareSession = bareHarness.session;
        expect(bareSession.isConnected, isTrue);
        expect(bareSession.hasLiveState, isTrue);
        expect(bareSession.muxer, isEmpty);
        expect(bareSession.tabs, isEmpty);
        expect(bareSession.isCtrlDegraded, isFalse);
        expect(
          bareSession.nodeStats?.hasAny == true,
          isTrue,
          reason: 'bare node GET /v1/status must still report host stats',
        );
        expect(
          bareEvents.where((e) => e.kind == 'ctrl_degraded'),
          isEmpty,
          reason: 'bare node must never trigger ctrl_degraded / rehome spam',
        );
        expect(
          bareEvents.where((e) => e.kind == 'ctrl_error'),
          isEmpty,
          reason: 'bare node must never emit ctrl_error',
        );

        // SSH PTY echo works on bare node.
        await qaEchoAndWait(
          bareHarness,
          'BARE_NODE_PTY_OK',
          timeout: const Duration(seconds: 15),
          description: 'BARE_NODE_PTY_OK in bare node vt',
        );

        // OSC 7 bare-shell CWD works and is not clobbered by empty muxer polls.
        bareSession.sendText(
          r"printf '\033]7;file://localhost/tmp\007'"
          '\n',
        );
        await qaWaitUntil(
          () => bareSession.cwd == '/tmp',
          timeout: const Duration(seconds: 10),
          description: 'bare node OSC 7 CWD == /tmp',
        );

        // SFTP still works on bare node.
        final sftp = await bareSession.openSftp();
        try {
          final entries = await sftp.list('/tmp');
          expect(entries, isNotNull);
        } finally {
          await sftp.close();
        }

        // Git status degrades cleanly on bare node without crashing.
        final bareGit = await bareSession.filesCache.loadGitStatus(
          '/tmp',
          force: true,
        );
        expect(bareGit.isRepo, isFalse);
      } finally {
        await bareHarness.close();
      }

      // Part 2: Primary muxer node with tunn-app stopped -> clean bare-shell
      // fallback + SFTP + host stats (zero ctrl_degraded/ctrl_error), then live
      // discovery & recovery on the same session once tunn-app restarts.
      QaSessionHarness? primaryHarness;
      try {
        await qaPostFaultJson(env.faultCtrlUrl, '/tunn_app/stop');

        final primaryEvents = <TerminalEvent>[];
        primaryHarness = await QaSessionHarness.open(
          env,
          scenario: 'bare-node-and-ext-degradation',
          expectMuxer: false,
          statePollInterval: const Duration(milliseconds: 300),
          onEvent: primaryEvents.add,
        );
        final session = primaryHarness.session;
        expect(session.isConnected, isTrue);
        expect(session.hasLiveState, isTrue);
        expect(session.muxer, isEmpty);
        expect(session.tabs, isEmpty);
        expect(session.isCtrlDegraded, isFalse);
        expect(session.nodeStats?.hasAny == true, isTrue);
        expect(
          primaryEvents.where((e) => e.kind == 'ctrl_degraded'),
          isEmpty,
          reason: 'stopped tunn-app must not trigger ctrl_degraded / rehome',
        );
        expect(
          primaryEvents.where((e) => e.kind == 'ctrl_error'),
          isEmpty,
          reason:
              'stopped tunn-app (503 ext_unavailable / absent ext) must not emit ctrl_error',
        );

        await qaEchoAndWait(
          primaryHarness,
          'PRIMARY_BARE_FALLBACK_OK',
          timeout: const Duration(seconds: 15),
          description: 'PRIMARY_BARE_FALLBACK_OK with tunn-app stopped',
        );

        // SFTP still works while tunn-app is down.
        final sftp = await session.openSftp();
        try {
          final entries = await sftp.list('/tmp');
          expect(entries, isNotNull);
        } finally {
          await sftp.close();
        }

        // Restart tunn-app and verify live automatic discovery on the existing session!
        await qaPostFaultJson(env.faultCtrlUrl, '/tunn_app/start');
        await qaWaitUntil(
          () => session.muxer == env.muxer && session.tabs.isNotEmpty,
          timeout: const Duration(seconds: 15),
          description:
              'primary session discovers extensions.app and muxer tabs after tunn-app restart',
        );
        expect(session.isCtrlDegraded, isFalse);
      } finally {
        try {
          await qaPostFaultJson(env.faultCtrlUrl, '/tunn_app/start');
        } catch (_) {}
        if (primaryHarness != null) {
          await primaryHarness.close();
        }
      }
    },

    // Scenario 2: new-tab
    'new-tab': (env) => qaRunScenario(
      env,
      scenario: 'new-tab',
      body: (harness) async {
        final session = harness.session;
        final log = harness.log;
        final tabAId = (session.activeTab ?? session.tabs.first).id;
        final initialCount = session.tabs.length;

        log.log(
          'tab_action',
          '[new-tab] newTab()',
          extra: {'scenario': 'new-tab'},
        );
        final created = await session.newTab();
        expect(created, isTrue, reason: 'newTab() must succeed');
        await qaWaitUntil(
          () =>
              session.tabs.length == 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description:
              'controller auto-switched to settled Tab B (2 tabs total)',
        );
        final tabBId = session.activeTab!.id;
        harness.registerCleanupTab(tabBId);

        await Future<void>.delayed(const Duration(milliseconds: 300));
        await qaEchoAndWait(
          harness,
          'NEW_TAB_B_MARK',
          timeout: const Duration(seconds: 15),
          description: 'NEW_TAB_B_MARK in vt screen',
        );
        log.dumpVt('2_new_tab_b', session.terminal);

        // Verify the latest muxer state_applied event agrees on tab count == 2.
        final ctrlStateEvents = log.events
            .where(
              (e) => e.kind == 'state_applied' && e.fields['source'] == 'ctrl',
            )
            .toList();
        expect(
          ctrlStateEvents,
          isNotEmpty,
          reason: 'expected live ctrl state_applied events',
        );
        final latestCtrlTabCount = ctrlStateEvents.last.fields['tab_count'];

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[new-tab] initial=$initialCount tabs=${session.tabs.length} '
              'active=$tabBId ctrlTabCount=$latestCtrlTabCount',
          extra: {
            'scenario': 'new-tab',
            'initial_tab_count': initialCount,
            'tab_count': session.tabs.length,
            'tab_b': tabBId,
            'ctrl_tab_count': latestCtrlTabCount,
          },
        );

        expect(harness.disconnectCount, 0);
        expect(session.tabs.length, 2, reason: '[N] tab count must be 2');
        expect(
          latestCtrlTabCount,
          session.tabs.length,
          reason: 'tab count must match muxer ground truth',
        );
        expect(
          session.activeTab?.id,
          tabBId,
          reason: 'controller must be focused on Tab B',
        );
        expect(
          TerminalSessionController.isPendingTabId(tabBId),
          isFalse,
          reason: 'Tab B id must be settled (not pending)',
        );
        expect(
          qaVtHasMarker(screen, 'NEW_TAB_B_MARK'),
          isTrue,
          reason: 'NEW_TAB_B_MARK must appear in active vt screen',
        );
      },
    ),

    // Scenario 3: switch-tab-replay
    'switch-tab-replay': (env) => qaRunScenario(
      env,
      scenario: 'switch-tab-replay',
      body: (harness) async {
        final session = harness.session;
        final log = harness.log;
        final tabAId = (session.activeTab ?? session.tabs.first).id;

        // Mark Tab A.
        await qaEchoAndWait(
          harness,
          'A_MARK',
          timeout: const Duration(seconds: 15),
          description: 'A_MARK on Tab A',
        );
        log.dumpVt('3_tab_a', session.terminal);
        qaAssertTerminalBufferSane(session.terminal, context: 'initial Tab A');

        // Create and mark Tab B.
        final created = await session.newTab();
        expect(created, isTrue, reason: 'newTab() must succeed');
        await qaWaitUntil(
          () =>
              session.tabs.length == 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'focus switched to Tab B',
        );
        final tabBId = session.activeTab!.id;
        harness.registerCleanupTab(tabBId);

        await Future<void>.delayed(const Duration(milliseconds: 300));
        await qaEchoAndWait(
          harness,
          'B_MARK',
          timeout: const Duration(seconds: 15),
          description: 'B_MARK on Tab B',
        );
        log.dumpVt('3_tab_b', session.terminal);
        qaAssertTerminalBufferSane(session.terminal, context: 'initial Tab B');

        // Switch B -> A.
        log.log(
          'tab_action',
          '[switch-tab-replay] selectTab($tabAId) (B -> A)',
          extra: {'scenario': 'switch-tab-replay', 'target': tabAId},
        );
        final switchedToA = await session.selectTab(tabAId);
        expect(switchedToA, isTrue, reason: 'selectTab(tabA) must succeed');
        await qaWaitUntil(
          () {
            final screen = activeScreenText(session.terminal);
            return session.activeTab?.id == tabAId &&
                qaVtHasMarker(screen, 'A_MARK') &&
                !screen.contains('B_MARK');
          },
          timeout: const Duration(seconds: 15),
          description: 'B -> A replay shows A_MARK and hides B_MARK',
        );
        log.dumpVt('3_switch_b_to_a', session.terminal);
        qaAssertTerminalBufferSane(session.terminal, context: 'after B -> A');
        final screenA = activeScreenText(session.terminal);
        expect(qaVtHasMarker(screenA, 'A_MARK'), isTrue);
        expect(screenA.contains('B_MARK'), isFalse);

        // Switch A -> B.
        log.log(
          'tab_action',
          '[switch-tab-replay] selectTab($tabBId) (A -> B)',
          extra: {'scenario': 'switch-tab-replay', 'target': tabBId},
        );
        final switchedToB = await session.selectTab(tabBId);
        expect(switchedToB, isTrue, reason: 'selectTab(tabB) must succeed');
        await qaWaitUntil(
          () {
            final screen = activeScreenText(session.terminal);
            return session.activeTab?.id == tabBId &&
                qaVtHasMarker(screen, 'B_MARK') &&
                !screen.contains('A_MARK');
          },
          timeout: const Duration(seconds: 15),
          description: 'A -> B replay shows B_MARK and hides A_MARK',
        );
        log.dumpVt('3_switch_a_to_b', session.terminal);
        qaAssertTerminalBufferSane(session.terminal, context: 'after A -> B');
        final screenB = activeScreenText(session.terminal);
        expect(qaVtHasMarker(screenB, 'B_MARK'), isTrue);
        expect(screenB.contains('A_MARK'), isFalse);

        log.log(
          'summary',
          '[switch-tab-replay] B->A->B verified disconnectCount=${harness.disconnectCount}',
          extra: {
            'scenario': 'switch-tab-replay',
            'tab_a': tabAId,
            'tab_b': tabBId,
            'disconnect_count': harness.disconnectCount,
          },
        );
        expect(harness.disconnectCount, 0);
        expect(session.status, TerminalConnectionStatus.connected);
      },
    ),

    // Scenario 4: close-active-tab
    'close-active-tab': (env) => qaRunScenario(
      env,
      scenario: 'close-active-tab',
      body: (harness) async {
        final session = harness.session;
        final log = harness.log;
        final tabAId = (session.activeTab ?? session.tabs.first).id;

        // Step 1: send `echo TAB_A_MARK\n` and wait for TAB_A_MARK on screen.
        await qaEchoAndWait(
          harness,
          'TAB_A_MARK',
          timeout: const Duration(seconds: 15),
          description: 'TAB_A_MARK in vt screen',
        );
        log.dumpVt('4_01_tab_a', session.terminal);
        log.log(
          'step',
          '[close-active-tab] TAB_A_MARK observed on tabA=$tabAId',
          extra: {'scenario': 'close-active-tab'},
        );

        // Step 2: call newTab(), confirm focus switched to Tab B, send TAB_B_MARK.
        log.log(
          'tab_action',
          '[close-active-tab] newTab()',
          extra: {'scenario': 'close-active-tab'},
        );
        final created = await session.newTab();
        expect(created, isTrue, reason: 'newTab() must succeed');
        await qaWaitUntil(
          () =>
              session.tabs.length == 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'focus switched to Tab B (2 tabs total)',
        );
        final tabBId = session.activeTab!.id;
        harness.registerCleanupTab(tabBId);
        log.log(
          'tab_action',
          '[close-active-tab] newTab() settled: tabB=$tabBId tabs=${session.tabs.length}',
          extra: {
            'scenario': 'close-active-tab',
            'tab_b': tabBId,
            'tab_count': session.tabs.length,
          },
        );

        // Give the newly attached shell a brief moment to initialize before sending.
        await Future<void>.delayed(const Duration(milliseconds: 300));
        await qaEchoAndWait(
          harness,
          'TAB_B_MARK',
          timeout: const Duration(seconds: 15),
          description: 'TAB_B_MARK in vt screen',
        );
        log.dumpVt('4_02_tab_b', session.terminal);
        log.log(
          'step',
          '[close-active-tab] TAB_B_MARK observed on tabB=$tabBId',
          extra: {'scenario': 'close-active-tab'},
        );

        // Step 3: closeTab(B) — closing the ACTIVE tab while Tab A survives.
        log.log(
          'tab_action',
          '[close-active-tab] closeTab($tabBId)',
          extra: {'scenario': 'close-active-tab'},
        );
        final closed = await session.closeTab(tabBId);
        log.log(
          'tab_action',
          '[close-active-tab] closeTab($tabBId) returned=$closed '
              'status=${session.status.name} tabs=${session.tabs.length} '
              'active=${session.activeTab?.id}',
          extra: {
            'scenario': 'close-active-tab',
            'returned': closed,
            'status': session.status.name,
            'tab_count': session.tabs.length,
            'active_tab': session.activeTab?.id,
          },
        );

        // Wait for retarget to Tab A (or early abort if session disconnected).
        final retargetBudget = env.responseBudget;
        await qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tabs.length == 1 && session.activeTab?.id == tabAId),
          timeout: retargetBudget,
          description: 'retarget to Tab A after closeTab($tabBId)',
        );
        log.dumpVt('4_03_after_close_tab_b', session.terminal);

        if (harness.disconnectCount > 0 || !session.isConnected) {
          log.log(
            'assert_fail',
            '[close-active-tab] session disconnected after closeTab($tabBId): '
                'status=${session.status.name} disconnectCount=${harness.disconnectCount}',
            extra: {'scenario': 'close-active-tab'},
          );
          fail(
            'Session disconnected after closeTab($tabBId): '
            'status=${session.status.name}, disconnectCount=${harness.disconnectCount}',
          );
        }

        // Step 4: send `echo AFTER_CLOSE_OK\n` and measure the `3s + 4*RTT`
        // budget strictly from the instant `sendText` is called.
        final afterCloseBudget = env.responseBudget;
        final t0 = DateTime.now();
        final afterCloseDeadline = t0.add(afterCloseBudget);
        await qaEchoAndWait(
          harness,
          'AFTER_CLOSE_OK',
          deadline: afterCloseDeadline,
          guard: () => harness.disconnectCount > 0 || !session.isConnected,
          description: 'AFTER_CLOSE_OK in vt within $afterCloseBudget',
        );
        log.dumpVt('4_04_after_close_ok', session.terminal);

        final finalScreen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[close-active-tab] disconnectCount=${harness.disconnectCount} '
              'active=${session.activeTab?.id} tabs=${session.tabs.length} '
              'minTabs=${harness.minTabCountAfterAttach}',
          extra: {
            'scenario': 'close-active-tab',
            'disconnect_count': harness.disconnectCount,
            'active_tab': session.activeTab?.id,
            'tab_a': tabAId,
            'tab_count': session.tabs.length,
            'min_tab_count': harness.minTabCountAfterAttach,
            'has_after_close_ok': qaVtHasMarker(finalScreen, 'AFTER_CLOSE_OK'),
            'has_tab_b_mark': finalScreen.contains('TAB_B_MARK'),
          },
        );

        expect(
          harness.disconnectCount,
          0,
          reason: 'expected zero disconnects after initial connect',
        );
        expect(
          session.status,
          TerminalConnectionStatus.connected,
          reason: 'session must remain connected',
        );
        expect(
          session.activeTab?.id,
          tabAId,
          reason: 'active tab must converge back to Tab A ($tabAId)',
        );
        expect(
          session.tabs.length,
          1,
          reason: 'tab count must be 1 after closing Tab B',
        );
        expect(
          harness.minTabCountAfterAttach,
          greaterThanOrEqualTo(1),
          reason: 'tab count must never drop to 0',
        );
        expect(
          qaVtHasMarker(finalScreen, 'AFTER_CLOSE_OK'),
          isTrue,
          reason: 'AFTER_CLOSE_OK must appear in active vt screen',
        );
        expect(
          finalScreen.contains('TAB_B_MARK'),
          isFalse,
          reason: 'TAB_B_MARK must be absent from the active screen',
        );
      },
    ),

    // Scenario 5: ctrl-recover
    'ctrl-recover': (env) => qaRunScenario(
      env,
      scenario: 'ctrl-recover',
      requiresFaultCtrl: true,
      // Keep maxAutoReconnectAttempts: 0 so recovery must come from the
      // embedded dial resume engine + TunnCtrlChannel's own backoff/re-open,
      // not a silent SSH session teardown/reconnect.
      body: (harness) async {
        final session = harness.session;
        final log = harness.log;
        await qaEchoAndWait(
          harness,
          'PRE_FAULT_OK',
          timeout: const Duration(seconds: 15),
          description: 'PRE_FAULT_OK before fault injection',
        );
        log.dumpVt('5_01_pre_fault', session.terminal);

        final routeBefore = session.tunnelRoute?.kind;
        final udpBefore = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final droppedBefore = qaUdpDroppedTotal(udpBefore);

        final faultEventIndex = log.events.length;
        log.log(
          'step',
          '[ctrl-recover] injecting 8s TCP+UDP blackhole + TCP drop via '
              '${env.faultCtrlUrl} (route=$routeBefore)',
          extra: {'scenario': 'ctrl-recover', 'route': routeBefore},
        );
        await qaPostFaultJson(env.faultCtrlUrl, '/profile', <String, Object?>{
          'profile': 'blackhole',
          'duration_ms': 8000,
        });
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all', 'duration_ms': 8000},
        );
        await qaPostFaultJson(env.faultCtrlUrl, '/drop');

        // Wait for the 8s blackhole window to elapse so recovery checks cannot
        // match pre-blackhole state.
        await Future<void>.delayed(const Duration(milliseconds: 8500));
        final udpAfter = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final droppedAfter = qaUdpDroppedTotal(udpAfter);
        if (routeBefore == TunnelRouteKind.direct) {
          expect(
            droppedAfter,
            greaterThan(droppedBefore),
            reason:
                '8s UDP all-blackhole must drop live direct datagrams '
                '(before=$droppedBefore, after=$droppedAfter, udp=$udpAfter)',
          );
        }
        final postBlackholeIndex = log.events.length;
        session.refreshState();

        bool hasCtrlRecovered() => log.events
            .skip(faultEventIndex)
            .any((e) => e.kind == 'ctrl_recovered');

        bool hasPostBlackholeCtrlSuccess() => log.events
            .skip(postBlackholeIndex)
            .any(
              (e) =>
                  (e.kind == 'ctrl_req' &&
                      (e.fields['op'] == 'state' || e.fields['op'] == 'tab') &&
                      e.fields['ok'] == true) ||
                  (e.kind == 'state_applied' && e.fields['source'] == 'ctrl'),
            );

        await qaWaitUntil(
          () =>
              session.status == TerminalConnectionStatus.disconnected ||
              session.status == TerminalConnectionStatus.failed ||
              (session.isConnected &&
                  !session.isCtrlDegraded &&
                  (hasCtrlRecovered() || hasPostBlackholeCtrlSuccess())),
          timeout: const Duration(seconds: 30),
          description: 'control channel recovery after 8s blackhole + drop',
        );

        expect(
          session.isConnected,
          isTrue,
          reason:
              'session must remain connected (status=${session.status.name}, '
              'disconnectCount=${harness.disconnectCount})',
        );
        expect(
          session.isCtrlDegraded,
          isFalse,
          reason: 'isCtrlDegraded must not remain stuck true after recovery',
        );
        expect(
          hasCtrlRecovered() || hasPostBlackholeCtrlSuccess(),
          isTrue,
          reason:
              'expected ctrl_recovered event or successful post-blackhole '
              'ctrl state/tab operation',
        );

        await qaEchoAndWait(
          harness,
          'RECOVERED_OK',
          timeout: const Duration(seconds: 15),
          description: 'RECOVERED_OK in vt after ctrl recovery',
        );
        log.dumpVt('5_02_ctrl_recovered', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[ctrl-recover] ctrlRecovered=${hasCtrlRecovered()} '
              'postBlackholeCtrlOk=${hasPostBlackholeCtrlSuccess()} '
              'isCtrlDegraded=${session.isCtrlDegraded} '
              'hasRecoveredOk=${qaVtHasMarker(screen, 'RECOVERED_OK')}',
          extra: {
            'scenario': 'ctrl-recover',
            'ctrl_recovered': hasCtrlRecovered(),
            'post_blackhole_ctrl_ok': hasPostBlackholeCtrlSuccess(),
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_recovered_ok': qaVtHasMarker(screen, 'RECOVERED_OK'),
            'disconnect_count': harness.disconnectCount,
          },
        );
        expect(
          qaVtHasMarker(screen, 'RECOVERED_OK'),
          isTrue,
          reason: 'RECOVERED_OK must appear in active vt screen',
        );
      },
    ),

    // Scenario W2-2: inflight-tab-op-during-roam
    'inflight-tab-op-during-roam': (env) => qaRunScenario(
      env,
      scenario: 'inflight-tab-op-during-roam',
      requiresFaultCtrl: true,
      body: (harness) async {
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason: 'inflight-tab-op-during-roam must start on direct',
        );
        final tabAId = (session.activeTab ?? session.tabs.first).id;
        await qaEchoAndWait(
          harness,
          'INFLIGHT_TABA_PRE',
          timeout: const Duration(seconds: 15),
          description: 'INFLIGHT_TABA_PRE on tabA before newTab()',
        );

        // Phase 1: Fire newTab() and immediately inject UDP existing_flows
        // blackhole + probeLink() while the RPC is in flight.
        log.log(
          'step',
          '[inflight-tab-op-during-roam] firing newTab() + UDP existing_flows blackhole + probeLink()',
          extra: {'scenario': 'inflight-tab-op-during-roam'},
        );
        final newTabFuture = session.newTab();
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'existing_flows', 'duration_ms': 15000},
        );
        session.probeLink();
        final created = await newTabFuture;
        log.log(
          'step',
          '[inflight-tab-op-during-roam] newTab() returned $created tabs=${session.tabs.length} route=${session.tunnelRoute?.kind}',
          extra: {
            'scenario': 'inflight-tab-op-during-roam',
            'created': created,
            'tab_count': session.tabs.length,
            'route': session.tunnelRoute?.kind,
          },
        );

        await qaWaitUntil(
          () {
            if (harness.disconnectCount > 0 || !session.isConnected) {
              return true;
            }
            final screen = activeScreenText(session.terminal);
            return session.tabs.length == 2 &&
                session.activeTab != null &&
                session.tabs.every(
                  (t) => !TerminalSessionController.isPendingTabId(t.id),
                ) &&
                screen.trim().isNotEmpty &&
                !screen.contains('INFLIGHT_TABA_PRE');
          },
          timeout: const Duration(seconds: 20),
          description:
              'settled 2 non-pending tabs with tabB painted after in-flight newTab during UDP roam',
        );
        await Future<void>.delayed(const Duration(milliseconds: 300));
        final tabBId = session.tabs.firstWhere((t) => t.id != tabAId).id;
        harness.registerCleanupTab(tabBId);
        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);
        expect(session.tabs.length, 2);

        // Phase 2: Fire selectTab(tabA) and immediately inject UDP all
        // blackhole + probeLink() to force failover to relay mid-RPC.
        log.log(
          'step',
          '[inflight-tab-op-during-roam] firing selectTab($tabAId) + UDP all blackhole + probeLink()',
          extra: {'scenario': 'inflight-tab-op-during-roam', 'tab_a': tabAId},
        );
        final selectFuture = session.selectTab(tabAId);
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );
        session.probeLink();
        await selectFuture;

        await qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  session.activeTab?.id == tabAId &&
                  !session.isCtrlDegraded &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  ) &&
                  qaVtHasMarker(
                    activeScreenText(session.terminal),
                    'INFLIGHT_TABA_PRE',
                  )),
          timeout: const Duration(seconds: 25),
          description:
              'failover to relay with settled active tabA and tabA screen replayed',
        );
        await Future<void>.delayed(const Duration(milliseconds: 300));

        await qaEchoAndWait(
          harness,
          'INFLIGHT_TAB_OK',
          timeout: const Duration(seconds: 15),
          guard: () => harness.disconnectCount > 0 || !session.isConnected,
          description: 'INFLIGHT_TAB_OK on tabA after relay failover',
        );
        log.dumpVt('w2_inflight_tab_ok', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[inflight-tab-op-during-roam] route=${session.tunnelRoute?.kind} '
              'active=${session.activeTab?.id} tabs=${session.tabs.length} '
              'disconnectCount=${harness.disconnectCount}',
          extra: {
            'scenario': 'inflight-tab-op-during-roam',
            'route': session.tunnelRoute?.kind,
            'active_tab': session.activeTab?.id,
            'tab_count': session.tabs.length,
            'disconnect_count': harness.disconnectCount,
          },
        );

        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);
        expect(session.tunnelRoute?.kind, TunnelRouteKind.relay);
        expect(session.activeTab?.id, tabAId);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          qaVtHasMarker(screen, 'INFLIGHT_TAB_OK'),
          isTrue,
          reason: 'INFLIGHT_TAB_OK must appear in active vt screen',
        );
      },
    ),

    // Scenario W2-4: dual-client-same-muxer
    'dual-client-same-muxer': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for dual-client-same-muxer',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      QaSessionHarness? harnessA;
      QaSessionHarness? harnessB;
      String? tabBId;
      try {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        // Open TWO TerminalSessionController instances concurrently to the SAME
        // qa-node and SAME muxer, assigning each handle as soon as it resolves
        // so finally always closes both even if the other fails.
        final openA = QaSessionHarness.open(
          env,
          scenario: 'dual-client-same-muxer-A',
        ).then((h) => harnessA = h);
        final openB = QaSessionHarness.open(
          env,
          scenario: 'dual-client-same-muxer-B',
        ).then((h) => harnessB = h);
        final results = await Future.wait<QaSessionHarness>([openA, openB]);
        final hA = results[0];
        final hB = results[1];
        final sessionA = hA.session;
        final sessionB = hB.session;
        final log = hA.log;

        final tabAId = (sessionA.activeTab ?? sessionA.tabs.first).id;
        final initialTabCount = sessionA.tabs.length;

        // harnessA creates a new tab and echoes a marker.
        expect(
          await sessionA.newTab(),
          isTrue,
          reason: 'harnessA.newTab() must succeed',
        );
        await qaWaitUntil(
          () =>
              sessionA.tabs.length == initialTabCount + 1 &&
              sessionA.activeTab != null &&
              sessionA.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(sessionA.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'harnessA tabB settled',
        );
        tabBId = sessionA.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 250));

        await qaEchoAndWait(
          hA,
          'DUAL_A_TAB2_OK',
          timeout: const Duration(seconds: 15),
          description: 'DUAL_A_TAB2_OK on harnessA',
        );

        // harnessB must converge to the new tab count and observe tabBId.
        await qaWaitUntil(
          () =>
              sessionB.tabs.length == initialTabCount + 1 &&
              sessionB.tabs.any((t) => t.id == tabBId),
          timeout: const Duration(seconds: 15),
          description: 'harnessB converged to new tab count',
        );

        // Inject a UDP roam on qa-node and verify BOTH clients stay connected
        // and interactive.
        log.log(
          'step',
          '[dual-client-same-muxer] injecting UDP existing_flows roam',
          extra: {'scenario': 'dual-client-same-muxer'},
        );
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'existing_flows', 'duration_ms': 15000},
        );
        sessionA.probeLink();
        sessionB.probeLink();

        await qaWaitUntil(
          () =>
              harnessA!.disconnectCount > 0 ||
              harnessB!.disconnectCount > 0 ||
              (sessionA.isConnected &&
                  sessionB.isConnected &&
                  !(sessionA.tunnelRoute?.linkDown ?? false) &&
                  !(sessionB.tunnelRoute?.linkDown ?? false) &&
                  !sessionA.isCtrlDegraded &&
                  !sessionB.isCtrlDegraded),
          timeout: const Duration(seconds: 20),
          description: 'both dual clients recovered after UDP roam',
        );

        await qaEchoAndWait(
          hA,
          'DUAL_A_ROAM_OK',
          timeout: const Duration(seconds: 15),
          guard: () => harnessA!.disconnectCount > 0 || !sessionA.isConnected,
          description: 'DUAL_A_ROAM_OK on harnessA',
        );

        await qaEchoAndWait(
          hB,
          'DUAL_B_ROAM_OK',
          timeout: const Duration(seconds: 15),
          guard: () => harnessB!.disconnectCount > 0 || !sessionB.isConnected,
          description: 'DUAL_B_ROAM_OK on harnessB',
        );

        log.log(
          'summary',
          '[dual-client-same-muxer] A(route=${sessionA.tunnelRoute?.kind}, '
              'disconnects=${hA.disconnectCount}, tabs=${sessionA.tabs.length}) '
              'B(route=${sessionB.tunnelRoute?.kind}, '
              'disconnects=${hB.disconnectCount}, tabs=${sessionB.tabs.length})',
          extra: {
            'scenario': 'dual-client-same-muxer',
            'a_route': sessionA.tunnelRoute?.kind,
            'b_route': sessionB.tunnelRoute?.kind,
            'a_disconnects': hA.disconnectCount,
            'b_disconnects': hB.disconnectCount,
          },
        );

        expect(hA.disconnectCount, 0);
        expect(hB.disconnectCount, 0);
        expect(sessionA.isConnected, isTrue);
        expect(sessionB.isConnected, isTrue);
        expect(sessionA.isCtrlDegraded, isFalse);
        expect(sessionB.isCtrlDegraded, isFalse);
        expect(
          qaVtHasMarker(activeScreenText(sessionA.terminal), 'DUAL_A_ROAM_OK'),
          isTrue,
        );
        expect(
          qaVtHasMarker(activeScreenText(sessionB.terminal), 'DUAL_B_ROAM_OK'),
          isTrue,
        );
      } on Object catch (err) {
        final failedA = harnessA;
        if (failedA != null) {
          failedA.log.dumpVt(
            'FAIL_dual-client-same-muxer_A',
            failedA.session.terminal,
          );
          failedA.log.log(
            'assert_fail',
            '[dual-client-same-muxer] $err',
            extra: {'scenario': 'dual-client-same-muxer'},
          );
        }
        final failedB = harnessB;
        if (failedB != null) {
          failedB.log.dumpVt(
            'FAIL_dual-client-same-muxer_B',
            failedB.session.terminal,
          );
        }
        rethrow;
      } finally {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        final closeA = harnessA;
        if (closeA != null) {
          await closeA.cleanupTabIfPresent(tabBId);
          await closeA.close();
        }
        final closeB = harnessB;
        if (closeB != null) {
          await closeB.close();
        }
      }
    },
  });
}
