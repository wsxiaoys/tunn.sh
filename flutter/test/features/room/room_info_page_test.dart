import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

import '../../support/room_doubles.dart';
import 'room_widget_test_support.dart';

PingResult _result(String target, {double lanMs = 0.4, double relayMs = 41}) {
  return PingResult(
    target: target,
    callerNat: 'cone',
    nodeNat: 'symmetric',
    routes: [
      PingRouteResult(
        route: 'direct-lan',
        status: 'ok',
        detail: '10.0.0.5:53412',
        count: 5,
        minMs: lanMs,
        avgMs: lanMs + 0.2,
        p95Ms: lanMs + 0.7,
        connectMs: 3.2,
      ),
      const PingRouteResult(
        route: 'direct-wan',
        status: 'skipped',
        detail: 'node symmetric NAT',
      ),
      const PingRouteResult(
        route: 'peer-relay',
        status: 'failed',
        detail: 'peer relay refused',
        connectMs: 120,
        error: 'peer relay refused',
      ),
      PingRouteResult(
        route: 'relay',
        status: 'ok',
        detail: 'relay',
        count: 4,
        lost: 1,
        minMs: relayMs,
        avgMs: relayMs + 3,
        p95Ms: relayMs + 19,
        connectMs: 210,
      ),
    ],
    verdict: 'fastest: direct-lan (${lanMs}ms vs relay ${relayMs}ms)',
  );
}

const _netcheck = NetcheckResult(
  nat: 'cone',
  external: '203.0.113.42:54321',
  relayRtt: Duration(milliseconds: 18),
  relayRegion: 'sjc',
  notes: ['secondary STUN timed out'],
);

