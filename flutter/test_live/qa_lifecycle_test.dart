import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import 'qa_harness.dart';

const qaLifecycleScenarios = <String>[
  'attach',
  'new-tab',
  'switch-tab-replay',
  'close-active-tab',
  'ctrl-recover',
  'inflight-tab-op-during-roam',
  'dual-client-same-muxer',
];

void main() {
  qaMain(
    <String, Future<void> Function(QaEnv env)>{
      // Scenario 1: attach
      'attach': (env) async {
      final harness = await QaSessionHarness.open(env, scenario: 'attach');
      final session = harness.session;
      final log = harness.log;
      try {
        final budget = env.responseBudget;
        final t0 = DateTime.now();
        final deadline = t0.add(budget);
        session.sendText(qaEchoMarker('ATTACH_OK'));
        await qaWaitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(activeScreenText(session.terminal), 'ATTACH_OK'),
          deadline: deadline,
          description: 'ATTACH_OK in conduit_vt within $budget',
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
          reason: 'ATTACH_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_attach', session.terminal);
        log.log('assert_fail', '[attach] $err', extra: {'scenario': 'attach'});
        rethrow;
      } finally {
        await harness.close();
      }
      },

      // Scenario 2: new-tab
      'new-tab': (env) async {
      final harness = await QaSessionHarness.open(env, scenario: 'new-tab');
      final session = harness.session;
      final log = harness.log;
      String? tabBId;
      try {
        final tabAId = (session.activeTab ?? session.tabs.first).id;
        final initialCount = session.tabs.length;

        log.log('tab_action', '[new-tab] newTab()', extra: {'scenario': 'new-tab'});
        final created = await session.newTab();
        expect(created, isTrue, reason: 'newTab() must succeed');
        await qaWaitUntil(
          () =>
              session.tabs.length == 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'controller auto-switched to settled Tab B (2 tabs total)',
        );
        tabBId = session.activeTab!.id;

        await Future<void>.delayed(const Duration(milliseconds: 300));
        session.sendText(qaEchoMarker('NEW_TAB_B_MARK'));
        await qaWaitUntil(
          () => qaVtHasMarker(
            activeScreenText(session.terminal),
            'NEW_TAB_B_MARK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'NEW_TAB_B_MARK in conduit_vt screen',
        );
        log.dumpVt('2_new_tab_b', session.terminal);

        // Verify the latest muxer state_applied event agrees on tab count == 2.
        final ctrlStateEvents = log.events
            .where(
              (e) =>
                  e.kind == 'state_applied' &&
                  e.fields['source'] == 'ctrl',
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
          reason: 'NEW_TAB_B_MARK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_new-tab', session.terminal);
        log.log('assert_fail', '[new-tab] $err', extra: {'scenario': 'new-tab'});
        rethrow;
      } finally {
        await harness.cleanupTabIfPresent(tabBId);
        await harness.close();
      }
      },

      // Scenario 3: switch-tab-replay
      'switch-tab-replay': (env) async {
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'switch-tab-replay',
      );
      final session = harness.session;
      final log = harness.log;
      String? tabBId;
      try {
        final tabAId = (session.activeTab ?? session.tabs.first).id;

        // Mark Tab A.
        session.sendText(qaEchoMarker('A_MARK'));
        await qaWaitUntil(
          () => qaVtHasMarker(activeScreenText(session.terminal), 'A_MARK'),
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
        tabBId = session.activeTab!.id;

        await Future<void>.delayed(const Duration(milliseconds: 300));
        session.sendText(qaEchoMarker('B_MARK'));
        await qaWaitUntil(
          () => qaVtHasMarker(activeScreenText(session.terminal), 'B_MARK'),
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
      } on Object catch (err) {
        log.dumpVt('FAIL_switch-tab-replay', session.terminal);
        log.log(
          'assert_fail',
          '[switch-tab-replay] $err',
          extra: {'scenario': 'switch-tab-replay'},
        );
        rethrow;
      } finally {
        await harness.cleanupTabIfPresent(tabBId);
        await harness.close();
      }
      },

      // Scenario 4: close-active-tab
      'close-active-tab': (env) async {
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'close-active-tab',
      );
      final session = harness.session;
      final log = harness.log;
      String? tabBId;
      try {
        final tabAId = (session.activeTab ?? session.tabs.first).id;

        // Step 1: send `echo TAB_A_MARK\n` and wait for TAB_A_MARK on screen.
        session.sendText(qaEchoMarker('TAB_A_MARK'));
        await qaWaitUntil(
          () => qaVtHasMarker(activeScreenText(session.terminal), 'TAB_A_MARK'),
          timeout: const Duration(seconds: 15),
          description: 'TAB_A_MARK in conduit_vt screen',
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
        tabBId = session.activeTab!.id;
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
        session.sendText(qaEchoMarker('TAB_B_MARK'));
        await qaWaitUntil(
          () => qaVtHasMarker(activeScreenText(session.terminal), 'TAB_B_MARK'),
          timeout: const Duration(seconds: 15),
          description: 'TAB_B_MARK in conduit_vt screen',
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
        session.sendText(qaEchoMarker('AFTER_CLOSE_OK'));

        await qaWaitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(
                activeScreenText(session.terminal),
                'AFTER_CLOSE_OK',
              ),
          deadline: afterCloseDeadline,
          description: 'AFTER_CLOSE_OK in conduit_vt within $afterCloseBudget',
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
          reason: 'AFTER_CLOSE_OK must appear in active conduit_vt screen',
        );
        expect(
          finalScreen.contains('TAB_B_MARK'),
          isFalse,
          reason: 'TAB_B_MARK must be absent from the active screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_close-active-tab', session.terminal);
        log.log(
          'assert_fail',
          '[close-active-tab] $err',
          extra: {'scenario': 'close-active-tab'},
        );
        rethrow;
      } finally {
        await harness.cleanupTabIfPresent(tabBId);
        await harness.close();
      }
      },

      // Scenario 5: ctrl-recover
      'ctrl-recover': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason: 'env.json must provide fault_ctrl_url for ctrl-recover',
      );
      // Preserve the configured base profile (`clean` or `slow`); only fall
      // back to `clean` if the harness was started with `drop`/`blackhole`
      // (which would reject the initial connection before mid-session fault
      // injection).
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      // Keep maxAutoReconnectAttempts: 0 so recovery must come from the
      // embedded dial resume engine + TunnCtrlChannel's own backoff/re-open,
      // not a silent SSH session teardown/reconnect.
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'ctrl-recover',
      );
      final session = harness.session;
      final log = harness.log;
      try {
        session.sendText(qaEchoMarker('PRE_FAULT_OK'));
        await qaWaitUntil(
          () =>
              qaVtHasMarker(activeScreenText(session.terminal), 'PRE_FAULT_OK'),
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

        session.sendText(qaEchoMarker('RECOVERED_OK'));
        await qaWaitUntil(
          () =>
              qaVtHasMarker(activeScreenText(session.terminal), 'RECOVERED_OK'),
          timeout: const Duration(seconds: 15),
          description: 'RECOVERED_OK in conduit_vt after ctrl recovery',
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
          reason: 'RECOVERED_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_ctrl-recover', session.terminal);
        log.log(
          'assert_fail',
          '[ctrl-recover] $err',
          extra: {'scenario': 'ctrl-recover'},
        );
        rethrow;
      } finally {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
      },

      // Scenario W2-2: inflight-tab-op-during-roam
      'inflight-tab-op-during-roam': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for inflight-tab-op-during-roam',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      QaSessionHarness? harness;
      String? tabBId;
      try {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        harness = await QaSessionHarness.open(
          env,
          scenario: 'inflight-tab-op-during-roam',
        );
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason: 'inflight-tab-op-during-roam must start on direct',
        );
        final tabAId = (session.activeTab ?? session.tabs.first).id;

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
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tabs.length == 2 &&
                  session.activeTab != null &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  )),
          timeout: const Duration(seconds: 20),
          description: 'settled 2 non-pending tabs after in-flight newTab during UDP roam',
        );
        tabBId = session.tabs.firstWhere((t) => t.id != tabAId).id;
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
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  session.activeTab?.id == tabAId &&
                  !session.isCtrlDegraded &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  )),
          timeout: const Duration(seconds: 25),
          description: 'failover to relay with settled active tabA',
        );
        await Future<void>.delayed(const Duration(milliseconds: 250));

        session.sendText(qaEchoMarker('INFLIGHT_TAB_OK'));
        await qaWaitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(activeScreenText(session.terminal), 'INFLIGHT_TAB_OK'),
          timeout: const Duration(seconds: 15),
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
          reason: 'INFLIGHT_TAB_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_inflight-tab-op-during-roam',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[inflight-tab-op-during-roam] $err',
            extra: {'scenario': 'inflight-tab-op-during-roam'},
          );
        }
        rethrow;
      } finally {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        if (harness != null) {
          await harness.cleanupTabIfPresent(tabBId);
          await harness.close();
        }
      }
      },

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

        sessionA.sendText(qaEchoMarker('DUAL_A_TAB2_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(activeScreenText(sessionA.terminal), 'DUAL_A_TAB2_OK'),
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

        sessionA.sendText(qaEchoMarker('DUAL_A_ROAM_OK'));
        await qaWaitUntil(
          () =>
              harnessA!.disconnectCount > 0 ||
              !sessionA.isConnected ||
              qaVtHasMarker(activeScreenText(sessionA.terminal), 'DUAL_A_ROAM_OK'),
          timeout: const Duration(seconds: 15),
          description: 'DUAL_A_ROAM_OK on harnessA',
        );

        sessionB.sendText(qaEchoMarker('DUAL_B_ROAM_OK'));
        await qaWaitUntil(
          () =>
              harnessB!.disconnectCount > 0 ||
              !sessionB.isConnected ||
              qaVtHasMarker(activeScreenText(sessionB.terminal), 'DUAL_B_ROAM_OK'),
          timeout: const Duration(seconds: 15),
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
    },
  );
}
