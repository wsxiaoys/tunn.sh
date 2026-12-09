import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import 'qa_harness.dart';

const qaRouteScenarios = <String>[
  'direct-roam-under-load',
  'direct-silent-roam-ctrl-probe',
  'direct-to-relay-failover',
  'relay-blackhole-to-direct',
  'relay-to-direct-upgrade',
  'relay-first-punch-carryover',
  'path-switch-under-load',
  'tcp-rst-vs-fin-recovery',
];

void main() {
  qaMain(
    <String, Future<void> Function(QaEnv env)>{
      // Scenario 6: direct-roam-under-load
      'direct-roam-under-load': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for direct-roam-under-load',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'direct-roam-under-load',
      );
      final session = harness.session;
      final log = harness.log;
      String? loadTabId;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason: 'direct-roam-under-load must start on a direct QUIC route',
        );

        // Run the ~76 KiB streaming load in a dedicated temporary tab so we do
        // not bloat the shared initial tab's muxer scrollback for subsequent
        // scenarios.
        final baseTabId = (session.activeTab ?? session.tabs.first).id;
        expect(
          await session.newTab(),
          isTrue,
          reason: 'newTab() for load burst must succeed',
        );
        await qaWaitUntil(
          () =>
              session.tabs.length >= 2 &&
              session.activeTab != null &&
              session.activeTab!.id != baseTabId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'dedicated load tab settled',
        );
        loadTabId = session.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 300));

        final udpBefore = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsBefore = qaUdpTotalFlows(udpBefore);
        final droppedBefore = qaUdpDroppedTotal(udpBefore);

        log.log(
          'step',
          '[direct-roam-under-load] starting PTY stream before UDP roam '
              '(flowsBefore=$flowsBefore droppedBefore=$droppedBefore)',
          extra: {
            'scenario': 'direct-roam-under-load',
            'flows_before': flowsBefore,
            'dropped_before': droppedBefore,
          },
        );

        // Stream ~76 KiB over ~1.0-1.5s so the node is actively pushing PTY
        // frames into the blackholed QUIC link while returning to a clean
        // prompt shortly after reattach.
        session.sendText(
          r'i=0; while [ $i -lt 50 ]; do j=0; while [ $j -lt 20 ]; do '
          r"printf 'LOAD-%04d-%02d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n' $i $j; "
          r'j=$((j+1)); done; sleep 0.02; i=$((i+1)); done'
          '\n',
        );
        await Future<void>.delayed(const Duration(milliseconds: 100));

        final roamDeadline = DateTime.now().add(const Duration(seconds: 15));
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'existing_flows'},
        );
        session.probeLink();

        Map<String, dynamic> udpAfter = udpBefore;
        while (DateTime.now().isBefore(roamDeadline)) {
          if (harness.disconnectCount > 0 || !session.isConnected) {
            break;
          }
          udpAfter = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
          if (qaUdpTotalFlows(udpAfter) > flowsBefore &&
              qaUdpDroppedTotal(udpAfter) > droppedBefore &&
              session.isConnected &&
              !session.isCtrlDegraded) {
            break;
          }
          await Future<void>.delayed(const Duration(milliseconds: 100));
        }

        session.sendText(qaEchoMarker('ROAM_LOAD_OK'));
        await qaWaitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(activeScreenText(session.terminal), 'ROAM_LOAD_OK'),
          deadline: roamDeadline,
          description: 'ROAM_LOAD_OK in conduit_vt within 15s after roam',
        );
        log.dumpVt('6_direct_roam_under_load', session.terminal);

        udpAfter = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsAfter = qaUdpTotalFlows(udpAfter);
        final droppedAfter = qaUdpDroppedTotal(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[direct-roam-under-load] route=${session.tunnelRoute?.kind} '
              'flows=$flowsBefore->$flowsAfter dropped=$droppedBefore->$droppedAfter '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'direct-roam-under-load',
            'route': session.tunnelRoute?.kind,
            'flows_before': flowsBefore,
            'flows_after': flowsAfter,
            'dropped_before': droppedBefore,
            'dropped_after': droppedAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_roam_load_ok': qaVtHasMarker(screen, 'ROAM_LOAD_OK'),
          },
        );

        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          flowsAfter,
          greaterThan(flowsBefore),
          reason:
              'rebindUDP must establish a new UDP flow (before=$flowsBefore, '
              'after=$flowsAfter, udp=$udpAfter)',
        );
        expect(
          droppedAfter,
          greaterThan(droppedBefore),
          reason:
              'existing_flows blackhole must drop packets on the old flow '
              '(before=$droppedBefore, after=$droppedAfter, udp=$udpAfter)',
        );
        expect(
          qaVtHasMarker(screen, 'ROAM_LOAD_OK'),
          isTrue,
          reason: 'ROAM_LOAD_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_direct-roam-under-load', session.terminal);
        log.log(
          'assert_fail',
          '[direct-roam-under-load] $err',
          extra: {'scenario': 'direct-roam-under-load'},
        );
        rethrow;
      } finally {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.cleanupTabIfPresent(loadTabId);
        await harness.close();
      }
      },

      // Scenario 7: direct-silent-roam-ctrl-probe
      'direct-silent-roam-ctrl-probe': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for '
            'direct-silent-roam-ctrl-probe',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'direct-silent-roam-ctrl-probe',
        statePollInterval: const Duration(seconds: 2),
      );
      final session = harness.session;
      final log = harness.log;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason:
              'direct-silent-roam-ctrl-probe must start on a direct QUIC route',
        );

        final udpBefore = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsBefore = qaUdpTotalFlows(udpBefore);
        final droppedBefore = qaUdpDroppedTotal(udpBefore);

        log.log(
          'step',
          '[direct-silent-roam-ctrl-probe] blackholing existing UDP flows '
              'WITHOUT probeLink() (flowsBefore=$flowsBefore '
              'droppedBefore=$droppedBefore)',
          extra: {
            'scenario': 'direct-silent-roam-ctrl-probe',
            'flows_before': flowsBefore,
            'dropped_before': droppedBefore,
          },
        );

        // Intentionally do NOT call session.probeLink() — recovery must be
        // driven by onCtrlDegraded -> probeLink() + redial()'s unconditional
        // rebindUDP(), far faster than the 60s QUIC idle timeout.
        final recoverDeadline = DateTime.now().add(const Duration(seconds: 30));
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'existing_flows'},
        );

        Map<String, dynamic> udpAfter = udpBefore;
        while (DateTime.now().isBefore(recoverDeadline)) {
          if (harness.disconnectCount > 0 || !session.isConnected) {
            break;
          }
          udpAfter = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
          if (qaUdpTotalFlows(udpAfter) > flowsBefore &&
              qaUdpDroppedTotal(udpAfter) > droppedBefore &&
              session.isConnected &&
              !session.isCtrlDegraded) {
            break;
          }
          await Future<void>.delayed(const Duration(milliseconds: 150));
        }

        session.sendText(qaEchoMarker('SILENT_ROAM_OK'));
        await qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(
                activeScreenText(session.terminal),
                'SILENT_ROAM_OK',
              ),
          timeout: const Duration(seconds: 15),
          description: 'SILENT_ROAM_OK in conduit_vt after silent roam',
        );
        log.dumpVt('7_direct_silent_roam', session.terminal);

        udpAfter = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsAfter = qaUdpTotalFlows(udpAfter);
        final droppedAfter = qaUdpDroppedTotal(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[direct-silent-roam-ctrl-probe] route=${session.tunnelRoute?.kind} '
              'flows=$flowsBefore->$flowsAfter dropped=$droppedBefore->$droppedAfter '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'direct-silent-roam-ctrl-probe',
            'route': session.tunnelRoute?.kind,
            'flows_before': flowsBefore,
            'flows_after': flowsAfter,
            'dropped_before': droppedBefore,
            'dropped_after': droppedAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_silent_roam_ok': qaVtHasMarker(screen, 'SILENT_ROAM_OK'),
          },
        );

        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          flowsAfter,
          greaterThan(flowsBefore),
          reason:
              'silent roam recovery must establish a new UDP flow via '
              'rebindUDP (before=$flowsBefore, after=$flowsAfter, '
              'udp=$udpAfter)',
        );
        expect(
          droppedAfter,
          greaterThan(droppedBefore),
          reason:
              'existing_flows blackhole must drop packets on the old flow '
              '(before=$droppedBefore, after=$droppedAfter, udp=$udpAfter)',
        );
        expect(
          qaVtHasMarker(screen, 'SILENT_ROAM_OK'),
          isTrue,
          reason: 'SILENT_ROAM_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_direct-silent-roam-ctrl-probe', session.terminal);
        log.log(
          'assert_fail',
          '[direct-silent-roam-ctrl-probe] $err',
          extra: {'scenario': 'direct-silent-roam-ctrl-probe'},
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

      // Scenario 8: direct-to-relay-failover
      'direct-to-relay-failover': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for direct-to-relay-failover',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'direct-to-relay-failover',
      );
      final session = harness.session;
      final log = harness.log;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason:
              'direct-to-relay-failover must start on a direct QUIC route',
        );

        final udpBefore = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final droppedBefore = qaUdpDroppedTotal(udpBefore);

        log.log(
          'step',
          '[direct-to-relay-failover] injecting UDP all-blackhole + TCP /drop '
              '+ probeLink() (droppedBefore=$droppedBefore)',
          extra: {
            'scenario': 'direct-to-relay-failover',
            'dropped_before': droppedBefore,
          },
        );

        final failoverDeadline = DateTime.now().add(
          const Duration(seconds: 20),
        );
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );
        // Drop any idle pooled relay TCP connection so retireStale + fresh
        // relay dial is exercised alongside UDP failover.
        await qaPostFaultJson(env.faultCtrlUrl, '/drop');
        session.probeLink();

        await qaWaitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          deadline: failoverDeadline,
          description: 'failover to TunnelRouteKind.relay within 20s',
        );

        session.sendText(qaEchoMarker('FAILOVER_RELAY_OK'));
        await qaWaitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(
                activeScreenText(session.terminal),
                'FAILOVER_RELAY_OK',
              ),
          deadline: failoverDeadline,
          description: 'FAILOVER_RELAY_OK in conduit_vt within 20s',
        );
        log.dumpVt('8_direct_to_relay_failover', session.terminal);

        final udpAfter = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final droppedAfter = qaUdpDroppedTotal(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[direct-to-relay-failover] route=${session.tunnelRoute?.kind} '
              'dropped=$droppedBefore->$droppedAfter '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'direct-to-relay-failover',
            'route': session.tunnelRoute?.kind,
            'dropped_before': droppedBefore,
            'dropped_after': droppedAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_failover_relay_ok': qaVtHasMarker(screen, 'FAILOVER_RELAY_OK'),
          },
        );

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason: 'session must fail over to relay when all UDP is blackholed',
        );
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          droppedAfter,
          greaterThan(droppedBefore),
          reason:
              'all-blackhole must drop UDP datagrams (before=$droppedBefore, '
              'after=$droppedAfter, udp=$udpAfter)',
        );
        expect(
          qaVtHasMarker(screen, 'FAILOVER_RELAY_OK'),
          isTrue,
          reason: 'FAILOVER_RELAY_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_direct-to-relay-failover', session.terminal);
        log.log(
          'assert_fail',
          '[direct-to-relay-failover] $err',
          extra: {'scenario': 'direct-to-relay-failover'},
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

      // Scenario 9: relay-blackhole-to-direct
      'relay-blackhole-to-direct': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for relay-blackhole-to-direct',
      );
      QaSessionHarness? harness;
      try {
        await qaBestEffortResetFaults(env.faultCtrlUrl, tcpProfile: 'clean');
        // Block UDP before connecting so the session starts on relay.
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );

        harness = await QaSessionHarness.open(
          env,
          scenario: 'relay-blackhole-to-direct',
        );
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason:
              'relay-blackhole-to-direct must start on relay when UDP is blackholed',
        );
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);

        final tcpStatusBefore = await qaGetFaultJson(
          env.faultCtrlUrl,
          '/status',
        );
        final faultStart = DateTime.now();
        final deadline = faultStart.add(const Duration(seconds: 15));

        // Simulate VPN-off: blackhole existing relay TCP sockets for 25s
        // without sending FIN/RST while unblocking Direct QUIC and allowing
        // new TCP dials.
        final bhResp = await qaPostFaultJson(
          env.faultCtrlUrl,
          '/tcp/blackhole',
          <String, Object?>{'mode': 'existing_conns', 'duration_ms': 25000},
        );
        await qaPostFaultJson(env.faultCtrlUrl, '/udp/clean');

        final blackholedConns =
            (bhResp['blackholed_conns'] as num?)?.toInt() ?? 0;
        log.log(
          'step',
          '[relay-blackhole-to-direct] injected TCP existing_conns blackhole '
              '(25s, blackholed_conns=$blackholedConns) + UDP clean '
              '(tcpBefore=$tcpStatusBefore)',
          extra: {
            'scenario': 'relay-blackhole-to-direct',
            'blackholed_conns': blackholedConns,
            'tcp_before': tcpStatusBefore,
          },
        );
        expect(
          blackholedConns,
          greaterThanOrEqualTo(1),
          reason:
              'POST /tcp/blackhole must blackhole at least one live relay TCP '
              'connection (resp=$bhResp)',
        );

        // Give background upgradeLoop up to 6s to upgrade relay -> direct on
        // its own; if still on relay (e.g. slow initial connect), nudge once
        // via probeLink().
        final autoUpgradeDeadline = faultStart.add(const Duration(seconds: 6));
        while (DateTime.now().isBefore(autoUpgradeDeadline)) {
          if (harness.disconnectCount > 0 ||
              !session.isConnected ||
              session.tunnelRoute?.kind == TunnelRouteKind.direct) {
            break;
          }
          await Future<void>.delayed(const Duration(milliseconds: 100));
        }
        var probedManually = false;
        if (session.isConnected &&
            harness.disconnectCount == 0 &&
            session.tunnelRoute?.kind != TunnelRouteKind.direct) {
          probedManually = true;
          log.log(
            'step',
            '[relay-blackhole-to-direct] still on ${session.tunnelRoute?.kind} '
                'after 6s; calling probeLink()',
            extra: {'scenario': 'relay-blackhole-to-direct'},
          );
          session.probeLink();
        }

        // Strict 15s deadline from fault injection (well under 25s TCP
        // blackhole, so the old channelPipe deadlock would always time out).
        await qaWaitUntilDeadline(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.direct &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          deadline: deadline,
          description:
              'upgrade from blackholed relay to TunnelRouteKind.direct within 15s',
        );

        final postUpgradeEventIndex = log.events.length;
        bool hasPostUpgradeCtrlStateOk() => log.events
            .skip(postUpgradeEventIndex)
            .any(
              (e) =>
                  e.kind == 'ctrl_req' &&
                  e.fields['op'] == 'state' &&
                  e.fields['ok'] == true,
            );

        session.refreshState();
        session.sendText(qaEchoMarker('RELAY_BLACKHOLE_DIRECT_OK'));
        await qaWaitUntilDeadline(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (qaVtHasMarker(
                    activeScreenText(session.terminal),
                    'RELAY_BLACKHOLE_DIRECT_OK',
                  ) &&
                  hasPostUpgradeCtrlStateOk()),
          deadline: deadline,
          description:
              'RELAY_BLACKHOLE_DIRECT_OK in conduit_vt and post-upgrade '
              'ctrl_req(state, ok=true) within 15s',
        );

        final elapsedMs = DateTime.now().difference(faultStart).inMilliseconds;
        log.dumpVt('9_relay_blackhole_to_direct', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[relay-blackhole-to-direct] route=${session.tunnelRoute?.kind} '
              'elapsed_ms=$elapsedMs probed_manually=$probedManually '
              'blackholed_conns=$blackholedConns '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded} '
              'ctrlStateOk=${hasPostUpgradeCtrlStateOk()}',
          extra: {
            'scenario': 'relay-blackhole-to-direct',
            'route': session.tunnelRoute?.kind,
            'elapsed_ms': elapsedMs,
            'probed_manually': probedManually,
            'blackholed_conns': blackholedConns,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'ctrl_state_ok': hasPostUpgradeCtrlStateOk(),
            'has_relay_blackhole_direct_ok': qaVtHasMarker(
              screen,
              'RELAY_BLACKHOLE_DIRECT_OK',
            ),
          },
        );
        // ignore: avoid_print
        print(
          '[relay-blackhole-to-direct] route=${session.tunnelRoute?.kind} '
          'elapsed=${elapsedMs}ms probed_manually=$probedManually '
          'blackholed_conns=$blackholedConns',
        );

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.direct,
          reason:
              'session must upgrade from blackholed relay to direct within 15s',
        );
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          qaVtHasMarker(screen, 'RELAY_BLACKHOLE_DIRECT_OK'),
          isTrue,
          reason:
              'RELAY_BLACKHOLE_DIRECT_OK must appear in active conduit_vt screen',
        );
        expect(
          hasPostUpgradeCtrlStateOk(),
          isTrue,
          reason:
              'post-upgrade ctrl_req (op=state, ok=true) must succeed after '
              'relay -> direct upgrade',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_relay-blackhole-to-direct',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[relay-blackhole-to-direct] $err',
            extra: {'scenario': 'relay-blackhole-to-direct'},
          );
        }
        rethrow;
      } finally {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: (env.netProfile == 'clean' || env.netProfile == 'slow')
              ? env.netProfile
              : null,
        );
        if (harness != null) {
          await harness.close();
        }
      }
      },

      // Scenario 9: relay-to-direct-upgrade (P0-2)
      'relay-to-direct-upgrade': (env) async {
        expect(
          env.faultCtrlUrl,
          isNotEmpty,
          reason:
              'env.json must provide fault_ctrl_url for relay-to-direct-upgrade',
        );
        final baseProfile = qaBaseNetProfile(env.netProfile);
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
        );
      // Force initial connection onto Relay by blackholing all UDP.
      await qaPostFaultJson(
        env.faultCtrlUrl,
        '/udp/blackhole',
        <String, Object?>{'mode': 'all'},
      );
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'relay-to-direct-upgrade',
      );
      final session = harness.session;
      final log = harness.log;
      try {
        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason:
              'relay-to-direct-upgrade must initially connect on relay when UDP is blackholed',
        );

        session.sendText(qaEchoMarker('RELAY_BEFORE_UPGRADE_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(
            activeScreenText(session.terminal),
            'RELAY_BEFORE_UPGRADE_OK',
          ),
          timeout: const Duration(seconds: 15),
          description: 'RELAY_BEFORE_UPGRADE_OK on initial relay link',
        );

        final udpBefore = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsBefore = qaUdpTotalFlows(udpBefore);

        log.log(
          'step',
          '[relay-to-direct-upgrade] clearing UDP blackhole to trigger background upgradeLoop '
              '(flowsBefore=$flowsBefore)',
          extra: {
            'scenario': 'relay-to-direct-upgrade',
            'flows_before': flowsBefore,
          },
        );
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );

        // On slow networks, opening the session + echoing RELAY_BEFORE_UPGRADE_OK
        // can exceed DefaultUpgradeDelay (2s), so the first probe fires while
        // UDP is still blackholed and backs off DefaultUpgradeBackoff[0] (30s).
        final upgradeWait = baseProfile == 'slow'
            ? const Duration(seconds: 40)
            : const Duration(seconds: 25);
        final upgradeDeadline = DateTime.now().add(upgradeWait);
        await qaWaitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.direct &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          deadline: upgradeDeadline,
          description:
              'background upgradeLoop transition relay -> direct within ${upgradeWait.inSeconds}s',
        );

        session.sendText(qaEchoMarker('DIRECT_AFTER_UPGRADE_OK'));
        await qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(
                activeScreenText(session.terminal),
                'DIRECT_AFTER_UPGRADE_OK',
              ),
          timeout: const Duration(seconds: 15),
          description: 'DIRECT_AFTER_UPGRADE_OK after upgrade to direct',
        );
        log.dumpVt('9_relay_to_direct_upgrade', session.terminal);

        final udpAfter = await qaGetFaultJson(env.faultCtrlUrl, '/udp/status');
        final flowsAfter = qaUdpTotalFlows(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[relay-to-direct-upgrade] route=${session.tunnelRoute?.kind} '
              'flows=$flowsBefore->$flowsAfter disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'relay-to-direct-upgrade',
            'route': session.tunnelRoute?.kind,
            'flows_before': flowsBefore,
            'flows_after': flowsAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_direct_after_upgrade_ok': qaVtHasMarker(
              screen,
              'DIRECT_AFTER_UPGRADE_OK',
            ),
          },
        );

        expect(session.tunnelRoute?.kind, TunnelRouteKind.direct);
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(flowsAfter, greaterThan(flowsBefore));
        expect(qaVtHasMarker(screen, 'DIRECT_AFTER_UPGRADE_OK'), isTrue);
      } on Object catch (err) {
        log.dumpVt('FAIL_relay-to-direct-upgrade', session.terminal);
        log.log(
          'assert_fail',
          '[relay-to-direct-upgrade] $err',
          extra: {'scenario': 'relay-to-direct-upgrade'},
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

      // Scenario 10: relay-first-punch-carryover (P0-3)
      'relay-first-punch-carryover': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for relay-first-punch-carryover',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );

      final wanInfo = await qaPostFaultJson(env.faultCtrlUrl, '/wan_node/start');
      final wanNodeName = wanInfo['node_name'] as String;
      // Block WAN UDP briefly (600ms) while keeping its post-expiry RTT low
      // (~36ms on clean, ~120ms on slow): Relay TCP deterministically wins the
      // initial Relay-First race on both clean and slow profiles, then Track B
      // settles well inside DefaultCarryoverTimeout (2s) with an RTT that
      // passes acceptUpgrade and completes carryoverSwap -> direct-wan.
      await qaPostFaultJson(env.faultCtrlUrl, '/wan_udp/clean');
      await qaPostFaultJson(
        env.faultCtrlUrl,
        '/wan_udp/impair',
        <String, Object?>{
          'delay_ms': baseProfile == 'slow' ? 60 : 18,
          'jitter_ms': 0,
          'loss_pct': 0,
        },
      );
      await qaPostFaultJson(
        env.faultCtrlUrl,
        '/wan_udp/blackhole',
        <String, Object?>{
          'mode': 'all',
          'duration_ms': baseProfile == 'slow' ? 3500 : 600,
        },
      );

      final udpBefore = await qaGetFaultJson(env.faultCtrlUrl, '/wan_udp/status');
      final flowsBefore = qaUdpTotalFlows(udpBefore);

      final harness = await QaSessionHarness.open(
        env,
        scenario: 'relay-first-punch-carryover',
        nodeName: wanNodeName,
      );
      final session = harness.session;
      final log = harness.log;
      try {
        final linkRoutes = log.events
            .where((e) => e.kind == 'link' && e.fields['route'] is String)
            .map((e) => e.fields['route'] as String)
            .toList();
        expect(
          linkRoutes.isNotEmpty && linkRoutes.first == TunnelRouteKind.relay,
          isTrue,
          reason:
              'Relay-First race must land on relay first before WAN punch carryover '
              '(observed link routes: $linkRoutes)',
        );

        session.sendText(qaEchoMarker('RELAY_FIRST_OK'));
        await qaWaitUntil(
          () => qaVtHasMarker(activeScreenText(session.terminal), 'RELAY_FIRST_OK'),
          timeout: const Duration(seconds: 15),
          description: 'RELAY_FIRST_OK on initial relay-first session',
        );

        final swapDeadline = DateTime.now().add(const Duration(seconds: 15));
        await qaWaitUntilDeadline(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.directWan &&
                  session.isConnected &&
                  !session.isCtrlDegraded),
          deadline: swapDeadline,
          description: 'carryover swap relay -> direct-wan within 15s',
        );

        session.sendText(qaEchoMarker('CARRYOVER_WAN_OK'));
        await qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              qaVtHasMarker(
                activeScreenText(session.terminal),
                'CARRYOVER_WAN_OK',
              ),
          timeout: const Duration(seconds: 15),
          description: 'CARRYOVER_WAN_OK after carryover swap to direct-wan',
        );
        log.dumpVt('10_relay_first_punch_carryover', session.terminal);

        final udpAfter = await qaGetFaultJson(env.faultCtrlUrl, '/wan_udp/status');
        final flowsAfter = qaUdpTotalFlows(udpAfter);
        final screen = activeScreenText(session.terminal);

        log.log(
          'summary',
          '[relay-first-punch-carryover] initial=${linkRoutes.first} '
              'final=${session.tunnelRoute?.kind} wanFlows=$flowsBefore->$flowsAfter '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'relay-first-punch-carryover',
            'initial_route': linkRoutes.first,
            'final_route': session.tunnelRoute?.kind,
            'wan_flows_before': flowsBefore,
            'wan_flows_after': flowsAfter,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
            'has_carryover_wan_ok': qaVtHasMarker(screen, 'CARRYOVER_WAN_OK'),
          },
        );

        expect(session.tunnelRoute?.kind, TunnelRouteKind.directWan);
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(flowsAfter, greaterThan(flowsBefore));
        expect(qaVtHasMarker(screen, 'CARRYOVER_WAN_OK'), isTrue);
      } on Object catch (err) {
        log.dumpVt('FAIL_relay-first-punch-carryover', session.terminal);
        log.log(
          'assert_fail',
          '[relay-first-punch-carryover] $err',
          extra: {'scenario': 'relay-first-punch-carryover'},
        );
        rethrow;
      } finally {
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

      // Scenario 14: path-switch-under-load (P1-7)
      'path-switch-under-load': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason: 'env.json must provide fault_ctrl_url for path-switch-under-load',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      await qaBestEffortResetFaults(
        env.faultCtrlUrl,
        tcpProfile: baseProfile,
        restoreSlowUdp: baseProfile == 'slow',
      );
      final harness = await QaSessionHarness.open(
        env,
        scenario: 'path-switch-under-load',
      );
      final session = harness.session;
      final log = harness.log;
      String? loadTabId;
      try {
        expect(session.tunnelRoute?.kind, TunnelRouteKind.direct);
        final baseTabId = (session.activeTab ?? session.tabs.first).id;
        expect(await session.newTab(), isTrue);
        await qaWaitUntil(
          () =>
              session.tabs.length >= 2 &&
              session.activeTab != null &&
              session.activeTab!.id != baseTabId &&
              !TerminalSessionController.isPendingTabId(session.activeTab!.id),
          timeout: const Duration(seconds: 15),
          description: 'dedicated load tab settled',
        );
        loadTabId = session.activeTab!.id;
        await Future<void>.delayed(const Duration(milliseconds: 300));

        // Stream ~100 KiB continuously over ~2s, then switch Direct -> Relay
        // mid-stream and verify the terminal receives the trailing sentinel
        // intact with zero disconnects.
        session.sendText(
          r'i=0; while [ $i -lt 80 ]; do j=0; while [ $j -lt 15 ]; do '
          r"printf 'SW-%04d-%02d-yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy\n' $i $j; "
          r'j=$((j+1)); done; sleep 0.025; i=$((i+1)); done; '
          '${qaEchoMarker('LOAD_SWITCH_END_OK')}',
        );
        await Future<void>.delayed(const Duration(milliseconds: 250));

        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );
        session.probeLink();

        await qaWaitUntil(
          () =>
              harness.disconnectCount > 0 ||
              !session.isConnected ||
              (session.tunnelRoute?.kind == TunnelRouteKind.relay &&
                  !session.isCtrlDegraded &&
                  qaVtHasMarker(
                    activeScreenText(session.terminal),
                    'LOAD_SWITCH_END_OK',
                  )),
          timeout: const Duration(seconds: 30),
          description: 'Direct -> Relay failover + LOAD_SWITCH_END_OK under load',
        );
        qaAssertTerminalBufferSane(
          session.terminal,
          context: 'path-switch-under-load',
        );
        expect(session.tunnelRoute?.kind, TunnelRouteKind.relay);
        expect(session.isConnected, isTrue);
        expect(harness.disconnectCount, 0);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          qaVtHasMarker(activeScreenText(session.terminal), 'LOAD_SWITCH_END_OK'),
          isTrue,
        );
      } on Object catch (err) {
        log.dumpVt('FAIL_path-switch-under-load', session.terminal);
        log.log(
          'assert_fail',
          '[path-switch-under-load] $err',
          extra: {'scenario': 'path-switch-under-load'},
        );
        rethrow;
      } finally {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        await harness.cleanupTabIfPresent(loadTabId);
        await harness.close();
      }
      },

      // Scenario W2-6: tcp-rst-vs-fin-recovery
      'tcp-rst-vs-fin-recovery': (env) async {
      expect(
        env.faultCtrlUrl,
        isNotEmpty,
        reason:
            'env.json must provide fault_ctrl_url for tcp-rst-vs-fin-recovery',
      );
      final baseProfile = qaBaseNetProfile(env.netProfile);
      QaSessionHarness? harness;
      try {
        await qaBestEffortResetFaults(
          env.faultCtrlUrl,
          tcpProfile: baseProfile,
          restoreSlowUdp: baseProfile == 'slow',
        );
        // Force session onto relay.
        await qaPostFaultJson(
          env.faultCtrlUrl,
          '/udp/blackhole',
          <String, Object?>{'mode': 'all'},
        );

        harness = await QaSessionHarness.open(
          env,
          scenario: 'tcp-rst-vs-fin-recovery',
        );
        final session = harness.session;
        final log = harness.log;

        expect(
          session.tunnelRoute?.kind,
          TunnelRouteKind.relay,
          reason: 'tcp-rst-vs-fin-recovery must start on relay',
        );
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);

        // Inject an immediate TCP RST via POST /drop {"rst": true}.
        final dropResp = await qaPostFaultJson(
          env.faultCtrlUrl,
          '/drop',
          <String, Object?>{'rst': true},
        );
        log.log(
          'step',
          '[tcp-rst-vs-fin-recovery] injected TCP RST drop resp=$dropResp',
          extra: {
            'scenario': 'tcp-rst-vs-fin-recovery',
            'drop_resp': dropResp,
          },
        );
        expect(
          (dropResp['dropped'] as num?)?.toInt() ?? 0,
          greaterThanOrEqualTo(1),
          reason: 'POST /drop {"rst": true} must drop at least 1 live TCP conn',
        );
        expect(dropResp['rst'], isTrue);

        // Give transparent resume + RelayPool time to retire the reset socket
        // and recover cleanly.
        await qaWaitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (session.isConnected &&
                  !(session.tunnelRoute?.linkDown ?? false) &&
                  !session.isCtrlDegraded),
          timeout: const Duration(seconds: 20),
          description: 'session recovered after TCP RST',
        );

        final postRstIdx = log.events.length;
        session.refreshState();
        session.sendText(qaEchoMarker('TCP_RST_RECOVERED_OK'));
        await qaWaitUntil(
          () =>
              harness!.disconnectCount > 0 ||
              !session.isConnected ||
              (qaVtHasMarker(
                    activeScreenText(session.terminal),
                    'TCP_RST_RECOVERED_OK',
                  ) &&
                  !session.isCtrlDegraded &&
                  log.events.skip(postRstIdx).any(
                        (e) =>
                            e.kind == 'ctrl_req' &&
                            e.fields['op'] == 'state' &&
                            e.fields['ok'] == true,
                      )),
          timeout: const Duration(seconds: 20),
          description: 'TCP_RST_RECOVERED_OK and ctrl_req(state, ok=true) after TCP RST',
        );
        log.dumpVt('w2_tcp_rst_recovered', session.terminal);

        final screen = activeScreenText(session.terminal);
        log.log(
          'summary',
          '[tcp-rst-vs-fin-recovery] route=${session.tunnelRoute?.kind} '
              'disconnectCount=${harness.disconnectCount} '
              'isCtrlDegraded=${session.isCtrlDegraded}',
          extra: {
            'scenario': 'tcp-rst-vs-fin-recovery',
            'route': session.tunnelRoute?.kind,
            'disconnect_count': harness.disconnectCount,
            'is_ctrl_degraded': session.isCtrlDegraded,
          },
        );

        expect(harness.disconnectCount, 0);
        expect(session.isConnected, isTrue);
        expect(session.isCtrlDegraded, isFalse);
        expect(
          qaVtHasMarker(screen, 'TCP_RST_RECOVERED_OK'),
          isTrue,
          reason: 'TCP_RST_RECOVERED_OK must appear in active conduit_vt screen',
        );
      } on Object catch (err) {
        if (harness != null) {
          harness.log.dumpVt(
            'FAIL_tcp-rst-vs-fin-recovery',
            harness.session.terminal,
          );
          harness.log.log(
            'assert_fail',
            '[tcp-rst-vs-fin-recovery] $err',
            extra: {'scenario': 'tcp-rst-vs-fin-recovery'},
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
    },
  );
}
