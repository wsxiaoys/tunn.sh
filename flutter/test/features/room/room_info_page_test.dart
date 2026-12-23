import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/network_diagnostics_page.dart';

import '../../support/room_doubles.dart';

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
  Future<RoomController> readyController(List<RoomNode> nodes) async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: RoomInfo(room: 'ab12', self: 'meng', nodes: nodes),
    );
    final controller = RoomController(repository, client);
    await controller.init();
    return controller;
  }

  Widget page(
    RoomController controller, {
    required FakeNetcheckProbe netcheck,
    required FakePingProbe ping,
    String relayHostKey = '',
  }) {
    return MaterialApp(
      home: NetworkDiagnosticsPage(
        roomController: controller,
        palette: AppPalette.catppuccin,
        netcheckProbe: netcheck,
        pingProbe: ping,
        relayHostKey: relayHostKey,
      ),
    );
  }

  Finder nodeCard(String name) => find.byKey(ValueKey('room-info-node-$name'));

  Finder inCard(String name, Finder matching) =>
      find.descendant(of: nodeCard(name), matching: matching);

  /// Taps [name]'s Ping button (the idle card's only trigger) and pumps once.
  Future<void> tapPing(WidgetTester tester, String name) async {
    final button = find.byKey(ValueKey('room-info-ping-$name'));
    await tester.ensureVisible(button);
    await tester.tap(button);
    await tester.pump();
  }

  testWidgets('opening runs the netcheck and starts zero node pings', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online),
      RoomNode(name: 'gpu', status: NodeStatus.offline),
      RoomNode(name: 'nas', status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(
      page(
        controller,
        netcheck: netcheck,
        ping: ping,
        relayHostKey: 'ssh-ed25519 AAAArelay',
      ),
    );
    await tester.pump();

    expect(find.text('Network diagnostics'), findsOneWidget);
    expect(find.text('Diagnose'), findsNothing);
    expect(netcheck.relays, [controller.relayHost.host]);
    // Loading is signalled by the reload slot's spinner, not a caption: there
    // is no "Checking NAT & relay…" text anywhere.
    final card = find.byKey(const ValueKey('room-info-netcheck'));
    expect(
      find.descendant(
        of: card,
        matching: find.byKey(const ValueKey('room-info-netcheck-reload')),
      ),
      findsOneWidget,
    );
    expect(find.textContaining('Checking NAT'), findsNothing);
    // Nothing to warn about or expand yet.
    expect(
      find.byKey(const ValueKey('room-info-netcheck-warning')),
      findsNothing,
    );
    expect(
      find.byKey(const ValueKey('room-info-netcheck-notes-toggle')),
      findsNothing,
    );

    // Every online node gets an idle card with its own Ping trigger; the
    // offline one gets no card. Nothing is pinged.
    expect(ping.calls, isEmpty);
    expect(nodeCard('gpu'), findsNothing);
    for (final n in ['laptop', 'nas']) {
      expect(inCard(n, find.text('Not pinged yet')), findsOneWidget);
      expect(find.byKey(ValueKey('room-info-ping-$n')), findsOneWidget);
    }

    netcheck.calls.single.complete(_netcheck);
    await tester.pumpAndSettle();

    // No global refresh button in the AppBar.
    expect(find.byTooltip('Run again'), findsNothing);
    expect(
      find.descendant(
        of: find.byType(AppBar),
        matching: find.byIcon(Icons.refresh_rounded),
      ),
      findsNothing,
    );

    expect(find.text('cone'), findsOneWidget);
    expect(find.text('18ms · sjc'), findsOneWidget);
    expect(find.text('203.0.113.42:54321'), findsOneWidget);
    // The healthy reading carries a note, so the neutral notes toggle appears
    // (not a warning) — the footer stays closed, and the ↻ glyph is back in
    // the reload slot.
    expect(
      find.byKey(const ValueKey('room-info-netcheck-notes-toggle')),
      findsOneWidget,
    );
    expect(
      find.byKey(const ValueKey('room-info-netcheck-warning')),
      findsNothing,
    );
    expect(find.text('secondary STUN timed out'), findsNothing);
    expect(
      find.descendant(
        of: card,
        matching: find.byIcon(Icons.refresh_rounded),
      ),
      findsOneWidget,
    );
    // Still nothing pinged once the page has settled.
    expect(ping.calls, isEmpty);
  });

  testWidgets('a per-node Ping runs only that node\'s four-route ping', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online),
      RoomNode(name: 'nas', status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(
      page(
        controller,
        netcheck: netcheck,
        ping: ping,
        relayHostKey: 'ssh-ed25519 AAAArelay',
      ),
    );
    await tester.pump();
    netcheck.calls.single.complete(_netcheck);
    await tester.pumpAndSettle();

    await tapPing(tester, 'laptop');

    expect(ping.targets, ['laptop']);
    expect(inCard('laptop', find.text('Pinging…')), findsOneWidget);
    expect(inCard('nas', find.text('Not pinged yet')), findsOneWidget);

    // The call carries the room's relay, identity, and the pinned key.
    final call = ping.calls.single;
    expect(call.relay, controller.relay.endpoint);
    expect(call.user, 'tunn.sh');
    expect(call.keyPem, controller.identity!.privateKeyPem);
    expect(call.hostKey, 'ssh-ed25519 AAAArelay');

    call.completer.complete(_result('laptop'));
    await tester.pumpAndSettle();

    expect(
      inCard('laptop', find.text('direct-lan · 0.6ms avg')),
      findsOneWidget,
    );
    expect(
      inCard('laptop', find.textContaining('fastest: direct-lan')),
      findsOneWidget,
    );
    expect(inCard('nas', find.text('Not pinged yet')), findsOneWidget);
    expect(ping.targets, ['laptop']);
    expect(netcheck.relays, hasLength(1));
  });

  testWidgets('keeps at most three user-started pings in flight', (
    tester,
  ) async {
    final names = ['a', 'b', 'c', 'd', 'e', 'f'];
    final controller = await readyController([
      for (final n in names) RoomNode(name: n, status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    for (final n in names) {
      await tapPing(tester, n);
    }

    // Every card was started; only the first three are dialing.
    expect(ping.targets, ['a', 'b', 'c']);
    expect(ping.inFlight, 3);
    for (final n in ['a', 'b', 'c']) {
      expect(inCard(n, find.text('Pinging…')), findsOneWidget);
    }
    for (final n in ['d', 'e', 'f']) {
      expect(inCard(n, find.text('Queued…')), findsOneWidget);
    }

    // A settled slot is refilled straight away from the queue, in order.
    ping.call('b').completer.complete(_result('b'));
    await tester.pump();
    expect(ping.targets, ['a', 'b', 'c', 'd']);
    expect(ping.inFlight, 3);

    // A failure frees its slot too.
    ping.call('a').completer.completeError(StateError('boom'));
    await tester.pump();
    expect(ping.targets, ['a', 'b', 'c', 'd', 'e']);

    ping.call('c').completer.complete(_result('c'));
    ping.call('d').completer.complete(_result('d'));
    await tester.pump();
    expect(ping.targets, names);

    ping.call('e').completer.complete(_result('e'));
    ping.call('f').completer.complete(_result('f'));
    netcheck.calls.single.complete(_netcheck);
    await tester.pumpAndSettle();

    expect(ping.maxInFlight, 3);
    expect(ping.inFlight, 0);
  });

  testWidgets(
    'updates each card as soon as its own ping settles, in any order',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(name: 'alpha', status: NodeStatus.online),
        RoomNode(name: 'beta', status: NodeStatus.online),
        RoomNode(name: 'gamma', status: NodeStatus.online),
      ]);
      final netcheck = FakeNetcheckProbe.manual();
      final ping = FakePingProbe.manual();

      await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
      await tester.pump();
      for (final n in ['alpha', 'beta', 'gamma']) {
        await tapPing(tester, n);
      }

      // The last-started node answers first: only its card changes.
      ping.call('gamma').completer.complete(_result('gamma', lanMs: 2));
      await tester.pump();
      expect(
        inCard('gamma', find.text('direct-lan · 2.2ms avg')),
        findsOneWidget,
      );
      expect(inCard('alpha', find.text('Pinging…')), findsOneWidget);
      expect(inCard('beta', find.text('Pinging…')), findsOneWidget);

      ping.call('alpha').completer.completeError(StateError('relay closed'));
      await tester.pump();
      expect(
        inCard('alpha', find.textContaining('Ping failed: Bad state: relay')),
        findsOneWidget,
      );
      expect(inCard('beta', find.text('Pinging…')), findsOneWidget);

      ping
          .call('beta')
          .completer
          .complete(
            const PingResult(
              target: 'beta',
              routes: [
                PingRouteResult(
                  route: 'direct-lan',
                  status: 'skipped',
                  detail: 'unsupported (old node)',
                ),
                PingRouteResult(
                  route: 'relay',
                  status: 'skipped',
                  detail: 'unsupported (old node)',
                ),
              ],
              verdict: 'no route: unsupported (old node)',
            ),
          );
      netcheck.calls.single.complete(_netcheck);
      await tester.pumpAndSettle();
      expect(
        inCard('beta', find.text('unsupported (old node)')),
        findsOneWidget,
      );
      expect(
        inCard('gamma', find.text('direct-lan · 2.2ms avg')),
        findsOneWidget,
      );
    },
  );

  testWidgets('tapping a result expands the four-route breakdown', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    netcheck.calls.single.complete(_netcheck);
    await tester.pumpAndSettle();

    // An idle card has nothing to expand.
    await tester.tap(find.text('laptop'));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('room-info-route-relay')), findsNothing);
    expect(ping.calls, isEmpty);

    await tapPing(tester, 'laptop');
    ping.call('laptop').completer.complete(_result('laptop'));
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('room-info-route-relay')), findsNothing);

    await tester.tap(find.text('laptop'));
    await tester.pumpAndSettle();

    for (final route in pingRoutes) {
      expect(find.byKey(ValueKey('room-info-route-$route')), findsOneWidget);
    }
    Finder route(String name, Finder matching) => find.descendant(
      of: find.byKey(ValueKey('room-info-route-$name')),
      matching: matching,
    );
    expect(route('direct-lan', find.text('ok')), findsOneWidget);
    expect(route('direct-lan', find.text('10.0.0.5:53412')), findsOneWidget);
    expect(
      route('direct-lan', find.text('rtt 0.4 / 0.6 / 1.1 ms')),
      findsOneWidget,
    );
    expect(route('direct-lan', find.text('loss 0/5')), findsOneWidget);
    expect(route('direct-lan', find.text('connect 3.2ms')), findsOneWidget);
    expect(route('direct-wan', find.text('skipped')), findsOneWidget);
    expect(
      route('direct-wan', find.text('node symmetric NAT')),
      findsOneWidget,
    );
    expect(route('peer-relay', find.text('failed')), findsOneWidget);
    expect(route('peer-relay', find.text('connect 120ms')), findsOneWidget);
    expect(route('relay', find.text('loss 1/5')), findsOneWidget);
    expect(route('relay', find.text('connect 210ms')), findsOneWidget);
    expect(find.text('you cone · node symmetric'), findsOneWidget);

    await tester.tap(find.text('laptop'));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('room-info-route-relay')), findsNothing);
  });

  testWidgets('retrying one node re-pings only that node', (tester) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online),
      RoomNode(name: 'nas', status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    await tapPing(tester, 'laptop');
    await tapPing(tester, 'nas');
    netcheck.calls.single.complete(_netcheck);
    ping.call('laptop').completer.completeError(StateError('timeout'));
    ping.call('nas').completer.complete(_result('nas'));
    await tester.pumpAndSettle();

    expect(
      inCard('laptop', find.textContaining('Ping failed')),
      findsOneWidget,
    );
    expect(inCard('laptop', find.text('Retry')), findsNothing);
    expect(find.byKey(const ValueKey('room-info-ping-laptop')), findsOneWidget);

    await tapPing(tester, 'laptop');

    expect(ping.targets, ['laptop', 'nas', 'laptop']);
    expect(inCard('laptop', find.text('Pinging…')), findsOneWidget);
    // The other card keeps its result and is not re-pinged.
    expect(inCard('nas', find.text('direct-lan · 0.6ms avg')), findsOneWidget);
    expect(netcheck.relays, hasLength(1));

    ping.call('laptop').completer.complete(_result('laptop', lanMs: 0.9));
    await tester.pumpAndSettle();
    expect(
      inCard('laptop', find.text('direct-lan · 1.1ms avg')),
      findsOneWidget,
    );

    // The per-card refresh icon re-pings a settled node too.
    await tester.tap(find.byTooltip('Ping nas again'));
    await tester.pump();
    expect(ping.targets, ['laptop', 'nas', 'laptop', 'nas']);
    ping.call('nas').completer.complete(_result('nas'));
    await tester.pumpAndSettle();
  });

  testWidgets('netcheck reload is disabled while a probe is already in flight', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();

    // While the initial probe is still running, tapping reload is a no-op and
    // does not launch a second overlapping netcheck isolate.
    await tester.tap(find.byKey(const ValueKey('room-info-netcheck-reload')));
    await tester.pump();
    expect(netcheck.relays, hasLength(1));

    netcheck.calls[0].complete(_netcheck);
    await tester.pumpAndSettle();
    expect(find.text('cone'), findsOneWidget);

    // Once idle again, tapping reload starts a fresh check.
    await tester.tap(find.byKey(const ValueKey('room-info-netcheck-reload')));
    await tester.pump();
    expect(netcheck.relays, hasLength(2));
    netcheck.calls[1].complete(_netcheck);
    await tester.pumpAndSettle();
    expect(find.text('cone'), findsOneWidget);
  });

  testWidgets('a failed netcheck warns, expands its error, and can be retried', (
    tester,
  ) async {
    final controller = await readyController(const []);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();
    final card = find.byKey(const ValueKey('room-info-netcheck'));
    final warning = find.byKey(const ValueKey('room-info-netcheck-warning'));
    final notesToggle = find.byKey(
      const ValueKey('room-info-netcheck-notes-toggle'),
    );
    final reload = find.byKey(const ValueKey('room-info-netcheck-reload'));

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    final loading = tester.getSize(card);

    // Nothing to warn about while the check runs.
    expect(warning, findsNothing);
    expect(notesToggle, findsNothing);

    netcheck.calls.single.completeError(StateError('no route to relay'));
    await tester.pumpAndSettle();

    // The failure shows only as a warning until the footer is opened, and the
    // collapsed card is the same height as the loading one.
    expect(warning, findsOneWidget);
    expect(notesToggle, findsNothing);
    expect(find.textContaining('Network check failed'), findsNothing);
    expect(tester.getSize(card), loading);

    await tester.tap(warning);
    await tester.pumpAndSettle();
    expect(
      find.textContaining('Network check failed: Bad state: no route'),
      findsOneWidget,
    );

    // The always-present reload control is the retry.
    await tester.tap(reload);
    await tester.pump();
    expect(netcheck.relays, hasLength(2));
    netcheck.calls[1].complete(_netcheck);
    await tester.pumpAndSettle();
    // The error clears; the healthy reading's note switches the control to the
    // neutral toggle, and the failure line is gone.
    expect(warning, findsNothing);
    expect(notesToggle, findsOneWidget);
    expect(find.textContaining('Network check failed'), findsNothing);
    expect(find.text('cone'), findsOneWidget);
    expect(find.text('secondary STUN timed out'), findsOneWidget);

    // Collapsing the footer returns the card to the settled three rows.
    await tester.tap(notesToggle);
    await tester.pumpAndSettle();
    expect(find.text('secondary STUN timed out'), findsNothing);
    expect(tester.getSize(card), loading);
  });

  testWidgets('the netcheck card keeps one height from checking to the '
      'reading', (tester) async {
    final controller = await readyController(const []);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();
    final card = find.byKey(const ValueKey('room-info-netcheck'));

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    final loading = tester.getSize(card);

    netcheck.calls.single.complete(_netcheck);
    await tester.pumpAndSettle();
    expect(tester.getSize(card), loading);

    // Re-running holds the height, and so does a settled reading whose notes
    // stay behind the notes toggle until it is tapped.
    await tester.tap(find.byKey(const ValueKey('room-info-netcheck-reload')));
    await tester.pump();
    expect(tester.getSize(card), loading);
    netcheck.calls.last.complete(
      const NetcheckResult(
        nat: 'symmetric',
        external: '203.0.113.42:54321',
        relayRtt: Duration(milliseconds: 18),
        relayRegion: 'sjc',
        notes: ['secondary STUN timed out', 'udp hole punch blocked'],
      ),
    );
    await tester.pumpAndSettle();
    expect(tester.getSize(card), loading);
  });

  testWidgets('the netcheck card draws its three rows at one height and one '
      'spacing', (tester) async {
    final controller = await readyController(const []);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();
    final nat = find.byKey(const ValueKey('room-info-netcheck-row-nat'));
    final relay = find.byKey(const ValueKey('room-info-netcheck-row-relay'));
    final external = find.byKey(
      const ValueKey('room-info-netcheck-row-external'),
    );

    void expectUniformRows() {
      final natSize = tester.getSize(nat);
      final relaySize = tester.getSize(relay);
      final externalSize = tester.getSize(external);

      // The trailing action slot no longer stretches the NAT row past the two
      // rows that carry no actions.
      expect(natSize.height, relaySize.height);
      expect(relaySize.height, externalSize.height);

      // The gaps between the rows read evenly, rather than the uneven split the
      // taller NAT row produced.
      final natTop = tester.getTopLeft(nat).dy;
      final relayTop = tester.getTopLeft(relay).dy;
      final externalTop = tester.getTopLeft(external).dy;
      final firstGap = relayTop - (natTop + natSize.height);
      final secondGap = externalTop - (relayTop + relaySize.height);
      expect(firstGap, closeTo(secondGap, 0.01));
    }

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    // Loading state: reload spinner only.
    expectUniformRows();

    // Neutral notes toggle + reload slot.
    netcheck.calls.single.complete(_netcheck);
    await tester.pumpAndSettle();
    expectUniformRows();

    // Warning toggle + reload slot.
    await tester.tap(find.byKey(const ValueKey('room-info-netcheck-reload')));
    await tester.pump();
    netcheck.calls.last.complete(
      const NetcheckResult(
        nat: 'unknown',
        external: '203.0.113.42:54321',
        relayRtt: Duration(milliseconds: 18),
        relayRegion: 'sjc',
        notes: ['stun leg stun.cloudflare.com:3478 → no answer'],
      ),
    );
    await tester.pumpAndSettle();
    expectUniformRows();
  });

  testWidgets(
    'the netcheck card uses a neutral notes toggle for healthy readings '
    'with per-leg STUN notes',
    (tester) async {
      final controller = await readyController(const []);
      final netcheck = FakeNetcheckProbe.manual();
      final ping = FakePingProbe.manual();
      final card = find.byKey(const ValueKey('room-info-netcheck'));
      final reload = find.byKey(const ValueKey('room-info-netcheck-reload'));
      final warning = find.byKey(const ValueKey('room-info-netcheck-warning'));
      final notesToggle = find.byKey(
        const ValueKey('room-info-netcheck-notes-toggle'),
      );
      final footer = find.byKey(const ValueKey('room-info-netcheck-notes'));
      Finder within(Finder matching) =>
          find.descendant(of: card, matching: matching);

      await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
      await tester.pump();

      // Loading: the reload control is present, its slot holds the spinner in
      // place of the ↻ glyph, and neither toggle is shown.
      expect(reload, findsOneWidget);
      expect(within(find.byIcon(Icons.refresh_rounded)), findsNothing);
      expect(warning, findsNothing);
      expect(notesToggle, findsNothing);
      expect(footer, findsNothing);

      // A clean reading with no notes: neither toggle shows, and the card is
      // exactly the three labelled rows.
      netcheck.calls.single.complete(
        const NetcheckResult(
          nat: 'cone',
          external: '203.0.113.42:54321',
          relayRtt: Duration(milliseconds: 18),
          relayRegion: 'sjc',
        ),
      );
      await tester.pumpAndSettle();
      expect(reload, findsOneWidget);
      expect(within(find.byIcon(Icons.refresh_rounded)), findsOneWidget);
      expect(warning, findsNothing);
      expect(notesToggle, findsNothing);
      expect(footer, findsNothing);
      for (final label in ['NAT', 'Relay', 'External']) {
        expect(within(find.text(label)), findsOneWidget);
      }
      expect(within(find.text('Retry')), findsNothing);

      // A healthy cone reading carrying per-leg STUN notes renders the neutral
      // toggle (not a warning) and still expands one line per note.
      const legNotes = [
        'stun leg tunn.sh:3478 → mapped 203.0.113.7:41000',
        'stun leg stun.chat.bilibili.com:3478 → mapped 203.0.113.7:41000',
        'stun leg stun.cloudflare.com:3478 → mapped 203.0.113.7:41000',
      ];
      await tester.tap(reload);
      await tester.pump();
      expect(netcheck.relays, hasLength(2));
      netcheck.calls.last.complete(
        const NetcheckResult(
          nat: 'cone',
          external: '203.0.113.7:41000',
          relayRtt: Duration(milliseconds: 18),
          relayRegion: 'sjc',
          notes: legNotes,
        ),
      );
      await tester.pumpAndSettle();
      expect(notesToggle, findsOneWidget);
      expect(warning, findsNothing);
      expect(within(find.byIcon(Icons.expand_more)), findsOneWidget);
      expect(footer, findsNothing);

      await tester.tap(notesToggle);
      await tester.pumpAndSettle();
      expect(footer, findsOneWidget);
      expect(within(find.byIcon(Icons.expand_less)), findsOneWidget);
      for (final note in legNotes) {
        expect(within(find.text(note)), findsOneWidget);
      }

      await tester.tap(notesToggle);
      await tester.pumpAndSettle();
      expect(footer, findsNothing);
      expect(within(find.byIcon(Icons.expand_more)), findsOneWidget);
      expect(within(find.text(legNotes.first)), findsNothing);

      // A symmetric reading with notes is a routing caveat, not a warning.
      await tester.tap(reload);
      await tester.pump();
      netcheck.calls.last.complete(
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
    },
  );

  testWidgets(
    'the netcheck card warns on unknown or blocked NAT classes and check '
    'failures',
    (tester) async {
      final controller = await readyController(const []);
      final netcheck = FakeNetcheckProbe.manual();
      final ping = FakePingProbe.manual();
      final card = find.byKey(const ValueKey('room-info-netcheck'));
      final reload = find.byKey(const ValueKey('room-info-netcheck-reload'));
      final warning = find.byKey(const ValueKey('room-info-netcheck-warning'));
      final notesToggle = find.byKey(
        const ValueKey('room-info-netcheck-notes-toggle'),
      );
      final footer = find.byKey(const ValueKey('room-info-netcheck-notes'));
      Finder within(Finder matching) =>
          find.descendant(of: card, matching: matching);

      await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
      await tester.pump();

      // Reporter's case: unknown NAT with silent-leg notes renders the warning
      // triangle and expands the per-leg notes.
      const silentLegNotes = [
        'stun leg tunn.sh:3478 → mapped 203.0.113.7:41000',
        'stun leg stun.chat.bilibili.com:3478 → no answer',
        'stun leg stun.cloudflare.com:3478 → no answer',
      ];
      netcheck.calls.single.complete(
        const NetcheckResult(
          nat: 'unknown',
          external: '203.0.113.7:41000',
          relayRtt: Duration(milliseconds: 26),
          relayRegion: 'sjc',
          notes: silentLegNotes,
        ),
      );
      await tester.pumpAndSettle();
      expect(warning, findsOneWidget);
      expect(notesToggle, findsNothing);
      expect(footer, findsNothing);

      await tester.tap(warning);
      await tester.pumpAndSettle();
      expect(footer, findsOneWidget);
      for (final note in silentLegNotes) {
        expect(within(find.text(note)), findsOneWidget);
      }

      await tester.tap(warning);
      await tester.pumpAndSettle();
      expect(footer, findsNothing);

      // Other problem NAT classes (including empty -> unknown) also warn.
      for (final nat in ['udp-blocked', 'stun-timeout', '']) {
        await tester.tap(reload);
        await tester.pump();
        netcheck.calls.last.complete(
          NetcheckResult(
            nat: nat,
            external: '',
            relayRtt: const Duration(milliseconds: 26),
            relayRegion: 'sjc',
            notes: const ['stun leg tunn.sh:3478 → no answer'],
          ),
        );
        await tester.pumpAndSettle();
        expect(warning, findsOneWidget, reason: 'nat="$nat" should warn');
        expect(notesToggle, findsNothing, reason: 'nat="$nat" should not show neutral toggle');
      }

      // A failed check warns even with no new result.
      await tester.tap(reload);
      await tester.pump();
      netcheck.calls.last.completeError(StateError('relay unreachable'));
      await tester.pumpAndSettle();
      expect(warning, findsOneWidget);
      expect(notesToggle, findsNothing);
    },
  );

  testWidgets('a room with no online nodes shows an empty state', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'gpu', status: NodeStatus.offline),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    netcheck.calls.single.complete(_netcheck);
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(ping.calls, isEmpty);
    expect(
      find.byKey(const ValueKey('room-info-no-online-nodes')),
      findsOneWidget,
    );
    expect(find.textContaining('No online nodes'), findsOneWidget);

    // A reload with still no online nodes stays calm.
    await tester.tap(find.byKey(const ValueKey('room-info-netcheck-reload')));
    await tester.pump();
    netcheck.calls[1].complete(_netcheck);
    await tester.pumpAndSettle();
    expect(ping.calls, isEmpty);
  });

  testWidgets('leaving the page with probes pending is safe', (tester) async {
    final names = ['a', 'b', 'c', 'd', 'e'];
    final controller = await readyController([
      for (final n in names) RoomNode(name: n, status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    for (final n in names) {
      await tapPing(tester, n);
    }
    expect(ping.targets, ['a', 'b', 'c']);

    // Navigate away (the page is disposed) while everything is in flight.
    await tester.pumpWidget(const MaterialApp(home: SizedBox()));

    netcheck.calls.single.complete(_netcheck);
    ping.call('a').completer.complete(_result('a'));
    ping.call('b').completer.completeError(StateError('late'));
    ping.call('c').completer.complete(_result('c'));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    // The queued nodes never start once the page is gone.
    expect(ping.targets, ['a', 'b', 'c']);
  });

  testWidgets('fits a 375pt-wide phone with a long node name expanded', (
    tester,
  ) async {
    tester.view.physicalSize = const Size(375 * 3, 812 * 3);
    tester.view.devicePixelRatio = 3.0;
    tester.view.padding = const FakeViewPadding(top: 47 * 3, bottom: 34 * 3);
    addTearDown(tester.view.reset);

    const longName = 'a-very-long-node-name-that-would-overflow-a-narrow-row';
    final controller = await readyController(const [
      RoomNode(name: longName, status: NodeStatus.online),
      RoomNode(name: 'nas', status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    // The idle cards (long name + Ping button) fit too.
    expect(tester.takeException(), isNull);

    await tapPing(tester, longName);
    await tapPing(tester, 'nas');
    expect(tester.takeException(), isNull);

    netcheck.calls.single.complete(
      const NetcheckResult(
        nat: 'symmetric',
        external: '[2001:db8:85a3:0000:0000:8a2e:0370:7334]:54321',
        relayRtt: Duration(milliseconds: 180),
        relayRegion: 'sin',
        notes: [
          'a long note explaining that the secondary STUN server did not '
              'answer within the deadline so the NAT class is a best guess',
        ],
      ),
    );
    ping.call(longName).completer.complete(_result(longName));
    ping
        .call('nas')
        .completer
        .completeError(StateError('a very long failure message ' * 6));
    await tester.pumpAndSettle();

    await tester.tap(find.text(longName));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.byKey(const ValueKey('room-info-route-relay')), findsOneWidget);

    // The 32pt reload control is still hit-testable on a narrow phone.
    final reload = find.byKey(const ValueKey('room-info-netcheck-reload'));
    await tester.ensureVisible(reload);
    await tester.tap(reload);
    await tester.pump();
    expect(netcheck.relays, hasLength(2));
  });

  testWidgets('displays amp label for amp peer-relay ping routes', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'gpu', status: NodeStatus.online),
    ]);
    final netcheck = FakeNetcheckProbe.manual();
    final ping = FakePingProbe.manual();

    await tester.pumpWidget(page(controller, netcheck: netcheck, ping: ping));
    await tester.pump();
    await tapPing(tester, 'gpu');
    netcheck.calls.single.complete(_netcheck);
    ping.call('gpu').completer.complete(
      const PingResult(
        target: 'gpu',
        routes: [
          PingRouteResult(
            route: 'direct-lan',
            status: PingRouteStatus.skipped,
            detail: 'no host candidates',
          ),
          PingRouteResult(
            route: 'direct-wan',
            status: PingRouteStatus.skipped,
            detail: 'node symmetric NAT',
          ),
          PingRouteResult(
            route: 'peer-relay',
            amp: true,
            status: PingRouteStatus.ok,
            detail: 'via amp-fra-1',
            count: 5,
            minMs: 12.0,
            avgMs: 14.0,
            p95Ms: 18.0,
          ),
          PingRouteResult(
            route: 'relay',
            status: PingRouteStatus.ok,
            detail: 'relay',
            count: 5,
            minMs: 48.0,
            avgMs: 50.0,
            p95Ms: 55.0,
          ),
        ],
        verdict: 'fastest: amp (12.0ms vs relay 48.0ms, 4.0x faster)',
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('amp · 14.0ms avg'), findsOneWidget);

    await tester.tap(find.text('gpu'));
    await tester.pumpAndSettle();

    final peerRow = find.byKey(const ValueKey('room-info-route-peer-relay'));
    expect(peerRow, findsOneWidget);
    expect(
      find.descendant(of: peerRow, matching: find.text('amp')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: peerRow, matching: find.text('peer-relay')),
      findsNothing,
    );
  });
}
