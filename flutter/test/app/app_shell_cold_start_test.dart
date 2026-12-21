import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';

import '../features/browser/browser_test_support.dart';
import '../support/room_doubles.dart';
import 'app_shell_test_support.dart';

class _TrackingSystemVpnService implements SystemVpnService {
  _TrackingSystemVpnService(this.currentState);

  SystemVpnSnapshot currentState;
  final List<List<Map<String, String>>> updateNodesCalls =
      <List<Map<String, String>>>[];
  int stopCalls = 0;

  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() async => currentState;

  @override
  Future<SystemVpnInstallResult> installProfile() async =>
      SystemVpnInstallResult.installed;

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async =>
      currentState;

  @override
  Future<void> stop() async {
    stopCalls += 1;
    currentState = const SystemVpnSnapshot(
      status: SystemVpnStatus.disconnected,
      profileInstalled: true,
    );
  }

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {
    updateNodesCalls.add(nodes);
  }

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async => currentState;

  @override
  Future<void> setRoutePolicy(String policy) async {}

  @override
  Future<void> setRewriteHosts(List<String> origins) async {}

  @override
  Future<String?> configureTunnelDebugLog({required bool enabled}) async =>
      null;

  @override
  Future<void> clearTunnelDebugLog() async {}

  @override
  Stream<SystemVpnSnapshot> get stateStream => _controller.stream;
}

class _ProgrammableRoomClient implements RoomClient {
  Completer<RoomInfo> nextFetch = Completer<RoomInfo>();

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) => nextFetch.future;
}

