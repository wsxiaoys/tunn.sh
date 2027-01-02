import 'dart:async';
import 'dart:convert';
import 'dart:isolate';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/main.dart';

import '../features/browser/browser_test_support.dart';
import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/terminal_doubles.dart';
import '../support/vpn_doubles.dart';
import 'app_shell_test_support.dart';

class _ProgrammableRoomClient implements RoomClient {
  Completer<RoomInfo> nextFetch = Completer<RoomInfo>();

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) => nextFetch.future;
}

class _HangingRoomRepository extends InMemoryRoomRepository {
  @override
  Future<RelayConfig> loadRelay() => Completer<RelayConfig>().future;
}

class _SequentialSocksBackend extends FakeSocksBackend {
  _SequentialSocksBackend({this.basePort = 54320});

  final int basePort;

  @override
  String start({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) {
    super.start(
      relay: relay,
      keyPem: keyPem,
      relayHostKey: relayHostKey,
      nodesJson: nodesJson,
    );
    return '{"addr":"127.0.0.1:${basePort + starts.length}"}';
  }
}

String _sealedWatchLine({
  required String roomId,
  required String self,
  required String nodeName,
  required RoomIdentity recipient,
  required List<Map<String, Object?>> agents,
}) {
  return jsonEncode({
    'room': roomId,
    'self': self,
    'nodes': [
      {
        'name': nodeName,
        'status': 'online',
        'host_key': 'ssh-ed25519 AAAA',
        'presence': {
          'agents': fakePresenceBlobJson(
            roomId: roomId,
            agents: agents,
            keyFingerprint: recipient.fingerprintSha256,
          ),
        },
      },
    ],
  });
}

void main() {
  Future<void> openBrowser(
    WidgetTester tester, {
    String address = 'laptop:3000',
  }) async {
    await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
    await settleAppShell(tester);
    await tester.enterText(
      find.byKey(const ValueKey('room-web-address-input')),
      address,
    );
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await settleAppShell(tester);
  }

  group('cold start & loading', () {
    testWidgets(
      'renders cached room while fetchRoom is pending, and shows full-screen spinner without cache',
      (tester) async {
        final repo = InMemoryRoomRepository(
          paired: true,
          cachedRoom: const RoomInfo(
            room: 'ab12',
            self: 'meng',
            nodes: [RoomNode(name: 'cached-laptop', status: NodeStatus.online)],
          ),
        );
        await repo.createIdentity();
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'meng',
            nodes: [RoomNode(name: 'fresh-gpu', status: NodeStatus.online)],
          ),
        )..gate = Completer<void>();
        final controller = RoomController(repo, client);
        addTearDown(controller.dispose);

        await mountAppShell(tester, roomController: controller);
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);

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

        // Unmount before testing cold start without cache.
        await tester.pumpWidget(const SizedBox.shrink());
        await tester.pump();
        final coldRepo = InMemoryRoomRepository(paired: true);
        await coldRepo.createIdentity();
        final coldClient = FakeRoomClient()..gate = Completer<void>();
        final coldController = RoomController(coldRepo, coldClient);
        addTearDown(coldController.dispose);

        await mountAppShell(tester, roomController: coldController);
        expect(coldController.status, RoomStatus.connecting);
        expect(find.byType(RoomPage), findsNothing);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);

        coldClient.gate!.complete();
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        expect(find.byType(RoomPage), findsOneWidget);
      },
    );

    testWidgets(
      'uses unified TunnSurfaceOverlay in RoomStatus.loading before connecting',
      (tester) async {
        final controller = RoomController(
          _HangingRoomRepository(),
          FakeRoomClient(),
        );
        addTearDown(controller.dispose);
        await tester.pumpWidget(buildAppShell(roomController: controller));
        await tester.pump();

        expect(controller.status, RoomStatus.loading);
        expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
      },
    );

    testWidgets(
      'running System VPN does not receive empty nodes while loading or errored, propagates on ready, and stops on disconnect',
      (tester) async {
        final vpn = FakeSystemVpnService(
          currentState: const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'tokyo-vps',
            exitStatus: 'direct-wan',
          ),
        );
        addTearDown(vpn.close);

        final repo = InMemoryRoomRepository(paired: true);
        await repo.createIdentity();
        final client = _ProgrammableRoomClient();
        final controller = RoomController(repo, client);
        addTearDown(controller.dispose);

        final browserWorkspace = BrowserWorkspaceController(
          roomController: controller,
          startProxy: () async => testSocksEndpoint,
          systemVpn: vpn,
        );
        addTearDown(browserWorkspace.dispose);
        await tester.pump();
        expect(browserWorkspace.isSystemVpnActive, isTrue);
        expect(browserWorkspace.exitNodeName, 'tokyo-vps');

        await mountAppShell(
          tester,
          roomController: controller,
          browserWorkspace: browserWorkspace,
        );

        // Connecting with room == null: no [] push and exit preserved.
        expect(controller.status, RoomStatus.connecting);
        expect(vpn.updateNodesCalls, isEmpty);
        expect(browserWorkspace.exitNodeName, 'tokyo-vps');

        // Transient error with room == null: still no [] push.
        client.nextFetch.completeError(const AppFailure('temporary timeout'));
        await settleAppShell(tester);
        expect(controller.status, RoomStatus.error);
        expect(vpn.updateNodesCalls, isEmpty);
        expect(browserWorkspace.exitNodeName, 'tokyo-vps');

        // Fetch succeeds with tokyo-vps: propagated and exit preserved.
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
        expect(vpn.updateNodesCalls.last, [
          {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
        ]);
        expect(browserWorkspace.exitNodeName, 'tokyo-vps');

        // Live room update removes tokyo-vps -> propagated and exit cleared.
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

        // Disconnect (needsSetup) clears browser nodes and stops System VPN.
        await controller.disconnect();
        await settleAppShell(tester);
        expect(controller.status, RoomStatus.needsSetup);
        expect(browserWorkspace.nodes, isEmpty);
        expect(vpn.stopCalls, 1);
      },
    );
  });

  group('room-leaving teardown', () {
    Future<
      ({
        TerminalWorkspaceController workspace,
        FakeSocksBackend socksBackend,
        TunnSocksProxy proxy,
        RoomController roomController,
        BrowserWorkspaceController browserWorkspace,
      })
    >
    mountTeardownShell(
      WidgetTester tester, {
      required RoomClient client,
    }) async {
      final terminalRepo = FakeTerminalRepository.immediate(
        FakeTerminalSession(),
      );
      final workspace = TerminalWorkspaceController(terminalRepo);
      addTearDown(workspace.dispose);

      final socksBackend = FakeSocksBackend();
      final proxy = TunnSocksProxy(socksBackend);
      final browserStorage = BrowserStorageRepository(MemoryKvStore());
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        client,
      );
      addTearDown(roomController.dispose);

      final browserWorkspace = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: proxy,
        storage: browserStorage,
      );
      addTearDown(browserWorkspace.dispose);

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: terminalRepo,
        workspaceController: workspace,
        browserStorage: browserStorage,
        socksProxy: proxy,
        browserWorkspace: browserWorkspace,
      );

      final session = workspace.open(buildHost('gpu'));
      await session.connect();
      browserWorkspace.newTab(url: 'http://gpu.tunn:8080');
      proxy.start(relay: 'tunn.sh', keyPem: 'KEY');
      return (
        workspace: workspace,
        socksBackend: socksBackend,
        proxy: proxy,
        roomController: roomController,
        browserWorkspace: browserWorkspace,
      );
    }

    testWidgets(
      'Re-enroll from error state closes sessions, browser tabs, and SOCKS proxy',
      (tester) async {
        final h = await mountTeardownShell(
          tester,
          client: FakeRoomClient(error: const AppFailure('relay unreachable')),
        );
        expect(h.roomController.status, RoomStatus.error);

        await tester.tap(find.text('Re-enroll'));
        await settleAppShell(tester);

        expect(h.roomController.status, RoomStatus.needsSetup);
        expect(find.byType(OnboardingPage), findsOneWidget);
        expect(h.workspace.sessions, isEmpty);
        expect(h.browserWorkspace.tabCount, 0);
        expect(h.proxy.isRunning, isFalse);
        expect(h.socksBackend.stoppedAddrs, ['127.0.0.1:54321']);
      },
    );

    testWidgets(
      'Room-menu Disconnect confirms open work and tears down sessions, browser tabs, and SOCKS proxy',
      (tester) async {
        final h = await mountTeardownShell(
          tester,
          client: FakeRoomClient(
            info: const RoomInfo(
              room: 'r1',
              self: 'ios',
              nodes: [
                RoomNode(
                  name: 'gpu',
                  status: NodeStatus.online,
                  hostKey: 'ssh-ed25519 AAAA',
                ),
              ],
            ),
          ),
        );
        expect(h.roomController.status, RoomStatus.ready);

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(
          find.byWidgetPredicate((widget) => widget is PopupMenuButton),
        );
        await settleAppShell(tester);
        await tester.tap(find.text('Disconnect'));
        await settleAppShell(tester);

        final confirm = find.widgetWithText(FilledButton, 'Disconnect');
        await tester.tap(
          confirm.evaluate().isNotEmpty
              ? confirm
              : find.widgetWithText(TextButton, 'Disconnect'),
        );
        await settleAppShell(tester);

        expect(h.roomController.status, RoomStatus.needsSetup);
        expect(find.byType(OnboardingPage), findsOneWidget);
        expect(h.workspace.sessions, isEmpty);
        expect(h.browserWorkspace.tabCount, 0);
        expect(h.proxy.isRunning, isFalse);
        expect(h.socksBackend.stoppedAddrs, ['127.0.0.1:54321']);
      },
    );

    testWidgets(
      'disconnecting while a pushed route is open pops routes to root',
      (tester) async {
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'r1',
              self: 'ios',
              nodes: [
                RoomNode(
                  name: 'gpu',
                  status: NodeStatus.online,
                  hostKey: 'ssh-ed25519 AAAA',
                ),
              ],
            ),
          ),
        );
        addTearDown(roomController.dispose);

        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: FakeTerminalRepository.completing(),
        );

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.text('gpu'));
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        tester
            .widget<RoomPage>(find.byType(RoomPage, skipOffstage: false))
            .onDisconnect();
        await settleAppShell(tester);

        expect(roomController.status, RoomStatus.needsSetup);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byType(OnboardingPage), findsOneWidget);
      },
    );
  });

  group('SOCKS & relayHostKey sync', () {
    testWidgets(
      'TunnApp restarts running proxy on clearRelayHostKey (with same-key TOFU) and setRelay without stale override',
      (tester) async {
        const pinnedKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPINNED1';
        final backend = _SequentialSocksBackend(basePort: 55000);
        final proxy = TunnSocksProxy(backend);
        final roomController = RoomController(
          InMemoryRoomRepository(
            paired: true,
            relay: const RelayConfig(
              host: 'relay-a.example',
              hostKey: pinnedKey,
            ),
          ),
          FakeRoomClient(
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
          ),
        );
        addTearDown(roomController.dispose);
        final deps = buildTestAppDependencies(
          roomController: roomController,
          socksProxy: proxy,
        );

        await tester.pumpWidget(TunnApp(deps: deps));
        await settleAppShell(tester);

        await openBrowser(tester);
        expect(find.byType(BrowserPage), findsOneWidget);
        expect(backend.starts, hasLength(1));
        expect(backend.starts.single['relay'], 'relay-a.example');
        expect(backend.starts.single['relayHostKey'], pinnedKey);
        const initialAddr = '127.0.0.1:55001';
        final browserPage = tester.widget<BrowserPage>(
          find.byType(BrowserPage),
        );
        expect(browserPage.workspace.endpoint?.addr, initialAddr);

        await roomController.clearRelayHostKey();
        await settleAppShell(tester, frames: 5);

        expect(backend.stoppedAddrs, contains(initialAddr));
        expect(
          backend.starts.any((call) => call['relayHostKey'] == ''),
          isTrue,
        );
        expect(backend.starts.last['relayHostKey'], pinnedKey);
        final addrAfterReset = proxy.endpoint!.addr;
        expect(addrAfterReset, isNot(initialAddr));
        expect(browserPage.workspace.endpoint?.addr, addrAfterReset);

        final startsBeforeSetRelay = backend.starts.length;
        await roomController.setRelay(
          const RelayConfig(host: 'relay-b.example', port: 2222),
        );
        await settleAppShell(tester, frames: 5);

        expect(backend.stoppedAddrs, contains(addrAfterReset));
        expect(backend.starts.length, startsBeforeSetRelay + 1);
        expect(backend.starts.last['relay'], 'relay-b.example:2222');
        expect(backend.starts.last['relayHostKey'], '');
        expect(browserPage.workspace.endpoint?.addr, isNot(addrAfterReset));
      },
    );

    testWidgets(
      'didUpdateWidget syncs network config when deps.relayHostKey or deps.socksProxy changes',
      (tester) async {
        final backend1 = _SequentialSocksBackend(basePort: 56000);
        final proxy1 = TunnSocksProxy(backend1);
        final roomController = await readyRoomController(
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
            builder: (context, _) => buildAppShell(
              roomController: roomController,
              terminalRepository: terminalRepo,
              workspaceController: workspaceController,
              themeController: themeController,
              browserStorage: browserStorage,
              browserWorkspace: browserWorkspace,
              socksProxy: proxyOverride.value,
              relayHostKey: relayHostKeyOverride.value,
            ),
          ),
        );
        await settleAppShell(tester);

        await openBrowser(tester);
        expect(backend1.starts.single['relayHostKey'], 'ssh-ed25519 KEY-A');
        final browserPage = tester.widget<BrowserPage>(
          find.byType(BrowserPage),
        );

        relayHostKeyOverride.value = 'ssh-ed25519 KEY-B';
        await settleAppShell(tester, frames: 5);
        expect(backend1.stoppedAddrs, ['127.0.0.1:56001']);
        expect(backend1.starts.last['relayHostKey'], 'ssh-ed25519 KEY-B');
        expect(browserPage.workspace.endpoint?.addr, '127.0.0.1:56002');

        final backend2 = _SequentialSocksBackend(basePort: 57000);
        final proxy2 = TunnSocksProxy(backend2)
          ..start(relay: 'stale.example', keyPem: 'OLD');
        proxyOverride.value = proxy2;
        await settleAppShell(tester, frames: 5);
        expect(backend2.stoppedAddrs, ['127.0.0.1:57001']);
        expect(backend2.starts.last['relay'], 'tunn.sh');
        expect(backend2.starts.last['relayHostKey'], 'ssh-ed25519 KEY-B');
        expect(browserPage.workspace.endpoint?.addr, '127.0.0.1:57002');
      },
    );

    testWidgets(
      'room updates while BrowserPage is mounted fire systemVpn.updateNodes and socks updateNodes exactly once',
      (tester) async {
        final backend = _SequentialSocksBackend(basePort: 58000);
        final proxy = TunnSocksProxy(backend);
        final vpn = FakeSystemVpnService(
          currentState: const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'laptop',
            exitStatus: 'direct-wan',
          ),
        );
        addTearDown(vpn.close);

        final roomController = await readyRoomController(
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
        addTearDown(roomController.dispose);

        await mountAppShell(
          tester,
          roomController: roomController,
          socksProxy: proxy,
          systemVpn: vpn,
        );
        await openBrowser(tester);
        vpn.updateNodesCalls.clear();
        backend.updatedNodes.clear();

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

        expect(vpn.updateNodesCalls, hasLength(1));
        expect(vpn.updateNodesCalls.single, [
          {'name': 'laptop', 'host_key': 'ssh-ed25519 LAPTOP-1'},
          {'name': 'gpu-box', 'host_key': 'ssh-ed25519 GPU-1'},
        ]);
        expect(backend.updatedNodes, hasLength(1));
      },
    );
  });

  group('RoomWatch AppShell lifecycle', () {
    testWidgets(
      'watcher stream error leaves room intact, and watch lifecycle survives pushed pages and stops on background/disconnect',
      (tester) async {
        final watchSource = FakeRoomWatchSource();
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'meng',
              nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
            ),
          ),
          agentsDecoder: const FakeRoomAgentsDecoder(),
        );
        addTearDown(controller.dispose);

        await mountAppShell(
          tester,
          roomController: controller,
          terminalRepository: FakeTerminalRepository.completing(),
          roomWatch: watchSource,
        );
        expect(watchSource.handles, hasLength(1));

        // Background stops watch, resume restarts it.
        tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
        await tester.pump();
        expect(watchSource.handles.first.stopCount, 1);

        tester.binding.handleAppLifecycleStateChanged(
          AppLifecycleState.resumed,
        );
        await tester.pump();
        expect(watchSource.handles, hasLength(2));
        final second = watchSource.handles[1];

        // Switch to Room, deliver valid sealed agent, then inject errors/close.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        second.controller.add(
          _sealedWatchLine(
            roomId: 'ab12',
            self: 'meng',
            nodeName: 'laptop',
            recipient: controller.identity!,
            agents: const [
              {'tab': 'p1', 'title': 'claude-build', 'state': 'working'},
            ],
          ),
        );
        await settleAppShell(tester);
        expect(find.text('claude-build'), findsOneWidget);

        // Push TerminalPage -> watch stays alive; pop -> reuses handle.
        await tester.tap(find.text('laptop'));
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(second.stopCount, 0);
        Navigator.of(tester.element(find.byType(TerminalPage))).pop();
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsNothing);
        expect(watchSource.handles, hasLength(2));

        // Stream errors/EOF leave room ready & agents intact (never RoomStatus.error).
        second.controller.add('{"error":"unexpected EOF"}');
        second.controller.addError(StateError('stream broke'));
        await second.controller.close();
        await settleAppShell(tester);
        expect(controller.status, RoomStatus.ready);
        expect(controller.errorMessage, isNull);
        expect(
          find.byKey(const ValueKey('room-agent-row:laptop:p1')),
          findsOneWidget,
        );

        // Disconnect stops active watch.
        await controller.refresh();
        await tester.pump();
        final third = watchSource.handles.last;
        await controller.disconnect();
        await tester.pump();
        expect(third.stopCount, 1);
      },
    );

    testWidgets(
      'terminal {"error":...} on NativeRoomWatch tears down handle so refresh restarts watch',
      (tester) async {
        final backend = FakeTunnDialBackend('{}');
        final ports = <ReceivePort>[];
        final nativeWatch = NativeRoomWatch(
          backend,
          createReceivePort: () {
            final port = ReceivePort();
            ports.add(port);
            return port;
          },
        );
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'meng',
              nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
            ),
          ),
          agentsDecoder: const FakeRoomAgentsDecoder(),
        );
        addTearDown(controller.dispose);

        await mountAppShell(
          tester,
          roomController: controller,
          roomWatch: nativeWatch,
        );
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        expect(backend.roomWatchStarts, hasLength(1));

        ports.first.sendPort.send(
          _sealedWatchLine(
            roomId: 'ab12',
            self: 'meng',
            nodeName: 'laptop',
            recipient: controller.identity!,
            agents: const [
              {'tab': 'p1', 'title': 'claude-fix', 'state': 'working'},
            ],
          ),
        );
        await tester.runAsync(pumpEventQueue);
        await settleAppShell(tester);
        expect(find.text('claude-fix'), findsOneWidget);

        ports.first.sendPort.send('{"error":"unexpected EOF"}');
        await tester.runAsync(pumpEventQueue);
        await tester.pump();

        expect(controller.status, RoomStatus.ready);
        await controller.refresh();
        await tester.pump();
        expect(backend.roomWatchStarts, hasLength(2));
        expect(ports, hasLength(2));
      },
    );

    testWidgets(
      'didUpdateWidget re-syncs room watch when roomWatch or relayHostKey changes',
      (tester) async {
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'meng',
              nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
            ),
          ),
        );
        addTearDown(controller.dispose);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);
        final themeController = ThemeController(InMemoryThemePreferences());
        addTearDown(themeController.dispose);
        final browserStorage = BrowserStorageRepository(MemoryKvStore());
        final watchA = FakeRoomWatchSource();
        final watchB = FakeRoomWatchSource();

        Widget build({
          required RoomWatchSource? roomWatch,
          required String relayHostKey,
        }) => buildAppShell(
          roomController: controller,
          workspaceController: workspace,
          themeController: themeController,
          browserStorage: browserStorage,
          roomWatch: roomWatch,
          relayHostKey: relayHostKey,
        );

        await tester.pumpWidget(
          build(roomWatch: watchA, relayHostKey: 'key-1'),
        );
        await settleAppShell(tester);
        expect(watchA.relayHostKeys, ['key-1']);

        await tester.pumpWidget(
          build(roomWatch: watchA, relayHostKey: 'key-2'),
        );
        await tester.pump();
        expect(watchA.handles[0].stopCount, 1);
        expect(watchA.relayHostKeys, ['key-1', 'key-2']);

        await tester.pumpWidget(
          build(roomWatch: watchB, relayHostKey: 'key-2'),
        );
        await tester.pump();
        expect(watchA.handles[1].stopCount, 1);
        expect(watchB.relayHostKeys, ['key-2']);

        await tester.pumpWidget(build(roomWatch: null, relayHostKey: 'key-2'));
        await tester.pump();
        expect(watchB.handles[0].stopCount, 1);
      },
    );
  });
}
