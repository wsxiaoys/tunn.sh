import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import 'qa_harness.dart';

const qaResilienceScenarios = <String>[
  'multi-session-relay-pool',
  'throttle-backpressure-ctrl-liveness',
  'linkdown-ctrl-guard-and-reconnect',
];

void main() {
  qaMain(
    <String, Future<void> Function(QaEnv env)>{
      // Scenario 11: multi-session-relay-pool (P0-4)
      'multi-session-relay-pool': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason: 'env.json must provide fault_ctrl_url for multi-session-relay-pool',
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
      final wanInfo = await qaPostFaultJson(env.faultCtrlUrl, '/wan_node/start');
      final wanNodeName = wanInfo['node_name'] as String;

      // Force BOTH sessions onto the shared RelayPool TCP connection so we
      // directly exercise multi-session pool sharing, concurrent TCP drop
      // recovery, and single-target isolation when one node goes offline.
      await qaPostFaultJson(
        env.faultCtrlUrl,
        '/udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );
      await qaPostFaultJson(
        env.faultCtrlUrl,
        '/wan_udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );

      final harnessA = await QaSessionHarness.open(
        env,
        scenario: 'multi-session-relay-pool-A',
      );
      QaSessionHarness? harnessB;
      try {
        harnessB = await QaSessionHarness.open(
          env,
          scenario: 'multi-session-relay-pool-B',
          nodeName: wanNodeName,
        );
        final sessionA = harnessA.session;
        final sessionB = harnessB.session;
        final log = harnessA.log;

        expect(sessionA.tunnelRoute?.kind, TunnelRouteKind.relay);
        expect(sessionB.tunnelRoute?.kind, TunnelRouteKind.relay);

        // 1. Both sessions stay concurrently open on the shared RelayPool;
        // serialize echo checks because qa-node and qa-node-wan share the same
        // isolated muxer PTY.
        await qaEchoAndWait(
          harnessA,
          'POOL_A_1',
          timeout: const Duration(seconds: 15),
          description: 'POOL_A_1 on pooled relay session A',
        );
        await qaEchoAndWait(
          harnessB,
          'POOL_B_1',
          timeout: const Duration(seconds: 15),
          description: 'POOL_B_1 on pooled relay session B',
        );

        // 2. Drop the shared client->relay TCP connection; both sessions must
        // recover cleanly via resume redial without deadlocking each other.
        log.log(
          'step',
          '[multi-session-relay-pool] dropping shared client->relay TCP conn',
          extra: {'scenario': 'multi-session-relay-pool'},
        );
        await qaPostFaultJson(env.faultCtrlUrl, '/drop');

        await qaWaitUntil(
          () =>
              harnessA.disconnectCount > 0 ||
              harnessB!.disconnectCount > 0 ||
              (sessionA.isConnected &&
                  !sessionA.isCtrlDegraded &&
                  sessionB.isConnected &&
                  !sessionB.isCtrlDegraded),
          timeout: const Duration(seconds: 25),
          description: 'both pooled sessions healthy after shared TCP drop',
        );
        await qaEchoAndWait(
          harnessA,
          'POOL_A_AFTER_DROP',
          timeout: const Duration(seconds: 20),
          description: 'session A responsive after shared TCP drop',
        );
        await qaEchoAndWait(
          harnessB,
          'POOL_B_AFTER_DROP',
          timeout: const Duration(seconds: 20),
          description: 'session B responsive after shared TCP drop',
        );

        // 3. Sever ONLY qa-node's node->relay link so sessionA enters backoff
        // redial against an offline node; sessionB (on qa-node-wan via the
        // same RelayPool) must stay completely unaffected.
        log.log(
          'step',
          '[multi-session-relay-pool] severing primary node->relay link while sessionB stays active',
          extra: {'scenario': 'multi-session-relay-pool'},
        );
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/node/profile',
          <String, Object?>{'profile': 'drop'},
        );
        sessionA.probeLink();
        await Future<void>.delayed(const Duration(seconds: 2));

        sessionB.sendText(qaEchoMarker('POOL_B_ISOLATED_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(
            activeScreenText(sessionB.terminal),
            'POOL_B_ISOLATED_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'sessionB stays responsive while sessionA target node is offline',
        );
        expect(harnessB.disconnectCount, 0);
        expect(sessionB.isConnected, isTrue);

        // 4. Restore qa-node's relay link and verify sessionA recovers cleanly.
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/node/profile',
          <String, Object?>{'profile': 'clean'},
        );
        await qaWaitUntil(
          () =>
              harnessA.disconnectCount > 0 ||
              !sessionA.isConnected ||
              (sessionA.isConnected && !sessionA.isCtrlDegraded),
          timeout: const Duration(seconds: 30),
          description: 'sessionA recovers after primary node->relay restored',
        );
        sessionA.sendText(qaEchoMarker('POOL_A_RECOVERED_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(
            activeScreenText(sessionA.terminal),
            'POOL_A_RECOVERED_OK',
          ),
          timeout: const Duration(seconds: 20),
          description: 'POOL_A_RECOVERED_OK after primary node restored',
        );

        log.log(
          'summary',
          '[multi-session-relay-pool] PASS disconnectsA=${harnessA.disconnectCount} '
              'disconnectsB=${harnessB.disconnectCount}',
          extra: {
            'scenario': 'multi-session-relay-pool',
            'disconnects_a': harnessA.disconnectCount,
            'disconnects_b': harnessB.disconnectCount,
          },
        );
        expect(harnessA.disconnectCount, 0);
        expect(harnessB.disconnectCount, 0);
        expect(sessionA.isConnected, isTrue);
        expect(sessionB.isConnected, isTrue);
      } on Object catch (err) {
        harnessA.log.dumpVt('FAIL_multi-session-A', harnessA.session.terminal);
        if (harnessB != null) {
          harnessB.log.dumpVt('FAIL_multi-session-B', harnessB.session.terminal);
        }
        harnessA.log.log(
          'assert_fail',
          '[multi-session-relay-pool] $err',
          extra: {'scenario': 'multi-session-relay-pool'},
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
        try {
          await qaPostFaultJson(env.faultCtrlUrl, '/wan_udp/clean');
        } catch (_) {}
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harnessB?.close();
        await harnessA.close();
      }
      },

      // Scenario W2-1: throttle-backpressure-ctrl-liveness
      'throttle-backpressure-ctrl-liveness': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for throttle-backpressure-ctrl-liveness',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      QaSessionHarness? harness;
      String? tabBId;
      String? tabCId;
      try {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        // Force relay mode by blackholing UDP before connect.
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );

        harness = await QaSessionHarness.open(
          env,
          scenario: 'throttle-backpressure-ctrl-liveness',
        );
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason:
              'throttle-backpressure-ctrl-liveness must start on relay when UDP is blackholed',
        );
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);

        final tabAId = (session.activeTab ?? session.tabs.first).id;
        await qaEchoAndWait(
          harness,
          'THROTTLE_TABA_PRE',
          timeout: const Duration(seconds: 15),
          description: 'THROTTLE_TABA_PRE on tabA before throttle',
        );

        // Open a temp tab (tabB) to absorb the ~64 KiB stream.
        expect(
          await session.newTab(),
          isTrue,
          reason: 'initial temp tabB creation must succeed',
        );
        await qaWaitUntil(
          () =>
              session.tabs.length == 2 &&
              session.activeTab != null &&
              session.activeTab!.id != tabAId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'temp tabB settled before throttle',
        );
        tabBId = session.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 250));

        // Apply 32 KiB/s per-direction TCP throttle.
        final impairResp = await qaPostFaultJson(
          env.faultCtrlUrl,
          '/impair',
          <String, Object?>{'rate_bps': 32768},
        );
        log.log(
          'step',
          '[throttle-backpressure-ctrl-liveness] enabled rate_bps=32768 resp=$impairResp',
          extra: {
            'scenario': 'throttle-backpressure-ctrl-liveness',
            'impair': impairResp,
          },
        );

        // Stream ~64 KiB of PTY output (1024 lines * 64 bytes = 65536 bytes).
        final preStreamEventIdx = log.events.length;
        session.sendText(
          'seq 1 1024 | awk \'{printf "%063d\\n", \$1}\' && '
          '${qaEchoMarker('THROTTLE_STREAM_DONE')}',
        );
        await Future<void>.delayed(const Duration(milliseconds: 150));

        // Concurrently issue refreshState() and newTab() while the 64 KiB
        // PTY burst is saturating the 32 KiB/s throttled relay link.
        session.refreshState();
        final createdC = await session.newTab();
        expect(
          createdC,
          isTrue,
          reason: 'newTab() during 32 KiB/s backpressure must succeed',
        );

        await qaWaitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tabs.length == 3 &&
                  session.activeTab != null &&
                  session.activeTab!.id != tabAId &&
                  session.activeTab!.id != tabBId &&
                  !TerminalSessionController.isPendingTabId(
                    session.activeTab!.id,
                  )),
          timeout: const Duration(seconds: 25),
          description: 'tabC settled under 32 KiB/s backpressure',
        );
        tabCId = session.activeTab!.id;

        // Verify at least one ctrl_req(op=state, ok=true) succeeded during throttle.
        await qaWaitUntil(
          () => log.events.skip(preStreamEventIdx).any(
                (e) =>
                    e.kind == 'ctrl_req' &&
                    e.fields['op'] == 'state' &&
                    e.fields['ok'] == true,
              ),
          timeout: const Duration(seconds: 15),
          description: 'ctrl_req(state, ok=true) during 32 KiB/s throttle',
        );

        // Switch back to tabA and verify interactive echo is intact.
        expect(
          await session.selectTab(tabAId),
          isTrue,
          reason: 'selectTab(tabA) under throttle must succeed',
        );
        await qaWaitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.activeTab?.id == tabAId &&
                  qaVtHasMarker(
                    activeScreenText(session.terminal),
                    'THROTTLE_TABA_PRE',
                  )),
          timeout: const Duration(seconds: 25),
          description: 'switched back to tabA with screen replayed under throttle',
        );
        await Future<void>.delayed(const Duration(milliseconds: 300));

        session.sendText(qaEchoMarker('THROTTLE_END_OK'));
        await qaWaitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(activeScreenText(session.terminal), 'THROTTLE_END_OK'),
          timeout: const Duration(seconds: 25),
          description: 'THROTTLE_END_OK on tabA after backpressure',
        );
        log.dumpVt('w2_throttle_end', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[throttle-backpressure-ctrl-liveness] tabs=${session.tabs.length} '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'throttle-backpressure-ctrl-liveness',
            'tab_count': session.tabs.length,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
          },
        );

        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          qaVtHasMarker(screen, 'THROTTLE_END_OK'),
          isTrue,
          reason: 'THROTTLE_END_OK must appear intact on tabA',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_throttle-backpressure-ctrl-liveness',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[throttle-backpressure-ctrl-liveness] $err',
            extra: {'scenario': 'throttle-backpressure-ctrl-liveness'},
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
          await harness.cleanupTabIfPresent(tabCId);
          await harness.cleanupTabIfPresent(tabBId);
          await harness.close();
        }
      }
      },

      // Scenario 16: linkdown-ctrl-guard-and-reconnect (P2-9)
      'linkdown-ctrl-guard-and-reconnect': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for linkdown-ctrl-guard-and-reconnect',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'linkdown-ctrl-guard-and-reconnect',
        maxAutoReconnectAttempts: 3,
      );
      final session = harness.session;
      final log = harness.log;
      try {
        session.sendText(qaEchoMarker('LINKDOWN_PRE_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(activeScreenText(session.terminal), 'LINKDOWN_PRE_OK'),
          timeout: const Duration(seconds: 15),
          description: 'LINKDOWN_PRE_OK before full blackout',
        );

        final faultIdx = log.events.length;
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/profile',
          <String, Object?>{'profile': 'blackhole', 'duration_ms': 6000},
        );
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all', 'duration_ms': 6000},
        );
        await qaPostFaultJson(env.faultCtrlUrl, '/drop');
        session.probeLink();

        // Confirm linkDown (`down: true`) is surfaced while the session stays
        // attached in transparent resume mode.
        await qaWaitUntil(
          () => log.events
              .skip(faultIdx)
              .any((e) => e.kind == 'link' && e.fields['down'] == true),
          timeout: const Duration(seconds: 10),
          description: 'link down=true event during 6s total blackout',
        );
        expect(session.isConnected, isTrue);

        await Future<void>.delayed(const Duration(milliseconds: 6500));
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        await qaWaitUntil(
          () =>
              session.isConnected &&
              !(session.tunnelRoute?.linkDown ?? true) &&
              !session.isCtrlDegraded,
          timeout: const Duration(seconds: 25),
          description: 'link and ctrl recovered after 6s total blackout',
        );
        session.sendText(qaEchoMarker('LINKDOWN_RECOVERED_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(
            activeScreenText(session.terminal),
            'LINKDOWN_RECOVERED_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'LINKDOWN_RECOVERED_OK after blackout',
        );
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
      } on Object catch (err) {
        log.dumpVt('FAIL_linkdown-ctrl-guard', session.terminal);
        log.log(
          'assert_fail',
          '[linkdown-ctrl-guard-and-reconnect] $err',
          extra: {'scenario': 'linkdown-ctrl-guard-and-reconnect'},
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
    },
    timeouts: const <String, Timeout>{
      'multi-session-relay-pool': Timeout(Duration(minutes: 3)),
    },
  );
}
