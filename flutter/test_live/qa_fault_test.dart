import 'dart:io';
import 'dart:math';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import 'qa_harness.dart';

const qaFaultScenarios = <String>[
  'node-relay-fault',
  'node-daemon-restart',
  'peer-relay-failover',
  'mid-handshake-connect-fault',
  'relay-server-restart',
  'l2-rehydrate-active-tab',
  'l2-rehydrate-missed-output',
  'l2-rehydrate-cold-start',
  'l2-rehydrate-grace-expired',
  'chaos',
];

void main() {
  qaMain(
    <String, Future<void> Function(QaEnv env)>{
      // Scenario 13a: node-relay-fault (P1-6a)
      'node-relay-fault': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason: 'env.json must provide fault_ctrl_url for node-relay-fault',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
      );
      await qaPostFaultJson(
        env.faultCtrlUrl,
        '/node/profile',
        <String, Object?>{'profile': 'clean'},
      );
      // Blackhole UDP so the session rides the node->relay TCP hop, then inject
      // a 3s blackhole + drop on the node->relay side and verify transparent
      // resume recovery (maxAutoReconnectAttempts: 0).
      await qaPostFaultJson(
        env.faultCtrlUrl,
        '/udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );
      final harnessA = await QaSessionHarness.open(
        env,
        scenario: 'node-relay-fault',
      );
      try {
        expect(harnessA.session.tunnelRoute?.kind, TunnelRouteKind.relay);
        harnessA.session.sendText(qaEchoMarker('NODE_FAULT_PRE_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(
            activeScreenText(harnessA.session.terminal),
            'NODE_FAULT_PRE_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'NODE_FAULT_PRE_OK before node->relay fault',
        );

        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/node/profile',
          <String, Object?>{'profile': 'blackhole', 'duration_ms': 3000},
        );
        await qaPostFaultJson(env.faultCtrlUrl, '/node/drop');
        await Future<void>.delayed(const Duration(milliseconds: 3500));
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/node/profile',
          <String, Object?>{'profile': 'clean'},
        );

        await qaWaitUntil(
          () =>
              harnessA.disconnectCount > 0 ||
              !harnessA.session.isConnected ||
              (harnessA.session.isConnected && !harnessA.session.isCtrlDegraded),
          timeout: const Duration(seconds: 30),
          description: 'recovery after 3s node->relay blackhole + drop',
        );
        harnessA.session.sendText(qaEchoMarker('NODE_FAULT_RECOVERED_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(
            activeScreenText(harnessA.session.terminal),
            'NODE_FAULT_RECOVERED_OK',
          ),
          timeout: const Duration(seconds: 20),
          description: 'NODE_FAULT_RECOVERED_OK after node->relay recovery',
        );
        expect(harnessA.disconnectCount, 0);
        expect(harnessA.session.isConnected, isTrue);
      } on Object catch (err) {
        harnessA.log.dumpVt('FAIL_node-relay-fault', harnessA.session.terminal);
        harnessA.log.log(
          'assert_fail',
          '[node-relay-fault] $err',
          extra: {'scenario': 'node-relay-fault'},
        );
        rethrow;
      } finally {
        try {
          await qaPostFaultJson(
            env.faultCtrlUrl,
            '/node/profile',
            <String, Object?>{'profile': 'clean'},
          );
        } catch (_) {}
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harnessA.close();
      }
      },

      // Scenario 13b: node-daemon-restart (P1-6b)
      'node-daemon-restart': (env) async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for node-daemon-restart',
        );
        final baseProfile = qaBaseNetProfile(env.netProfile);
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        final harnessB = await QaSessionHarness.open(
          env,
          scenario: 'node-daemon-restart',
          maxAutoReconnectAttempts: 5,
        );
        try {
          harnessB.session.sendText(qaEchoMarker('NODE_RESTART_PRE_OK'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(harnessB.session.terminal),
              'NODE_RESTART_PRE_OK',
            ),
            timeout: const Duration(seconds: 15),
            description: 'NODE_RESTART_PRE_OK before node restart',
          );

          await qaPostFaultJson(env.faultCtrlUrl, '/node/restart');
          // Wait until the old session observes the node restart (disconnects
          // via ErrInvalidSession) AND auto-reconnects to the new daemon.
          await qaWaitUntil(
            () =>
                harnessB.session.status == TerminalConnectionStatus.failed ||
                (harnessB.disconnectCount >= 1 &&
                    harnessB.session.isConnected &&
                    !harnessB.session.isCtrlDegraded &&
                    harnessB.session.tabs.isNotEmpty),
            timeout: const Duration(seconds: 35),
            description: 'auto-reconnect after node daemon restart',
          );
          expect(harnessB.disconnectCount, greaterThanOrEqualTo(1));
          expect(harnessB.session.isConnected, isTrue);

          // Allow TUI muxers (e.g. herdr) to finish attaching stdin after L2 reconnect.
          await Future<void>.delayed(const Duration(milliseconds: 300));
          harnessB.session.sendText(qaEchoMarker('NODE_RESTART_POST_OK'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(harnessB.session.terminal),
              'NODE_RESTART_POST_OK',
            ),
            timeout: const Duration(seconds: 20),
            description: 'NODE_RESTART_POST_OK after node daemon restart',
          );
        } on Object catch (err) {
          harnessB.log.dumpVt('FAIL_node-restart', harnessB.session.terminal);
          harnessB.log.log(
            'assert_fail',
            '[node-daemon-restart] $err',
            extra: {'scenario': 'node-daemon-restart'},
          );
          rethrow;
        } finally {
          await qaBestEffortResetFaults(
            env.faultCtrlUrl,
            tcpProfile: baseProfile,
            restoreSlowUdp: baseProfile == 'slow',
          );
          await harnessB.close();
        }
      },

      // Scenario 15: peer-relay-failover (P2-8)
      'peer-relay-failover': (env) async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for peer-relay-failover',
        );
        final baseProfile = qaBaseNetProfile(env.netProfile);
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
        );
      await qaPostFaultJson(env.faultCtrlUrl, '/peer_relay/start');
      final wanInfo = await qaPostFaultJson(env.faultCtrlUrl, '/wan_node/start');
      final wanNodeName = wanInfo['node_name'] as String;
      // Blackhole direct UDP to qa-node-wan so the caller must route through
      // the in-room peer relay (qa-peer-relay, both advertising loopback srflx).
      await qaPostFaultJson(
        env.faultCtrlUrl,
        '/wan_udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'peer-relay-failover',
        nodeName: wanNodeName,
      );
      final session = harness.session;
      final log = harness.log;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.peerRelay,
          reason:
              'peer-relay-failover must land on peer-relay when direct UDP is blackholed',
        );
        session.sendText(qaEchoMarker('PEER_RELAY_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(activeScreenText(session.terminal), 'PEER_RELAY_OK'),
          timeout: const Duration(seconds: 15),
          description: 'PEER_RELAY_OK over in-room peer relay',
        );

        // Kill the in-room peer relay mid-session; the session must fail over
        // seamlessly to the central relay with zero disconnects.
        await qaPostFaultJson(env.faultCtrlUrl, '/peer_relay/stop');
        session.probeLink();

        await qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          timeout: const Duration(seconds: 25),
          description: 'peer-relay -> central relay failover within 25s',
        );
        session.sendText(qaEchoMarker('PEER_RELAY_FAILOVER_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(
            activeScreenText(session.terminal),
            'PEER_RELAY_FAILOVER_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'PEER_RELAY_FAILOVER_OK after peer relay died',
        );
        expect(session.tunnelRoute?.kind, TunnelRouteKind.relay);
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
      } on Object catch (err) {
        log.dumpVt('FAIL_peer-relay-failover', session.terminal);
        log.log(
          'assert_fail',
          '[peer-relay-failover] $err',
          extra: {'scenario': 'peer-relay-failover'},
        );
        rethrow;
      } finally {
        try {
          await qaPostFaultJson(env.faultCtrlUrl, '/peer_relay/stop');
        } catch (_) {}
        try {
          await qaPostFaultJson(env.faultCtrlUrl, '/wan_udp/clean');
        } catch (_) {}
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.close();
      }
      },

      // Scenario W2-3: mid-handshake-connect-fault
      'mid-handshake-connect-fault': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for mid-handshake-connect-fault',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      QaSessionHarness? harness;
      try {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        // Inject a 1.5s TCP + UDP blackout BEFORE calling open().
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/profile',
          <String, Object?>{'profile': 'blackhole', 'duration_ms': 1500},
        );
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all', 'duration_ms': 1500},
        );

        harness = await QaSessionHarness.open(
          env,
          scenario: 'mid-handshake-connect-fault',
          maxAutoReconnectAttempts: 3,
        );
        final session = harness.session;
        final log = harness.log;

        // Ensure base slow impairment is restored if running under slow net.
        if (baseProfile == 'slow') {
          await qaBestEffortResetFaults(
            env.faultCtrlUrl,
            tcpProfile: baseProfile,
            restoreSlowUdp: true,
          );
        }

        session.sendText(qaEchoMarker('MID_HANDSHAKE_OK'));
        await qaWaitUntil(
          () =>
              !session.isConnected ||
              qaVtHasMarker(activeScreenText(session.terminal), 'MID_HANDSHAKE_OK'),
          timeout: const Duration(seconds: 15),
          description: 'MID_HANDSHAKE_OK after mid-handshake connect fault',
        );
        log.dumpVt('w2_mid_handshake_ok', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[mid-handshake-connect-fault] route=${session.tunnelRoute?.kind} '
              'isConnected=${session.isConnected} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'mid-handshake-connect-fault',
            'route': session.tunnelRoute?.kind,
            'is_connected': session.isConnected,
            'is_ctrl_degraded': session.isCtrlDegraded,
          },
        );

        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          qaVtHasMarker(screen, 'MID_HANDSHAKE_OK'),
          isTrue,
          reason: 'MID_HANDSHAKE_OK must appear in conduit_vt after recovery',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_mid-handshake-connect-fault',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[mid-handshake-connect-fault] $err',
            extra: {'scenario': 'mid-handshake-connect-fault'},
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
          await harness.close();
        }
      }
      },

      // Scenario W2-5: relay-server-restart
      'relay-server-restart': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for relay-server-restart',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      QaSessionHarness? harnessDirect;
      QaSessionHarness? harnessRelay;
      try {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        // Phase A (Direct): open on direct, restart relay, verify live Direct
        // session is completely unaffected.
        harnessDirect = await QaSessionHarness.open(
          env,
          scenario: 'relay-server-restart-direct',
        );
        final directSession = harnessDirect.session;
        final directLog = harnessDirect.log;

        expect(
          directSession.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason: 'relay-server-restart Phase A must start on direct',
        );

        directLog.log(
          'step',
          '[relay-server-restart] Phase A: POST /relay/restart while on direct',
          extra: {'scenario': 'relay-server-restart', 'phase': 'direct'},
        );
        final restartRespA = await qaPostFaultJson(
          env.faultCtrlUrl,
          '/relay/restart',
        );
        expect(restartRespA['restarted'], isTrue);

        directSession.sendText(qaEchoMarker('RELAY_RESTART_DIRECT_OK'));
        await qaWaitUntil(
          () =>
              harnessDirect!.disconnectCount > 0 ||
              !directSession.isConnected ||
              qaVtHasMarker(
                activeScreenText(directSession.terminal),
                'RELAY_RESTART_DIRECT_OK',
              ),
          timeout: const Duration(seconds: 15),
          description: 'RELAY_RESTART_DIRECT_OK after relay restart',
        );
        directLog.dumpVt('w2_relay_restart_direct', directSession.terminal);

        expect(harnessDirect.disconnectCount, 0);
        expect(directSession.isConnected, isTrue);
        expect(directSession.tunnelRoute?.kind, TunnelRouteKind.direct);
        expect(
          qaVtHasMarker(
            activeScreenText(directSession.terminal),
            'RELAY_RESTART_DIRECT_OK',
          ),
          isTrue,
        );

        await harnessDirect.close();
        harnessDirect = null;

        // Phase B (Relay): blackhole UDP so session rides relay, restart relay,
        // verify Relay session recovers cleanly.
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );
        harnessRelay = await QaSessionHarness.open(
          env,
          scenario: 'relay-server-restart-relay',
        );
        final relaySession = harnessRelay.session;
        final relayLog = harnessRelay.log;

        expect(
          relaySession.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason: 'relay-server-restart Phase B must start on relay',
        );

        relayLog.log(
          'step',
          '[relay-server-restart] Phase B: POST /relay/restart while on relay',
          extra: {'scenario': 'relay-server-restart', 'phase': 'relay'},
        );
        final restartRespB = await qaPostFaultJson(
          env.faultCtrlUrl,
          '/relay/restart',
        );
        expect(restartRespB['restarted'], isTrue);

        await qaWaitUntil(
          () =>
              harnessRelay!.disconnectCount > 0 ||
              !relaySession.isConnected ||
              (relaySession.isConnected &&
                  !(relaySession.tunnelRoute?.linkDown ?? false) &&
                  !relaySession.isCtrlDegraded),
          timeout: const Duration(seconds: 25),
          description: 'relay session recovered after POST /relay/restart',
        );

        final postRestartIdx = relayLog.events.length;
        relaySession.refreshState();
        relaySession.sendText(qaEchoMarker('RELAY_RESTART_RELAY_OK'));
        await qaWaitUntil(
          () =>
              harnessRelay!.disconnectCount > 0 ||
              !relaySession.isConnected ||
              (qaVtHasMarker(
                    activeScreenText(relaySession.terminal),
                    'RELAY_RESTART_RELAY_OK',
                  ) &&
                  !relaySession.isCtrlDegraded &&
                  relayLog.events.skip(postRestartIdx).any(
                        (e) =>
                            e.kind == 'ctrl_req' &&
                            e.fields['op'] == 'state' &&
                            e.fields['ok'] == true,
                      )),
          timeout: const Duration(seconds: 20),
          description:
              'RELAY_RESTART_RELAY_OK and post-restart ctrl_req(state, ok=true) after relay restart',
        );
        relayLog.dumpVt('w2_relay_restart_relay', relaySession.terminal);

        relayLog.log(
          'summary',
          '[relay-server-restart] Phase B recovered route=${relaySession.tunnelRoute?.kind} '
              'disconnectCount=${harnessRelay.disconnectCount} '
              'isCtrlDegraded=${relaySession.isCtrlDegraded}',
          extra: {
            'scenario': 'relay-server-restart',
            'route': relaySession.tunnelRoute?.kind,
            'disconnect_count': harnessRelay.disconnectCount,
            'is_ctrl_degraded': relaySession.isCtrlDegraded,
          },
        );

        expect(harnessRelay.disconnectCount, 0);
        expect(relaySession.isConnected, isTrue);
        expect(relaySession.isCtrlDegraded, isFalse);
        expect(
          qaVtHasMarker(
            activeScreenText(relaySession.terminal),
            'RELAY_RESTART_RELAY_OK',
          ),
          isTrue,
        );
      } on Object catch (err) {
        if (harnessDirect != null) {
          harnessDirect.log.dumpVt(
            'FAIL_relay-server-restart_direct',
            harnessDirect.session.terminal,
          );
          harnessDirect.log.log(
            'assert_fail',
            '[relay-server-restart] $err',
            extra: {'scenario': 'relay-server-restart', 'phase': 'direct'},
          );
        }
        if (harnessRelay != null) {
          harnessRelay.log.dumpVt(
            'FAIL_relay-server-restart_relay',
            harnessRelay.session.terminal,
          );
          harnessRelay.log.log(
            'assert_fail',
            '[relay-server-restart] $err',
            extra: {'scenario': 'relay-server-restart', 'phase': 'relay'},
          );
        }
        rethrow;
      } finally {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        if (harnessDirect != null) {
          await harnessDirect.close();
        }
        if (harnessRelay != null) {
          await harnessRelay.close();
        }
      }
      },

      // Scenario 6: chaos (long-lived single-session churn + interleaved faults)
      'chaos': (env) async {
      final seedEnv = Platform.environment['QA_SEED']?.trim() ?? '';
      final seed = int.tryParse(seedEnv) ??
          (DateTime.now().millisecondsSinceEpoch & 0x7fffffff);
      final stepsEnv = Platform.environment['QA_CHAOS_STEPS']?.trim() ?? '';
      final steps = (int.tryParse(stepsEnv) ?? 16).clamp(4, 100);
      final rng = Random(seed);

      // Reset netfault to env.netProfile (or clean if drop/blackhole) and UDP
      // to clean so the long-lived session can connect cleanly before
      // mid-flight faults run.
      final baseNetProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseNetProfile,
        restoreSlowUdp: baseNetProfile == 'slow',
      );

      final harness = await QaSessionHarness.open(env, scenario: 'chaos');
      final session = harness.session;
      final log = harness.log;
      final opCounts = <String, int>{};
      void bumpOp(String name) => opCounts[name] = (opCounts[name] ?? 0) + 1;

      Future<void> waitSettled({Duration timeout = const Duration(seconds: 15)}) {
        return qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tabs.isNotEmpty &&
                  session.activeTab != null &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  )),
          timeout: timeout,
          description: '[chaos seed=$seed] tabs settled',
        );
      }

      Future<void> verifyEcho(String marker, {required String context}) async {
        final deadline = DateTime.now().add(
          env.responseBudget + const Duration(seconds: 5),
        );
        session.sendText(qaEchoMarker(marker));
        await qaWaitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(activeScreenText(session.terminal), marker),
          deadline: deadline,
          description: '[chaos seed=$seed] $marker ($context)',
        );
        expect(
          harness.disconnectCount,
          0,
          reason: '[chaos seed=$seed] disconnected during $context',
        );
        expect(
          session.isConnected,
          isTrue,
          reason: '[chaos seed=$seed] not connected during $context',
        );
        expect(
          qaVtHasMarker(activeScreenText(session.terminal), marker),
          isTrue,
          reason: '[chaos seed=$seed] $marker missing ($context)',
        );
        qaAssertTerminalBufferSane(
          session.terminal,
          context: 'chaos seed=$seed $context',
        );
      }

      try {
        log.log(
          'step',
          '[chaos] start seed=$seed steps=$steps muxer=${env.muxer} net=$baseNetProfile',
          extra: {
            'scenario': 'chaos',
            'seed': seed,
            'steps': steps,
          },
        );
        // ignore: avoid_print
        print('[chaos] seed=$seed steps=$steps muxer=${env.muxer} net=$baseNetProfile');

        // -----------------------------------------------------------------
        // Phase 1: Deterministic multi-op churn inside ONE long-lived session.
        // Exercises select -> new -> close(active) and rapid double-switch
        // back-to-back without reopening the SSH session.
        // -----------------------------------------------------------------
        final tabAId = (session.activeTab ?? session.tabs.first).id;
        await verifyEcho('CHAOS_A0', context: 'phase1 initial tabA');

        expect(await session.newTab(), isTrue, reason: 'phase1 newTab(B)');
        await qaWaitUntil(
          () =>
              session.tabs.length >= 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 Tab B settled',
        );
        final tabBId = session.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 250));
        await verifyEcho('CHAOS_B0', context: 'phase1 tabB');

        // select(A) -> newTab(C) -> closeTab(C): verifies retargeting on new &
        // close after a prior select in the same session.
        expect(await session.selectTab(tabAId), isTrue);
        await qaWaitUntil(
          () => session.activeTab?.id == tabAId,
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 select(A)',
        );
        expect(await session.newTab(), isTrue, reason: 'phase1 newTab(C)');
        await qaWaitUntil(
          () =>
              session.tabs.length >= 3 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              session.activeTab!.id != tabBId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 Tab C settled',
        );
        final tabCId = session.activeTab!.id;
        expect(await session.closeTab(tabCId), isTrue);
        await qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              session.tabs.every((t) => t.id != tabCId),
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 closeTab(C) settled',
        );
        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);

        // Rapid double-switch: select(B) immediately followed by select(A)
        // without waiting for B's replay to settle.
        final sw1 = session.selectTab(tabBId);
        await Future<void>.delayed(const Duration(milliseconds: 30));
        final sw2 = session.selectTab(tabAId);
        await Future.wait(<Future<bool>>[sw1, sw2]);
        await qaWaitUntil(
          () => session.activeTab?.id == tabAId,
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] phase1 rapid double-switch -> A',
        );
        await Future<void>.delayed(const Duration(milliseconds: 200));
        await verifyEcho('CHAOS_RAPID_OK', context: 'phase1 after rapid double-switch');

        // -----------------------------------------------------------------
        // Phase 2: Seeded random interleaved operations.
        // -----------------------------------------------------------------
        var faultInjected = false;
        final faultStep = env.faultCtrlUrl.isNotEmpty
            ? (steps ~/ 2).clamp(2, steps - 2)
            : -1;

        for (var step = 0; step < steps; step++) {
          expect(
            harness.disconnectCount,
            0,
            reason: '[chaos seed=$seed] unexpected disconnect before step $step',
          );
          expect(
            session.isConnected,
            isTrue,
            reason: '[chaos seed=$seed] session not connected before step $step',
          );

          // Inject one mid-flight blackhole + drop overlapping a ctrl refresh.
          if (step == faultStep && !faultInjected) {
            faultInjected = true;
            bumpOp('mid_flight_fault');
            log.log(
              'step',
              '[chaos] step=$step mid_flight_fault (2.5s blackhole + drop)',
              extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
            );
            session.refreshState();
            await qaPostFaultJson(
              env.faultCtrlUrl,
              '/profile',
              <String, Object?>{'profile': 'blackhole', 'duration_ms': 2500},
            );
            await qaPostFaultJson(env.faultCtrlUrl, '/drop');
            await Future<void>.delayed(const Duration(milliseconds: 2800));
            await qaPostFaultJson(
              env.faultCtrlUrl,
              '/profile',
              <String, Object?>{'profile': baseNetProfile},
            );
            session.refreshState();
            await qaWaitUntil(
              () =>
                  session.status == TerminalConnectionStatus.disconnected ||
                  session.status == TerminalConnectionStatus.failed ||
                  (session.isConnected && !session.isCtrlDegraded),
              timeout: const Duration(seconds: 25),
              description: '[chaos seed=$seed] recovery after mid-flight fault',
            );
            await verifyEcho(
              'CHAOS_FAULT_OK_$step',
              context: 'step $step after mid-flight fault',
            );
            continue;
          }

          await waitSettled();
          final tabs = session.tabs;
          final activeId = session.activeTab?.id ?? tabs.first.id;
          final roll = rng.nextInt(100);

          if (roll < 20 && tabs.length < 4) {
            // Create a new tab.
            bumpOp('new_tab');
            final prevCount = tabs.length;
            log.log(
              'tab_action',
              '[chaos] step=$step newTab (prev=$prevCount)',
              extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
            );
            final ok = await session.newTab();
            expect(ok, isTrue, reason: '[chaos seed=$seed] step $step newTab');
            await qaWaitUntil(
              () =>
                  session.tabs.length > prevCount &&
                  session.tabs.every(
                    (t) => !TerminalSessionController.isPendingTabId(t.id),
                  ),
              timeout: const Duration(seconds: 15),
              description: '[chaos seed=$seed] step $step newTab settled',
            );
          } else if (roll < 48 && tabs.length >= 2) {
            // Single or rapid 2-hop tab switch.
            final others = tabs.where((t) => t.id != activeId).toList();
            final target1 = others[rng.nextInt(others.length)].id;
            final doRapidDouble = rng.nextBool() && tabs.length >= 2;
            if (doRapidDouble) {
              bumpOp('rapid_double_switch');
              final target2 = tabs[rng.nextInt(tabs.length)].id;
              log.log(
                'tab_action',
                '[chaos] step=$step rapid_switch $target1 -> $target2',
                extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
              );
              final f1 = session.selectTab(target1);
              await Future<void>.delayed(
                Duration(milliseconds: rng.nextInt(60)),
              );
              final f2 = session.selectTab(target2);
              await Future.wait(<Future<bool>>[f1, f2]);
              await qaWaitUntil(
                () => session.activeTab?.id == target2,
                timeout: const Duration(seconds: 15),
                description:
                    '[chaos seed=$seed] step $step rapid_switch -> $target2',
              );
            } else {
              bumpOp('select_tab');
              log.log(
                'tab_action',
                '[chaos] step=$step selectTab($target1)',
                extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
              );
              expect(await session.selectTab(target1), isTrue);
              await qaWaitUntil(
                () => session.activeTab?.id == target1,
                timeout: const Duration(seconds: 15),
                description: '[chaos seed=$seed] step $step select($target1)',
              );
            }
          } else if (roll < 62 && tabs.length >= 2) {
            // Close a NON-active tab and verify active tab is preserved.
            bumpOp('close_non_active');
            final others = tabs.where((t) => t.id != activeId).toList();
            final victim = others[rng.nextInt(others.length)].id;
            log.log(
              'tab_action',
              '[chaos] step=$step closeNonActive($victim) active=$activeId',
              extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
            );
            expect(await session.closeTab(victim), isTrue);
            await qaWaitUntil(
              () => session.tabs.every((t) => t.id != victim),
              timeout: const Duration(seconds: 15),
              description:
                  '[chaos seed=$seed] step $step closeNonActive($victim)',
            );
            expect(
              session.activeTab?.id,
              activeId,
              reason:
                  '[chaos seed=$seed] step $step closing non-active tab '
                  '$victim must preserve active tab $activeId',
            );
          } else if (roll < 74 && tabs.length >= 2) {
            // Close the ACTIVE tab and verify session survives & retargets.
            bumpOp('close_active');
            log.log(
              'tab_action',
              '[chaos] step=$step closeActive($activeId)',
              extra: {'scenario': 'chaos', 'seed': seed, 'step': step},
            );
            expect(await session.closeTab(activeId), isTrue);
            await qaWaitUntil(
              () =>
                  harness.disconnectCount > 0 ||
                  !session.isConnected ||
                  (session.tabs.every((t) => t.id != activeId) &&
                      session.activeTab != null &&
                      session.activeTab!.id != activeId),
              timeout: const Duration(seconds: 15),
              description:
                  '[chaos seed=$seed] step $step closeActive($activeId)',
            );
          } else if (roll < 86) {
            // Heavy burst output + long wrapped URL to exercise VT/transport.
            bumpOp('heavy_burst');
            final mark = 'CHAOS_BURST_${step}_OK';
            session.sendText(
              'seq 1 120 | sed "s/^/line-/" && '
              'echo "https://example.com/very/long/path/segment/'
              '0123456789abcdef0123456789abcdef/step-$step?q=chaos" && '
              '${qaEchoMarker(mark)}',
            );
            await qaWaitUntil(
              () =>
                  harness.disconnectCount > 0 ||
                  !session.isConnected ||
                  qaVtHasMarker(activeScreenText(session.terminal), mark),
              timeout: const Duration(seconds: 15),
              description: '[chaos seed=$seed] step $step heavy_burst $mark',
            );
            qaAssertTerminalBufferSane(
              session.terminal,
              context: 'chaos seed=$seed step=$step heavy_burst',
            );
          } else {
            // Echo liveness check on current active tab.
            bumpOp('echo_verify');
            await verifyEcho('CHAOS_S${step}_OK', context: 'step $step echo');
          }
        }

        // -----------------------------------------------------------------
        // Phase 3: Global convergence & liveness oracle.
        // -----------------------------------------------------------------
        session.refreshState();
        await qaWaitUntil(
          () =>
              session.isConnected &&
              !session.isCtrlDegraded &&
              session.tabs.isNotEmpty &&
              session.activeTab != null &&
              session.tabs.every(
                (t) => !TerminalSessionController.isPendingTabId(t.id),
              ),
          timeout: const Duration(seconds: 15),
          description: '[chaos seed=$seed] final convergence',
        );

        final finalMark = 'CHAOS_FINAL_OK_$seed';
        await verifyEcho(finalMark, context: 'phase3 final liveness');
        log.dumpVt('6_chaos_final', session.terminal);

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
          reason: '[chaos seed=$seed] expected ctrl state_applied events',
        );
        final latestCtrlTabCount = ctrlStateEvents.last.fields['tab_count'];
        expect(
          latestCtrlTabCount,
          session.tabs.length,
          reason:
              '[chaos seed=$seed] final tab count must match ctrl ground truth',
        );
        expect(
          harness.disconnectCount,
          0,
          reason: '[chaos seed=$seed] expected zero disconnects during chaos',
        );
        expect(
          harness.minTabCountAfterAttach,
          greaterThanOrEqualTo(1),
          reason: '[chaos seed=$seed] tab count must never drop to 0',
        );

        log.log(
          'summary',
          '[chaos] PASS seed=$seed steps=$steps tabs=${session.tabs.length} '
              'disconnects=${harness.disconnectCount} ops=$opCounts',
          extra: {
            'scenario': 'chaos',
            'seed': seed,
            'steps': steps,
            'tab_count': session.tabs.length,
            'disconnect_count': harness.disconnectCount,
            'ops': opCounts,
          },
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_chaos', session.terminal);
        log.log(
          'assert_fail',
          '[chaos seed=$seed] $err',
          extra: {'scenario': 'chaos', 'seed': seed, 'ops': opCounts},
        );
        // ignore: avoid_print
        print('[chaos] FAILED — repro with QA_SCENARIOS=chaos QA_SEED=$seed');
        rethrow;
      } finally {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseNetProfile,
          restoreSlowUdp: baseNetProfile == 'slow',
        );
        // Tidy up extra tabs so subsequent runs start from a single tab.
        if (session.isConnected && session.tabs.length > 1) {
          final keepId = session.tabs.first.id;
          final extras = session.tabs
              .where((t) => t.id != keepId)
              .map((t) => t.id)
              .toList();
          for (final id in extras) {
            await harness.cleanupTabIfPresent(id);
          }
        }
        await harness.close();
      }
      },

      // Scenario L2-1: l2-rehydrate-active-tab (Multi-Tab Active Tab Preservation)
      'l2-rehydrate-active-tab': (env) async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for l2-rehydrate-active-tab',
        );
        final baseProfile = qaBaseNetProfile(env.netProfile);
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        final harness = await QaSessionHarness.open(
          env,
          scenario: 'l2-rehydrate-active-tab',
          maxAutoReconnectAttempts: 5,
        );
        final session = harness.session;
        final log = harness.log;
        String? tabBId;
        String? tabCId;
        try {
          final baseTabIds = session.tabs.map((t) => t.id).toSet();
          final baseCount = baseTabIds.length;

          expect(await session.newTab(), isTrue, reason: 'newTab(B)');
          await qaWaitUntil(
            () =>
                session.tabs.length == baseCount + 1 &&
                session.activeTab != null &&
                !baseTabIds.contains(session.activeTab!.id) &&
                !TerminalSessionController.isPendingTabId(session.activeTab!.id),
            timeout: const Duration(seconds: 15),
            description: 'tabB settled',
          );
          tabBId = session.activeTab!.id;

          expect(await session.newTab(), isTrue, reason: 'newTab(C)');
          await qaWaitUntil(
            () =>
                session.tabs.length == baseCount + 2 &&
                session.activeTab != null &&
                !baseTabIds.contains(session.activeTab!.id) &&
                session.activeTab!.id != tabBId &&
                !TerminalSessionController.isPendingTabId(session.activeTab!.id),
            timeout: const Duration(seconds: 15),
            description: 'tabC settled',
          );
          tabCId = session.activeTab!.id;

          // Switch to middle tab (tabBId) so active != first and != last.
          expect(await session.selectTab(tabBId), isTrue, reason: 'selectTab(B)');
          await qaWaitUntil(
            () => session.activeTab?.id == tabBId,
            timeout: const Duration(seconds: 15),
            description: 'activeTab == tabBId ($tabBId)',
          );
          await Future<void>.delayed(const Duration(milliseconds: 250));
          session.sendText(qaEchoMarker('L2_ACTIVE_TAB_B_PRE'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(session.terminal),
              'L2_ACTIVE_TAB_B_PRE',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_ACTIVE_TAB_B_PRE on tabB',
          );

          final expectedTabIds = session.tabs.map((t) => t.id).toSet();
          log.log(
            'step',
            '[l2-rehydrate-active-tab] POST /node/restart with tabs=$expectedTabIds active=$tabBId',
            extra: {'scenario': 'l2-rehydrate-active-tab'},
          );
          await qaPostFaultJson(env.faultCtrlUrl, '/node/restart');

          await qaWaitUntil(
            () =>
                session.status == TerminalConnectionStatus.failed ||
                (harness.disconnectCount >= 1 &&
                    session.isConnected &&
                    !session.isCtrlDegraded &&
                    session.tabs.isNotEmpty),
            timeout: const Duration(seconds: 35),
            description: 'L2 auto-reconnect after /node/restart',
          );

          expect(harness.disconnectCount, greaterThanOrEqualTo(1));
          expect(session.isConnected, isTrue);
          expect(session.status, isNot(TerminalConnectionStatus.failed));
          expect(
            session.tabs.length,
            expectedTabIds.length,
            reason:
                'Exact tab count must be preserved (expected ${expectedTabIds.length}, got ${session.tabs.map((t) => t.id).toList()})',
          );
          expect(
            session.tabs.map((t) => t.id).toSet(),
            equals(expectedTabIds),
            reason: 'All pre-restart tab IDs must be preserved after L2 reconnect',
          );
          expect(
            session.activeTab?.id,
            tabBId,
            reason:
                'Active tab must remain tabBId=$tabBId (got ${session.activeTab?.id})',
          );

          // Allow TUI muxers (e.g. herdr) to finish attaching stdin after L2 reconnect.
          await Future<void>.delayed(const Duration(milliseconds: 300));
          session.sendText(qaEchoMarker('L2_ACTIVE_TAB_B_POST'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(session.terminal),
              'L2_ACTIVE_TAB_B_POST',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_ACTIVE_TAB_B_POST after L2 reconnect',
          );
          expect(session.activeTab?.id, tabBId);
        } on Object catch (err) {
          log.dumpVt('FAIL_l2-rehydrate-active-tab', session.terminal);
          log.log(
            'assert_fail',
            '[l2-rehydrate-active-tab] $err',
            extra: {'scenario': 'l2-rehydrate-active-tab'},
          );
          rethrow;
        } finally {
          await harness.cleanupTabIfPresent(tabCId);
          await harness.cleanupTabIfPresent(tabBId);
          await qaBestEffortResetFaults(
            env.faultCtrlUrl,
            tcpProfile: baseProfile,
            restoreSlowUdp: baseProfile == 'slow',
          );
          await harness.close();
        }
      },

      // Scenario L2-2: l2-rehydrate-missed-output (Missed Output Resync)
      'l2-rehydrate-missed-output': (env) async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for l2-rehydrate-missed-output',
        );
        final baseProfile = qaBaseNetProfile(env.netProfile);
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        final harness = await QaSessionHarness.open(
          env,
          scenario: 'l2-rehydrate-missed-output',
          maxAutoReconnectAttempts: 5,
        );
        final session = harness.session;
        final log = harness.log;
        try {
          session.sendText(qaEchoMarker('L2_MISSED_PRE'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(session.terminal),
              'L2_MISSED_PRE',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_MISSED_PRE before disconnect',
          );

          // Launch delayed background output that fires during the node restart.
          session.sendText(
            '(sleep 1; echo "L2_MISSED_""DURING_1"; sleep 1; echo "L2_MISSED_""DURING_2") &\n',
          );
          await Future<void>.delayed(const Duration(milliseconds: 250));

          log.log(
            'step',
            '[l2-rehydrate-missed-output] POST /node/restart',
            extra: {'scenario': 'l2-rehydrate-missed-output'},
          );
          await qaPostFaultJson(env.faultCtrlUrl, '/node/restart');

          await qaWaitUntil(
            () =>
                session.status == TerminalConnectionStatus.failed ||
                (harness.disconnectCount >= 1 &&
                    session.isConnected &&
                    !session.isCtrlDegraded &&
                    session.tabs.isNotEmpty),
            timeout: const Duration(seconds: 35),
            description: 'L2 auto-reconnect after /node/restart',
          );
          expect(harness.disconnectCount, greaterThanOrEqualTo(1));
          expect(session.isConnected, isTrue);
          expect(session.status, isNot(TerminalConnectionStatus.failed));

          await qaWaitUntil(
            () {
              final screen = activeScreenText(session.terminal);
              return qaVtHasMarker(screen, 'L2_MISSED_DURING_1') &&
                  qaVtHasMarker(screen, 'L2_MISSED_DURING_2');
            },
            timeout: const Duration(seconds: 15),
            description:
                'Both L2_MISSED_DURING_1 and L2_MISSED_DURING_2 visible after L2 reconnect',
          );

          session.sendText(qaEchoMarker('L2_MISSED_POST'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(session.terminal),
              'L2_MISSED_POST',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_MISSED_POST after L2 reconnect',
          );
        } on Object catch (err) {
          log.dumpVt('FAIL_l2-rehydrate-missed-output', session.terminal);
          log.log(
            'assert_fail',
            '[l2-rehydrate-missed-output] $err',
            extra: {'scenario': 'l2-rehydrate-missed-output'},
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

      // Scenario L2-3: l2-rehydrate-cold-start (Client kill & reattach / Jetsam)
      'l2-rehydrate-cold-start': (env) async {
        final baseProfile = qaBaseNetProfile(env.netProfile);
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        QaSessionHarness? harness1;
        QaSessionHarness? harness2;
        String? tabBId;
        try {
          harness1 = await QaSessionHarness.open(
            env,
            scenario: 'l2-rehydrate-cold-start-1',
          );
          final s1 = harness1.session;
          final baseTabIds = s1.tabs.map((t) => t.id).toSet();
          final baseCount = baseTabIds.length;

          expect(await s1.newTab(), isTrue, reason: 'newTab(B)');
          await qaWaitUntil(
            () =>
                s1.tabs.length == baseCount + 1 &&
                s1.activeTab != null &&
                !baseTabIds.contains(s1.activeTab!.id) &&
                !TerminalSessionController.isPendingTabId(s1.activeTab!.id),
            timeout: const Duration(seconds: 15),
            description: 'tabB settled on harness1',
          );
          tabBId = s1.activeTab!.id;
          await Future<void>.delayed(const Duration(milliseconds: 250));

          s1.sendText(qaEchoMarker('L2_COLD_CONTEXT_B'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(s1.terminal),
              'L2_COLD_CONTEXT_B',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_COLD_CONTEXT_B on tabB before cold kill',
          );

          final preTabIds = s1.tabs.map((t) => t.id).toSet();
          final preActiveTabId = s1.activeTab!.id;

          harness1.log.log(
            'step',
            '[l2-rehydrate-cold-start] closing harness1 (tabs=$preTabIds active=$preActiveTabId)',
            extra: {'scenario': 'l2-rehydrate-cold-start'},
          );
          await harness1.close();
          harness1 = null;

          // Brand-new client cold start (no prior resume state or controller).
          harness2 = await QaSessionHarness.open(
            env,
            scenario: 'l2-rehydrate-cold-start-2',
          );
          final s2 = harness2.session;

          expect(s2.isConnected, isTrue);
          expect(s2.isCtrlDegraded, isFalse);
          expect(
            s2.tabs.length,
            preTabIds.length,
            reason:
                'Cold start must preserve exact tab count (expected ${preTabIds.length}, got ${s2.tabs.map((t) => t.id).toList()})',
          );
          expect(
            s2.tabs.map((t) => t.id).toSet(),
            equals(preTabIds),
            reason: 'Cold start must preserve existing tab IDs',
          );
          expect(
            s2.activeTab?.id,
            preActiveTabId,
            reason:
                'Cold start must preserve active tab $preActiveTabId (got ${s2.activeTab?.id})',
          );

          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(s2.terminal),
              'L2_COLD_CONTEXT_B',
            ),
            timeout: const Duration(seconds: 5),
            description: 'L2_COLD_CONTEXT_B replayed on cold-start attach',
          );

          s2.sendText(qaEchoMarker('L2_COLD_POST_OK'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(s2.terminal),
              'L2_COLD_POST_OK',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_COLD_POST_OK interactive echo after cold start',
          );
        } on Object catch (err) {
          final active = harness2 ?? harness1;
          if (active != null) {
            active.log.dumpVt(
              'FAIL_l2-rehydrate-cold-start',
              active.session.terminal,
            );
            active.log.log(
              'assert_fail',
              '[l2-rehydrate-cold-start] $err',
              extra: {'scenario': 'l2-rehydrate-cold-start'},
            );
          }
          rethrow;
        } finally {
          if (harness2 != null) {
            await harness2.cleanupTabIfPresent(tabBId);
            await harness2.close();
          }
          if (harness1 != null) {
            await harness1.cleanupTabIfPresent(tabBId);
            await harness1.close();
          }
          await qaBestEffortResetFaults(
            env.faultCtrlUrl,
            tcpProfile: baseProfile,
            restoreSlowUdp: baseProfile == 'slow',
          );
        }
      },

      // Scenario L2-4: l2-rehydrate-grace-expired (GraceTTL expiry, daemon alive)
      'l2-rehydrate-grace-expired': (env) async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for l2-rehydrate-grace-expired',
        );
        final baseProfile = qaBaseNetProfile(env.netProfile);
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        final nodeInfo = await qaPostFaultJson(
          env.faultCtrlUrl,
          '/short_grace_node/start',
        );
        final shortGraceNodeName = nodeInfo['node_name'] as String;
        final initialPid = (nodeInfo['pid'] as num).toInt();

        QaSessionHarness? harness;
        String? tabBId;
        try {
          await qaPostFaultJson(
            env.faultCtrlUrl,
            '/short_grace_udp/blackhole',
            <String, Object?>{'mode': 'all'},
          );

          harness = await QaSessionHarness.open(
            env,
            scenario: 'l2-rehydrate-grace-expired',
            nodeName: shortGraceNodeName,
            maxAutoReconnectAttempts: 5,
          );
          final session = harness.session;
          final log = harness.log;
          final baseTabIds = session.tabs.map((t) => t.id).toSet();
          final baseCount = baseTabIds.length;

          expect(await session.newTab(), isTrue, reason: 'newTab(B)');
          await qaWaitUntil(
            () =>
                session.tabs.length == baseCount + 1 &&
                session.activeTab != null &&
                !baseTabIds.contains(session.activeTab!.id) &&
                !TerminalSessionController.isPendingTabId(session.activeTab!.id),
            timeout: const Duration(seconds: 15),
            description: 'tabB settled on short-grace node',
          );
          tabBId = session.activeTab!.id;
          final expectedTabIds = session.tabs.map((t) => t.id).toSet();
          await Future<void>.delayed(const Duration(milliseconds: 250));

          session.sendText(qaEchoMarker('L2_GRACE_PRE_OK'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(session.terminal),
              'L2_GRACE_PRE_OK',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_GRACE_PRE_OK before GraceTTL expiry',
          );

          // Delayed output that lands while the TCP hop is blackholed and L1 expires.
          session.sendText('(sleep 2; echo "L2_GRACE_""MISSED_OK") &\n');
          await Future<void>.delayed(const Duration(milliseconds: 250));

          log.log(
            'step',
            '[l2-rehydrate-grace-expired] blackholing client->relay TCP 4000ms + /drop (pid=$initialPid)',
            extra: {'scenario': 'l2-rehydrate-grace-expired', 'pid': initialPid},
          );
          await qaPostFaultJson(
            env.faultCtrlUrl,
            '/profile',
            <String, Object?>{'profile': 'blackhole', 'duration_ms': 4000},
          );
          await qaPostFaultJson(env.faultCtrlUrl, '/drop');

          await Future<void>.delayed(const Duration(milliseconds: 4500));
          await qaPostFaultJson(
            env.faultCtrlUrl,
            '/profile',
            <String, Object?>{'profile': baseProfile},
          );

          await qaWaitUntil(
            () =>
                session.status == TerminalConnectionStatus.failed ||
                (harness!.disconnectCount >= 1 &&
                    session.isConnected &&
                    !session.isCtrlDegraded &&
                    session.tabs.isNotEmpty),
            timeout: const Duration(seconds: 35),
            description: 'L2 reconnect after GraceTTL expiry',
          );

          expect(harness.disconnectCount, greaterThanOrEqualTo(1));
          expect(session.isConnected, isTrue);
          expect(session.isReconnecting, isFalse);
          expect(session.status, isNot(TerminalConnectionStatus.failed));

          final settledDisconnects = harness.disconnectCount;
          await Future<void>.delayed(const Duration(milliseconds: 1500));
          expect(
            harness.disconnectCount,
            settledDisconnects,
            reason: 'disconnectCount must not keep climbing (reconnect loop)',
          );
          expect(session.isConnected, isTrue);

          final statusInfo = await qaGetFaultJson(
            env.faultCtrlUrl,
            '/short_grace_node/status',
          );
          expect(statusInfo['alive'], isTrue, reason: 'daemon must stay alive');
          expect(
            (statusInfo['pid'] as num).toInt(),
            initialPid,
            reason: 'daemon PID must remain unchanged',
          );

          expect(
            session.tabs.length,
            expectedTabIds.length,
            reason:
                'Tab count must remain ${expectedTabIds.length} (got ${session.tabs.map((t) => t.id).toList()})',
          );
          expect(
            session.tabs.map((t) => t.id).toSet(),
            equals(expectedTabIds),
          );
          expect(
            session.activeTab?.id,
            tabBId,
            reason:
                'Active tab must remain tabBId=$tabBId (got ${session.activeTab?.id})',
          );

          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(session.terminal),
              'L2_GRACE_MISSED_OK',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_GRACE_MISSED_OK visible after GraceTTL reconnect',
          );

          session.sendText(qaEchoMarker('L2_GRACE_POST_OK'));
          await qaWaitUntil(
            () => qaVtHasMarker(
              activeScreenText(session.terminal),
              'L2_GRACE_POST_OK',
            ),
            timeout: const Duration(seconds: 15),
            description: 'L2_GRACE_POST_OK after GraceTTL reconnect',
          );
        } on Object catch (err) {
          if (harness != null) {
            harness.log.dumpVt(
              'FAIL_l2-rehydrate-grace-expired',
              harness.session.terminal,
            );
            harness.log.log(
              'assert_fail',
              '[l2-rehydrate-grace-expired] $err',
              extra: {'scenario': 'l2-rehydrate-grace-expired'},
            );
          }
          rethrow;
        } finally {
          if (harness != null) {
            await harness.cleanupTabIfPresent(tabBId);
          }
          try {
            await qaPostFaultJson(env.faultCtrlUrl, '/short_grace_udp/clean');
          } catch (_) {}
          await qaBestEffortResetFaults(
            env.faultCtrlUrl,
            tcpProfile: baseProfile,
            restoreSlowUdp: baseProfile == 'slow',
          );
          if (harness != null) {
            await harness.close();
          }
        }
      },
    },
    timeouts: const <String, Timeout>{
      'chaos': Timeout(Duration(minutes: 4)),
    },
  );
}