void main() {
  Finder nodeCard(String name) => find.byKey(ValueKey('room-info-node-$name'));
  Finder inCard(String name, Finder matching) =>
      find.descendant(of: nodeCard(name), matching: matching);

  Future<void> tapPing(WidgetTester tester, String name) async {
    final button = find.byKey(ValueKey('room-info-ping-$name'));
    await tester.ensureVisible(button);
    await tester.tap(button);
    await tester.pump();
  }

  Future<
    ({
      FakeNetcheckProbe netcheck,
      FakePingProbe ping,
    })
  >
  mountDiagnostics(
    WidgetTester tester,
    List<RoomNode> nodes, {
    String relayHostKey = '',
    int? maxConcurrentPings,
  }) async {
    await tester.pumpWidget(const SizedBox.shrink());
    await tester.pump();
    final controller = await createReadyRoomController(nodes: nodes);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();
    await tester.pumpWidget(
      wrapNetworkDiagnosticsPage(
        controller,
        netcheckProbe: netcheck,
        pingProbe: ping,
        relayHostKey: relayHostKey,
        maxConcurrentPings: maxConcurrentPings,
      ),
    );
    await tester.pump();
    return (netcheck: netcheck, ping: ping);
  }

  testWidgets(
    'opening runs netcheck only, per-node Ping carries relay/key/pin, and tapping expands/collapses four-route breakdown',
    (tester) async {
      final controller = await createReadyRoomController(
        nodes: const [
          RoomNode(name: 'laptop', status: NodeStatus.online),
          RoomNode(name: 'gpu', status: NodeStatus.offline),
          RoomNode(name: 'nas', status: NodeStatus.online),
        ],
      );
      final netcheck = FakeNetcheckProbe.manual();
      final ping = FakePingProbe.manual();

      await tester.pumpWidget(
        wrapNetworkDiagnosticsPage(
          controller,
          netcheckProbe: netcheck,
          pingProbe: ping,
          relayHostKey: 'ssh-ed25519 AAAArelay',
        ),
      );
      await tester.pump();

      expect(find.text('Network diagnostics'), findsOneWidget);
      expect(netcheck.relays, [controller.relay.host.trim()]);
      expect(ping.calls, isEmpty);
      expect(nodeCard('gpu'), findsNothing);
      for (final n in ['laptop', 'nas']) {
        expect(inCard(n, find.text('Not pinged yet')), findsOneWidget);
      }

      // Reload is a no-op while probe is in flight.
      await tester.tap(find.byKey(const ValueKey('room-info-netcheck-reload')));
      await tester.pump();
      expect(netcheck.relays, hasLength(1));

      netcheck.calls.single.complete(_netcheck);
      await tester.pumpAndSettle();

      expect(find.byTooltip('Run again'), findsNothing);
      expect(find.text('cone'), findsOneWidget);
      expect(find.text('18ms · sjc'), findsOneWidget);
      expect(find.text('203.0.113.42:54321'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('room-info-netcheck-notes-toggle')),
        findsOneWidget,
      );

      // Tapping an idle card does not expand or ping.
      await tester.tap(find.text('laptop'));
      await tester.pump();
      expect(ping.calls, isEmpty);

      // Ping laptop only.
      await tapPing(tester, 'laptop');
      expect(ping.targets, ['laptop']);
      expect(inCard('laptop', find.text('Pinging…')), findsOneWidget);
      final call = ping.calls.single;
      expect(call.relay, controller.relay.endpoint);
      expect(call.keyPem, controller.identity!.privateKeyPem);
      expect(call.hostKey, 'ssh-ed25519 AAAArelay');

      call.completer.complete(_result('laptop'));
      await tester.pumpAndSettle();
      expect(
        inCard('laptop', find.text('direct-lan · 0.6ms avg')),
        findsOneWidget,
      );
      expect(inCard('nas', find.text('Not pinged yet')), findsOneWidget);

      // Expand & collapse four-route breakdown.
      await tester.tap(find.text('laptop'));
      await tester.pumpAndSettle();
      for (final route in pingRoutes) {
        expect(find.byKey(ValueKey('room-info-route-$route')), findsOneWidget);
      }
      expect(find.text('rtt 0.4 / 0.6 / 1.1 ms'), findsOneWidget);
      expect(find.text('loss 1/5'), findsOneWidget);
      expect(find.text('you cone · node symmetric'), findsOneWidget);

      await tester.tap(find.text('laptop'));
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('room-info-route-relay')), findsNothing);
    },
  );

  testWidgets(
    'enforces concurrency cap, renders static queue icon for queued nodes, settles out-of-order, and retries single node',
    (tester) async {
      // 1. maxConcurrentPings = 1 shows 1 netcheck spinner + 1 running ping spinner + static queue icons.
      final singleCap = await mountDiagnostics(
        tester,
        const [
          RoomNode(name: 'workstation-a', status: NodeStatus.online),
          RoomNode(name: 'gpu-box', status: NodeStatus.online),
          RoomNode(name: 'build-host', status: NodeStatus.online),
        ],
        maxConcurrentPings: 1,
      );
      for (final n in ['workstation-a', 'gpu-box', 'build-host']) {
        await tapPing(tester, n);
      }
      expect(find.byType(CircularProgressIndicator), findsNWidgets(2));
      expect(
        find.byKey(const ValueKey('room-info-ping-queued-gpu-box')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('room-info-ping-queued-build-host')),
        findsOneWidget,
      );
      singleCap.netcheck.calls.single.complete(_netcheck);

      // 2. Default cap = 3 refills slots on success/error and updates cards independently.
      final names = ['a', 'b', 'c', 'd', 'e', 'f'];
      final h = await mountDiagnostics(tester, [
        for (final n in names) RoomNode(name: n, status: NodeStatus.online),
      ]);
      for (final n in names) {
        await tapPing(tester, n);
      }
      expect(h.ping.targets, ['a', 'b', 'c']);
      expect(h.ping.inFlight, 3);
      expect(inCard('d', find.text('Queued…')), findsOneWidget);

      h.ping.call('c').completer.complete(_result('c', lanMs: 2));
      await tester.pump();
      expect(h.ping.targets, ['a', 'b', 'c', 'd']);
      expect(inCard('c', find.text('direct-lan · 2.2ms avg')), findsOneWidget);

      h.ping.call('a').completer.completeError(StateError('timeout'));
      await tester.pump();
      expect(h.ping.targets, ['a', 'b', 'c', 'd', 'e']);
      expect(inCard('a', find.textContaining('Ping failed')), findsOneWidget);

      h.ping.call('b').completer.complete(
        const PingResult(
          target: 'b',
          routes: [
            PingRouteResult(
              route: 'relay',
              status: 'skipped',
              detail: 'unsupported (old node)',
            ),
          ],
          verdict: 'no route: unsupported (old node)',
        ),
      );
      h.ping.call('d').completer.complete(_result('d'));
      await tester.pump();
      h.ping.call('e').completer.complete(_result('e'));
      h.ping.call('f').completer.complete(_result('f'));
      h.netcheck.calls.single.complete(_netcheck);
      await tester.pumpAndSettle();

      expect(h.ping.maxInFlight, 3);
      expect(inCard('b', find.text('unsupported (old node)')), findsOneWidget);

      // Retry failed node `a` only; per-card refresh tooltip re-pings settled node `c`.
      await tapPing(tester, 'a');
      expect(h.ping.targets.last, 'a');
      h.ping.call('a').completer.complete(_result('a', lanMs: 0.9));
      await tester.pumpAndSettle();
      expect(inCard('a', find.text('direct-lan · 1.1ms avg')), findsOneWidget);

      final rePing = find.byTooltip('Ping c again');
      await tester.ensureVisible(rePing);
      await tester.tap(rePing);
      await tester.pump();
      expect(h.ping.targets.last, 'c');
      h.ping.call('c').completer.complete(_result('c'));
      await tester.pumpAndSettle();
    },
  );

  testWidgets(
    'netcheck card keeps uniform height/row spacing across loading, clean, notes, warning, and failure states',
    (tester) async {
      final h = await mountDiagnostics(tester, const []);
      final card = find.byKey(const ValueKey('room-info-netcheck'));
      final reload = find.byKey(const ValueKey('room-info-netcheck-reload'));
      final warning = find.byKey(const ValueKey('room-info-netcheck-warning'));
      final notesToggle = find.byKey(
        const ValueKey('room-info-netcheck-notes-toggle'),
      );
      final footer = find.byKey(const ValueKey('room-info-netcheck-notes'));
      final nat = find.byKey(const ValueKey('room-info-netcheck-row-nat'));
      final relay = find.byKey(const ValueKey('room-info-netcheck-row-relay'));
      final external = find.byKey(
        const ValueKey('room-info-netcheck-row-external'),
      );

      final loadingSize = tester.getSize(card);
      void expectUniformRows() {
        final ns = tester.getSize(nat);
        final rs = tester.getSize(relay);
        final es = tester.getSize(external);
        expect(ns.height, rs.height);
        expect(rs.height, es.height);
        final gap1 =
            tester.getTopLeft(relay).dy - (tester.getTopLeft(nat).dy + ns.height);
        final gap2 =
            tester.getTopLeft(external).dy -
            (tester.getTopLeft(relay).dy + rs.height);
        expect(gap1, closeTo(gap2, 0.01));
      }

      expectUniformRows();

      // 1. Failed netcheck warns, keeps collapsed height, expands error, and retries.
      h.netcheck.calls.single.completeError(StateError('no route to relay'));
      await tester.pumpAndSettle();
      expect(warning, findsOneWidget);
      expect(notesToggle, findsNothing);
      expect(tester.getSize(card), loadingSize);
      expectUniformRows();

      await tester.tap(warning);
      await tester.pumpAndSettle();
      expect(
        find.textContaining('Network check failed: Bad state: no route'),
        findsOneWidget,
      );
      await tester.tap(warning);
      await tester.pumpAndSettle();
      expect(tester.getSize(card), loadingSize);

      // 2. Clean reading with no notes hides both toggles.
      await tester.tap(reload);
      await tester.pump();
      h.netcheck.calls.last.complete(
        const NetcheckResult(
          nat: 'cone',
          external: '203.0.113.42:54321',
          relayRtt: Duration(milliseconds: 18),
          relayRegion: 'sjc',
        ),
      );
      await tester.pumpAndSettle();
      expect(warning, findsNothing);
      expect(notesToggle, findsNothing);
      expect(footer, findsNothing);
      expect(tester.getSize(card), loadingSize);

      // 3. Healthy reading with STUN leg notes uses neutral toggle (not warning) and toggles footer.
      const legNotes = [
        'stun leg tunn.sh:3478 → mapped 203.0.113.7:41000',
        'stun leg stun.cloudflare.com:3478 → mapped 203.0.113.7:41000',
      ];
      await tester.tap(reload);
      await tester.pump();
      h.netcheck.calls.last.complete(
        const NetcheckResult(
          nat: 'symmetric',
          external: '203.0.113.7:41000',
          relayRtt: Duration(milliseconds: 18),
          relayRegion: 'sjc',
          notes: legNotes,
        ),
      );
      await tester.pumpAndSettle();
      expect(notesToggle, findsOneWidget);
      expect(warning, findsNothing);
      expect(tester.getSize(card), loadingSize);
      expectUniformRows();

      await tester.tap(notesToggle);
      await tester.pumpAndSettle();
      expect(footer, findsOneWidget);
      for (final note in legNotes) {
        expect(find.text(note), findsOneWidget);
      }
      await tester.tap(notesToggle);
      await tester.pumpAndSettle();
      expect(footer, findsNothing);
      expect(tester.getSize(card), loadingSize);

      // 4. Problem NAT classes show warning triangle.
      for (final badNat in ['unknown', 'udp-blocked', 'stun-timeout', '']) {
        await tester.tap(reload);
        await tester.pump();
        h.netcheck.calls.last.complete(
          NetcheckResult(
            nat: badNat,
            external: '',
            relayRtt: const Duration(milliseconds: 26),
            relayRegion: 'sjc',
            notes: const ['stun leg tunn.sh:3478 → no answer'],
          ),
        );
        await tester.pumpAndSettle();
        expect(warning, findsOneWidget, reason: 'nat="$badNat"');
        expect(notesToggle, findsNothing, reason: 'nat="$badNat"');
      }
    },
  );

  testWidgets(
    'handles empty online nodes, safe disposal with pending probes, 375pt narrow layout, and amp peer-relay label',
    (tester) async {
      // 1. No online nodes shows empty state.
      final emptyH = await mountDiagnostics(tester, const [
        RoomNode(name: 'gpu', status: NodeStatus.offline),
      ]);
      emptyH.netcheck.calls.single.complete(_netcheck);
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('room-info-no-online-nodes')),
        findsOneWidget,
      );

      // 2. Narrow 375pt phone with long node name + amp peer-relay label.
      setPhoneViewport(tester, logicalSize: const Size(375, 812));
      const longName = 'a-very-long-node-name-that-would-overflow-a-narrow-row';
      final narrowH = await mountDiagnostics(tester, const [
        RoomNode(name: longName, status: NodeStatus.online),
        RoomNode(name: 'nas', status: NodeStatus.online),
      ]);
      await tapPing(tester, longName);
      await tapPing(tester, 'nas');
      narrowH.netcheck.calls.single.complete(
        const NetcheckResult(
          nat: 'symmetric',
          external: '[2001:db8:85a3:0000:0000:8a2e:0370:7334]:54321',
          relayRtt: Duration(milliseconds: 180),
          relayRegion: 'sin',
          notes: ['secondary STUN did not answer within deadline'],
        ),
      );
      narrowH.ping.call(longName).completer.complete(
        const PingResult(
          target: longName,
          routes: [
            PingRouteResult(
              route: 'peer-relay',
              amp: true,
              status: PingRouteStatus.ok,
              detail: 'via amp-fra-1',
              count: 5,
              minMs: 12,
              avgMs: 14,
              p95Ms: 18,
            ),
            PingRouteResult(
              route: 'relay',
              status: PingRouteStatus.ok,
              detail: 'relay',
              count: 5,
              minMs: 48,
              avgMs: 50,
              p95Ms: 55,
            ),
          ],
          verdict: 'fastest: amp (12.0ms vs relay 48.0ms)',
        ),
      );
      narrowH.ping
          .call('nas')
          .completer
          .completeError(StateError('a very long failure message ' * 6));
      await tester.pumpAndSettle();

      expect(tester.takeException(), isNull);
      expect(find.text('amp · 14.0ms avg'), findsOneWidget);
      await tester.tap(find.text(longName));
      await tester.pumpAndSettle();
      final peerRow = find.byKey(const ValueKey('room-info-route-peer-relay'));
      expect(find.descendant(of: peerRow, matching: find.text('amp')), findsOneWidget);
      expect(
        find.descendant(of: peerRow, matching: find.text('peer-relay')),
        findsNothing,
      );

      // 3. Disposing page with pending/queued probes completes safely without starting queued nodes.
      final names = ['a', 'b', 'c', 'd'];
      final pendH = await mountDiagnostics(tester, [
        for (final n in names) RoomNode(name: n, status: NodeStatus.online),
      ]);
      for (final n in names) {
        await tapPing(tester, n);
      }
      await tester.pumpWidget(const MaterialApp(home: SizedBox()));
      pendH.netcheck.calls.single.complete(_netcheck);
      pendH.ping.call('a').completer.complete(_result('a'));
      pendH.ping.call('b').completer.completeError(StateError('late'));
      pendH.ping.call('c').completer.complete(_result('c'));
      await tester.pumpAndSettle();
      expect(tester.takeException(), isNull);
      expect(pendH.ping.targets, ['a', 'b', 'c']);
    },
  );
}