void main() {

  testWidgets(
    'a cold start renders the cached room while fetchRoom is pending',
    (tester) async {
      final repository = InMemoryRoomRepository(
        paired: true,
        cachedRoom: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'cached-laptop', status: NodeStatus.online)],
        ),
      );
      await repository.createIdentity();
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [RoomNode(name: 'fresh-gpu', status: NodeStatus.online)],
        ),
      )..gate = Completer<void>();
      final controller = RoomController(repository, client);

      await mountAppShell(tester, roomController: controller);

      // Switch to the Room tab to inspect the cached node and inline spinner.
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settleAppShell(tester);

      // The relay round-trip is still pending, yet the room page shows the
      // cached node with the unified AppBar refresh button spinner — not a
      // full-screen takeover or a duplicate inline spinner.
      expect(client.fetchCount, 1);
      expect(controller.status, RoomStatus.connecting);
      expect(find.byType(RoomPage), findsOneWidget);
      expect(find.text('cached-laptop'), findsOneWidget);
      expect(find.text('fresh-gpu'), findsNothing);
      final appBarSpinner = find.descendant(
        of: find.byKey(const ValueKey('room-appbar-refresh')),
        matching: find.byType(CircularProgressIndicator),
      );
      expect(appBarSpinner, findsOneWidget);

      client.gate!.complete();
      await settleAppShell(tester);

      expect(controller.status, RoomStatus.ready);
      expect(find.text('fresh-gpu'), findsOneWidget);
      expect(find.text('cached-laptop'), findsNothing);
      expect(appBarSpinner, findsNothing);
    },
  );

  testWidgets('without a cache the cold start shows the full-screen spinner', (
    tester,
  ) async {
    final repository = InMemoryRoomRepository(paired: true);
    await repository.createIdentity();
    final client = FakeRoomClient()..gate = Completer<void>();
    final controller = RoomController(repository, client);

    await mountAppShell(tester, roomController: controller);

    expect(controller.status, RoomStatus.connecting);
    expect(find.byType(RoomPage), findsNothing);
    expect(find.byType(CircularProgressIndicator), findsOneWidget);

    client.gate!.complete();
    await settleAppShell(tester);
    await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
    await settleAppShell(tester);
    expect(find.byType(RoomPage), findsOneWidget);
  });

  testWidgets(
    'cold start with running System VPN does not push empty nodes while room is loading or errored',
    (tester) async {
      final vpn = _TrackingSystemVpnService(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'tokyo-vps',
          exitStatus: 'direct-wan',
        ),
      );
      addTearDown(vpn.close);

      final browserWorkspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
      );
      addTearDown(browserWorkspace.dispose);
      // Let _hydrateVpnState() complete before mounting AppShell, matching
      // cold-start when the OS VPN tunnel is already running in the background.
      await tester.pump();
      expect(browserWorkspace.isSystemVpnActive, isTrue);
      expect(browserWorkspace.exitNodeName, 'tokyo-vps');

      final repository = InMemoryRoomRepository(paired: true);
      await repository.createIdentity();
      final client = _ProgrammableRoomClient();
      final controller = RoomController(repository, client);
      addTearDown(controller.dispose);

      await mountAppShell(
        tester,
        roomController: controller,
        deps: AppShellDeps(
          controllers: AppShellControllers(browserWorkspace: browserWorkspace),
        ),
      );

      // Room is connecting with room == null: VPN must NOT receive [] and exit
      // selection must remain intact.
      expect(controller.status, RoomStatus.connecting);
      expect(controller.room, isNull);
      expect(vpn.updateNodesCalls, isEmpty);
      expect(browserWorkspace.exitNodeName, 'tokyo-vps');

      // Transient fetch error with room == null: still must NOT push [] or
      // clear exit selection.
      client.nextFetch.completeError(const AppFailure('temporary timeout'));
      await settleAppShell(tester);
      expect(controller.status, RoomStatus.error);
      expect(controller.room, isNull);
      expect(vpn.updateNodesCalls, isEmpty);
      expect(browserWorkspace.exitNodeName, 'tokyo-vps');

      // Room fetch succeeds with tokyo-vps present: nodes ARE propagated and
      // exit selection is preserved.
      client.nextFetch = Completer<RoomInfo>();
      final refreshFuture = controller.refresh();
      client.nextFetch.complete(
        const RoomInfo(
          room: 'r1',
          self: 'ios-client',
          nodes: [
            RoomNode(
              name: 'tokyo-vps',
              status: NodeStatus.online,
              relay: true,
              hostKey: 'ssh-ed25519 AAAA',
            ),
          ],
        ),
      );
      await refreshFuture;
      await settleAppShell(tester);

      expect(controller.status, RoomStatus.ready);
      expect(vpn.updateNodesCalls, isNotEmpty);
      expect(vpn.updateNodesCalls.last, [
        {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
      ]);
      expect(browserWorkspace.exitNodeName, 'tokyo-vps');

      // Live room update removes tokyo-vps: propagated and exit cleared.
      controller.applyWatchedRoom(
        const RoomInfo(
          room: 'r1',
          self: 'ios-client',
          nodes: [
            RoomNode(
              name: 'frankfurt-01',
              status: NodeStatus.online,
              relay: true,
              hostKey: 'ssh-ed25519 BBBB',
            ),
          ],
        ),
      );
      await settleAppShell(tester);

      expect(vpn.updateNodesCalls.last, [
        {'name': 'frankfurt-01', 'host_key': 'ssh-ed25519 BBBB'},
      ]);
      expect(browserWorkspace.exitNodeName, isNull);
      expect(browserWorkspace.exitStatus, BrowserExitStatus.off);
    },
  );

  testWidgets(
    'disconnecting room (needsSetup) clears browser nodes and stops System VPN',
    (tester) async {
      final vpn = _TrackingSystemVpnService(
        const SystemVpnSnapshot(
          status: SystemVpnStatus.connected,
          profileInstalled: true,
          exitNodeName: 'tokyo-vps',
          exitStatus: 'direct-wan',
        ),
      );
      addTearDown(vpn.close);

      final browserWorkspace = BrowserWorkspaceController(
        startProxy: () async => testSocksEndpoint,
        systemVpn: vpn,
      );
      addTearDown(browserWorkspace.dispose);
      await tester.pump();

      final repository = InMemoryRoomRepository(paired: true);
      await repository.createIdentity();
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'r1',
          self: 'ios-client',
          nodes: [
            RoomNode(
              name: 'tokyo-vps',
              status: NodeStatus.online,
              relay: true,
              hostKey: 'ssh-ed25519 AAAA',
            ),
          ],
        ),
      );
      final controller = RoomController(repository, client);
      addTearDown(controller.dispose);

      await mountAppShell(
        tester,
        roomController: controller,
        deps: AppShellDeps(
          controllers: AppShellControllers(browserWorkspace: browserWorkspace),
        ),
      );
      expect(browserWorkspace.nodes, hasLength(1));
      expect(browserWorkspace.exitNodeName, 'tokyo-vps');

      await controller.disconnect();
      await settleAppShell(tester);

      expect(controller.status, RoomStatus.needsSetup);
      expect(browserWorkspace.nodes, isEmpty);
      expect(browserWorkspace.exitNodeName, isNull);
      expect(vpn.stopCalls, 1);
    },
  );
}
