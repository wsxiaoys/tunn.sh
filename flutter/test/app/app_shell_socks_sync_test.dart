import 'dart:async';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/main.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

/// A [FakeSocksBackend] that assigns a fresh loopback port on every [start],
/// so tests can assert that a proxy restart stopped the dead endpoint and
/// pushed the new one instead of reusing the old address.
class _SequentialSocksBackend extends FakeSocksBackend {
  _SequentialSocksBackend({this.basePort = 54320});

  final int basePort;

  @override
  String start({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) {
    super.start(
      relay: relay,
      user: user,
      keyPem: keyPem,
      relayHostKey: relayHostKey,
      nodesJson: nodesJson,
    );
    return '{"addr":"127.0.0.1:${basePort + starts.length}"}';
  }
}

void main() {
  Future<void> openBrowser(
    WidgetTester tester, {
    String address = 'laptop:3000',
  }) async {
    if (find.byKey(const ValueKey('room-section-web')).evaluate().isEmpty) {
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settleAppShell(tester);
    }
    await tester.tap(find.byKey(const ValueKey('room-section-web')));
    await settleAppShell(tester);
    await tester.enterText(
      find.byKey(const ValueKey('room-web-address-input')),
      address,
    );
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await settleAppShell(tester);
  }

  testWidgets(
    'TunnApp restarts running proxy on clearRelayHostKey (with same-key TOFU) and setRelay without stale relayHostKey override',
    (tester) async {
      const pinnedKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPINNED1';
      final backend = _SequentialSocksBackend(basePort: 55000);
      final proxy = TunnSocksProxy(backend);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          relayHostKey: pinnedKey,
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 LAPTOP',
            ),
          ],
        ),
      );
      final roomController = RoomController(
        InMemoryRoomRepository(
          paired: true,
          relay: const RelayConfig(
            host: 'relay-a.example',
            hostKey: pinnedKey,
          ),
        ),
        client,
      );
      addTearDown(roomController.dispose);
      final terminalRepo = FakeTerminalRepository.noNetwork();
      final workspaceController = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspaceController.dispose);
      final themeController = ThemeController(InMemoryThemePreferences());
      addTearDown(themeController.dispose);
      final deps = AppDependencies.create(
        themeController: themeController,
        roomController: roomController,
        terminalRepository: terminalRepo,
        workspaceController: workspaceController,
        sftpRepository: NoNetworkSftpRepository(),
        browserStorage: BrowserStorageRepository(MemoryKvStore()),
        socksProxy: proxy,
      );
      addTearDown(deps.dispose);

      await tester.pumpWidget(TunnApp(deps: deps));
      await settleAppShell(tester);

      // Open Browser so the SOCKS5 proxy starts against the pinned relay.
      await openBrowser(tester);
      expect(find.byType(BrowserPage), findsOneWidget);
      expect(backend.starts, hasLength(1));
      expect(backend.starts.single['relay'], 'relay-a.example');
      expect(backend.starts.single['relayHostKey'], pinnedKey);
      const initialAddr = '127.0.0.1:55001';
      expect(proxy.endpoint?.addr, initialAddr);
      final browserPage = tester.widget<BrowserPage>(find.byType(BrowserPage));
      expect(browserPage.workspace.endpoint?.addr, initialAddr);

      // Reset relay host key: RoomController sets hostKey="" and notifies
      // synchronously BEFORE fetchRoom re-pins the same pinnedKey via TOFU.
      // Because TunnApp does not pass a stale relayHostKey override into
      // AppDependencies, ExitNetworkCoordinator immediately sees "" (restarts
      // to 55002), and then restarts again to 55003 when TOFU re-pins pinnedKey.
      await roomController.clearRelayHostKey();
      await settleAppShell(tester, frames: 5);

      expect(backend.stoppedAddrs, contains(initialAddr));
      expect(backend.starts.length, greaterThanOrEqualTo(2));
      expect(
        backend.starts.any((call) => call['relayHostKey'] == ''),
        isTrue,
        reason: 'clearRelayHostKey must synchronously restart with empty pin',
      );
      expect(backend.starts.last['relay'], 'relay-a.example');
      expect(backend.starts.last['relayHostKey'], pinnedKey);
      final addrAfterReset = proxy.endpoint!.addr;
      expect(addrAfterReset, isNot(initialAddr));
      expect(browserPage.workspace.endpoint?.addr, addrAfterReset);

      // Switching relay must restart against the new relay with empty pin
      // (never paired with the old relay's stale pinnedKey).
      final startsBeforeSetRelay = backend.starts.length;
      await roomController.setRelay(
        const RelayConfig(host: 'relay-b.example', port: 2222),
      );
      await settleAppShell(tester, frames: 5);

      expect(backend.stoppedAddrs, contains(addrAfterReset));
      expect(backend.starts.length, startsBeforeSetRelay + 1);
      expect(backend.starts.last['relay'], 'relay-b.example:2222');
      expect(backend.starts.last['relayHostKey'], '');
      final addrAfterSetRelay = proxy.endpoint!.addr;
      expect(addrAfterSetRelay, isNot(addrAfterReset));
      expect(browserPage.workspace.endpoint?.addr, addrAfterSetRelay);
    },
  );

  testWidgets(
    'AppShell.didUpdateWidget syncs network config after update when deps.relayHostKey or deps.socksProxy changes',
    (tester) async {
      final backend1 = _SequentialSocksBackend(basePort: 56000);
      final proxy1 = TunnSocksProxy(backend1);
      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'meng',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 LAPTOP',
            ),
          ],
        ),
      );
      final roomController = await readyRoomController(client: client);
      addTearDown(roomController.dispose);
      final terminalRepo = FakeTerminalRepository.noNetwork();
      final workspaceController = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspaceController.dispose);
      final themeController = ThemeController(InMemoryThemePreferences());
      addTearDown(themeController.dispose);
      final browserStorage = BrowserStorageRepository(MemoryKvStore());
      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy1,
        relayHostKey: 'ssh-ed25519 KEY-A',
        storage: browserStorage,
      );
      addTearDown(browserWorkspace.dispose);

      final relayHostKeyOverride = ValueNotifier<String>('ssh-ed25519 KEY-A');
      final proxyOverride = ValueNotifier<TunnSocksProxy>(proxy1);
      addTearDown(() {
        relayHostKeyOverride.dispose();
        proxyOverride.dispose();
      });

      await tester.pumpWidget(
        ListenableBuilder(
          listenable: Listenable.merge([relayHostKeyOverride, proxyOverride]),
          builder: (context, _) {
            return buildAppShell(
              roomController: roomController,
              terminalRepository: terminalRepo,
              workspaceController: workspaceController,
              themeController: themeController,
              sftpRepository: NoNetworkSftpRepository(),
              browserStorage: browserStorage,
              browserWorkspace: browserWorkspace,
              socksProxy: proxyOverride.value,
              relayHostKey: relayHostKeyOverride.value,
            );
          },
        ),
      );
      await settleAppShell(tester);

      await openBrowser(tester);
      expect(find.byType(BrowserPage), findsOneWidget);
      expect(backend1.starts, hasLength(1));
      expect(backend1.starts.single['relayHostKey'], 'ssh-ed25519 KEY-A');
      expect(proxy1.endpoint?.addr, '127.0.0.1:56001');
      final browserPage = tester.widget<BrowserPage>(find.byType(BrowserPage));
      expect(browserPage.workspace.endpoint?.addr, '127.0.0.1:56001');

      // Updating deps.relayHostKey alone (no RoomController notification) must
      // call syncRoom() AFTER updateNetworkConfig(...) and restart the proxy.
      relayHostKeyOverride.value = 'ssh-ed25519 KEY-B';
      await settleAppShell(tester, frames: 5);

      expect(backend1.stoppedAddrs, ['127.0.0.1:56001']);
      expect(backend1.starts, hasLength(2));
      expect(backend1.starts.last['relayHostKey'], 'ssh-ed25519 KEY-B');
      expect(proxy1.endpoint?.addr, '127.0.0.1:56002');
      expect(browserPage.workspace.endpoint?.addr, '127.0.0.1:56002');

      // Swapping deps.socksProxy to an already-running replacement proxy must
      // also call syncRoom() AFTER updateNetworkConfig(...) so the replacement
      // restarts against the current room target.
      final backend2 = _SequentialSocksBackend(basePort: 57000);
      final proxy2 = TunnSocksProxy(backend2)
        ..start(relay: 'stale.example', user: 'tunn.sh', keyPem: 'OLD');
      expect(proxy2.endpoint?.addr, '127.0.0.1:57001');

      proxyOverride.value = proxy2;
      await settleAppShell(tester, frames: 5);

      expect(backend2.stoppedAddrs, ['127.0.0.1:57001']);
      expect(backend2.starts, hasLength(2));
      expect(backend2.starts.last['relay'], 'tunn.sh');
      expect(backend2.starts.last['relayHostKey'], 'ssh-ed25519 KEY-B');
      expect(proxy2.endpoint?.addr, '127.0.0.1:57002');
      expect(browserPage.workspace.endpoint?.addr, '127.0.0.1:57002');
    },
  );

  testWidgets(
    'room updates while BrowserPage is mounted fire systemVpn.updateNodes and socks updateNodes exactly once',
    (tester) async {
      final backend = _SequentialSocksBackend(basePort: 58000);
      final proxy = TunnSocksProxy(backend);
      final vpn = _RecordingSystemVpnService();
      addTearDown(vpn.close);

      final client = FakeRoomClient(
        info: const RoomInfo(
          room: 'ab12',
          self: 'phone-1',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              relay: true,
              hostKey: 'ssh-ed25519 LAPTOP-1',
            ),
          ],
        ),
      );
      final roomController = await readyRoomController(client: client);
      addTearDown(roomController.dispose);

      await mountAppShell(
        tester,
        roomController: roomController,
        socksProxy: proxy,
        systemVpn: vpn,
      );

      // Open BrowserPage while System VPN is active.
      await openBrowser(tester);
      expect(find.byType(BrowserPage), findsOneWidget);

      vpn.updateNodesCalls.clear();
      backend.updatedNodes.clear();

      // Emit a single room update with an updated node list.
      roomController.applyWatchedRoom(
        const RoomInfo(
          room: 'ab12',
          self: 'phone-1',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              relay: true,
              hostKey: 'ssh-ed25519 LAPTOP-1',
            ),
            RoomNode(
              name: 'gpu-box',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 GPU-1',
            ),
          ],
        ),
      );
      await settleAppShell(tester, frames: 5);

      expect(
        vpn.updateNodesCalls,
        hasLength(1),
        reason: 'BrowserPage must not duplicate systemVpn.updateNodes IPC',
      );
      expect(vpn.updateNodesCalls.single, [
        {'name': 'laptop', 'host_key': 'ssh-ed25519 LAPTOP-1'},
        {'name': 'gpu-box', 'host_key': 'ssh-ed25519 GPU-1'},
      ]);
      expect(
        backend.updatedNodes,
        hasLength(1),
        reason: 'BrowserPage must not duplicate SOCKS updateNodes calls',
      );
    },
  );
}

class _RecordingSystemVpnService implements SystemVpnService {
  final StreamController<SystemVpnSnapshot> _controller =
      StreamController<SystemVpnSnapshot>.broadcast();
  final List<List<Map<String, String>>> updateNodesCalls = [];

  Future<void> close() => _controller.close();

  @override
  Future<SystemVpnSnapshot> getState() async => const SystemVpnSnapshot(
    status: SystemVpnStatus.connected,
    profileInstalled: true,
    exitNodeName: 'laptop',
    exitStatus: 'direct-wan',
  );

  @override
  Future<SystemVpnInstallResult> installProfile() async =>
      SystemVpnInstallResult.installed;

  @override
  Future<SystemVpnSnapshot> start(SystemVpnStartConfig config) async =>
      getState();

  @override
  Future<void> stop() async {}

  @override
  Future<void> updateNodes(List<Map<String, String>> nodes) async {
    updateNodesCalls.add(nodes);
  }

  @override
  Future<SystemVpnSnapshot> setExit(String nodeName) async => getState();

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
