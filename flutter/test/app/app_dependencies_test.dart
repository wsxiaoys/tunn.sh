import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_dependencies.dart';
import 'package:tunn_app/app/app_route_state.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/core_doubles.dart';
import '../support/mock_room_management_service.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';
import '../support/vpn_doubles.dart';

class _FakeConnectivity implements NetworkConnectivity {
  final StreamController<void> _controller = StreamController<void>.broadcast();

  @override
  Stream<void> get onNetworkChanged => _controller.stream;

  void emitChange() => _controller.add(null);

  Future<void> close() => _controller.close();
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('AppDependencies', () {
    test(
      'owns and disposes BrowserViewPoolChannel, wires systemVpn and networkConnectivity consistently, and shares redacted diagnostics',
      () async {
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'dev',
              nodes: [
                RoomNode(name: 'box', status: NodeStatus.online),
                RoomNode(name: 'off', status: NodeStatus.offline),
              ],
            ),
          ),
        );
        await roomController.init();
        addTearDown(roomController.dispose);

        final terminalRepo = FakeTerminalRepository.noNetwork();
        final workspace = TerminalWorkspaceController(terminalRepo);
        addTearDown(workspace.dispose);
        final theme = ThemeController(InMemoryThemePreferences());
        addTearDown(theme.dispose);

        final vpn = FakeSystemVpnService();
        addTearDown(vpn.close);
        final connectivity = _FakeConnectivity();
        addTearDown(connectivity.close);

        var relayResetCalls = 0;
        var socksResetCalls = 0;
        final socksProxy = TunnSocksProxy(
          FakeSocksBackend(),
          resetInvoker: (_) async {
            socksResetCalls += 1;
            return '{"ok":true,"addr":"127.0.0.1:59001"}';
          },
        );
        final debugLogStore = DebugLogStore(
          enabled: true,
          files: [
            DebugLogFile(
              name: 'tunn.log',
              updatedAt: DateTime.utc(2026, 12, 26),
              sizeBytes: 12,
              lines: const ['hello-log'],
            ),
          ],
        );
        addTearDown(debugLogStore.dispose);

        final deps = AppDependencies.create(
          themeController: theme,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          socksProxy: socksProxy,
          systemVpn: vpn,
          networkConnectivity: connectivity,
          resetRelay: () async => relayResetCalls += 1,
          debugLogStore: debugLogStore,
        );

        expect(
          deps.alertController.autoDismissAfter,
          InAppAlertController.defaultAutoDismissAfter,
        );
        expect(
          deps.alertController.autoDismissAfter,
          const Duration(seconds: 10),
        );

        // BrowserViewPoolChannel is owned by AppDependencies when
        // browserWorkspace is created by the composition root.
        expect(deps.browserViewPoolChannel, isNotNull);

        // systemVpn was wired into BrowserWorkspaceController (hydrated via getState).
        await Future<void>.delayed(Duration.zero);
        expect(vpn.getStateCalls, 1);

        // Starting the proxy via BrowserWorkspaceController and emitting a
        // foreground network roam triggers both relay reset and SOCKS reset
        // through the single owner without AppResumeCoordinator holding
        // BrowserSocksProxy directly.
        await deps.browserWorkspace.ensureProxy();
        expect(deps.browserWorkspace.endpoint?.addr, '127.0.0.1:54321');

        connectivity.emitChange();
        await Future<void>.delayed(Duration.zero);
        expect(relayResetCalls, 1);
        expect(socksResetCalls, 1);
        expect(deps.browserWorkspace.endpoint?.addr, '127.0.0.1:59001');

        // Shared diagnostics and debug log attachment helpers.
        deps.browserWorkspace.newTab(url: 'http://box.tunn:3000');
        expect(
          deps.buildRedactedDiagnostics(),
          'room=ready, nodes=1/2 online, sessions=0, browserTabs=1',
        );
        final attachment = await deps.buildDebugLogAttachment();
        expect(attachment, isNotNull);
        expect(attachment!.fileName, 'tunn.log');
        expect(attachment.content, 'hello-log');

        // AppDependencies.create also wires resetRelay into workspaceController
        // so manual terminal reconnects flush pooled relay connections.
        final session = workspace.open(buildHost('box'));
        await session.reconnect();
        expect(relayResetCalls, 2);

        // Disposing AppDependencies disposes owned workspace, stops the proxy,
        // and tears down BrowserViewPoolChannel idempotently.
        deps.dispose();
        expect(deps.isDisposed, isTrue);
        expect(deps.browserWorkspace.isDisposed, isTrue);
        expect(socksProxy.isRunning, isFalse);
        expect(deps.dispose, returnsNormally);
      },
    );

    test(
      'owns RoomManagementController lifecycle, creates DialProbe from sshLibrary, and supplies demo repositories',
      () async {
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'ab12', self: 'dev', nodes: []),
          ),
        );
        await roomController.init();
        addTearDown(roomController.dispose);

        final terminalRepo = FakeTerminalRepository.noNetwork();
        final workspace = TerminalWorkspaceController(terminalRepo);
        addTearDown(workspace.dispose);
        final theme = ThemeController(InMemoryThemePreferences());
        addTearDown(theme.dispose);

        final mgmtService = MockRoomManagementService();
        final deps = AppDependencies.create(
          themeController: theme,
          roomController: roomController,
          terminalRepository: terminalRepo,
          workspaceController: workspace,
          sftpRepository: NoNetworkSftpRepository(),
          browserStorage: BrowserStorageRepository(MemoryKvStore()),
          dialLibrary: FakeTunnDialBackend('{}'),
          sshLibrary: FakeTunnSshBackend(),
          roomManagementService: mgmtService,
        );

        expect(deps.dialProbe, isNotNull);
        expect(deps.roomManagementController, isNotNull);

        final demo = deps.createDemoRepositories();
        expect(demo.target, demoRoomTarget);
        final demoSession = await demo.terminalRepository.connect(
          demo.target,
          columns: 80,
          rows: 24,
        );
        await demoSession.close();

        // Disposing AppDependencies disposes the owned RoomManagementController.
        final mgmt = deps.roomManagementController!;
        deps.dispose();
        expect(
          () => mgmt.addListener(() {}),
          throwsFlutterError,
        );
      },
    );

    test(
      'AppDependencies.production disposes PigeonPushService cleanly and tears down its Pigeon channel and streams',
      () async {
        final tempDir = Directory.systemTemp.createTempSync('tunn_deps_test_');
        addTearDown(() {
          if (tempDir.existsSync()) {
            tempDir.deleteSync(recursive: true);
          }
        });

        final deps = AppDependencies.production(appSupportDir: tempDir);
        final pushService = deps.pushService;
        expect(pushService, isNotNull);

        final messenger =
            TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
        const channel =
            'dev.flutter.pigeon.tunn_app.TunnPushFlutterApi.onDeliveredAlert';

        // Before dispose, TunnPushFlutterApi is registered and responds to messages.
        var deliveredEvents = 0;
        final sub = pushService!.onDeliveredAlert.listen((_) {
          deliveredEvents += 1;
        });
        addTearDown(sub.cancel);

        ByteData? beforeReply;
        await messenger.handlePlatformMessage(channel, null, (ByteData? data) {
          beforeReply = data;
        });
        expect(beforeReply, isNotNull);
        expect(deliveredEvents, 1);

        // Track completion of all 6 broadcast streams exposed by PigeonPushService.
        final doneFutures = <Future<void>>[
          pushService.onToken.drain<void>(),
          pushService.onNotificationTap.drain<void>(),
          pushService.onAlertDismiss.drain<void>(),
          pushService.onDeliveredAlert.drain<void>(),
          pushService.onLiveActivityToken.drain<void>(),
          pushService.onDeepLink.drain<void>(),
        ];

        deps.dispose();
        expect(deps.isDisposed, isTrue);

        // All 6 broadcast StreamControllers must be closed.
        await Future.wait(doneFutures).timeout(const Duration(seconds: 2));

        // After dispose, TunnPushFlutterApi handler must be unregistered (null reply).
        ByteData? afterReply = ByteData(1);
        await messenger.handlePlatformMessage(channel, null, (ByteData? data) {
          afterReply = data;
        });
        expect(afterReply, isNull);
        expect(deps.dispose, returnsNormally);
      },
    );
  });

  group('AppRouteState', () {
    test('tracks root visibility, terminal topmost state, and page/modal re-entrancy', () async {
      final state = AppRouteState();

      expect(state.isRootVisible, isTrue);
      expect(state.isTerminalTopmost, isFalse);
      expect(state.isTerminalRouteActive, isFalse);

      // Opening Terminal makes it topmost and hides root.
      final terminalCompleter = Completer<void>();
      final terminalFuture = state.runPage(AppShellPage.terminal, () async {
        expect(state.isRootVisible, isFalse);
        expect(state.isTerminalTopmost, isTrue);
        expect(state.isPageOpen(AppShellPage.terminal), isTrue);

        // Re-entrant terminal push is skipped.
        final reentrant = await state.runPage(
          AppShellPage.terminal,
          () async => fail('should not run'),
        );
        expect(reentrant, isFalse);

        // Pushing Browser on top of Terminal clears isTerminalTopmost.
        final browserRan = await state.runPage(
          AppShellPage.browser,
          floatingBrowserNodeId: 'node-a',
          () async {
            expect(state.isTerminalTopmost, isFalse);
            expect(state.isRootVisible, isFalse);
            expect(state.activeFloatingBrowserNodeId, 'node-a');
          },
        );
        expect(browserRan, isTrue);
        expect(state.activeFloatingBrowserNodeId, isNull);
        expect(state.isTerminalTopmost, isTrue);

        await terminalCompleter.future;
      });

      terminalCompleter.complete();
      expect(await terminalFuture, isTrue);
      expect(state.isRootVisible, isTrue);
      expect(state.isTerminalTopmost, isFalse);
    });

    test('cleans up page and modal state even when action throws', () async {
      final state = AppRouteState();

      await expectLater(
        state.runPage(AppShellPage.roomInfo, () async {
          expect(state.isPageOpen(AppShellPage.roomInfo), isTrue);
          throw StateError('boom');
        }),
        throwsStateError,
      );
      expect(state.isPageOpen(AppShellPage.roomInfo), isFalse);
      expect(state.isRootVisible, isTrue);

      await expectLater(
        state.runModal(AppShellModal.pairingConfirmDialog, () async {
          expect(state.isModalOpen(AppShellModal.pairingConfirmDialog), isTrue);
          throw StateError('boom');
        }),
        throwsStateError,
      );
      expect(state.isModalOpen(AppShellModal.pairingConfirmDialog), isFalse);
    });

    testWidgets('isTerminalRouteActive reflects Navigator route active state', (
      tester,
    ) async {
      final state = AppRouteState();
      late NavigatorState nav;
      await tester.pumpWidget(
        MaterialApp(
          home: Builder(
            builder: (context) {
              nav = Navigator.of(context);
              return const SizedBox.shrink();
            },
          ),
        ),
      );

      final route = MaterialPageRoute<void>(
        builder: (_) => const SizedBox.shrink(),
      );
      expect(state.enterPage(AppShellPage.terminal), isTrue);
      state.attachRoute(AppShellPage.terminal, route);
      expect(state.isTerminalRouteActive, isFalse);

      unawaited(nav.push(route));
      await tester.pump();
      expect(state.isTerminalRouteActive, isTrue);

      nav.pop();
      await tester.pumpAndSettle();
      state.exitPage(AppShellPage.terminal, route: route);
      expect(state.isTerminalRouteActive, isFalse);
      expect(state.routeFor(AppShellPage.terminal), isNull);
    });
  });
}
